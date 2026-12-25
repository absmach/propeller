# FluxMQ application stream source

This opt-in Manager adapter admits MQTT events into the [execution
store](../../pkg/execution/README.md). It has no worker, publisher or action
client. Existing deployments start no consumer. Configure a live route
in the [Manager execution file](../engine/README.md) after loading the
private [authority](../../pkg/execution/authz/README.md) and migrating the
execution database. Keep shadow comparisons in a separate process.

## Deployment

1. Use a separate application broker and Atom trust domain. Keep the
   [control broker](../../docker/fluxmq/node1.yaml), artifact routes, Manager
   and Proplet credentials out of the application network. Never bridge them.
   Follow the [pinned stream client contract](https://github.com/absmach/fluxmq/blob/3228fd5b3cdb59ac7716779dacc441243bd0a0bb/docs/content/docs/clients/go-client.mdx#L657-L761)
   and [stream fixture](https://github.com/absmach/magistrala/blob/0fbcd9c995dec6533c2be3e90a3ca9cce24e3188/docker/fluxmq/node1.yaml#L142-L191).
   Use a stream queue with a durable volume, broker message size limit at
   most 1 MiB, and retention longer than expected outages and backlog.
   Prefer an exact topic per queue for isolation and throughput.
2. Require broker authentication and per-channel publish ACLs. Bind each
   publisher's external ID to its canonical Atom subject UUID. Only trusted
   broker projection may set origin headers. Give no client or relay direct
   publish access to the queue. Use a dedicated FluxMQ local service with
   exactly one URI SAN, secret, subscribe permission on the queue name and
   **no** publish grants. Set the AMQP 0-9-1 local listener to require
   verified client certificates. Explicitly set both AMQP plain addresses
   and the admin API address to empty strings. Use a private server CA and
   a certificate whose DNS or IP SAN matches the configured address.
3. Use a dedicated scoped Atom consumer with the binding's `consume` rule
   and the channel subscribe grant. Each trigger needs an `invoke` rule
   with this exact stream source, actor publish permission on that channel,
   approved principal, task and workers. Configure any approved action
   separately. Recheck dispatch and effect authority at those boundaries.
   Use distinct output identities and topics. Allow only input devices
   in `publishers`. A device's output cannot be distinguished from its own
   fresh reading if it can republish to the same topic with the same identity.
4. Call `execution.Migrate` once before startup. Migration
   [005](../../pkg/execution/migrations/005_stream_source.sql) adds checkpoint,
   origin, rejection and cache invalidation tables. Use one instance per
   tenant, binding, channel and exact subtopic. Give each route a unique
   group on that stream. A broad queue is supported. Each consumer must
   then traverse unrelated records and record their offsets as rejected.
   Use dedicated queues where access to another tenant's bytes is prohibited.
   Run independent loops with separate connection budgets for noisy tenants.

Example private configuration with illustrative UUIDs and relative paths
resolved beside the JSON file:

```json
{
  "mode": "live",
  "address": "flux.internal:5671",
  "service": "stream-reader",
  "caFile": "ca.crt",
  "certFile": "reader.crt",
  "keyFile": "reader.key",
  "secretFile": "reader.secret",
  "streamId": "telemetry-2026-01",
  "queue": "readings",
  "group": "site-a",
  "startOffset": 0,
  "tenant": "11111111-1111-4111-8111-111111111111",
  "binding": "readings",
  "channel": "22222222-2222-4222-8222-222222222222",
  "subtopic": "sensors/test",
  "publishers": ["33333333-3333-4333-8333-333333333333"],
  "stateKey": "sensor-sequence",
  "batchSize": 16,
  "maxBytes": 65536,
  "maxFanOut": 8,
  "maxPending": 256,
  "retries": 5
}
```

```go
cfg, err := streamsource.Load(path)
if err != nil {
    return err
}
source, err := streamsource.New(cfg, repos.ExecutionDB, authority)
if err != nil {
    return err
}
return source.Start(ctx) // blocking, once per instance
```

Use a trusted Manager background context. Cancel and wait for Start before
closing the pool. Reload credentials by restarting the instance. For rollback,
stop input first, drain or cancel outstanding work and retain the ledger,
checkpoint and receipts. Do not turn on a second independent effect writer.

## Identity and progress

* The exact accepted topic is `m/{tenant}/c/{channel}/{subtopic}`.
  Only the signed-in MQTT publisher's broker-projected `external_id` counts.
  Client ID, user properties and body fields cannot override the route,
  authenticated identity, time, protocol or trace. Keep the original JSON
  bytes and millisecond broker timestamp. Optional reserved W3C trace
  context supplies the trace ID and parent. Ordinary MQTT can have neither.
* The stable event ID is `streamId:queue:0:offset`. The pinned queue is
  single partition (0). Receipt uniqueness also includes tenant and source.
  A separate MQTT publish has a different offset even if its bytes match.
  To recognize two publishes of one physical reading an upstream producer
  needs an authenticated stable ID scoped by publisher and channel, plus
  immutable content and event time. This adapter only deduplicates stream
  replays. It never substitutes a user property for that identity.
* Assign a unique stream ID to each physical stream incarnation. A fresh
  group starts at the **inclusive numeric** startOffset (default 0).
  A positive value explicitly excludes earlier history. Verify it against
  broker inventory before startup. Never reuse a queue name and epoch
  after recreation or reset. FluxMQ does not attest to its incarnation.
  Stop the old reader, provision a new stream ID and group, reconcile any
  missing data and choose the new starting point. A changed stream, queue,
  route, state key or start offset on an existing position fails closed.
* Live groups use `propeller-live-{group}`. PostgreSQL is authoritative.
  Use manual ACK, numeric seek and `x-auto-commit=false` on
  `$queue/{queue}`. No broker commit publish is required. The locked
  position advances one offset together with the receipt, runs and origin,
  or a redacted rejection. Only then ACK the individual delivery. An older
  offset is replayed without advancing. A higher offset stops with ErrGap
  and both positions. Restore the missing records or explicitly reconcile
  the loss before a new group starts. Do not silently reset to first or last.
  Replay in another group only inside the execution receipt retention
  window (at least 30 days after settlement). Never delete active cursors.
  Keep rejection evidence for the replay window too. A redelivery below the
  cursor with neither receipt nor rejection evidence stops with ErrPosition.
* Live replay checks the retained receipt **before** applying current filters
  or fan-out limits. The verified publisher, original payload digest, broker
  timestamp, trace, protocol and physical route must agree. A changed or
  malformed replacement stops with ErrReceiptConflict and no ACK. Recheck
  the original pinned versions against current input permissions, even after
  publication or retirement. A denied replay leaves the cursor unchanged.
  Replaying the same route creates no new run or rejection. A sibling group
  configured for another subtopic records its own route rejection after
  confirming that the original record is unchanged.
* Local matching caches up to 128 active versions for the exact source.
  A per-tenant epoch tracks registry publication and eligibility in PostgreSQL.
  Extending a valid Atom lease refreshes cached deadlines without interrupting
  in-flight authorization. When the refresh counter changes, the consumer
  checks for a route that became eligible again after its old deadline.
  After a previously active Atom rule loses its lease, an unavailable
  source, changing revision or temporary worker readiness failure holds
  the whole route at that offset. The reader retries once per second with
  fresh service authorization and no open database transaction. It must
  observe renewal or a definitive decision before advancing. Disabled,
  deleted, denied and operator-paused rules remain excluded. Read-only
  comparison roles need tenant-scoped access to the tenant, trigger_id
  and failure columns of `execution_atom_bindings` for this check.
  A final check rolls back stale selections,
  including empty ones. On a race with publication, expiry or a competing
  receipt, reselect and reauthorize up to twice on the same connection
  before using the connection retry budget. Resolve typed filters and
  arguments locally, then authorize each match outside locks.
  Authorization failures leave the position unchanged. Malformed data,
  wrong topic, publisher or protocol, invalid metadata and oversize bodies
  are counted with fixed codes. No rejected body is persisted. A missing
  transport identity cannot be acknowledged safely.
* Prefetch and batch size are 1–64. Check service access before subscribing
  and before each batch of up to five seconds. Do not wait for a batch to
  fill. The pinned broker can wait for a single ACK. Each active instance
  handles one input at a time. Max fan-out is 1–128 with a 16 MiB combined
  argument ceiling. Exceeding these limits stops admission without truncation.
  Use the same maxPending (maxFanOut through 10000) across tenant routes.
  Pending stream runs and a nonempty static stateKey are checked across
  Managers under a tenant transaction lock. For that key, successive inputs
  wait until all runs of the prior input are terminal. A single input's
  fan-out can run concurrently. Use one ordered partition per key. Each
  receipt saves maxPending. The strictest bound among open stream receipts
  applies to the tenant. Manual retries use the same lock and return
  `execution.ErrStreamCapacity` without reopening a run if another input
  owns the key or the budget is full. Retry after that work settles.
  Admission waits outside locks and rechecks authority. Connection and
  admission errors use 0–10 retries with exponential delay capped at 3.2 seconds.

## Shadow and observation

Use a separate subscribe-only service, group, read-only execution database
role and authority with no writer credentials. For shadow runs use reviewed
snapshots without output bindings or a read-only copy of the registry with
equivalent admission policy. Set mode to `shadow`. The group is always
`propeller-shadow-{group}`. Its independent in-memory position survives
reconnects and restarts from startOffset on a new instance. It never writes
a position, rejection, receipt, run or effect and cannot dispatch. ACKs
only release its own deliveries.

Read `Status()` through tenant-authorized administration. Offsets are the
next expected and last observed delivery (-1 before the first). Counters
are process-local. RetentionHeadroomKnown is false because the transport
does not report the retention floor. Monitor broker storage independently.
Drain `Decisions()` for accepted and rejected records. Both carry a stable
event ID derived from the verified transport offset. Join that ID to a
separately trusted test input and use the exact trigger IDs
and revisions to simulate the function in isolation. The feed reports
admission decisions only. It contains no arguments or outputs. Its 64 slots
are best effort. Check Dropped and replay from the desired start on loss.

## Checks

Use disposable PostgreSQL 15 schemas for the Go suite. The benchmark times
decoding and local matching, excluding PostgreSQL, Atom and transport.
The Python test uses the [authority fixture](../../tools/ci/test-execution-authority.py)
and its prerequisites (including pika, PyYAML, PostgreSQL and OpenSSL).
All servers, ports, credentials and data are temporary.

```sh
go test -race -count=3 -shuffle=on ./manager/streamsource/...
go test -run TestNoisyTenant -bench BenchmarkMatch -benchmem -v ./manager/streamsource
export CI_CLI="$PWD/build/cli" PG_BIN=/usr/lib/postgresql/15/bin
export ATOM_BIN=/path/to/atom-73bb216c7 PROTON_BIN=/path/to/proton-73bb216c7
export FLUXMQ_BIN=/path/to/fluxmq-v1.0.0 APPLICATION_FLUXMQ_BIN=/path/to/fluxmq-3228fd5b3c
python3 tools/ci/test-stream-source.py
STREAM_RETENTION_TEST=1 python3 tools/ci/test-stream-source.py
```

The second invocation publishes a full 64 MiB segment of incompressible
data and waits just over five minutes for real eviction. The first verifies
the original stream group and a conventional MQTT subscriber separately.
Ordinary MQTT delivery before and after restart establishes continuity
only. No equivalent offline recovery guarantee is assumed.

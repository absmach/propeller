# Approved deliveries

These adapters implement [actions.Adapter](../actions/README.md) for a trusted
host. They start no loops and register no destinations by default. The component
can return only the approved boolean decision. Deployment code supplies
destinations, credentials, renderers and current authorization checks.

## Setup

1. Back up the execution database and private volume together. On the assembled
   feature branch apply `execution.Migrate(ctx, db)` after the preceding source
   migrations. [006](../migrations/006_delivery.sql) adds the delivery ledger
   and private object index. Use the same PostgreSQL database and private volume
   on every replica, including during a writer handoff.
2. Configure a pinned [action template](../actions/README.md) with an explicit
   `destination` and scalar `payload`. Bind exactly the same tenant, trigger,
   principal, versioned template, output and field names in a `delivery.Config`.
   Each registration name must be unique. Keep old versions and their routes
   immutable for outstanding work. Never use event data to configure an adapter.
3. Supply a live `Authorize(ctx, Access) error` function. Check the tenant,
   destination enabled state, original actor, runner, trigger and operation
   against current application policy. Check data access for Render and
   publisher/channel permission for Publish. For Notify and Inspect check the
   actual registered recipient or webhook and any referenced file, including
   permission to share it with that recipient. For Download, authenticate the
   reader first and check their current permission on that exact tenant,
   delivery key and file. The reader replaces the initiating actor in this
   check. Source, event ID and revision are absent on downloads. Deny unknown
   cases, return `delivery.ErrUnavailable` for a temporary authorization outage
   and return nil only on explicit approval. Do not cache grants across calls.
4. Set a timeout between zero (exclusive) and five minutes per operation,
   leaving room for all steps, local completion and recovery within the apply
   lease. Every call inherits the shorter parent deadline. The renderer,
   publisher and authorization callback must honor cancellation and bound their
   own I/O. A send rechecks access after acquiring its database reservation.
   The provider must enforce any conditions required atomically at acceptance.

For example, a trusted host can construct a notification registration as follows.
The private configuration supplies the token and exact HTTPS route.

```go
cfg := delivery.Config{
    Name: "reports-mail-v1", Tenant: tenant, TriggerID: trigger, Principal: runner,
    Action: execution.Action{ActionTemplate: "report-v1", OutputID: "report"},
    Fields: []string{"window"}, Timeout: 5 * time.Second, Authorize: checkCurrent,
}
gateway := delivery.Endpoint{URL: mailURL, Token: token, Lookup: true}
sender, err := delivery.NewMail(db, cfg, gateway, recipient, nil)
if err != nil {
    return err
}
reg := actions.Registration{Name: cfg.Name, Adapter: sender}
executor, err := actions.Load(path, store, registry, catalog, authority, reg)
```

Pass only approved registrations to the Manager composition root. Fail startup
on a configuration error. The executor checks the active lifecycle, reviewed
mapping and execution authority, reserves the action, then calls the adapter.
Use the normal Apply, ReapExpired and Scan loops. Never call Send directly from
a browser, component, operator retry handler or reconciliation worker.

## Guarantees

| Adapter | Confirmed evidence | Recovery boundary |
| --- | --- | --- |
| Stream | Acknowledged publish to the fixed application output topic | A failed publish may have reached the broker. An ambiguous acknowledgement requires independent review. |
| Artifact | One published reference with verified size and SHA-256 for this tenant, rendition and key | Retries reuse the winner. Missing or damaged winners cannot confirm a lookup. |
| Mail | A matching receipt from the configured mail gateway | Confirmation means gateway acceptance. Mailbox delivery remains a separate provider concern. |
| Webhook | A matching receipt from the registered HTTPS route | Use provider deduplication by key and optional read-only lookup. An ordinary HTTP status alone is inconclusive. |

### Stream

Open a dedicated application session using the deployment's TLS broker
address, for example `tls://broker.internal:8883`. Supply a unique client ID
and credentials scoped to the one output topic.

```go
publisher, err := mqtt.NewAcknowledgedPublisher(address, id, username, password, 5*time.Second, tlsConfig)
if err != nil {
    return err
}
defer publisher.Close() // keep this scope alive until the host drains all calls
stream, err := delivery.NewStream(db, cfg, channel, publisher)
if err != nil {
    return err
}
reg := actions.Registration{Name: cfg.Name, Adapter: stream}
```

This publisher owns one clean MQTT 3.1.1 session with QoS 1. It waits for
PUBACK, disables automatic reconnect and connection retries, and never shares
its in-memory packet store with another session. Ordinary `mqtt.PubSub`
clients are rejected at registration. They retain automatic reconnect for
Manager and Proxy, where Paho can complete an old token while replacing it
for replay before the broker acknowledges anything. Do not wrap such a
client as a custom publisher.

Use a short transport timeout and ACLs restricted to
`m/{tenant}/c/{channel}/outputs/{name}`. Keep this identity out of the input
publisher list. Never share control, artifact or input credentials. The
[stream source](../../../manager/streamsource/README.md) excludes output topics.
The adapter also denies the source channel and checks the original durable
input for reserved `propellerOrigin` and `hops` fields before publication.
The hop limit is one. Never configure a bridge that strips these markers and
reintroduces the message as a trusted new reading.

The JSON envelope carries `deliveryId`, `traceId`, `hops: 1`, selected `fields`
and `propellerOrigin` with original tenant, source, event ID and actor. Metadata
comes from the verified input. Downstream consumers must deduplicate by
delivery ID because the broker can redeliver.

After connection loss, drain in-flight calls, close the publisher and
recreate the registration with a fresh session. Keep the same ledger.
A wait that expires before acquiring publish capacity or a disconnected
client that refuses the message can retry with the same delivery ID.
Custom publishers may wrap `mqtt.ErrNotSubmitted` only with proof that no
queue or transport accepted the message. A timeout inside the broker client
or a missing acknowledgement requires reconciliation.

### Private files and trusted report composition

Open a dedicated absolute directory owned by the Manager service, mode 0700,
outside any web root. Use a durable filesystem with exclusive creation and
directory sync. Only this adapter may write the bucket. Call
`NewArtifact(db, cfg, dir, mediaType, maxBytes, render)` once per rendition.
Use separate immutable destination names for `text/csv` and `application/pdf`.
Set a positive size limit up to 64 MiB. Budget for bounded read-back memory
per concurrent operation. Close the adapter after draining calls.

The host callback has signature
`func(context.Context, actions.Effect, io.Writer) error`. Read only authorized,
bounded inputs and write the complete file synchronously. Return an error on
any failure, including a failed renderer, and `delivery.ErrDenied` on revocation.
Never retain the writer. The adapter rejects overflow even if the callback
ignores a write error. It creates a private mode 0600 object per attempt and
upload, syncs it, verifies its digest and length, and checks authority again
before promotion. A unique partial index selects one winner. Promotion is a
database transition, so no copy or rename can overwrite another winner.
The winning reference is an opaque UUID, media type, size and SHA-256.
`Winner(ctx, effect)` verifies the pinned request and object.
An explicit denial during post-promotion inspection returns `Refused` from
`Send`. The winner stays private. A temporary verification outage at this
point returns `Unknown`. Read-only `Lookup` requires a verified winner to
confirm publication and returns `Unknown` for denied or missing evidence.
`Download(ctx, tenant, actor, ref)` verifies the exact reference and file before
returning bytes and rechecks permission before release. Never expose paths,
temporary objects or a public bucket URL.

Exclusive creation holds a row lock on the unexpired temporary reservation.
If cleanup got there first, creation stops before opening the file. Use the
execution database's pgx stdlib driver. Its native transaction applies the
caller deadline to each database operation and keeps the lock across the
synchronous filesystem open even if cancellation arrives during creation.
The adapter releases the lock and checks cancellation before rendering.

Run `Cleanup(ctx, limit)` periodically with a batch of 1 to 64. Abandoned
uploads become eligible after ten minutes. A database claim makes an orphan
ineligible for promotion before unlinking it. Cleanup syncs the directory
before deleting the orphan row, including on retry after an interrupted unlink.
Keep winners and delivery evidence through the entire replay horizon,
including after input receipt cleanup. Plan private storage capacity and
coordinate any later retirement with application reference retention.

[The tested application example](notification_test.go) implements a single
registered adapter in `TestTrustedReportComposition`. It calls CSV Send, test
PDF Send and mail Send in order with the same effect, stopping at the first
non-confirmed step. The PDF renderer reads the authorized CSV winner. Pass the
PDF adapter to `NewMail` to bind the notification to that exact winner.
The gateway gets only the opaque reference and selected fields. A retry after
a known failure reuses both files. Lookup checks the final notification only.
A crash after publication and before mail starts leaves the run uncertain.
An existing file proves only publication. Follow the procedure below before
retrying mail.

### HTTPS gateway contract

`NewMail(db, cfg, endpoint, recipient, file)` fixes a single mailbox.
`NewWebhook(db, cfg, endpoint, file)` fixes the webhook. Use nil for no file.
Both use a dedicated TLS transport, optional private CA roots, no environment
proxy, no cookies, no redirect following, no automatic decompression and no
connection reuse. Each request gives DNS, TCP and the TLS handshake one
shared deadline, including any shorter caller budget. Restrict egress and
DNS to the approved gateway. Supply a
scoped bearer token from trusted secret storage. Do not put credentials in a
URL or log configuration, raw bodies, receipts, effects or authorization errors.

POST JSON contains `deliveryId`, `kind` (mail or webhook), `template`, `fields`,
and if configured, `recipient` and `file`. The provider implements the reviewed
template and treats fields strictly as data. The `Idempotency-Key` header is
[actions.BusinessKey](../actions/README.md), stable across attempts. Require
the provider to retain any deduplication and lookup records through the replay
horizon. With `Lookup: true`, GET on the same route uses that header and
credential without resubmitting the body. Accept only HTTP 200 with at most
16 KiB of headers and 4096 bytes of JSON. A positive example follows.

```json
{"deliveryId":"<same key>","outcome":"confirmed","receipt":"<opaque receipt>"}
```

Only a matching POST response may explicitly attest to `not_sent` (retryable)
or `refused` (rejected), both without a receipt. A dial or TLS timeout before
obtaining a connection also proves non-submission. After submission, timeouts,
truncation, redirects, oversized responses, mismatches and malformed evidence
produce `unknown`. A negative search cannot prove non-acceptance.

## Recovery and rollback

* PostgreSQL reserves one external send per tenant and logical key before
  provider I/O. A timeout waiting for a database connection before reservation
  returns `not_sent`. An ambiguous reservation result stays `unknown`.
  The digest binds the request, identity and route. Only a
  different attempt after proven non-acceptance or rejection can submit again.
  Immediate confirmation stores a SHA-256 receipt fingerprint. The original
  provider ID, endpoint, mailbox, token and payload stay out of the ledger.
* An ambiguous send stays fenced. The executor persists `uncertain` and
  `delivery_unknown`. Ordinary retry and cancellation cannot reopen it.
  Scan can use a matching local confirmation or a positive gateway GET to
  reconcile the execution action. Lookup is read-only, so a late GET leaves
  the original send reservation fenced even after execution succeeds.
* If a crash interrupts completion after a refusal, lookup uses the durable
  refusal as proof of non-acceptance only for the matching request and attempt.
  Reconciliation records a failed action that requires an authorized manual
  retry. A refusal from another attempt cannot clear uncertainty.
* For an unresolved row, pause the trigger, drain and fence all writers,
  including any provider queues. Record the tenant, run, generation, action
  UUID, logical key and attempt in a restricted incident record. Check the
  immutable route, request digest and independent broker or gateway records.
  If acceptance is proven, reconcile with `store.Reconcile` for the exact
  run, generation and action UUID using `execution.Confirmed`. If it is unknown,
  leave it paused. Never infer non-acceptance from absence or a timeout.
* Only with definitive proof that the attempt was never accepted and cannot
  complete later may a privileged recovery operator mark its matching
  `execution_deliveries` row `not_sent`. Guard this change by tenant, key,
  request digest, attempt and current `unknown` outcome. Require one matching
  row, retain the evidence and let Scan settle it as failed. For a proven crash
  before reservation, there is no row to update. Use the store's generation-
  and action-fenced Reconcile with `execution.NotSent` only after independently
  verifying the pre-send boundary. Then require an explicit authorized Retry.
  Never delete or reset an uncertain reservation to induce a retry.
* To roll back, stop new claims, finish or reconcile reservations, pause the
  affected triggers and remove the registrations and matching templates
  together. Keep private downloads authorized, retain migration 006, the
  immutable files and deduplication records, and prevent a second writer from
  resuming without the same delivery keys and evidence.

## Reproduce

Use Go 1.27.3 and a disposable PostgreSQL 15 database with schema privileges.
Each test migrates a unique schema and drops only that schema. The tests use
private temporary filesystem buckets, a Paho client with a simulated broker,
loopback TLS gateways and synthetic CSV and PDF bytes. No live deliveries,
broker or external renderer are required.

```sh
export PROPELLER_EXECUTION_TEST_DSN='<disposable PostgreSQL DSN>'
go test -race -shuffle=on -count=5 ./pkg/mqtt ./pkg/execution/delivery
go test -race -count=1 ./pkg/execution/...
go vet ./pkg/mqtt ./pkg/execution/...
golangci-lint run --allow-serial-runners ./pkg/mqtt ./pkg/execution/delivery
```

The PostgreSQL tests skip when the DSN is absent. The wider execution suite
has separate opt-in live Atom and Proplet fixtures.

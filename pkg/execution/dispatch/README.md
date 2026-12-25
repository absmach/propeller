# Private execution protocol v1

The Manager calls a reviewed Wasmtime Proplet over a dedicated TCP listener
using mutual TLS 1.3. Ordinary task discovery and invoke messages never enter
this listener. A broker subscriber, a claimed worker ID and an optional
JSON-RPC envelope from #274 cannot identify either peer. There is no legacy
fallback. Disable the listener by leaving `PROPLET_EXECUTION_LISTEN` unset.

## Provisioning and rollout

1. Deploy the [execution storage](../README.md) and the Proplet with the
   triggered Wasmtime runtime (#332). Keep claims stopped. Configure a
   private, routable endpoint for each worker. Restrict inbound connections
   to Managers. Synchronize database, Manager and worker clocks.
2. Issue separate worker server and Manager client certificates with the
   appropriate EKUs. Use a dedicated private CA, a DNS SAN for each server
   and one distinct leaf and key per worker. Distribute private keys through
   protected files. Pin each peer's SHA-256 over the leaf certificate DER
   independently of discovery and the payload. Never reuse MQTT credentials.
3. Set the variables below on the Proplet. For each trusted Manager route,
   configure `Worker.Tenant`, `ID`, `Pool`, `Address` (host and port),
   `ServerName` (the DNS SAN), `Roots` (the server CA pool), `Certificate`
   (the Manager client key pair) and `PeerSHA256` (32 raw bytes). Treat the
   configuration as immutable. Duplicate tenant/worker pairs or server pins
   fail construction. The worker checks the Manager chain and client pin
   before reading a frame. The Manager verifies the server name, chain and
   pin before sending one.
4. Probe and activate the reviewed version before starting the claim loop.
   A worker must support v1 and the entire pinned profile. An incompatible
   worker is skipped before any arguments are sent. The external runtime
   cannot fall back to ordinary execution.
5. For rollback or key rotation, stop claims and drain or fence outstanding
   attempts. Replace certificates and trust settings together, restart,
   recheck readiness and reap expired leases before resuming. To roll back
   execution, keep claims stopped and remove the listener settings. Preserve
   the database and pending action keys.

| Proplet setting | Value |
| --- | --- |
| `PROPLET_ENTITY_ID` | Existing local worker ID, equal to the Manager route |
| `PROPLET_EXECUTION_LISTEN` | Private IP and port, e.g. `127.0.0.1:9443` for a local test |
| `PROPLET_EXECUTION_TENANT` | One authorized execution tenant per listener |
| `PROPLET_EXECUTION_POOL` | Reviewed worker pool |
| `PROPLET_EXECUTION_CA` | PEM file of trusted Manager CA certificates |
| `PROPLET_EXECUTION_CERT`, `PROPLET_EXECUTION_KEY` | PEM server chain and private key files |
| `PROPLET_EXECUTION_MANAGER_SHA256` | 64 hex digits for the authorized Manager leaf |

## Manager entry point

This package provides the integration boundary for the opt-in Manager.
Enabling storage alone starts no dispatch loop. Supply an independent
`execution.Catalog`, approved artifact reader and authorization callback.
The callback checks the actor, principal, tenant, pinned revision, task and
candidate worker against current policy. It runs before preparation and
again before assignment. It receives no arguments. The reader opens only
the trusted tenant/task/digest mapping and must honor context cancellation
while opening and reading. Do not log credentials, inputs, result bodies,
provider errors or entire configuration objects.

```go
fleet, err := dispatch.NewFleet(workers, openArtifact)
if err != nil {
    return err
}
registry, err := execution.NewPostgresRegistry(repos.ExecutionDB, catalog, fleet)
if err != nil {
    return err
}
dispatcher, err := dispatch.New(fleet, repos.Execution, registry, authorize)
if err != nil {
    return err
}
```

For each authorized tenant, call `ReapExpired` at startup and periodically.
Use bounded `Claim` batches with enough lease time for probing, cold load,
execution and persistence. For both synchronous and background work, pass
each `execution.Compute` claim to `dispatcher.Dispatch(ctx, claim)` exactly
once. Route `execution.Apply` claims directly to the action processor. Only
that processor may send effects and it must recheck current authority.
An authorized operator can call `dispatcher.Cancel(ctx, runID, generation)`.
This fences the run in PostgreSQL before best-effort interruption. A Manager
restart does not lose the remote cancellation coordinates.

## Frames and correlation

Use one request and one reply per fresh TLS connection. Both frames start
with two big-endian unsigned 32-bit lengths, then exactly those bytes of
UTF-8 JSON header (1–131072 bytes) and binary body (0–16777216 bytes).
The listener admits at most 16 connections. TLS handshake and request read
share a five-second limit. Reply writes have their own five-second limit.

The [shared fixture](testdata/reply.json) shows a completed reply header.
Its `request` member is the entire request header. Replace the illustrative
digest with the digest of the actual binary. Never put inputs or results
in headers. Every request carries `version`, a fresh UUID `requestId`,
`method`, `workerId` and `deployment`. Deployment contains tenant, task ID
and the complete [function manifest](../example.json). Invoke and cancel
add the same `attempt` containing run and attempt UUIDs, lease generation,
budget and absolute expiry in Unix milliseconds, and the receipt trace ID.
The budget starts at the committed assignment timestamp and is capped by
both the profile and lease. The worker deducts transit time and the runtime
includes queue time. The Manager also enforces the absolute deadline.

| Method | Request body | Successful status and response body |
| --- | --- | --- |
| `check` | Empty | `ready`, empty |
| `load` | Exact component bytes | `ready`, empty |
| `release` | Empty, no `attempt` | `released` or `missing_code`, empty |
| `invoke` | JSON array of ordered `execution.Argument` records | `completed`, one JSON scalar |
| `cancel` | Empty | `cancelled` or `not_running`, empty |

The Manager probes live state every time. On `missing_code`, only that
worker gets the pinned bytes. Both peers verify SHA-256. Wasmtime checks
imports, export types and limits, precompiles and performs a bounded
instantiation before confirming readiness. A different deployment under
the same task cannot replace it. Use a new task for a changed manifest.
This profile rejects secret parameters. Cache loss between check and invoke
requires a fresh attempt. A later probe reloads the same version.

## Releasing obsolete deployments

A worker keeps up to 16 ready deployments per tenant and 64 overall.
Compiled images also have byte limits of 128 MiB per tenant and 256 MiB per
worker. When a pool fills, a new load can return `busy`. To make room, an
authorized Manager can call
`fleet.Release(ctx, tenant, workerID, taskID, function)` on each worker that
cached an obsolete revision. Use the full reviewed manifest and the trusted
worker route. Upgrade Proplets first. A peer that lacks `release` may close
the connection without acknowledgement.

The [release reply](testdata/released.json) echoes the entire header over
the same pinned TLS channel. A different manifest for the same task returns
`deployment_mismatch` and preserves the existing binding. A missing binding
is already released. If a cache change is in progress the worker reports
`busy`. Retry the exact request with a fresh request ID after contention
or a lost acknowledgement.

Release frees a binding slot. Running invocations retain their charged
image and remain cancellable. Queued calls recheck readiness before use.
Retire or pause the trigger separately to stop new work. A later authorized
probe, including rollback or an older pinned run, can load the exact
reviewed bytes again. Never reuse a task ID for different code.

## Failure and recovery

* A missing or unauthorized route, bad artifact or incompatible protocol
  returns an explicit error. Denied and rejected computations fail closed.
  A compatible worker that is temporarily unavailable can be retried.
  Each retry starts after the last assigned worker found in the previous
  five attempts, wraps once, and checks authorization and readiness again.
  With no prior assignment in the pool it starts at the first route.
* `Assign` commits before sending arguments. Match every reply header
  field against the request on that authenticated connection. A wrong,
  duplicate, unknown or late reply cannot complete another attempt.
  `Fleet.RejectedReplies()` is a process-local count without payload labels.
  Runtime failures carry only the closed error codes from #332.
* A lost reply or Manager crash after assignment leaves the intent leased.
  On `ErrReplyUnknown`, never resend that token. Reaping records
  `reply_unknown`, then storage permits a new generation or stops after
  its retry limit. The same rule covers a crash after receipt and before
  database commit. A completed commit preserves its result and any
  pending action atomically. Reload state after an ambiguous database error.
* `ErrCancelUnknown` means the run is durably fenced but the interruption
  was unconfirmed. A racing computation may still finish within its budget.
  Its result cannot create a pending action. Cancellation cannot undo an
  action already sent.

## Checks

Run `go test -race ./pkg/execution/... ./manager ./tools/ci/evaluate` with
`PROPELLER_EXECUTION_TEST_DSN` pointing at an isolated PostgreSQL instance
with schema creation privileges. The dispatch tests create and drop only
their own random schemas. Omit the variable to skip database checks.

Run `CGO_ENABLED=0 go test ./pkg/execution/dispatch` for portable tests.
The optional integration test uses cgo to assemble the Wasm fixture.
Build the Proplet with `cargo build --locked` in `proplet` and point
`PROPELLER_EXECUTION_TEST_PROPLET` at that binary to enable `TestProplet`.
It starts a real process twice on loopback with temporary credentials and
uses the [CI component](../../../tools/ci/evaluate/evaluate.wat). No broker
or external service is required. Run `cargo test --locked` in `proplet`
to exercise the shared wire fixture, cancellation and ordinary task tests.

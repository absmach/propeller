# Reviewed event execution

This package owns the reviewed registry (#329) and durable execution storage
(#330). Ordinary task deployments continue independently. Source consumers,
worker transport, authorization, credential resolution and external writes
belong to the adapters that call this package.

## Contract and trust boundary

[The JSON Schema](schema.json) describes the [example snapshot](example.json).
Use `DecodeSnapshot` on bounded input, then validate against a **separate,
trusted** `Approval`. The schema checks structure. Go also checks ownership,
cross-field constraints, encoded sizes and reviewed values. Never construct
the approval from the candidate, the event or the component result.

| Field | Meaning |
| --- | --- |
| `function.id`, `digest` | Immutable version within a tenant and SHA-256 of the exact component bytes. A different manifest needs a new ID. |
| `taskId` | Existing latent deployment reference (`task.Task.ID`). A replacement can reuse the manifest in a new trigger revision. |
| `export`, `interfaceVersion`, `inputs`, `result` | Reviewed WIT contract. Inputs have unique names in export order. The supported scalar types are finite `f64`, `bool` and `string`. Dispatch handles WAVE encoding. |
| `allowedImports`, `pool`, `limits` | Explicit import list (empty denies all), worker pool, deadline and host timeout in milliseconds, memory bytes, table elements, instance count, input bytes and result bytes. All limits are positive. The host timeout cannot exceed the deadline. |
| `tenant`, `triggerId`, `revision` | Tenant-scoped key and positive, increasing revision. Pass the authorized key separately to `Save`. |
| `source`, `filter` | Exact approved binding. Streams require a channel. Atom and schedule bindings omit it. All filter entries must equal approved, typed top-level event fields. Missing fields do not match. |
| `inputs` | Exactly one mapping per parameter. Choose an approved `event.<field>`, typed saved scalar, or an opaque `secretRef` on a parameter marked `secret`. Only the exact approved reference for that parameter is accepted. |
| `runAs`, `onTrue` | Execution principal and optional approved template/output pair. Only boolean true selects an action. The template implementation owns the actual destination. |

`Catalog.Lookup` supplies the tenant and trigger grant, approved manifest,
deployment, principal, source, field types, secret IDs and allowed action
pairs. The caller authenticates the actor and authorizes the operation on
that key before calling registry methods. A lookup error denies publication.
The launch profile grants no ambient access. Store secret references only.
Any eventual secret resolution and worker limit enforcement happen outside
this registry. Never include argument or result data in status or logs.

`Readiness.Check` is the #331 integration point. Use a bounded context and
authenticated observations of a precompiled component on an eligible worker.
Verify actual artifact bytes, exact export signature, interface, import policy
and supported limits. Return the observed task ID, digest, export, interface
version, pool and positive readiness. Echoing the requested values without a
worker check is unsafe. The registry compares all observations before publishing.

Snapshots are limited to 64 KiB, 64 inputs, 64 imports and 16 filters. The
input budget covers the encoded ordered `[]Argument` including references.
Validate actual resolved sizes at invocation too. Result size is checked on
the scalar JSON representation. Adapters must independently bound the source
payload before decoding and use authenticated routing metadata.

## Publication and rollback

Call `Migrate(ctx, db)` explicitly against Propeller PostgreSQL using the
existing `*sql.DB` and pgx driver. It applies the embedded forward migrations
in order and records them in `execution_migrations`, separate from the task
ledger. Run migrations once before serving. Construct the registry with
`NewPostgresRegistry(db, catalog, readiness)`.

1. Call `Save(ctx, key, 0, snapshot)` to create a draft. Later edits use
   `Status.Generation` and a revision above `LatestRevision`. A stale edit,
   invalid transition or attempt to redefine a function ID returns `ErrConflict`.
   Reload status and reconcile the edit before retrying.
2. Call `Activate(ctx, key, generation, revision)` for the latest candidate
   or a previously verified revision. It persists the desired revision and
   pending attempt, releases the database connection, checks approval and
   readiness, then atomically marks the revision verified and moves the pointer.
   Rollback uses the same checks and keeps the latest revision high-water mark.
3. Inspect `Status` for desired, latest and active revisions, lifecycle,
   activation and a sanitized failure code. A draft, pending or failed edit
   leaves the last verified publication serving if its lifecycle is active.
   With no successful publication, `ActiveRevision` is zero. Use an explicit
   pause or retirement for disablement or loss of authority. A failed refresh
   alone does not revoke existing work.
4. If the Manager exits or its context expires during a check, read status
   and retry a pending activation with the current generation. A newer save,
   activation attempt or retirement prevents an old reply from publishing.
5. Use `SetLifecycle` to pause, explicitly resume or permanently retire.
   A pause survives concurrent checks, refreshes and rollbacks. Resume checks
   the currently published version again. Retired keys cannot be reused.
   Paused and retired keys retain their history and cannot accept new work.

## Durable storage and upgrade

Set `MANAGER_STORAGE_TYPE=postgres` and `MANAGER_DURABLE_EXECUTION=true` on
the Manager. Configure the [private execution authority](authz/README.md)
and set `MANAGER_EXECUTION_AUTH_FILE` before enabling durable mode. The flag
defaults to false. Memory, SQLite, Badger and unknown
backends reject the opt-in before opening storage. The flag enables the
storage contracts and protects Manager administration. It starts no source,
scheduler, worker or delivery loop by itself. To start the integrated services,
configure the [Manager execution file](../../manager/engine/README.md).

1. Upgrade one Manager first or run `execution.Migrate(ctx, db)` once before
   starting multiple Managers. Use Propeller's own PostgreSQL database
   (tested on PostgreSQL 15). The factory opens ordinary task storage first.
   The separate `execution_migrations` ledger then applies
   [001_registry.sql](migrations/001_registry.sql) followed by
   [002_runs.sql](migrations/002_runs.sql) and subsequent numbered migrations
   for schedules and sources. An existing 001 installation
   keeps its verified versions. An error stops startup.
2. Share `repos.ExecutionDB` with `NewPostgresRegistry` and adapter
   transactions. Use `repos.Execution` for the [Store interfaces](runs.go).
   A standalone caller can use `NewPostgresStore(db)` after migration.
   Keep one pool and close it through `repos.Closer`.
3. To disable, stop accepting input, cancel claim loops and let outstanding
   calls finish or expire. Turn off the flag without deleting rows or
   rolling back the schema. Resume with a compatible binary and reap leases.
   Retain the original application writer until the cutover policy permits
   the new one. Never enable two independent writers for the same effect.

## Receipt and version selection

`Acceptor.Accept(ctx, input, candidateIDs)` commits before returning success.
Authenticate the source, tenant and actor and provide a complete bounded list
of candidate trigger IDs for that tenant. These IDs come from a trusted index.
The caller supplies the event time, optional trace ID and an exact JSON object
of at most 1 MiB. Never put resolved secrets in the object. An event ID, actor
or trace ID starts with an ASCII letter or digit and allows letters, digits,
`_./:@-` up to 256 characters. Normalize adapter-specific IDs consistently.

* The unique key is tenant, source type, binding, channel and event ID.
  Replays return the original receipt ID and ordered run IDs, even after a
  configuration change or a prior empty selection. A changed SHA-256 of the
  exact payload bytes (including whitespace), actor or UTC event time at
  microsecond precision returns `ErrReceiptConflict`. Preserve original
  serialization and time on retries. The first trace ID stays with the input.
* The transaction sorts and deduplicates up to 128 IDs. It locks all
  existing candidates in ID order until commit, including drafts and pauses.
  A single statement selects the active revisions. Missing or inactive
  bindings are skipped. `Snapshot.Resolve` checks source, filters and ordered
  inputs. Invalid present filter scalars take precedence over absent or
  unequal filters. A validation or database error aborts acceptance. The
  combined encoded argument budget is 16 MiB across matches.
* Each run references its receipt and immutable verified revision by tenant.
  That revision pins the function version, digest, task and template. The
  receipt preserves the actor and input. The run stores the execution
  principal and resolved arguments, including opaque secret references.
  A unique constraint permits one run per trigger per receipt.

For a stream offset or schedule occurrence, use the same short READ COMMITTED
transaction for acceptance and progress. For example, a source can do this
after preparing its input and candidate list outside the transaction.

```go
tx, err := repos.ExecutionDB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
if err != nil {
    return err
}
defer tx.Rollback()
receipt, err := execution.AcceptInTx(ctx, tx, input, candidateIDs)
if err != nil {
    return err
}
if err := advanceContiguousOffset(ctx, tx, receipt.ID); err != nil {
    return err
}
return tx.Commit()
```

The adapter implements the conditional offset update or advances the locked
schedule row. Use a stable schedule ID and intended UTC instant for occurrence
identity. Check the selected runs before advancing if a schedule requires a
match. A savepoint protects against partial selection on validation errors.
Acknowledge externally only after commit. If the commit result is lost, retry
the same identity. Never call a broker, worker, catalog or API under a lock.

## Claims, results and recovery

For each authorized tenant, run bounded `WorkQueue.ReapExpired` and
`WorkQueue.Claim` passes at startup and periodically. They are independent.
Both skip rows locked by another Manager. Batches are 1–64 entries. Choose a
lease between one second and two hours, long enough for the bounded remote
call and completion. Deadlines use the PostgreSQL clock. Claims atomically
increment the run generation, insert a fresh UUID attempt and return a
`Token` and stage. Only dispatch after that commit. On shutdown, cancel the
claim context and call `StopClaims` to drain claims and reject new ones.
Already leased attempts may still finish.

Claims skip operator pauses before applying the batch limit. For active
Atom-managed triggers they also skip temporary source failures (`not_ready`,
`unavailable`, `changed`) and expired observations with an empty failure.
Queued computations, pending actions and due retries keep their pins, keys
and due times while held. On resume or refresh, the next claim repeats
the ordinary authorization and admission checks. Retirement and explicit
source refusals still prevent execution and can close work as denied.

If a hold wins after a claim, `ErrHeld` also matches `ErrInactive`.
Before any invocation bytes or effect have been submitted, dispatch and
actions call `Release` with the exact token and committed assignment or
reserved action key, using zero values before intent. This closes the
attempt as `held`, refunds that lease against the stage limit and makes
the run due again. Its next attempt gets a fresh generation and ID.
An expired lease without an intent can be released during a hold too.
If a temporary authorization or registry read failure, an attempt lookup
failure or a failed TLS connection prevents the usual hold check,
`FailAdmission` checks the durable hold while closing the unsent attempt.
It charges a retry only when no hold is present. Explicit denials retain
their terminal outcome.
After a possible send, preserve the normal recovery rules below. Use
`Cancel` to stop pending work permanently.

| Durable state | What happens next |
| --- | --- |
| `queued` | Claim a computation. |
| `running` | Load private input with `Work(token)`, verify placement and persist `Assign` before publication. |
| `applying` | A result and pending action exist. Claim an application attempt and reuse the saved key. |
| `retryable` | Wait for the stored deadline. Resume application if a result exists, otherwise compute. |
| `succeeded` | No selected action or delivery confirmed. |
| `failed` | Permanent rejection or exhausted attempts. An authorized operator can explicitly retry. |
| `canceled` | Dispatch and late replies are fenced. No new action can start. |
| `uncertain` | A send might have succeeded. Block automatic and manual retry pending reconciliation. |

* **Computation (#331).** Load the exact revision with `Registry.Pinned`.
  Use the stored arguments. Check current authorization, artifact readiness
  and deadline outside storage. `InvocationStore.Assign` records one worker
  for the pinned task and digest. Pass the authenticated worker and actual
  reply identifiers to `Complete`. Tenant, run, generation, attempt, stage,
  assignment and live lease must match. `Snapshot.ResultAction` validates
  the result against the same pinned version. A false result or no action
  succeeds immediately. A selected output commits the result, template,
  output ID and stable UUID key together before any effect.
* **Application (#335, #339).** Recheck current permissions for the actor,
  principal and approved destination. `ActionStore.BeginAction` records one
  send intent. Both intent methods check the trigger is still active.
  Publication of a newer revision preserves the original selection. Enforce
  stricter revision or authorization guards at the destination transaction
  itself. Send only after successful intent commit. Use the tenant and
  action key as the destination's unique business key across retries.
  Report `Confirmed`, `NotSent` (definitely unaccepted), `Refused` (permanent)
  or `Unknown` through `FinishAction`. An expired send or lost acknowledgement
  stays uncertain. Verify the original key and content at the destination
  before `Reconcile`. An authorized reconciler can use `UncertainWork`
  with the tenant, run, generation and original action key to reconstruct
  the expected content. This read cannot claim or resend work. Never expose
  it through a history endpoint. Confirmed evidence succeeds. Definitive non-acceptance
  moves to failed for explicit retry. Without evidence, leave it uncertain.
* **Recovery.** Before a send starts, expiry schedules safe recomputation
  or resumption of the saved action. A lost worker reply records
  `reply_unknown`. Only the action processor may produce external effects.
  Use `Fail` with an empty assignment before dispatch or the exact assigned
  worker after dispatch. `Unavailable` retries. `Denied`, `InvalidResult` and
  `Rejected` fail immediately. Each stage permits five leases including the
  first, excluding released holds. Delays use equal jitter in [1,2), [2,4),
  [4,8) and [8,16) seconds.
  The fifth failure stops automatic retry. Applying has its own budget.

## Operations and replay window

`RunStore.Get`, `List` and `Attempts` support authorized operator views (#336).
Page by descending creation time and run UUID using the last returned
`Cursor`, with optional trigger, state and half-open time range. Attempts
page by ascending generation. Return only authorized metadata. Keep raw
arguments, event payloads, results, provider errors and credentials out of
API responses, logs and metric labels.

`Cancel` and `Retry` require the observed generation. Cancellation rejects
an in-flight or uncertain send. An explicit retry of known failure resets
the stage budget and preserves the original identity and action key. The
caller owns permissions and audit for these operations and reconciliation.

Run `Cleanup(ctx, tenant, limit)` periodically. The clock starts at acceptance
for an empty selection or when the last run in a receipt settles. Reopening
a run clears the deadline. Keep the entire group, including private payload,
result, action and deduplication keys, for at least **30 days (720 hours)**
from that point. Open and uncertain groups never expire. Cleanup removes
at most 64 eligible receipt groups per call with their dependent records.
Registry versions remain. After deletion the same input can create new work.
Keep source replays inside the window or enforce longer-lived destination
deduplication. Restrict database access and account for unresolved groups
when sizing storage.

## Example and checks

In the example, a trusted event with `{"temperature":97,"unit":"C"}`
resolves to `reading=97` and the saved `limit=90`. A true result selects
`open-incident-v1` and `alarm-1`. Change the saved limit to 100 in revision 8
and activate it to affect only subsequent work for that key. Revision 7
remains available for existing runs and rollback. The example digest is
synthetic. Tests use a controlled readiness probe, without running a worker.

Run the contract tests with `go test -race ./pkg/execution/...`. For the
PostgreSQL cases set `PROPELLER_EXECUTION_TEST_DSN` to an isolated test database
with schema creation privileges. Each test creates its own random schema,
sets that search path on every connection and drops only that schema.
Without the variable the PostgreSQL cases skip. The factory integration
case requires a local passwordless test socket. The plan test runs the real
claim, lease expiry, history and cleanup statements with `EXPLAIN ANALYZE`
in rollback transactions against 12,000 additional receipts.

```sh
go test -race -count=3 -shuffle=on ./pkg/execution/...
go test -count=1 -v -run TestPlansAndCleanupUnderBacklog ./pkg/execution
python3 - <<'PYTHON'
import json
from pathlib import Path
from jsonschema import Draft202012Validator
base = Path("pkg/execution")
schema = json.loads((base / "schema.json").read_text())
Draft202012Validator.check_schema(schema)
Draft202012Validator(schema).validate(json.loads((base / "example.json").read_text()))
PYTHON
```

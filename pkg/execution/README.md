# Reviewed event execution

This package defines the opt-in registry for #329. Ordinary task deployments
continue independently. The registry owns version selection. It does not
dispatch, ingest events, resolve credentials or perform actions.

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

## Receipt and recovery integration for #330

Add forward migration `002` and higher in [migrations](migrations). The
embedded source includes all SQL files there. Runs can reference
`execution_trigger_versions (tenant, trigger_id, revision)` with a composite
foreign key. The registry retains every revision and its referenced
`execution_functions (tenant, version)` manifest. There is no deletion API.

* Begin a short read-committed `*sql.Tx` for the receipt. Deduplicate by
  trusted source, tenant and event ID before selecting work. Reuse the
  original selection for duplicate receipts.
* For candidate keys in stable tenant/trigger order, call
  `execution.ActiveInTx(ctx, tx, key)`. It takes a shared lock on the
  active pointer until commit. Skip `ErrInactive`. Abort on storage errors.
  `Registry.Active` is for inspection outside the acceptance transaction.
* Call `snapshot.Resolve(tenant, source, fields)` with the trusted tenant
  and source and a bounded `map[string]jsontext.Value` of event fields.
  For each match persist the receipt, trigger revision, function version
  and digest, actor, `RunAs`, and ordered arguments in that transaction.
  Commit before acknowledging. Keep remote checks out of this transaction.
* Recover with `Registry.Pinned(ctx, key, revision)` and the stored arguments.
  Never resolve against current configuration on retry. A pinned version is
  historical evidence. Dispatch and effects require current authorization.
  After validating the attempt, `snapshot.ResultAction(result)` returns the
  configured pair, a selection flag and any validation error for #335.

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
sets that search path on every connection, migrates twice and drops only
that schema. Without the variable the PostgreSQL cases skip.

```sh
go test -race -count=3 -shuffle=on ./pkg/execution/...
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

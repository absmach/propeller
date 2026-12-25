# Authorized actions

A reviewed boolean function can select one approved output by returning
`true`. The [execution store](../README.md) saves the result, template,
output ID and action UUID together before any application request. A false
result produces no action. Manager owns templates and the separate
[authority policy](../authz/README.md). Application operators own the Atom
schema, unique constraints, roles and Cedar policies.

## Composition

This package starts no loops. Load it at startup only for a configured
deployment. Provide the same store, registry and current approval catalog
used by the claim loop. Fail startup on a loader error. If every grant
declares an empty action list, use `{"version":1,"templates":[]}` in the
actions file. The array is required even for compute-only deployments.
Manager checks every selectable output against its template at startup.

```go
executor, err := actions.Load(path, store, registry, catalog, authority)
if err != nil {
    return err
}
// For one execution.Apply claim, pass the plain Manager loop context.
return executor.Apply(ctx, claim)
```

`Apply` owns completion and failure transitions. Never retry a token or call
`Fail` again on a returned error. Run `ReapExpired` for crashed attempts.
After restart and periodically, call
`next, err := executor.Scan(ctx, tenant, before, limit)` with a page size
of 1 through `execution.MaxBatch`. Start with a nil cursor. Advance even
on an individual lookup error, then start a new pass on a later tick when
the cursor is nil. Use `Reconcile(ctx, run)` for one uncertain row. Both
paths re-read the stored generation and action UUID and only look up
evidence. They never submit an application write.

## Deploy a template

The [synthetic configuration](testdata/templates.json) illustrates the JSON
format. Replace the tenant, runner and rule IDs with canonical UUIDs from
the application. Keep the file outside the application data plane. Only
the authority policy selects the Atom origin and the scoped writer's token
file. Keep credentials out of templates, events, responses and logs.

1. Bind each template to an exact tenant, trigger, versioned name such as
   `open-incident-v1`, output ID, `runAs` principal and `bool` result. Use a
   separate entry for each approved output. Give both the reviewed function
   and the authority policy this same pair. Use the same origin permission
   for invoke and apply. Give the dedicated writer read access for recovery
   plus only the required create and update grants.
2. Declare one to 100 writes, starting with a create. Use each destination
   model once per group. Every create names a string `uniqueKey` field with
   an actual tenant-scoped `@unique` constraint. Keep those fields and the
   mapped evidence immutable for the full replay and handoff horizon.
   Grant access to all affected records through the same tenant and writer.
3. Choose `versionPolicy` explicitly. With `pinned`, a later activation
   preserves historical work. Pausing or retiring blocks new reservations.
   With `active`, also declare the matching `cedarPolicies` entry. The
   executor injects a fixed rule reference and the pinned trigger revision
   into the first create. The application must enforce both enabled state
   and matching revision in that transaction. See the fixture
   [schema](testdata/actions.cedarschema) and [policy](testdata/actions.cedar).
   The loader rejects missing or conflicting guard declarations, including
   an active requirement on an external adapter.
4. Treat a policy declaration and each `uniqueKey` as deployment assertions.
   This client cannot inspect installed constraints or infer Cedar semantics.
   Verify the actual schema, grants and denial cases before enabling a
   writer. Omit the strict template if the application cannot enforce it.
   Keep reviewed definitions immutable. Use a new versioned ID for changed
   mappings and retain old definitions for pending work and reconciliation.

Each `values` or adapter `payload` field selects exactly one source.

| Source | Meaning |
| --- | --- |
| `{"value":"opened"}` | Deployment scalar constant |
| `{"from":"argument.reading"}` | Reviewed, non-secret scalar re-resolved against the pinned inputs |
| `{"from":"result"}` | Validated boolean decision |
| `{"from":"actor"}`, `{"from":"principal"}` | Original subject and pinned execution principal |
| `{"from":"triggerId"}`, `{"from":"revision"}`, `{"from":"eventId"}`, `{"from":"businessKey"}` | Durable metadata |
| `{"created":0}` | Atom reference to an earlier create, indexed from zero |

Use fixed UUIDs from deployment configuration for other application
references. Atom validates them in the group. Mappings may contain at most
32 fields per operation. The loader caps configuration at 4 MiB. Individual
mapped scalar encodings are limited to 4096 bytes. The group request,
adapter payload and each Atom response are bounded at 256 KiB. Use
canonical numeric representations for read-back. Comparison preserves
integer precision and treats different numeric encodings conservatively.

For a guarded update append an operation such as the following to the
group, substituting a verified application state ID.

```json
{
  "op": "update", "model": "AppState",
  "id": "44444444-4444-4444-8444-444444444444",
  "revisionField": "version",
  "when": {"enabled": true},
  "values": {"marker": {"from": "businessKey"}}
}
```

The executor reads this tenant's record, tests every scalar predicate and
submits its current `@revision` as `expected_revision`. A 409 first triggers
duplicate verification. If the root is absent, a bounded retry requires
evidence that the specific guarded update went stale. Pinned Atom includes
a newer numeric `revision` in the `CONFLICT` response for a moved record
and identifies the zero-based operation with a `write N: ` prefix. The
executor reads at most 4096 bytes of conflict evidence and discards the
message. It reloads all predicates and checks that the affected row has
reached at least the reported revision. A concurrent change to another
row cannot justify retrying a uniqueness violation. Missing, malformed or
unrecognized conflict evidence cannot authorize a retry. Revalidate the
response format when upgrading Atom.

## Decision and recovery boundaries

* The store fences cancellation, expiry, pause and concurrent reservations
  at `BeginAction`. Cancellation cannot undo a reserved send. The executor
  discards the credential used before reservation. Once reserved, it
  rechecks lifecycle, catalog approval, actor, execution principal and
  dedicated writer before either Atom or registered delivery. A denial
  records `refused`. A temporary authorization outage before submission
  records `not_sent` and permits a bounded retry. Each evidence read also
  requires fresh authorization.
* Permissions may change after Manager's final check. Atom evaluates the
  writer and Cedar policy on the grouped write itself. Manager's database
  and Atom do not share a transaction. Any condition that must remain true
  at commit needs an application-side guard.
* All operations use one `POST /app/write`. A valid receipt must cover the
  whole group. Creates may return only an ID for models without `@revision`.
  If supplied, the create revision must be 1. Guarded updates must return
  the target ID and exactly `expected_revision + 1`. A denied operation
  rolls back the group and ends the attempt without automatic retry.
* `BusinessKey` is lowercase hex SHA-256 of the compact JSON string array
  `["propeller-action-v1",tenant,source.type,source.binding,source.channel,eventID,triggerID,outputID]`.
  These inputs are durable before a send. The per-run action UUID fences
  local transitions. Keep the same source, tenant, event, trigger and
  output IDs across a writer handoff, independent of run or writer IDs.
* A lost or malformed receipt, redirect or ambiguous server failure enters
  `uncertain` before immediate lookup. A crash during sending reaches that
  state through lease expiry. Recovery lists each created model by key
  with a limit of two and gets updated rows by fixed ID. It checks tenant,
  IDs, **every** mapped value and references to the actual earlier rows.
  Missing, ambiguous, unreadable or changed evidence leaves the action
  uncertain. A 409 with different content returns `ErrConflict`. Never
  clear uncertainty based on an empty list. Restore read access and inspect
  application evidence before operator intervention.
* For rollback, stop new claims, drain reservations and reconcile outstanding
  sends before allowing a previous writer to resume at a recorded boundary.
  Keep the unique constraints and original key derivation in both paths.

## Registered deliveries

Pass `actions.Registration{Name: "local", Adapter: adapter}` to `Load` and
use a pinned template with `"destination":"local"` and a mapped `payload`
instead of `writes`. Registrations are trusted code. The adapter receives
only selected scalar fields and execution metadata, including the stable
key and attempt token. It owns its own destination, current recipient and
file authorization, credential isolation, deadline and response limits.
Never interpret mapped data as credentials or routing instructions.
`Send` returns `Confirmed`, `Refused`, `NotSent` (positive proof only) or
`Unknown`. Read-only `Lookup` may confirm or prove non-acceptance. The
latter requires an explicit authorized retry. No provider ships here.

## Reproduce the fixture

Run as a non-root user with Go from the repository, PostgreSQL 15,
Python 3.11 with PyYAML and pika, Make and OpenSSL. Supply absolute paths
to Atom and Proton built from `73bb216c7`, FluxMQ from `3228fd5b3c` and
the Propeller CLI built with Atom V2 provisioning.

```sh
go test -race -count=1 ./pkg/execution/actions
PG_BIN=/usr/lib/postgresql/15/bin ATOM_BIN=/path/to/atom PROTON_BIN=/path/to/proton \
  FLUXMQ_BIN=/path/to/fluxmq CI_CLI=/path/to/cli python3 tools/ci/test-execution-actions.py
```

Set `PROPELLER_EXECUTION_TEST_DSN` to a disposable PostgreSQL database to
include the isolated-schema store test in the first command. The second
command creates its own cluster, separate databases and loopback services
in a private temporary directory. It runs the Go test under the race
detector with real scoped access and a synthetic worker reply. Faults
include a denial on the last create, cancellation at reservation, revoked
grants and a temporary credential outage at reservation, a disabled or
outdated rule, a foreign reference, stale updates, a discarded committed
response, an unavailable read path and an independent writer using another
execution ledger. The fixture adds a second unique constraint on `eventId`
to force an unrelated conflict and leaves `PendingDelivery` unversioned
to test ID-only receipts. It uses no live delivery providers.

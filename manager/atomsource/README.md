# Atom V2 source for Manager

The opt-in service reads application configuration and pending commands. Use the
[Manager execution file](../engine/README.md) to start it. Embedders must
run [execution migrations](../../pkg/execution/README.md) through 004, load
[authority](../../pkg/execution/authz/README.md), and construct a registry
with the reviewed catalog and authenticated worker readiness. Use one
execution database for all replicas and their registry, separate from Atom.

```go
source, err := atomsource.Load(path, executionDB, registry, authority, logger)
if err != nil {
    return err
}
for _, tenant := range source.Tenants() {
    if !deploymentAllows(tenant) {
        return execution.ErrUnapproved
    }
}
if err := source.Reserve(ctx); err != nil {
    return err
}
return source.Start(ctx)
```

Validate the tenant set first. Call Reserve synchronously before opening
operator routes or starting work. It reserves rule keys in PostgreSQL without
a broker connection. A failed reservation can be retried. Start repeats
Reserve safely, then blocks until cancellation and returns the context error.
Run Start under supervision. Before admitting inputs, polling schedules
or claiming existing work, wait for the tenant's `InitialRules(tenant)`
channel to close or the process context to end. A nil channel indicates
that the tenant uses no managed rules and can start immediately.
The scoped registry must implement Active and PrepareAtom. Check the tenant
on both, including the supplied snapshot key, before delegating to
PostgresRegistry. The returned installation function runs in the source's
short transaction, after all remote checks. Use the same deployment files on
every replica.

## Broker trust and routing

Use a private RabbitMQ vhost and AMQP 0-9-1. Predeclare a durable topic
exchange `atom.events` and a durable nonexclusive queue `propeller.settings`
with an exact binding `atom.change`. Give each unrelated consumer its own
durable queue bound in parallel. Only replicas of this source may share
`propeller.settings`. Have an administrator verify the binding, broker
message size limit and ACLs before startup.

* Set Atom's `ATOM_EVENTS_AMQP_URL`, `ATOM_EVENTS_AMQP_EXCHANGE=atom.events`
  and `ATOM_EVENTS_AMQP_ROUTING_KEY=atom.change`. Pinned Atom 73bb216c7
  declares the exchange on connect. Grant its dedicated account configure
  and write only on `^atom\.events$`, no read. Restrict topic write to
  `^atom\.change$`. Deny all other publishers, bindings from other exchanges
  and untrusted topology changes. Isolate broker administration.
* Give Manager only read on `^propeller\.settings$`, with no write or
  configure grants. The private URL file contains
  `amqps://reader:PASSWORD@rabbit.internal/%2f` for the default vhost or
  the corresponding dedicated vhost URL. Use trusted TLS roots and
  percent-encode credentials. Plain AMQP is restricted to numeric loopback
  tests. Rotate the file atomically and reconnect. Keep secrets outside
  source and logs.
* Atom publishes to one destination. Verify a synthetic allowed edit
  produces the same event ID on the independent queue and in
  `execution_atom_events`. The exchange ACL authenticates the publisher.
  The source checks exchange, key, persistent JSON, schema 1, source
  `atom`, outcome `allow`, app record target, actor, timestamp, event,
  tenant and model. It accepts only create/update/delete for configuration
  and create for commands. Status updates cannot trigger new commands.
  Configure dead letters and monitor queue depth independently.

## Private deployment file

Paths resolve relative to this file. All values below are examples.

```json
{
  "urlFile": "broker.url", "exchange": "atom.events",
  "routingKey": "atom.change", "queue": "propeller.settings",
  "intervalSeconds": 30, "pageSize": 20, "pages": 4,
  "mappings": [
    {
      "tenant": "11111111-1111-4111-8111-111111111111",
      "triggerId": "rule-a", "binding": "settings", "model": "Setting",
      "actorField": "owner", "fields": {"limit": "amount"},
      "rule": {"keyField": "ruleKey", "snapshotFile": "rule-a.json",
               "enabledField": "enabled", "revisionField": "version"}
    },
    {
      "tenant": "11111111-1111-4111-8111-111111111111",
      "triggerId": "produce", "binding": "jobs", "model": "Job",
      "actorField": "creator", "fields": {"quantity": "amount"},
      "command": {"keyField": "requestKey", "stateField": "state", "pending": "pending"}
    }
  ]
}
```

Each binding needs a dedicated scoped `readConfig` grant in authority.
Give its reader the read scope on the permission anchor and required
application models. Each HTTP request uses fresh service authority and
the policy's fixed Atom origin. The reader has no status-write privilege.

* For rules, use a stable positive `@revision` Long, Bool enablement and an
  immutable `@unique` string key matching a reviewed trigger ID. Enforce
  ownership and key immutability in the application. First discovery uses a
  scoped exact query or a notification followed by a scoped point read.
  The UUID stays pinned after deletion. Alternatively supply `recordId`
  instead of `keyField` for a known UUID. Use the same selection mode and
  key field within a model. Use a new trigger key when replacing a record.
  Authorize creation and every edit as the stored owner, or enforce a
  trustworthy current editor for each revision. A freely editable actor
  field is unsafe. The service checks that actor's current `edit` and
  `activate` permissions before worker readiness and again after reading
  the unchanged record at the end of verification. Failure of either check
  holds the binding. Old envelopes may describe an earlier editor.
  Only the current record supplies actor evidence.
* Start from a reviewed [snapshot](../../pkg/execution/example.json)
  matching the exact tenant and trigger. The source replaces the revision
  and only the named literal input slots. The deployment controls source,
  task, code, runAs, filter, outputs and secret references. The catalog
  and readiness check must independently approve the result.
* Commands target an existing approved trigger with `invoke.source` equal
  to `{"type":"atom","binding":"jobs"}`. Map event field names to
  application fields. Use a distinct command model and binding. The
  application must enforce a unique immutable request key (1–128 identifier
  characters), immutable arguments, and principal equality with the
  creator on create. Protect status transitions with a separate service.
  Only pending rows are eligible. The creator must match any create
  envelope and pass current invoke checks alongside the runner through
  AuthorizeInput. The service repeats this check after a second scoped
  read confirms the command is unchanged. Recovery uses the Cedar-protected
  creator even without an envelope. EventTime is the Manager admission
  time. A committed command marker survives receipt cleanup. Keep keys
  unique permanently.

## Recovery and operations

Consumption with prefetch 8 starts before every scan. Configured rules
use bounded point reads, including records now invisible in a list.
Pending commands use ascending ID pages with durable cursors that wrap.
Limits are 256 mappings, 1–100 pages of 1–100 rows per command mapping,
2 MiB per Atom response and 64 KiB per notification. If a command list
exceeds 2 MiB, the source halves the requested row count without moving
the cursor. It retains the smaller limit for the rest of the scan, with
at most six extra requests at the maximum page size. If even one row
exceeds the response limit, the scan reports `oversized` and retains its
cursor. Reduce the record size before retrying. An oversized command
point read records the event as handled without accepting a run. Other
notifications can continue while the pending record awaits correction.
Size the scan below the
lease duration and allow for credential introspection in Atom's admin
rate limit. Delivery is acknowledged after durable progress.
Redelivery between progress and the event marker repeats an idempotent
refresh. PostgreSQL compares the pre-read generation on publication.
PostgreSQL timestamps each rule observation before the first read. The
lease ends three intervals plus 30 seconds after that timestamp. If the
observation expires or a live lease lapses during verification or a lock
wait, the source must read and authorize the rule again. After an allow
decision, rule publication and command admission each have a two-second
database budget including pool and lock waits. A timeout requires fresh
verification on retry. No remote request holds a database lock. Atom
grants can still change after verification, so dispatch and action checks
remain necessary.

Command deduplication and run creation share a transaction. Retain event
markers and command keys independently of payload retention and budget
for their growth.

Stream consumers prefilter the index on `lifecycle='active' AND (atom_until IS NULL OR atom_until
> statement_timestamp())`. Revalidate selections through ActiveInTx and
AcceptInTx. Publication, disablement and recovery change the public
generation. Expiry itself uses database time. Check it even with a cached
index. Check expiry against current database time after any row-lock
wait, including when resuming a paused binding. Assign and BeginAction
lock the trigger and attempt before comparing the exact dispatch time
with both leases. Run insertion checks eligibility after loading the pinned
version. Before sending invocation bytes on a new TLS connection, the
dispatcher reauthorizes the placement and checks the assigned attempt,
worker, cancellation state and source lease in one database snapshot.
The scheduler checks
ActiveInTx before accepting an occurrence. A known failure closes the
gate immediately on commit. Broker loss or removal of every reconciler
lets the last lease expire at its original deadline. The
interval is 1–3600 seconds. Pause before removing mappings or downgrading
and stop older Managers that cannot enforce migration 004.

For operator reads, authorize the tenant and trigger first. Call
`atomsource.Status(ctx, db, key)`. Only execution.ErrNotFound indicates
an unmanaged key. Fail closed on other lookup errors. DesiredRevision
is the upstream high-water mark. ActiveRevision is zero during quarantine,
expiry or retirement. Combine with Registry.Status for the independent
lifecycle and operator generation. A pause preserves the pinned revision
through refresh. A never-valid binding may have no registry row yet.
Source-owned keys reject manual Save and Activate. Conflicting prior
ownership quarantines the key. Missing or hidden records share a 404
and report `missing_or_hidden`. Other codes distinguish `denied`,
`unavailable`, `disabled`, `invalid`, worker errors and immutable conflicts.
A later successful refresh can recover an unchanged revision. In-flight
sends still require destination-side guards.

## Isolated verification

Use Go 1.27.3, PostgreSQL 15 tools, Docker with RabbitMQ 4 Alpine, Python
with pika and PyYAML, and Atom and Proton built from 73bb216c7. Run from
the repository root as a non-root user.

```sh
PROPELLER_EXECUTION_TEST_DSN=postgres://... go test -race ./manager/atomsource ./pkg/execution/...
PG_BIN=/usr/lib/postgresql/15/bin ATOM_BIN=/path/to/atom PROTON_BIN=/path/to/proton \
  python3 tools/ci/test-atom-source.py
```

The [fixture](../../tools/ci/test-atom-source.py) creates private temporary
databases and a disposable broker. It runs two service instances with
synthetic catalog and readiness implementations. It exercises publication,
replay, deletion, missed notifications, pagination and credential rotation.
Use the [Manager execution file](../engine/README.md) to run the service
with a real worker.

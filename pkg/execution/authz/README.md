# Manager execution authority

Set `MANAGER_DURABLE_EXECUTION=true`, `MANAGER_STORAGE_TYPE=postgres` and
`MANAGER_EXECUTION_AUTH_FILE` to a private JSON policy. Manager checks the
policy and credentials **before** connecting to control MQTT or opening
storage. A missing policy, bad credential, ambiguous rule, absent checker
permission or public HTTP bind stops startup. Keep the [execution database](../README.md)
separate from Atom. This switch starts no source or dispatch loops by itself.

## Private administration

Use a loopback `MANAGER_HTTP_HOST` for a local client or an explicit private
IP with `MANAGER_HTTP_SERVER_CERT` and `MANAGER_HTTP_SERVER_KEY`. Firewall the
port to operators. Never publish Manager behind a public application route.
For Compose, layer [compose.execution.yaml](../../../docker/compose.execution.yaml)
over `compose.propeller.yaml`. Set `MANAGER_POSTGRES_HOST`, the other database
settings, and `MANAGER_AUTH_DIR` to an absolute directory outside the source
and image build context. Keep the credentials readable only by Manager.
Mount `server.crt`, `server.key`, `policy.json` and the individual token files
there. The overlay uses a private IP on the control network and publishes
only to host loopback. Reserve that address or change `MANAGER_PRIVATE_IP`.
Use a certificate valid for the client address. Check HTTPS `GET /health`
externally as the distroless image has no wget.

In durable mode only `GET /health` is unauthenticated. Existing task, proplet,
job, workflow, FL and metrics routes require the `admin` mapping for the
configured Manager tenant. Without that mapping they stay closed. They
control one deployment and must never serve as a cross-tenant data API.
Disabling durable mode restores the ordinary task API and its historical
proxy assumptions. Restrict that listener before rolling back.

Send one `Authorization: Bearer ...` header. Strip forwarded user, actor,
tenant and scope headers, including `X-User-ID`. The direct validator rejects
identity overrides. Atom V2 authenticates the token through
`GET /auth/introspect`. Both an active entity and a tenant UUID are required.
Atom rejects expired and revoked tokens. A platform session without a
tenant cannot select a tenant by parameter. Each synchronous permission
check uses the original caller's own token for `authzCheck`, preserving
credential scopes. Legacy plugins receive the resulting entity ID only.
An empty plugin registry cannot bypass these checks.

## Application policy

The application owns its schema, roles, records and Cedar policies. Map
each operation and local ID to an **existing** application permission
record in the same tenant. Do not copy a model, action, principal, record,
service or URL from a request, event body or component. Use canonical Atom
UUIDs for tenant and subject IDs including `runAs`. Local trigger, task and
worker IDs can be names. Unknown mappings deny. Exact template and output
IDs further qualify each action rule.

| Operation | Local ID | Required permission |
| --- | --- | --- |
| `admin` | Manager tenant UUID | Caller may administer the private deployment |
| `publish` | Function version | Caller may publish this component |
| `edit`, `activate`, `pause` | Trigger | Separate caller grants for saving, activating or rolling back, and pausing or resuming |
| `list` | Tenant UUID | Caller may query this tenant, check each row separately |
| `history`, `retry`, `cancel` | Trigger from stored run | Specific caller grant for this trigger and command |
| `invoke` | Trigger | Actor may originate this work and the bound principal may run the pinned task on a worker approved for that task |
| `apply` | Trigger, template and output | Recheck invocation, then actor, principal and dedicated writer for this destination |
| `readConfig`, `consume` | Source binding ID | Dedicated scoped reader or consumer for this binding |
| `configureSchedule`, `inspectSchedule` | Schedule | Caller grant. Configuration also checks edit and invocation on the bound trigger |
| `poll` | Tenant UUID | Scoped scheduler may enumerate due work. Each occurrence separately checks its actor, principal and schedule binding |

For each trigger, **every** `apply` rule must use the same `runAs` and the
exact same actor model, record and action as `invoke`. Manager rejects a
mismatch at load, even on an alternate output or a different revision.
For example, accepting a read token for invocation and later checking the
actor's broader update rights would let that token cause a write. Choose
an origin grant that authorizes the complete operation. The runner and
writer still need their separate destination permissions. Use distinct
trigger IDs for different origin grants. Keep each ID's permission stable
across policy changes and restarts while runs or schedules can resume.
Drain or cancel existing work before repurposing a mapping.

Give one dedicated service per tenant an **unscoped** Atom API token and
exactly the role configured as `checkerRole`. On pinned Atom V2 a scoped
token cannot exercise `Tenant.check_access`. Declare a role such as
`checker: Role,` on Tenant and permit only this check for it.

```cedar
permit (principal is ServiceAccount, action == Action::"check_access", resource is Tenant)
when { principal in resource.checker };
```

Apply an explicit application migration for a new role on an existing
schema. Do not grant the checker platform, application or broker rights.
Manager verifies its sole tenant role via `myTenantRoles` and checks
`check_access` on the tenant at startup and before on-behalf checks. The
checker token is never used for an application operation. All other
services need their own tenant, model, action and where possible record
scoped tokens. Atom enforces these against the service's current Cedar
grants. Keep reader, stream consumer, scheduler, runner and each writer
class on distinct accounts. Issue the writer only the required operations
on its approved destination models plus the permission check. A setup
example with synthetic records is in the [live test](../../../tools/ci/test-execution-authority.py).

The following partial policy grants deployment access, config reading
and execution for one trigger. Replace the example names and UUIDs.
The application defines the named actions. Use an HTTPS Atom origin with
a trusted certificate. HTTP is accepted only on numeric loopback for tests.

```json
{
  "atomURL": "https://atom.internal",
  "tenants": [{
    "id": "11111111-1111-4111-8111-111111111111",
    "checkerRole": "checker",
    "checker": {"subject":"22222222-2222-4222-8222-222222222222","tokenFile":"/run/authority/checker"},
    "services": [
      {"subject":"33333333-3333-4333-8333-333333333333","tokenFile":"/run/authority/runner"},
      {"subject":"44444444-4444-4444-8444-444444444444","tokenFile":"/run/authority/reader"},
      {"subject":"55555555-5555-4555-8555-555555555555","tokenFile":"/run/authority/writer"}
    ],
    "rules": [
      {"op":"admin","id":"11111111-1111-4111-8111-111111111111",
       "actor":{"model":"Deployment","record":"66666666-6666-4666-8666-666666666666","action":"administer"}},
      {"op":"readConfig","id":"requests","service":"44444444-4444-4444-8444-444444444444",
       "permission":{"model":"Rule","record":"77777777-7777-4777-8777-777777777777","action":"read"}},
      {"op":"invoke","id":"rule-42","task":"task-1","workers":["worker-1"],
       "actor":{"model":"Channel","record":"88888888-8888-4888-8888-888888888888","action":"publish"},
       "runAs":"33333333-3333-4333-8333-333333333333",
       "principal":{"model":"Rule","record":"77777777-7777-4777-8777-777777777777","action":"execute"}},
      {"op":"apply","id":"rule-42","template":"open-incident-v1","output":"alarm-1",
       "actor":{"model":"Channel","record":"88888888-8888-4888-8888-888888888888","action":"publish"},
       "runAs":"33333333-3333-4333-8333-333333333333",
       "principal":{"model":"Rule","record":"77777777-7777-4777-8777-777777777777","action":"execute"},
       "service":"55555555-5555-4555-8555-555555555555",
       "permission":{"model":"Rule","record":"77777777-7777-4777-8777-777777777777","action":"emit"}}
    ]
  }]
}
```

## Upgrades and rollback

Keep one `invoke` rule per tenant and trigger. The single `task` and
`workers` fields above remain valid. To run two function versions during
an upgrade, replace those two fields with this member of the same rule.

```json
{
  "placements": {
    "task-1": ["worker-1"],
    "task-2": ["worker-2", "worker-3"]
  }
}
```

Each key is an exact deployment task ID. Only the workers in that task's
list can receive it. Manager rejects empty grants, wildcards, duplicate
task keys and policies that combine both forms. The rule's actor, principal,
source or schedule binding stays the same across versions. Each allowed
output still needs its own `apply` rule.

Keep both versions in the [deployment](../../../manager/runner/README.md)
and restart every Manager with the matching policy before activating the
new revision. Activation, rollback, resume and Atom refresh must reach an
approved worker in the version's pool. For schedules, save the schedule
against the selected revision after changing the active pointer. Previously
accepted runs keep their own revision, task and digest. Retain both grants
until those runs and actions have drained and the rollback window closes.
To withdraw a version, remove its deployment approval and placement together.
Removing just the placement fails Manager startup while the deployment
still lists that task. Withdrawal blocks queued dispatches and pending effects.

## Adapter contract

* Use `middleware.ExecutionIdentity` on private execution routes. Derive
  tenant and subject from `authz.Caller(ctx)`. Reject conflicting body or
  route fields. Check `Authority.Authorize` before touching the registry.
  A save introducing a component also needs `Publish`. For history use
  the authenticated tenant for all storage reads, including lookups by
  UUID. Require `List` before paging, then `AuthorizeRun(ctx, History, run)`
  on **each** returned row before exposing metadata, counts or cursors.
  For retry and cancellation load the tenant-keyed run and use
  `AuthorizeRun`. A bare `Authorize(ctx, Retry, ...)` always denies. A retry
  by the original actor checks invocation with the current caller token
  as well as the retry grant. A separately authorized operator can retry
  a device run without changing either pinned identity.
* Create a separate `Authority.Background(ctx, tenant)` from the Manager
  loop for each trusted tenant. This context cannot act as an operator.
  Check `AuthorizeService` before a protected read and `AuthorizeOrigin`
  for the authenticated source actor on configuration changes. Stream
  authentication and per-channel broker ACLs still apply independently.
  Persist the verified actor and approved principal separately. A browser
  token is never persisted. A resumed check evaluates current subject
  rights. Token-only restrictions must already pass at synchronous
  admission. Disable the subject or revoke its Cedar grant to stop
  previously accepted work.
* For **direct admission** use `AuthorizeInvocation(ctx, key, actor, principal)`
  with the authenticated caller context. A background context cannot
  make that request. Pass the same authority to `NewScheduler` and set
  `schedule` on that trigger's invoke rule to the exact schedule ID.
  Schedule configuration checks the caller's own token for invocation.
  No system user, worker, scheduler or broker credential supplies `runAs`.
* Pass `a.AuthorizeBackgroundDispatch` to the Manager queue runner. It
  constructs a tenant context for each placement and rejects an existing
  caller context. Use `a.AuthorizeDispatch` for an authenticated caller.
  Both checks report temporary outages as `execution.ErrNotReady` so the
  [dispatcher](../dispatch/README.md) can defer the attempt before sending.
  A revoked credential blocks dispatch without an automatic retry.
  The dispatcher verifies the pinned revision, component and worker.
  The authority rechecks current actor and runner grants.
* Use `AuthorizeAction(ctx, run)` immediately before an effect or a
  reconciliation read. It returns an opaque `Access`. Construct a fresh
  `Access.Request(ctx, "/app/write", body)` with a trusted template or use
  `/app/list` and `/app/get` for reads. Use a bounded client that refuses
  redirects. Retain no credential or request across attempts. A policy
  check cannot close a race between checking and sending. Protect strict
  revision and cancellation prerequisites at the destination transaction.
* Treat every error as a refusal to proceed. `ErrUnavailable` denotes an
  indeterminate decision. Retry the check before doing work. GraphQL errors
  or absent role results defer a scheduled occurrence. An explicit role
  mismatch or revoked credential returns `execution.ErrUnapproved` from
  `AuthorizeSchedule`, so the scheduler records a denied gap for that
  occurrence. HTTP authentication retains `authz.ErrUnauthorized`.
  Rotate token files by atomic replacement and restart for policy changes.
  Audit logs
  record operation and decision with hashed scope identifiers, without
  bearer tokens, payloads, raw provider responses or private results.

## Trusted source admission

Only a trusted source adapter can use
`AuthorizeInput(background, trigger, input)`. Supply the reviewed trigger
revision and verified event metadata, including tenant, source, event ID
and actor. The gate requires an exact `invoke.source` match, the approved
principal and any configured output grant. A source and a schedule cannot
share an invoke rule. For both source types, the service rule ID is
`input.Source.Binding`. The rule points to a fixed permission record.
An event ID or a command record ID never selects the service grant.

* For Atom commands, set `"source":{"type":"atom","binding":"requests"}`
  and use the matching `readConfig` rule. Require an application-owned
  command type whose create permission authorizes the command and whose
  Cedar policy enforces `resource.creator == principal` at creation.
  Protect creator and command semantics against later edits. A restricted
  tenant reader can then recover the immutable creator from an authenticated
  `/app/list` snapshot after AMQP loss, even without an envelope. Reject
  missing or conflicting origin evidence. Never accept an actor assertion
  from arbitrary application data or route a synchronous caller through
  this adapter. The authority rechecks the creator's current invoke grant.
* For streams, use a source such as
  `"source":{"type":"stream","binding":"readings","channel":"88888888-8888-4888-8888-888888888888"}`
  with a dedicated `consume` rule for `readings`. Bind the actor's
  `publish` permission to that channel. Authorize the consumer once before
  each bounded batch with `AuthorizeService`. Require broker authentication
  and channel ACLs. Validate broker-supplied publisher identity, tenant,
  topic and event identity on each message. Never trust payload fields or
  client-controlled headers. Match through the local index and validate
  matches against the database. Call `AuthorizeInput` on matched work only,
  outside database locks, before dispatch. It rechecks the service and
  origin grants. Unmatched readings require no per-reading Atom call.

These checks do not replace `AuthorizeDispatch` or `AuthorizeAction`.
Recheck current rights at those boundaries even after recovery.

## Control isolation and verification

Keep ordinary Manager, Proxy and Proplet MQTT on the standalone
[control broker](../../../docker/fluxmq/node1.yaml). Only assigned
`PropellerChannel` participants may publish or subscribe. Use an independent
application broker, Atom application, credentials, queues and storage for
device telemetry. Do not bridge the brokers. Worker execution uses its own
[pinned mTLS connection](../dispatch/README.md). Unused control AMQP 1.0,
AMQP 0-9-1 and administrative listeners have explicit empty addresses.
Omitting the keys can restore wildcard defaults. Neither nginx variant
forwards AMQP. A separate application stream may use a named mTLS listener
with a per-service queue ACL. Keep its plain listeners explicitly disabled.

Run the focused Go checks and isolated integration test from the repository
root. Use PostgreSQL tools, OpenSSL, Python with PyYAML and pika, the
[Atom and CLI prerequisites](../../../docker/atom/README.md), a matching
Proton binary and both pinned FluxMQ binaries. Use a temporary directory
owned by the test user. The live fixture runs a PostgreSQL scheduler
regression with injected authority failures. It also checks two scopes for
one Atom subject, immutable command recovery, broker publisher identity and
revocation. To run the scheduler regression separately set
`PROPELLER_EXECUTION_TEST_DSN` to a disposable PostgreSQL database where the
test can create a temporary schema.

```sh
go test -race ./pkg/execution/authz ./manager/api ./manager/middleware ./cmd/manager
go build -o build/manager cmd/manager/main.go
MANAGER_BIN="$PWD/build/manager" CI_CLI="$PWD/build/cli" \
  ATOM_BIN=/path/to/atom-73bb216c7 PROTON_BIN=/path/to/proton-73bb216c7 \
  FLUXMQ_BIN=/path/to/fluxmq-v1.0.0 APPLICATION_FLUXMQ_BIN=/path/to/fluxmq-3228fd5b3c \
  python3 tools/ci/test-execution-authority.py
```

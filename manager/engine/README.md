# Run durable execution in Manager

Manager can supervise an approved deployment, live sources, scheduled work,
and recovery alongside the ordinary task service. It uses one Propeller
PostgreSQL pool per Manager and a private operator listener. Application data
and permissions stay in Atom V2. Keep the application broker separate from
the Manager and Proplet control network.

## Enable in stages

1. Back up the Propeller database. Follow the [upgrade steps](../../pkg/execution/README.md)
   with a single Manager before starting multiple replicas. Configure the
   [private authority policy](../../pkg/execution/authz/README.md) and the
   separate application reader, worker, writer and operator grants. Test a
   denied call as well as an allowed one. Set the Manager storage type to
   PostgreSQL, enable durable mode and leave `MANAGER_EXECUTION_FILE` unset
   for the initial migration. This stage starts no execution loops.
2. Provision workers with [mutual TLS and deployment pins](../../pkg/execution/dispatch/README.md).
   Install the exact reviewed bytes in Manager. Keep the deployment,
   credentials, certificates and all files referenced below on read-only
   private mounts. Give only the Manager account access to its own secrets.
3. Prepare an execution file like this one. Replace the illustrative tenant
   and paths. Use the same policy and deployment on every replica that
   shares work. A Manager with a different approval set can refuse a run
   another replica accepted.

```json
{
  "version": 1,
  "deploymentFile": "deployment.json",
  "actionsFile": "actions.json",
  "atomSourceFile": "rules-and-commands.json",
  "streamFiles": ["cold-room.json"],
  "scheduleTenants": ["11111111-1111-4111-8111-111111111111"]
}
```

| Field | Purpose |
| --- | --- |
| `deploymentFile` | Required [worker routes, approved functions and trigger bindings](../runner/README.md) |
| `actionsFile` | Required [output templates and destination policies](../../pkg/execution/actions/README.md). Use `{"version":1,"templates":[]}` for a deployment with no actions. |
| `atomSourceFile` | Optional [AMQP source, rule projections and command readers](../atomsource/README.md) |
| `streamFiles` | Optional list of [live FluxMQ routes](../streamsource/README.md), one file per group and stream |
| `scheduleTenants` | Optional list of deployment tenants with [durable schedules](../../pkg/execution/schedules.md) and a poll grant |

Paths resolve beside the file that names them. Manager rejects unknown
members and execution files over 64 KiB. Omit unused optional fields.
Every action in an approval must match a loaded template for its tenant,
trigger, principal, result type and output. Argument mappings must refer to
visible parameters in every approved version that can select that output.
Manager rejects an incomplete deployment before opening operator routes.

Keep all live consumers stopped until the first approved revisions are
active. To stage the cutover, omit stream files while preparing rules,
check their status, and add the live streams at the agreed input boundary.
A new live group that starts earlier can consume inputs with zero matches.
For shadow comparison use an independent read-only consumer with its own
position. Manager rejects shadow routes in the live deployment file.
Configure one live reader per tenant, binding, channel and subtopic. Separate
routes on a shared queue need distinct groups and the same stream ID. Keep
that ID consistent across broker aliases and Manager replicas. Within a
tenant, binding and channel, give each subtopic a distinct group even when
the subtopics use different queues.

4. Set `MANAGER_EXECUTION_FILE` to the file inside the Manager container.
   With the [Compose overlay](../../docker/compose.execution.yaml), a file
   under `MANAGER_AUTH_DIR/runtime.json` mounts at
   `/run/authority/runtime.json`. Validate the resolved configuration
   privately. That overlay configures Manager only. For a worker on the
   same Compose network, also follow the [worker setup](#compose-worker).
   Start one instance, check the operator routes and make a
   controlled test input before expanding. Startup validates authorities
   and reserves Atom-managed keys before enabling operator writes.
   Reload deployment files by restarting Manager. An upstream rule edit
   needs no restart.

```sh
export MANAGER_STORAGE_TYPE=postgres
export MANAGER_DURABLE_EXECUTION=true
export MANAGER_HTTP_HOST=127.0.0.1
export MANAGER_EXECUTION_AUTH_FILE=/run/authority/policy.json
export MANAGER_EXECUTION_FILE=/run/authority/runtime.json
# Supply PostgreSQL and ordinary control credentials through the deployment.
./build/manager
```

## Observe and recover

On startup, a tenant with Atom-managed rules waits for a complete rule
scan before admitting pending commands, consuming streams, polling schedules
or claiming queued work. Pending command notifications received during startup
are recovered by scanning the application's pending records.
The queue must be reachable and the initial reads must complete. A disabled
or denied rule stays closed. Temporary outages and expired observations
defer startup for the affected tenant until a subsequent scan. A tenant
without managed rules can start immediately. After startup the ordinary
source leases apply. Monitor the source status and compare backlog against
the retention window even while Manager's HTTP endpoint is healthy.

Use the [private operations guide](../operator/README.md) for registration,
activation, incident history, pause, retry and cancellation. Check effective
source status as well as the lifecycle. Health alone cannot show whether a
binding is held. The readiness gauge counts distinct workers whose latest
observed readiness check succeeded in the last minute. With no observations
the measurement is unknown. Dispatch probes again on every placement.
Duplicate counts are local to live consumers since startup. Monitor disk
and retention at FluxMQ since this transport cannot report the retention
floor. A gap stops processing and reports the group, binding and expected
and received offsets. Restore missing records before resuming. Operator
outcomes use the authorization audit logger even if operational logs are
restricted to warnings.

The Manager polls each configured schedule tenant and inspects a page of
up to 16 uncertain actions per deployment tenant on startup and every five
seconds. Slow scans do not overlap for the same loop. Reconciliation only
looks up evidence. Verify the destination before any manual intervention
on an unresolved send. Budget Atom request capacity for all replicas,
including token introspection under the admin route limit. An unavailable
check cannot authorize a dispatch.

## Compose worker

The optional [worker overlay](../../docker/compose.execution-worker.yaml)
enables the private listener on the provisioned Proplet and selects
embedded Wasmtime. It changes the runtime for ordinary tasks on that
worker too. Use a dedicated worker if those tasks require the external
runtime. To use a separately managed worker, omit this layer.

1. Provision the control stack and the worker's `proplet-1.toml`. Follow the
   [private Manager setup](../../pkg/execution/authz/README.md) and
   [dispatch certificate instructions](../../pkg/execution/dispatch/README.md).
   Set `MANAGER_EXECUTION_IMAGE` and `PROPLET_EXECUTION_IMAGE` to compatible
   images built from this revision. Pin both. Set `MANAGER_EXECUTION_FILE`
   to `/run/authority/runtime.json` once ready to start the loops.
2. Set `PROPLET_EXECUTION_DIR` to a separate absolute directory outside the
   build context. Provide `ca.crt` for verifying the Manager client,
   `server.crt` and `server.key`. Make the files readable by the worker.
   Set `PROPLET_EXECUTION_MANAGER_SHA256` to the 64 hex digits of the
   Manager client certificate fingerprint. Keep its private key on Manager.
3. Set `PROPLET_EXECUTION_TENANT` and `PROPLET_EXECUTION_POOL` to the
   approved application tenant and pool. Match the provisioned worker's
   entity ID in Manager's deployment. Reserve `172.30.0.203` or change
   `PROPLET_PRIVATE_IP`. Use that IP and port 9443 for the worker address
   with the certificate DNS name as `serverName` and the worker leaf pin.
   Restrict access to Manager. The overlay publishes no worker control port.
4. Validate all layers from the repository root. Use these same layers
   when starting the worker and Manager. Check worker readiness before
   enabling live readers. Stop and drain the scope before removing the
   overlay or changing the runtime.

```sh
docker compose --env-file docker/.env -f docker/compose.propeller.yaml \
  -f docker/compose.execution.yaml -f docker/compose.execution-worker.yaml config --quiet
```

## Roll back

1. Stop new input and record the next stream offsets and schedule deadlines.
   Keep telemetry forwarding active. Drain claims, inspect unfinished sends
   and reconcile business keys with the destination. Pausing a trigger
   stops new dispatch and can leave pending work for later recovery.
2. Stop all Manager instances that own the scope. Keep PostgreSQL rows,
   broker data, reviewed artifacts and old worker routes through the replay
   window. A canceled run cannot undo an external operation already accepted.
3. Remove `MANAGER_EXECUTION_FILE` to retain private administration and
   storage without the additional loops or operator routes. For a full
   downgrade restrict access to the legacy listener before disabling
   durable mode. Restore the previous writer only after fencing the new
   one, using the same event and business identities from the recorded boundary.

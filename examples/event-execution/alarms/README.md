# Reference alarm application

This isolated CI exercise follows one reading from a device through FluxMQ,
Manager, a Wasmtime Proplet and an authorized Atom V2 transaction. It also
runs a synthetic previous writer against the same application and rehearses
both directions of a cutover. All identities, readings and delivery records
are disposable. Nothing sends notifications.

## Reproduce

Use a non-root Linux user with Go 1.27.3, cgo, a C toolchain, Make, OpenSSL,
Docker, Python 3.10+ and PostgreSQL 15 including pg_stat_statements. Use a
short, private temporary directory on a filesystem that permits execution.
Allow space for the Go build cache and a disposable PostgreSQL cluster.
The Manager checkout must include the [execution engine](../../../manager/engine/README.md).

Supply native executables built for the host. Build Atom and Proton from
[73bb216c7](https://github.com/absmach/atom/tree/73bb216c7b9cd93fccf0061a707259a4ac99039c),
the control FluxMQ from v1.0.0 and the application FluxMQ from 3228fd5b3c.
Use a Proplet built from this feature with its private execution listener.
A wrapper may set the native library path and must exec the process. Service
environments deliberately exclude ambient credentials and configuration.

Run from the repository root. Replace the paths with local builds. Save the
target's stdout as a CI artifact if the case records are needed after teardown.

```bash
python3 -m venv /tmp/alarm-venv
source /tmp/alarm-venv/bin/activate
python -m pip install -r examples/event-execution/alarms/requirements.txt
export PG_BIN=/usr/lib/postgresql/15/bin
export ATOM_BIN=/opt/fixture/atom-73bb216c7
export PROTON_BIN=/opt/fixture/proton-73bb216c7
export FLUXMQ_BIN=/opt/fixture/fluxmq-v1.0.0
export APPLICATION_FLUXMQ_BIN=/opt/fixture/fluxmq-3228fd5b3c
export PROPELLER_EXECUTION_TEST_PROPLET=/opt/fixture/proplet
set -o pipefail
make -C examples/event-execution/alarms test | tee alarm-run.log
```

The [target](../../../tools/ci/test-alarms.sh) builds Manager, the provisioning
CLI and a [test helper](../../../manager/runner/alarm_internal_test.go). The
[launcher](../../../tools/ci/test-alarms.py) reuses the Atom V2, authority
and Atom source fixtures. It creates loopback-only listeners, two independent
Atom and FluxMQ instances, PostgreSQL databases for control, application
and execution, and one disposable RabbitMQ 4 Alpine container for Atom
change events. Each workspace gets a separate stream, TLS identities,
subscriber ACLs, SQLite telemetry file and Proplet. The application Atom
process alone uses `ATOM_HTTP_RATE_LIMIT_ADMIN_ROUTES=20000` and
`ATOM_HTTP_RATE_LIMIT_GRAPHQL=20000` per minute for repeated introspection
and permissions checks. Size and validate those limits independently before
any rollout. Normal teardown stops the processes and removes temporary data.

## Read the exercise

* [Models](alarms.cedarschema), [policy](alarms.cedar) and [application](app.py)
  adapt the [Magistrala rules and alarms](https://github.com/absmach/atom/blob/73bb216c7b9cd93fccf0061a707259a4ac99039c/examples/magistrala/schema/magistrala-ee.cedarschema#L6-L51)
  and [roles](https://github.com/absmach/atom/blob/73bb216c7b9cd93fccf0061a707259a4ac99039c/examples/magistrala/schema/magistrala-ee.cedar#L19-L64).
  Only the owner with the editor role changes a versioned rule. A scoped
  reader projects its limit into a reviewed trigger. Separate credentials
  authorize subscription, checks, execution, writes and auditing. Both
  humans have the same token scopes. Cedar permits only a responder
  acknowledging as themself. An immutable acknowledgement marks the
  alarm acknowledged without changing replay evidence.
* [Stream routing](streams.py) narrows the [reference topic layout](https://github.com/absmach/magistrala/blob/0fbcd9c995dec6533c2be3e90a3ca9cce24e3188/docker/fluxmq/node1.yaml#L142-L191)
  to one workspace per queue. A separate subscriber persists every original
  payload by offset before ACK, even during a writer outage. It checks the
  broker's exact topic, MQTT protocol and authenticated publisher. The test
  compares every stored byte and position with the published set. It also
  checks a cross-workspace MQTT denial and private run visibility.
* Save 90 °C and disconnect the editor. Publish 21.5, 90 and 97 °C.
  The previous path reads the retained stream and evaluates the saved rule
  directly. Manager's actual shadow consumer reads a separate group and
  a tenant-filtered, SELECT-only registry projection with the action removed.
  Join its matches by event ID to independent telemetry and evaluate the
  exact [component](threshold.wat) in a Wasmtime instance without host imports.
  Both paths must return false, false, true. No live input is mounted,
  the destination credential cannot create records and no execution
  receipt, position, run or application output may appear during comparison.
* [Live replay](exercise.py) reads those same offsets. Each positive
  decision produces an alarm, an opening transition and a local delivery
  record in [one transaction](writes.json). Drop the 97 °C commit response
  and withhold evidence reads. Inspect the uncertain action and acknowledge
  the visible alarm. Restore reads, restart Manager and replay the same
  stream offset in a new group. Check the same run, attempts and action
  UUID, a single submission and unchanged application evidence.
* The [fault relay](faults.py) uses the fixture's temporary leaf certificates
  on two mutually authenticated TLS connections. It holds a real positive
  reply until the rule changes from 90 to 100 °C. Both the Manager version
  guard and a separate stale Atom create must refuse the old effect. The
  next 97 °C reading returns false with the same digest. The target removes
  the relays before the timed Manager bursts.
* After the measurements, stop the north worker until the rule reports
  `not_ready`. A new 101 °C reading reaches telemetry while Manager holds
  the stream offset. Restarting the worker produces exactly one more alarm.
* A below-absolute-zero sensor error exercises a real Wasmtime trap.
  A different unit is filtered, a string in a numeric field is rejected,
  a revoked south writer cannot apply a positive result, and a disabled
  north rule and a deleted south rule cannot select work. South has no
  referenced alarm. Atom preserves the reference to a rule with alarm
  history, so disable such rules instead of deleting their evidence.

## Handoff and rollback runbook

1. Freeze edits and input for one scope. Leave the telemetry subscriber
   running. Record tenant, channel, stream incarnation, queue, partition,
   inclusive last processed offset, next offset, trigger revision, function
   digest and output ID. Wait for the actual cursor. Check retention before
   seeking. A new MQTT publish has a new offset and is a different input.
2. Stop the old consumer. Drain active claims with intake disabled. Inspect
   every pending send. For Manager, the exercise restarts with no stream
   files to reconcile an uncertain action by lookup. Stop the process and
   revoke its scoped writer token. Require the old token to return 401.
   For the previous writer, close its consumer and revoke its token before
   reading its durable SQLite journal with the application auditor.
3. Match every expected business key, mapped field and referenced alarm ID
   against all three application records. Both writers use the
   [same stable identity](../../../pkg/execution/actions/README.md) across
   credential rotation and ledger changes. Missing, conflicting or unreadable
   evidence blocks handoff. Retain the ledger, journal, keys and artifacts
   and investigate. Never retry an uncertain send on absence alone.
4. Only after reconciliation, issue the receiving writer's scoped token.
   Resume at the recorded next offset. In this bounded rehearsal deliberately
   include the last confirmed offset too. The north rollback rechecks offset
   5 with next offset 6. The forward handoff rechecks offset 18 with next
   offset 19. A uniqueness conflict requires verification of the complete
   group. Confirm one effect per key before releasing new input.
5. To roll back again, repeat the same stop, drain, revoke and verify
   procedure with the roles reversed. Keep only one authorized writer.
   Preserve telemetry, execution receipts, stream positions and application
   history through the replay window. Never reset the stream or undo a
   migration as a substitute for restoring the previous writer.

## Evidence and limits

The [evidence checks](evidence.py) emit one `CASE` line per observed phase,
including function version, digest, rule revision, origin, event ID, attempt
count, result, action UUID and business key when applicable. A no-match
or rejection has zero attempts. The reported revision in that case is the
last saved application revision. `HANDOFF` lines mark the boundary and
`MEASURE` lines contain the sample data. Only synthetic IDs appear.

### Measurement method

[Measurement code](measure.py) times a burst of 12 north readings at
101 °C with a 100 °C threshold. The single-threaded Python baseline uses
the same MQTT device, independent stream cursor, local SQLite journal,
saved threshold, Atom group and business keys. It omits Manager's durable
execution and per-stage authority checks. The cold case publishes once
after restarting the north Proplet and waiting for its listener. The warm
case reuses that process. The busy case concurrently sends 24 south inputs
at 89 °C through the same Manager with two processor slots and two
separate workers. All south computations must finish without an alarm.

* Latency starts immediately before each MQTT publish and ends at the
  PostgreSQL commit timestamp of the corresponding Atom alarm, using
  `pg_xact_commit_timestamp(xmin)` on the same host. Throughput divides
  north alarm count by first publish to last north alarm commit. Percentiles
  use nearest rank. With 12 observations p95 and p99 are both the maximum.
* Backlog counts north alarms still uncommitted at the last north PUBACK.
  Catch-up is the remaining time until the last such commit. These numbers
  cover the end-to-end backlog, including inputs ahead of the Manager cursor.
* SQL calls are deltas from `pg_stat_statements` for the two service
  databases, divided by total inputs (36 with the busy neighbor). Polling,
  authorization and background work count. Observation uses a separate
  database role. These figures exclude control storage and SQLite.
* CPU is user plus system seconds divided by elapsed seconds. RSS is the
  peak sum sampled at 50 ms intervals. Both cover the local harness process
  tree through settlement, including both workspaces and idle processes.
  RabbitMQ runs in Docker outside that tree. Shared pages can count more
  than once and very short processes may escape sampling.

### One local run

The December 25, 2026 scratch integration used PostgreSQL 15.13, Go 1.27.3,
the pinned services above, two Wasmtime workers and the candidate Manager
startup integration. The component was `temperature-v1` with SHA-256
`c521db44f77c9b7a3f322686090233468e39ec28f1c5d1c1dc0f37fea641a6c4`.
North stored 48 telemetry inputs, covering 35 Manager receipts, 12 inputs
handled only by the previous writer and one payload rejection. South
stored all 26 inputs and 26 receipts. North had 40 alarm keys, each with
one transition and one delivery. South had none. The first three readings
produced just one visible alarm before later, separate test cases.

The worker outage check was added after this sample. It runs after the
timed phases and adds one North reading, receipt and alarm. With that check,
expect 49 North readings, 36 receipts and 41 distinct alarms. The other
counts stay the same.

| Scenario | Alarms/s | p50 / p95 / p99 ms | SQL calls/input, Atom / Manager | Backlog | Catch-up ms | CPU cores | Peak RSS MiB |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Previous writer | 9.73 | 578.47 / 1106.17 / 1106.17 | 18.67 / 0.00 | 11 | 1096.69 | 1.10 | 1030.6 |
| Cold Proplet | 0.77 | 1292.85 / 1292.85 / 1292.85 | 454.00 / 1990.00 | 1 | 1284.79 | 1.37 | 1185.5 |
| Warm Proplet | 1.46 | 6369.66 / 7966.54 / 7966.54 | 469.67 / 383.08 | 12 | 7942.47 | 1.99 | 1254.7 |
| Busy neighbor | 0.90 | 10104.74 / 13065.48 / 13065.48 | 320.78 / 188.94 | 12 | 13027.56 | 2.36 | 1320.4 |

The warm Manager burst took more database work per input and drained more
slowly than the previous writer. Profile authorization and polling before
drawing conclusions about worker capacity. Keep checks at admission,
dispatch and effect time when tuning.

### Qualification gaps

This is a single-host correctness exercise with small bursts, shared CPU
and local storage. The numbers cannot establish sustained capacity,
availability, tenant fairness or tail-latency objectives. The old path is
a reference implementation. The telemetry destination is SQLite and the
delivery destination is a local immutable Atom row. There is no remote
provider, customer data, external notification or production cutover.
The example stores alarm values as whole degrees in Atom. Fractional
non-breaches exercise floating-point evaluation. A real application needs
an explicit numeric representation for fractional alarm values. Qualify
that mapping, the authority request budget, retention and backlog recovery,
a provider's idempotency contract and multi-host failover before rollout.

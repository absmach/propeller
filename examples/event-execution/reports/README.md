# Scheduled and on-demand energy reports

A requester creates one immutable Atom command and can disconnect. A second
trigger runs daily at 08:00 UTC. Both use revision 1 of the same application
definition. The requester reads progress and a private PDF reference in Atom.
Only a scoped service can publish those records. The browser has no Manager
administration grant.

## Run the reference scenario

Use a non-root Linux account with Go 1.27.3, cgo, a C compiler, PostgreSQL
15 tools, Docker for a disposable RabbitMQ 4 Alpine broker, Python 3.10+
and a private temporary filesystem that permits execution. Use Atom and
Proton built from [73bb216c7](https://github.com/absmach/atom/tree/73bb216c7b9cd93fccf0061a707259a4ac99039c)
and a Proplet built from this feature with the private execution listener.
A wrapper may set its library path and must exec the worker. Run from
the repository root with paths to your local binaries.

```bash
python3 -m venv /tmp/reports-venv
source /tmp/reports-venv/bin/activate
python -m pip install -r examples/event-execution/alarms/requirements.txt
export PG_BIN=/usr/lib/postgresql/15/bin
export ATOM_BIN=/opt/fixture/atom
export PROTON_BIN=/opt/fixture/proton
export PROPELLER_EXECUTION_TEST_PROPLET=/opt/fixture/proplet
set -o pipefail
bash tools/ci/test-reports.sh | tee report-run.log
```

The [launcher](../../../tools/ci/test-reports.py) reuses the
[alarm fixture](../alarms/README.md) for temporary mTLS identities, Proplet
startup and resource sampling. It starts a private PostgreSQL cluster with
separate Atom and execution databases, runs the application migration and
uses the [Atom source fixture](../../../tools/ci/test-atom-source.py) for
loopback RabbitMQ with separate publisher and listener credentials. It
raises the local Atom admin, GraphQL and authentication rate limits for
the repeated authorization checks. The [Go exercise](reports_test.go)
embeds the actual Manager engine with the application adapters and runs
with the race detector. Ordinary Go tests skip this live exercise without
the launcher. Temporary files, databases and the broker are removed on exit.

## Submit a request and read status

Use the requester's tenant-scoped bearer with Atom V2. The test submits
the following body to `POST /app/create`, substituting the fixture IDs.
The browser can close as soon as Atom confirms creation.

```json
{
  "tenant_id": "<tenant>",
  "model": "ReportRequest",
  "values": {
    "requestKey": "on-demand",
    "creator": "<authenticated human>",
    "definition": "<energy-v1 record>",
    "windowStart": "2026-01-01T08:00:00Z",
    "windowEnd": "2026-01-02T08:00:00Z",
    "state": "pending"
  }
}
```

Use a stable key matching `^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`. Preserve the
key on retries and compare the existing command after a uniqueness conflict.
The colon in `report:1` is invalid. The scheduled key
`occurrence:2026-01-02T08:00:00Z` belongs to the separate `ScheduledRequest`
model, which only the service can create.

Send consecutive calendar dates in the exact UTC form `YYYY-MM-DDT08:00:00Z`.
Atom rejects malformed keys, offsets and fractional seconds with HTTP 400
before creating a record. For a JavaScript Date at exactly 08:00 UTC,
`date.toISOString().replace(/\.000Z$/, "Z")` removes the zero milliseconds.
The application rejects invalid calendar dates and ranges other than 24
hours with a visible refusal before reading data or reserving files or mail.

On reconnect, use `POST /app/list` with the same tenant and a filter on
`requestKey` for `Progress` and `ReportFile`. The command keeps its original
pending state for reconciliation. Read the highest `generation` of progress.
Within that generation, the final outcome takes precedence over earlier
checkpoints and uncertainty, regardless of row order. For example, “Private
PDF ready” can coexist with “Delivery unconfirmed, checking receipt”.
Only “Delivery confirmed” means a successful send.

## Data and expected results

The [provisioner](provision.py) writes immutable synthetic meter readings
into Atom. The meter reader checks its scoped grant for each page of up
to 64 readings. Each response is limited to 256 KiB. A full seventeenth
page fails closed instead of silently truncating. The fixture freezes data
before dispatch. A live source would also need a consistent pagination
snapshot or watermark.

The [reviewed component](energy.wat) has no imports. The real Proplet
checks the window and definition envelope via the boolean `valid` export.
The application validates a 24-hour window starting at 08:00 UTC. The
[calculation worker](worker.py) uses the same digest-pinned component in
Python Wasmtime with 200,000 fuel units and 64 KiB linear memory. Its
`credit` and `add` exports select and total positive whole watt-hours.
The worker receives bounded pages on stdin and no service credential.
The host controls the renderer, approved recipient and mail template.

The first window includes January 1, 2026 at 08:00 UTC and excludes January 2
at 08:00. Readings of 3 and 7 Wh fall in the first hour and 11 Wh in the
second. A 19 Wh reading before the start, a 23 Wh reading exactly at the
end and a 101 Wh reading received one second after the end are excluded.
Recovery at 08:05 uses the original cutoff. Both paths must produce this
exact private CSV before rendering.

```csv
hour_utc,readings,Wh
2026-01-01T08:00Z,2,10
2026-01-01T09:00Z,1,11
total,3,21
```

| Case | Expected evidence |
| --- | --- |
| On demand | A second create with the same key conflicts. Replaying the actual AMQP envelope and rescanning the pending command leave one run and one POST. |
| Missing event | With Manager stopped, discard the fixture queue's copy after independently observing the create. The restarted source finds the pending request. The empty window returns a header and zero total. |
| Missed schedule | Recover one 08:00 occurrence at 08:05. The 08:06 tick accepts none. The PDF contains the same two rows and total as the first request. |
| Large input | Read 1,025 readings of 2 Wh in 17 pages. One populated hour totals 2,050 Wh. |
| Renderer error | A test renderer exits after the PDF header. No partial PDF or reference is available. A retry uses the same CSV and succeeds. |
| Invalid window | A syntactically valid 48-hour request fails with a visible refusal. No artifact or mail reservation is created. |
| Data revoked | Withdraw data access after preparation begins and before reading. No object or mail reservation is created. |
| Recipient revoked | Withdraw receipt rights after the PDF is ready. The owner retains the file. No mail is submitted. |

Expect eight logical runs, five confirmed deliveries, two access denials
and one invalid window. The [schema](reports.cedarschema) and [policy](reports.cedar)
bind requests to their creator, separate service-created occurrences from
browser requests and deny updates to the definition, requests, progress
and file references. Only grant switches change in place. To change a
definition, create a new edition and review the new deployment and policy.
The exercise verifies cross-tenant and revoked downloads, rejects a forged
creator and status write, and records redacted download decisions.

## Recovery and control

* The [application adapter](report.go) consumes pinned arguments and
  calls the [delivery adapters](../../../pkg/execution/delivery/README.md)
  in order. CSV stays internal. The PDF renderer reads the authorized CSV
  winner. Only a verified winning PDF reference enters Atom. The private
  bucket limits CSV to 4 KiB and PDF to 16 KiB. Neither the opaque reference
  nor the notification grants access. Downloads check the authenticated
  caller and current grants before returning any bytes.
* A denied scheduled request, progress write, file reference write or
  conflict readback returns `Refused` and stops automatic retry. The same
  applies to a revoked meter or recipient grant and a denied inspection
  of a private winner, even immediately after promotion.
* A temporary outage during preparation or file verification returns
  `NotSent` because this live attempt has yet to call the mail adapter.
  A retry uses the same business key and verifies any existing winner.
  An ambiguous mail submission stays `Unknown` and requires receipt lookup.
  A denied lookup or missing mail evidence cannot authorize a resend.
* For the missed occurrence, the test kills a live renderer process after
  nine bytes, verifies no partial reference, then reconstructs the engine.
  A separate local HTTPS sink accepts one POST and drops the response.
  The action becomes uncertain. A negative lookup cannot authorize a resend.
  After another restart, a positive GET confirms that same submission.
  The original reservation stays fenced.
* The test returns HTTP 503 for status writes and their readbacks during
  the uncertain delivery and both access denials. The projector rebuilds
  progress from run history on restart. Immutable phase checkpoints identify
  which step was refused. Only a retryable run reports “retry pending”.
  Exhausted attempts report failure. The projector never sends or looks up mail.
* Each poll reads up to 64 runs and waits 200 ms before the next poll.
  The projector uses creation time and run ID to page through older runs,
  refreshing the newest page between older pages. It wraps at the end of
  history. A failed read retains the cursor. A failed write leaves the step
  eligible for the next visit. The cache holds 256 acknowledged steps.
  After eviction or restart, Atom's unique step per run, generation and
  outcome prevents duplicates.
* To stop only the morning schedule, authenticate the requester, authorize
  `Pause` on the dedicated `daily` trigger, read its registry generation and
  call `SetLifecycle` with that generation and `execution.Paused`. Keep the
  scheduler polling. The next due time records an inactive gap. To resume,
  repeat authorization and read the new generation before setting
  `execution.Active`. Inspect `scheduler.Status` for `morning`. The next
  due time advances without replaying the skipped interval. Do not call
  `Save` on restart or delete occurrence keys. See the
  [schedule contract](../../../pkg/execution/schedules.md) for clock and
  generation semantics.

Run the 257-run pagination regression separately. It uses a simulated
history store and a local HTTP stub that interrupts each first status write.

```bash
go test -race -count=1 -run TestProjectionPagination ./examples/event-execution/reports
```

With `PROPELLER_EXECUTION_TEST_DSN` set to an isolated PostgreSQL test
database, the following regressions check grant and writer denials, interrupt
verification after each artifact promotion, check that both winners are
reused after an outage, then drop a local TLS mail response and confirm one
submission. The readback test creates a temporary schema.

```bash
go test -race -count=1 -run 'TestReport(GrantErrors|Readback)' ./examples/event-execution/reports
```

## Local measurement and limits

One local race-enabled run on December 25, 2026 with PostgreSQL 15.13 and
Go 1.27.3 took **41.33 seconds** and measured **608.3 MiB peak RSS**.
The on-demand and scheduled PDFs were each 728 bytes. The empty PDF was
653 bytes and the large-input PDF was 701 bytes.

The launcher emits a `MEASURE` line for the race-enabled Go scenario,
including restarts, authorization, recovery polling and retries. It excludes
builds, fixture provisioning and teardown. Peak RSS sums the launcher and
its local process tree sampled every 50 ms, including PostgreSQL, Atom,
Proplet, the embedded engine and Python workers. Docker's RabbitMQ process
is outside this tree. Shared pages may count more than once.

The daily clock, telemetry, single-page PDF renderer and mailbox are test
fixtures. All external delivery stops at the private TLS sink. No SMTP
provider, customer system, production storage or browser UI is involved.
The numbers describe a single-host correctness run and do not measure
production capacity.

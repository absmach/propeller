# Durable function schedules

Use this opt-in Manager loop with the [reviewed registry and execution ledger](README.md).
A schedule supplies trusted inputs to one verified trigger. The ordinary Manager
task cron loop, task storage and startup behavior are unchanged.

## Wiring

Apply `execution.Migrate(ctx, executionDB)` once before serving. Forward migration
003 adds schedules, occurrence keys and gap history to the separate execution
database after 001 and 002. It does not import tasks. Install the same IANA time
zone data on every Manager and synchronize their clocks.

1. Approve and activate a trigger with source `{"type":"schedule","binding":"daily"}`,
   a dedicated `runAs`, and no event filter. The source binding is the schedule
   ID within a tenant. Use a separate trigger for an on-demand request.
2. In the authenticated configuration path, call `Save` once with generation
   zero. Use server time. Derive the actor from the authenticated request and
   the principal from the reviewed binding. Only trusted Manager code may
   provide the clock, route or identities.
3. Run `Start` with a scoped service context for each configured tenant. It ticks
   immediately and then at the supplied interval. Never call `Save` at startup
   to reconstruct a deadline. Cancellation of the context stops the loop.
   This package supplies the loop and interface. The deployment must explicitly
   bind its authorizer and start the loop in durable mode.

The following calls illustrate the configuration and polling paths. Use a
reviewed string mapping for each desired timestamp, for example
`"start":{"from":"event.windowStart"}`. The trusted catalog must approve those
fields as `execution.String`.

```go
scheduler, err := execution.NewScheduler(executionDB, authorizer)
if err != nil {
    return err
}
cfg := execution.Schedule{
    Key: key, ID: "daily", Revision: active.Trigger.Revision,
    Actor: originalActor, Principal: active.Trigger.RunAs,
    Zone: "America/New_York", Cron: "0 8 * * *",
    Policy: execution.CatchUpOnce, Window: 24 * time.Hour,
}
if _, err := scheduler.Save(actorCtx, cfg, 0, time.Now()); err != nil {
    return err
}
// In the Manager service loop, including after restart
return scheduler.Start(serviceCtx, key.Tenant, 16, 10*time.Second, observe)
```

### Authorization

A missing `ScheduleAuthorizer` fails construction. Its `AuthorizeSchedule`
implementation must authenticate the context, deny missing, expired or
conflicting scope, and record a redacted decision. Handle these operations
explicitly and deny unknown ones.

| Operation | Required checks |
| --- | --- |
| `ConfigureSchedule` | Authorize the caller to configure this tenant, schedule and trigger revision, including use of the supplied actor, principal, recurrence and window. |
| `InspectSchedule` | Authorize access to configuration for the requested tenant and schedule ID. |
| `PollSchedules` | Authorize the service to enumerate due schedules for the specified tenant. This grants no invocation or application permissions. |
| `InvokeSchedule` | Recheck the service scope and current invocation rights for the saved actor, principal, exact binding and intended UTC time. Use a bounded timeout. |

No external authorization call holds a database connection or row lock.
An explicit invocation denial (`execution.ErrUnapproved`) records a denied gap.
Other invocation errors return `ErrNotReady` and leave the schedule due for
retry. Failure to authorize configuration, inspection or polling stops that
operation. Never trust incoming event metadata as a schedule source. Restrict
raw ledger access to authenticated adapters.

Workers receive the original actor, the approved principal and pinned inputs
via the standard ledger. Reauthorize access when dispatching, reading private
data, retrying and applying actions. The acceptance decision cannot guarantee
that a later read or write is still allowed. Use the existing lease, attempt,
result, action key and reconciliation contracts. A Manager service account
does not supply application rights.

## Time, recovery and edits

Use a five-field minute cron expression from `pkg/cron` and an explicit zone
such as `UTC` or `America/New_York`. Invalid zones, process-local `Local`,
inline zone overrides and expressions without a next time in the parser's
search horizon fail validation. Nonexistent local minutes are skipped.
Repeated local minutes are separate UTC occurrences. For example, New York
01:30 on November 1, 2026 occurs at both 05:30Z and 06:30Z.

The event ID is `occurrence:<UTC RFC3339>` under the tenant and source binding.
`event.intendedAt` and the receipt event time are the intended instant.
An optional positive whole-second `Window` adds the UTC string fields
`event.windowStart` and `event.windowEnd` for the half-open interval
`[intendedAt - Window, intendedAt)`. The duration measures elapsed seconds
even across daylight-saving changes. For a 24-hour window and a January 2
08:00Z occurrence recovered at 08:05Z, the pinned range is January 1 08:00Z
through January 2 08:00Z exclusive. Retries read the same arguments and
revision after an edit.

| Policy | Selection through this poll, including any on-time occurrence |
| --- | --- |
| `Skip` | Accept only the current minute. A missed 08:00 run is skipped at 08:05. |
| `CatchUpOnce` | Accept the latest due occurrence, even at 08:05. |
| `BoundedCatchUp` | Accept the latest `CatchUpLimit` occurrences in chronological order, from 1 through 16. |

Leave `CatchUpLimit` zero for the first two policies. Each poll selects at most
`limit` schedules (1–64) by tenant and earliest deadline. A binary search using
cron's next occurrence finds the retained suffix without enumerating an outage.
The next deadline is strictly after the poll time. No worker or sleep is held
for a future occurrence or retry.

Each selected row is claimed separately with `FOR UPDATE SKIP LOCKED` after
authorization. The generation and original deadline must still match. A shared
registry lock checks the active revision, source and principal. In one
transaction the Manager records any omitted prefix, reserves unique
`(tenant, schedule_id, intended_at)` keys, calls `AcceptInTx` for the retained
occurrences and advances the deadline. A crash rolls all of this back or
leaves all of it committed. Another Manager might perform the same prechecks,
but cannot accept the same occurrence twice. Receipt cleanup never deletes
the occurrence keys. Budget storage for one permanent key per accepted
occurrence and for the gap intervals.

Use `Status(ctx, tenant, id)` to read the schedule generation and deadline.
Save an edit with that generation and the current active trigger revision.
The ID stays bound to the original trigger. An edit starts strictly after
the supplied Manager time and records overdue work under the previous
generation as `edited`. A stale generation or clock older than the last
evaluation returns `ErrConflict`. Publishing a different trigger revision
without updating the schedule produces `superseded` gaps until reconciled.

Pause the dedicated trigger using the authorized registry `SetLifecycle`
operation. Polls while paused or retired record `inactive` gaps and advance
without accepting work. Pause also fences new dispatch and send intents for
outstanding runs. Use authorized `Cancel` with the observed run generation to
stop a particular run permanently. A send already in progress still requires
reconciliation. Resume with `SetLifecycle(..., execution.Active)` after checking
current authority. Resuming sets a cutoff using PostgreSQL's clock, even if
no scheduler polled during the pause. Any unprocessed occurrence before
that cutoff is skipped, including backlog from before the pause. Selected
occurrences before the cutoff become `inactive` gaps. Missed-run policy
applies to occurrences at or after the cutoff. Already accepted runs remain
pinned and require explicit cancellation if they must never resume.

## Operations and verification

Keep at least one Manager polling per tenant. For `Skip`, size the batch and
poll interval to drain the busiest minute within that minute, including
authorization latency. More Managers can race safely. A busy or failing row
may occupy a slot on successive polls. Investigate persistent errors and
oldest-due age. The synchronous observer receives `ScheduleBatch` and an error
on each tick. Track selected and claimed counts, accepted count, denied and
gap intervals, poll errors, and the age of nonzero `OldestDue`. Do not log
private configuration, arguments, raw database errors or provider responses.

For authorized operators, these tenant-scoped queries show overdue work
and the latest half-open gap intervals. Reasons are `skip`, `older`, `denied`,
`inactive`, `superseded` and `edited`. One gap may represent many occurrences.

```sql
SELECT schedule_id, next_due, statement_timestamp() - next_due AS overdue
FROM execution_schedules
WHERE tenant = $1 AND next_due <= statement_timestamp()
ORDER BY next_due, schedule_id LIMIT 64;

SELECT generation, revision, gap_start, gap_end, reason
FROM execution_schedule_gaps
WHERE tenant = $1 AND schedule_id = $2
ORDER BY gap_start DESC LIMIT 64;
```

For rollback, pause the trigger, stop the loop and handle outstanding runs
through the ledger. Keep the migrated tables and occurrence keys intact.
Restart with the same schedule IDs and inspect overdue work before resuming.

Set `PROPELLER_EXECUTION_TEST_DSN` to an isolated PostgreSQL test database with
schema creation privileges. Each database test uses a random schema. Without
the variable the database tests skip. The fixture uses a fake authorizer and
readiness probe and sends no notifications.

```sh
go test -race -shuffle=on -count=3 ./pkg/execution/...
go test -count=1 -v -run TestSchedulePlanAndLongOutage ./pkg/execution
```

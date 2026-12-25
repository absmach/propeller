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
The due scan reads lifecycle, revision and resume time as a hint to avoid
unnecessary calls. The Manager checks permissions for each potentially
eligible instant separately. Under the claim lock it checks eligibility
again. Only decisions for the current binding at or after the latest resume
cutoff matter. Provider failures cannot prevent inactive or superseded gaps.

An explicit invocation denial (`execution.ErrUnapproved`) records a denied
gap. A missing decision or any other provider error for an eligible instant
defers that schedule as a unit. The same rule applies when the current
active revision is waiting for an Atom refresh after an expired lease,
a changed record, an unavailable source or a worker readiness failure.
An explicit pause or disabled rule still records an inactive gap.
The Manager commits only a retry deadline
five seconds after the poll time. It reports `ErrNotReady` and increments
`ScheduleBatch.Deferred`. Other schedules can still commit in the same poll.
The original `NextDue`, generation and identities stay pinned. The next
eligible poll reapplies the missed-run policy to the original backlog and
checks all applicable permissions afresh. A delay past the on-time minute
can still cause a `Skip` occurrence to be skipped. No grants are cached.

Failure to authorize configuration, inspection or polling stops that operation.
Never trust incoming event metadata as a schedule source. Restrict raw ledger
access to authenticated adapters. Workers receive the original actor, approved
principal and pinned inputs through the standard ledger. Reauthorize dispatch,
private reads and retries. Recheck current rights immediately before applying
each effect, even after a successful scheduling check. Enforce destination
guards at the write itself. Use the existing lease, attempt, result, action
key and reconciliation contracts. A Manager service account does not supply
application rights.

## Time, recovery and edits

Use a five-field minute cron expression from `pkg/cron` and an explicit IANA
name such as `UTC`, `America/New_York` or `Australia/Lord_Howe`. The scheduler
rejects machine-relative aliases (`Local`, `localtime`, `posixrules`), filesystem
paths such as `./localtime`, auxiliary `posix/` and `right/` trees, unknown
zones and inline zone overrides. The next match must exist within the cron
parser's search horizon, through the fifth calendar year after the start.

Cron matches the local calendar within each period of constant UTC offset.
At a transition the search starts again at the first instant under the new
offset. This preserves weekday and date restrictions through midnight changes
and handles shifts shorter or longer than one hour. Nonexistent local minutes
have no occurrence. Repeated minutes have two separate UTC identities. For
example, 01:45 on Lord Howe Island on April 5, 2026 occurs at both 14:45Z and
15:15Z on April 4. Deadlines and recovery use whole UTC seconds to preserve
historical offsets that include seconds.

When a stored deadline becomes due, the scheduler verifies it still matches
the configured calendar. An invalid schedule, unavailable zone or changed
offset can invalidate a deadline. The Manager quarantines that schedule
without creating an occurrence or changing its original deadline. The poll
reports `ErrInvalid` and increments `ScheduleBatch.Quarantined` after commit.
A full batch of invalid rows can consume one poll. The next poll can reach
later work, even if the clock has not moved.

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
| `Skip` | Accept the latest occurrence only while it is less than 60 seconds old. A missed 08:00 run is skipped at 08:05. |
| `CatchUpOnce` | Accept the latest due occurrence, even at 08:05. |
| `BoundedCatchUp` | Accept the latest `CatchUpLimit` occurrences in chronological order, from 1 through 16. |

Leave `CatchUpLimit` zero for the first two policies. Each poll selects at most
`limit` schedules (1–64) per tenant. The index orders rows by `RetryAt` when
deferred and by `NextDue` otherwise. This puts a failed batch behind work
already due, even when the poll interval exceeds five seconds. Binary search
finds the retained suffix without enumerating an outage. No worker or sleep
is held for a future occurrence or retry.

Each row is claimed separately with `FOR UPDATE SKIP LOCKED` after preparation.
Even if preparation failed, the transaction checks the generation, original
deadline, retry deadline and absence of a block. It checks lifecycle and
resume time under a shared registry lock. Quarantine and its gap commit
together. A concurrent edit or block fences a Manager that prepared work
using an older calendar. For eligible schedules,
the Manager verifies the active revision, source and principal. In one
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
the supplied Manager time. For eligible rows it records overdue work under
the previous generation as `edited`. A stale generation or clock older than the last
evaluation returns `ErrConflict`. Publishing a different trigger revision
without updating the schedule produces `superseded` gaps until reconciled.

Pause the dedicated trigger using the authorized registry `SetLifecycle`
operation. Polls while paused record `inactive` gaps and advance without
accepting work. On the first due poll after permanent retirement, the Manager
records one `inactive` gap and removes the row from the due index, even if its
calendar is invalid. The original deadline and generation remain visible
with `ScheduleRetired`. Retirement cannot be reversed. A replacement needs
a fresh trigger and schedule ID.

Pause also fences new dispatch and send intents for outstanding runs.
Use authorized `Cancel` with the observed run generation to stop a particular
run permanently. A send already in progress still requires
reconciliation. Resume with `SetLifecycle(..., execution.Active)` after checking
current authority. Resuming sets a cutoff using PostgreSQL's clock, even if
no scheduler polled during the pause. Any unprocessed occurrence before
that cutoff is skipped, including backlog from before the pause. Selected
occurrences before the cutoff become `inactive` gaps. Missed-run policy
applies to occurrences at or after the cutoff. Already accepted runs remain
pinned and require explicit cancellation if they must never resume.

## Repairing a quarantined schedule

1. Inspect `Status(ctx, tenant, id)` with authorization. A nonzero `BlockedAt`
   marks the time the Manager removed the row from the due index. Check
   `BlockedReason`, `NextDue`, the original configuration and registry lifecycle.
   A retired trigger stays disabled. Resume a paused trigger through the
   registry only when authorized.
2. For `ScheduleInvalid`, align IANA data across Managers and correct the
   configuration. Call `Save(ctx, corrected, status.Generation, time.Now())`
   with the authenticated actor context and current approved binding.
   Only an authorized, valid edit on an active trigger at or after the block
   time clears quarantine. A failed edit leaves the block and gap intact.
3. Verify the new generation, zero `BlockedAt` and first future deadline.
   The transaction extends the original `invalid_schedule` gap through the
   edit under the old generation. It never replays that interval, deletes
   occurrence keys or changes accepted runs. Restarting alone does not clear
   quarantine.

## Operations and verification

Keep at least one Manager polling per tenant. For `Skip`, size the batch and
poll interval to drain the busiest minute within that minute, including
authorization latency. More Managers can race safely. Investigate persistent
errors and oldest-due age. The synchronous observer receives `ScheduleBatch`
and an error on each tick. Track selected rows, advanced deadlines (`Claimed`),
newly blocked rows (`Quarantined` and `Retired`), retries (`Deferred`), accepted
and denied occurrences, gap intervals, poll errors and the age of nonzero
`OldestDue`, the earliest intended time among selected schedules. Do not log
private configuration, arguments, raw database errors or provider responses.

For authorized operators, these tenant-scoped queries show eligible overdue
work, blocked schedules and the latest half-open gap intervals. Reasons are
`skip`, `older`, `denied`, `inactive`, `superseded`, `edited` and `invalid_schedule`.
One gap may represent many occurrences.

```sql
SELECT schedule_id, next_due, retry_at, statement_timestamp() - next_due AS overdue
FROM execution_schedules
WHERE tenant = $1 AND blocked_at IS NULL
  AND COALESCE(retry_at, next_due) <= statement_timestamp()
ORDER BY COALESCE(retry_at, next_due), schedule_id LIMIT 64;

SELECT schedule_id, generation, revision, next_due, blocked_at, blocked_reason
FROM execution_schedules
WHERE tenant = $1 AND blocked_at IS NOT NULL
ORDER BY blocked_at, schedule_id LIMIT 64;

SELECT generation, revision, gap_start, gap_end, reason
FROM execution_schedule_gaps
WHERE tenant = $1 AND schedule_id = $2
ORDER BY gap_start DESC LIMIT 64;
```

### Rolling back scheduling

Pause the trigger, stop the scheduler loop and handle outstanding runs through
the ledger. Keep a Manager binary that recognizes migration 003 for durable
startup. The storage factory runs migrations on every durable startup, and
a binary containing only 001 and 002 fails on an upgraded database with
`003_schedules.sql: unknown migration in database`. Already-running older
registry clients can still resume a trigger because the PostgreSQL trigger
records the cutoff. Preserve the migration ledger, migrated tables and
occurrence keys. Restart with the same schedule IDs and inspect overdue
work before resuming.

Set `PROPELLER_EXECUTION_TEST_DSN` to an isolated PostgreSQL test database with
schema creation privileges. Each database test uses a random schema. Without
the variable the database tests skip. The fixture uses a fake authorizer and
readiness probe and sends no notifications.

```sh
go test -race -shuffle=on -count=3 ./pkg/execution/...
go test -count=1 -v -run TestSchedulePlanAndLongOutage ./pkg/execution
```

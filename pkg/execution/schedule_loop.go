package execution

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const scheduleRetryDelay = 5 * time.Second

// ScheduleBatch reports the bounded scan and confirmed commits. OldestDue is
// zero for an empty scan. Claimed counts advanced deadlines. Quarantined
// and Retired count newly blocked rows. Deferred counts schedules waiting
// for authorization or source recovery. Gaps counts intervals.
type ScheduleBatch struct {
	Selected, Claimed, Gaps, Denied int
	Quarantined, Retired, Deferred  int
	OldestDue                       time.Time
	Accepted                        []RunID
}

// Start runs immediately on startup and on each tick. A failed poll does
// not stop future polls. The observer runs synchronously without any locks.
func (s *Scheduler) Start(ctx context.Context, tenant string, limit int, interval time.Duration, observe func(ScheduleBatch, error)) error {
	if !validBatch(tenant, limit) || interval <= 0 || observe == nil {
		return ErrInvalid
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		observe(s.Tick(ctx, tenant, limit, time.Now()))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Tick processes at most limit schedules for one authenticated tenant. Each
// schedule commits independently. On error the batch includes prior successes.
func (s *Scheduler) Tick(ctx context.Context, tenant string, limit int, now time.Time) (ScheduleBatch, error) {
	if !validBatch(tenant, limit) || now.IsZero() {
		return ScheduleBatch{}, ErrInvalid
	}
	if s.auth.AuthorizeSchedule(ctx, ScheduleAccess{Operation: PollSchedules, Schedule: Schedule{Key: Key{Tenant: tenant}}}) != nil {
		return ScheduleBatch{}, ErrUnapproved
	}
	now = now.UTC().Truncate(time.Microsecond)
	list, err := s.due(ctx, tenant, limit, now)
	if err != nil {
		return ScheduleBatch{}, err
	}
	batch := ScheduleBatch{Selected: len(list)}
	for i := range list {
		if batch.OldestDue.IsZero() || list[i].NextDue.Before(batch.OldestDue) {
			batch.OldestDue = list[i].NextDue
		}
	}
	var failures []error
	for i := range list {
		if err := ctx.Err(); err != nil {
			return batch, err
		}
		work := &list[i]
		prepErr := work.prepare(ctx, s.auth)
		var result ScheduleBatch
		if err := s.store.transact(ctx, func(tx *sql.Tx) error {
			return work.commit(ctx, tx, &result, prepErr)
		}); err != nil {
			failures = append(failures, err)

			continue
		}
		batch.Claimed += result.Claimed
		batch.Quarantined += result.Quarantined
		batch.Retired += result.Retired
		batch.Deferred += result.Deferred
		batch.Gaps += result.Gaps
		batch.Denied += result.Denied
		batch.Accepted = append(batch.Accepted, result.Accepted...)
	}

	if batch.Deferred > 0 {
		failures = append(failures, ErrNotReady)
	}
	if batch.Quarantined > 0 {
		failures = append(failures, ErrInvalid)
	}

	return batch, errors.Join(failures...)
}

type invokeDecision uint8

const (
	// A missing decision and a provider failure both require a fresh check.
	invokeUnavailable invokeDecision = iota
	invokeAllowed
	invokeDenied
)

type scheduleWork struct {
	ScheduleStatus

	now, next, gapEnd time.Time
	due               []time.Time
	eligibleFrom      sql.NullTime
	decisions         map[time.Time]invokeDecision
}

func (w *scheduleWork) prepare(ctx context.Context, auth ScheduleAuthorizer) error {
	spec, err := w.parse()
	if err != nil {
		return err
	}
	w.next = spec.next(w.now)
	// A persisted deadline is also the lower bound of the suffix search.
	// Fail closed if it no longer matches the calendar, e.g. after a tzdata change.
	if !w.next.After(w.now) || !spec.next(w.NextDue.Add(-time.Second)).Equal(w.NextDue) {
		return ErrInvalid
	}
	w.due, w.gapEnd = spec.selectDue(w.ScheduleStatus, w.now)
	w.decisions = make(map[time.Time]invokeDecision, len(w.due))
	for _, at := range w.due {
		if !w.eligibleFrom.Valid || at.Before(w.eligibleFrom.Time) {
			continue
		}
		err := auth.AuthorizeSchedule(ctx, ScheduleAccess{Operation: InvokeSchedule, Schedule: w.Schedule, IntendedAt: at})
		switch {
		case err == nil:
			w.decisions[at] = invokeAllowed
		case errors.Is(err, ErrUnapproved):
			w.decisions[at] = invokeDenied
		default:
			w.decisions[at] = invokeUnavailable
		}
	}

	return nil
}

// Recheck the generation, deadline and block state even on preparation
// failure. A stale Manager must never quarantine a repaired schedule.
func (w *scheduleWork) commit(ctx context.Context, tx *sql.Tx, batch *ScheduleBatch, prepErr error) error {
	var lifecycle Lifecycle
	var resumed sql.NullTime
	var sameRevision bool
	retry := sql.NullTime{Time: w.RetryAt, Valid: !w.RetryAt.IsZero()}
	err := tx.QueryRowContext(ctx, `SELECT t.lifecycle,t.resumed_at,t.active_revision IS NOT DISTINCT FROM s.revision
        FROM execution_schedules s
        JOIN execution_triggers t USING (tenant,trigger_id)
        WHERE s.tenant=$1 AND s.schedule_id=$2 AND s.generation=$3 AND s.next_due=$4
        AND s.retry_at IS NOT DISTINCT FROM $5 AND s.blocked_at IS NULL
        FOR UPDATE OF s SKIP LOCKED FOR SHARE OF t`,
		w.Tenant, w.ID, w.Generation, w.NextDue, retry).Scan(&lifecycle, &resumed, &sameRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	switch {
	case lifecycle == Retired:
		return w.block(ctx, tx, batch, ScheduleRetired)
	case errors.Is(prepErr, ErrInvalid):
		return w.block(ctx, tx, batch, ScheduleInvalid)
	case prepErr != nil:
		return prepErr
	}

	active, err := ActiveInTx(ctx, tx, w.Key)
	switch {
	case errors.Is(err, ErrInvalid):
		return w.block(ctx, tx, batch, ScheduleInvalid)
	case lifecycle == Active && !sameRevision && errors.Is(err, ErrHeld):
		err = w.skipAll(ctx, tx, batch, "superseded")
	case lifecycle == Active && errors.Is(err, ErrHeld):
		// ErrHeld also matches ErrInactive. Only an active trigger can
		// recover from a source outage without an operator resume.
		return w.deferPoll(ctx, tx, batch)
	case errors.Is(err, ErrInactive):
		err = w.skipAll(ctx, tx, batch, "inactive")
	case err != nil:
		return err
	case active.Trigger.Revision != w.Revision:
		err = w.skipAll(ctx, tx, batch, "superseded")
	case active.Trigger.RunAs != w.Principal || active.Trigger.Source != w.source():
		return w.block(ctx, tx, batch, ScheduleInvalid)
	case w.needsRetry(resumed):
		return w.deferPoll(ctx, tx, batch)
	default:
		err = w.record(ctx, tx, batch, resumed)
	}
	if err != nil {
		return err
	}

	batch.Claimed++

	return changed(tx.ExecContext(ctx, `UPDATE execution_schedules SET next_due=$3,evaluated_at=$4,retry_at=NULL
        WHERE tenant=$1 AND schedule_id=$2`, w.Tenant, w.ID, w.next, w.now))
}

// Keep the original deadline and commit no occurrence, gap or permission
// decision until the next poll can recheck the source and authorization.
func (w *scheduleWork) deferPoll(ctx context.Context, tx *sql.Tx, batch *ScheduleBatch) error {
	batch.Deferred++

	return changed(tx.ExecContext(ctx, `UPDATE execution_schedules SET retry_at=$3
        WHERE tenant=$1 AND schedule_id=$2`, w.Tenant, w.ID, w.now.Add(scheduleRetryDelay)))
}

// The locked row leaves the due index in the same commit as its gap.
// Keep its deadline and pinned configuration intact for inspection.
func (w *scheduleWork) block(ctx context.Context, tx *sql.Tx, batch *ScheduleBatch, reason ScheduleBlock) error {
	gap := string(reason)
	if reason == ScheduleRetired {
		batch.Retired++
		gap = "inactive"
	} else {
		batch.Quarantined++
	}
	if err := w.skipAll(ctx, tx, batch, gap); err != nil {
		return err
	}

	return changed(tx.ExecContext(ctx, `UPDATE execution_schedules SET blocked_reason=$3,blocked_at=$4,retry_at=NULL
        WHERE tenant=$1 AND schedule_id=$2`, w.Tenant, w.ID, reason, w.now))
}

func (w *scheduleWork) skipAll(ctx context.Context, tx *sql.Tx, batch *ScheduleBatch, reason string) error {
	batch.Gaps++

	return w.gap(ctx, tx, w.NextDue, w.now.Add(time.Microsecond), reason)
}

// Evaluate provider failures only after locking the current lifecycle,
// revision and resume cutoff. A concurrent resume can invalidate either
// an earlier grant or the unlocked hint that a check could be skipped.
func (w *scheduleWork) needsRetry(resumed sql.NullTime) bool {
	for _, at := range w.due {
		if (!resumed.Valid || !at.Before(resumed.Time)) && w.decisions[at] == invokeUnavailable {
			return true
		}
	}

	return false
}

func (w *scheduleWork) record(ctx context.Context, tx *sql.Tx, batch *ScheduleBatch, resumed sql.NullTime) error {
	if w.NextDue.Before(w.gapEnd) {
		reason := "older"
		if w.Policy == Skip {
			reason = "skip"
		}
		if err := w.gap(ctx, tx, w.NextDue, w.gapEnd, reason); err != nil {
			return err
		}
		batch.Gaps++
	}
	for _, at := range w.due {
		if (resumed.Valid && at.Before(resumed.Time)) || w.decisions[at] == invokeDenied {
			reason := "inactive"
			if !resumed.Valid || !at.Before(resumed.Time) {
				reason = "denied"
				batch.Denied++
			}
			if err := w.gap(ctx, tx, at, at.Add(time.Minute), reason); err != nil {
				return err
			}
			batch.Gaps++

			continue
		}
		if w.decisions[at] != invokeAllowed {
			return ErrNotReady
		}
		runs, err := w.accept(ctx, tx, at)
		if err != nil {
			return err
		}
		batch.Accepted = append(batch.Accepted, runs...)
	}

	return nil
}

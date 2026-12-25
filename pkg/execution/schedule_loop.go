package execution

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// ScheduleBatch reports the bounded scan and confirmed commits. OldestDue is
// zero for an empty scan. Gaps counts intervals, not individual occurrences.
type ScheduleBatch struct {
	Selected, Claimed, Gaps, Denied int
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
	if len(list) > 0 {
		batch.OldestDue = list[0].NextDue
	}
	var failures []error
	for i := range list {
		if err := ctx.Err(); err != nil {
			return batch, err
		}
		work, err := s.prepare(ctx, list[i], now)
		if err != nil {
			failures = append(failures, err)

			continue
		}
		var result ScheduleBatch
		if err := s.store.transact(ctx, func(tx *sql.Tx) error {
			return work.commit(ctx, tx, &result)
		}); err != nil {
			failures = append(failures, err)

			continue
		}
		batch.Claimed += result.Claimed
		batch.Gaps += result.Gaps
		batch.Denied += result.Denied
		batch.Accepted = append(batch.Accepted, result.Accepted...)
	}

	return batch, errors.Join(failures...)
}

type scheduleWork struct {
	ScheduleStatus

	now, next, gapEnd time.Time
	due               []time.Time
	denied            map[time.Time]bool
}

func (s *Scheduler) prepare(ctx context.Context, cfg ScheduleStatus, now time.Time) (scheduleWork, error) {
	spec, err := cfg.parse()
	if err != nil {
		return scheduleWork{}, err
	}
	work := scheduleWork{ScheduleStatus: cfg, now: now, next: spec.next(now), denied: make(map[time.Time]bool)}
	// A persisted deadline is also the lower bound of the suffix search.
	// Fail closed if it no longer matches the calendar, e.g. after a tzdata change.
	if !work.next.After(now) || !spec.next(cfg.NextDue.Add(-time.Second)).Equal(cfg.NextDue) {
		return scheduleWork{}, ErrInvalid
	}
	work.due, work.gapEnd = spec.selectDue(cfg, now)
	for _, at := range work.due {
		err := s.auth.AuthorizeSchedule(ctx, ScheduleAccess{Operation: InvokeSchedule, Schedule: cfg.Schedule, IntendedAt: at})
		if errors.Is(err, ErrUnapproved) {
			work.denied[at] = true
		} else if err != nil {
			return scheduleWork{}, ErrNotReady
		}
	}

	return work, nil
}

// Fence both races since the unlocked read. Edits increment generation and
// another Manager's tick moves next_due. The registry lock then serializes
// acceptance with trigger publication, pause and retirement.
func (w scheduleWork) commit(ctx context.Context, tx *sql.Tx, batch *ScheduleBatch) error {
	var id string
	err := tx.QueryRowContext(ctx, `SELECT schedule_id FROM execution_schedules
        WHERE tenant=$1 AND schedule_id=$2 AND generation=$3 AND next_due=$4
        FOR UPDATE SKIP LOCKED`, w.Tenant, w.ID, w.Generation, w.NextDue).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	batch.Claimed++
	active, err := ActiveInTx(ctx, tx, w.Key)
	switch {
	case errors.Is(err, ErrInactive):
		err = w.skipAll(ctx, tx, batch, "inactive")
	case err != nil:
		return err
	case active.Trigger.Revision != w.Revision:
		err = w.skipAll(ctx, tx, batch, "superseded")
	case active.Trigger.RunAs != w.Principal || active.Trigger.Source != w.source():
		return ErrUnapproved
	default:
		err = w.record(ctx, tx, batch)
	}
	if err != nil {
		return err
	}

	return changed(tx.ExecContext(ctx, `UPDATE execution_schedules SET next_due=$3,evaluated_at=$4
        WHERE tenant=$1 AND schedule_id=$2`, w.Tenant, w.ID, w.next, w.now))
}

func (w scheduleWork) skipAll(ctx context.Context, tx *sql.Tx, batch *ScheduleBatch, reason string) error {
	batch.Gaps++

	return w.gap(ctx, tx, w.NextDue, w.now.Add(time.Microsecond), reason)
}

func (w scheduleWork) record(ctx context.Context, tx *sql.Tx, batch *ScheduleBatch) error {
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
	// ActiveInTx already holds a share lock on this trigger. A resume
	// before this lock suppresses even pre-authorized, overdue occurrences.
	var resumed sql.NullTime
	if err := tx.QueryRowContext(ctx, `SELECT resumed_at FROM execution_triggers
        WHERE tenant=$1 AND trigger_id=$2`, w.Tenant, w.TriggerID).Scan(&resumed); err != nil {
		return err
	}
	for _, at := range w.due {
		if (resumed.Valid && at.Before(resumed.Time)) || w.denied[at] {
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
		runs, err := w.accept(ctx, tx, at)
		if err != nil {
			return err
		}
		batch.Accepted = append(batch.Accepted, runs...)
	}

	return nil
}

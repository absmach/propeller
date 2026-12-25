package execution

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const scheduleColumns = `tenant,schedule_id,trigger_id,revision,generation,actor,principal,
    zone,recurrence,policy,catch_up_limit,window_seconds,next_due,retry_at,blocked_reason,blocked_at`

func scanSchedule(row interface{ Scan(dest ...any) error }, extra ...any) (ScheduleStatus, error) {
	var cfg ScheduleStatus
	var seconds int64
	var retry, blocked sql.NullTime
	fields := make([]any, 0, 16+len(extra)) // scheduleColumns plus optional scan projections
	fields = append(fields,
		&cfg.Tenant, &cfg.ID, &cfg.TriggerID, &cfg.Revision, &cfg.Generation,
		&cfg.Actor, &cfg.Principal, &cfg.Zone, &cfg.Cron, &cfg.Policy, &cfg.CatchUpLimit, &seconds, &cfg.NextDue,
		&retry, &cfg.BlockedReason, &blocked,
	)
	err := row.Scan(append(fields, extra...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return ScheduleStatus{}, ErrNotFound
	}
	if err != nil {
		return ScheduleStatus{}, err
	}
	cfg.Window = time.Duration(seconds) * time.Second
	cfg.NextDue = cfg.NextDue.UTC()
	cfg.BlockedAt = blocked.Time.UTC()
	cfg.RetryAt = retry.Time.UTC()

	return cfg, nil
}

func (s *Scheduler) Status(ctx context.Context, tenant, id string) (ScheduleStatus, error) {
	if !identifier.MatchString(tenant) || !identifier.MatchString(id) {
		return ScheduleStatus{}, ErrInvalid
	}
	request := ScheduleAccess{Operation: InspectSchedule, Schedule: Schedule{Key: Key{Tenant: tenant}, ID: id}}
	if s.auth.AuthorizeSchedule(ctx, request) != nil {
		return ScheduleStatus{}, ErrUnapproved
	}

	return scanSchedule(s.store.db.QueryRowContext(ctx, `SELECT `+scheduleColumns+`
        FROM execution_schedules WHERE tenant=$1 AND schedule_id=$2`, tenant, id))
}

// Save starts a new generation strictly after the supplied Manager time.
// An edit never transfers overdue work to another revision or principal.
func (s *Scheduler) Save(ctx context.Context, cfg Schedule, expectedGeneration int64, now time.Time) (ScheduleStatus, error) {
	if now.IsZero() || expectedGeneration < 0 {
		return ScheduleStatus{}, ErrInvalid
	}
	spec, err := cfg.parse()
	if err != nil {
		return ScheduleStatus{}, err
	}
	now = now.UTC().Truncate(time.Microsecond)
	next := spec.next(now)
	if !next.After(now) {
		return ScheduleStatus{}, ErrInvalid
	}
	if s.auth.AuthorizeSchedule(ctx, ScheduleAccess{Operation: ConfigureSchedule, Schedule: cfg}) != nil {
		return ScheduleStatus{}, ErrUnapproved
	}
	err = s.store.transact(ctx, func(tx *sql.Tx) error {
		if expectedGeneration > 0 {
			if err := cfg.lockForEdit(ctx, tx, expectedGeneration, now); err != nil {
				return err
			}
		}
		active, err := ActiveInTx(ctx, tx, cfg.Key)
		if err != nil {
			return err
		}
		if err := cfg.validateBinding(active, next); err != nil {
			return err
		}

		return changed(tx.ExecContext(ctx, `INSERT INTO execution_schedules AS s
            (tenant,schedule_id,trigger_id,revision,actor,principal,zone,recurrence,policy,catch_up_limit,window_seconds,evaluated_at,next_due)
            VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
            ON CONFLICT (tenant,schedule_id) DO UPDATE SET
                generation=s.generation+1,retry_at=NULL,blocked_at=NULL,blocked_reason='',
                revision=excluded.revision,actor=excluded.actor,principal=excluded.principal,
                zone=excluded.zone,recurrence=excluded.recurrence,policy=excluded.policy,catch_up_limit=excluded.catch_up_limit,
                window_seconds=excluded.window_seconds,evaluated_at=excluded.evaluated_at,next_due=excluded.next_due
            WHERE s.generation=$14`, cfg.Tenant, cfg.ID, cfg.TriggerID, cfg.Revision, cfg.Actor, cfg.Principal,
			cfg.Zone, cfg.Cron, cfg.Policy, cfg.CatchUpLimit, int64(cfg.Window/time.Second), now, next, expectedGeneration))
	})
	if err != nil {
		return ScheduleStatus{}, err
	}

	return ScheduleStatus{Schedule: cfg, Generation: expectedGeneration + 1, NextDue: next}, nil
}

func (cfg Schedule) lockForEdit(ctx context.Context, tx *sql.Tx, expectedGeneration int64, now time.Time) error {
	old, err := scanSchedule(tx.QueryRowContext(ctx, `SELECT `+scheduleColumns+` FROM execution_schedules
                WHERE tenant=$1 AND schedule_id=$2 AND trigger_id=$3 AND generation=$4 AND evaluated_at <= $5
                FOR UPDATE`, cfg.Tenant, cfg.ID, cfg.TriggerID, expectedGeneration, now))
	if errors.Is(err, ErrNotFound) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	if old.BlockedReason == ScheduleRetired {
		return ErrInactive
	}
	if old.BlockedReason == ScheduleInvalid {
		if now.Before(old.BlockedAt) {
			return ErrConflict
		}

		// The quarantine already recorded the original deadline. Extend
		// that same interval through repair, preserving its generation.
		return changed(tx.ExecContext(ctx, `UPDATE execution_schedule_gaps SET gap_end=$5
            WHERE tenant=$1 AND schedule_id=$2 AND generation=$3 AND gap_start=$4
            AND reason='invalid_schedule'`, old.Tenant, old.ID, old.Generation, old.NextDue, now.Add(time.Microsecond)))
	}
	if old.NextDue.After(now) {
		return nil
	}

	return old.gap(ctx, tx, old.NextDue, now.Add(time.Microsecond), "edited")
}

// Only the bounded due rows need a registry lookup. The eligibility hint
// avoids remote checks for work already known to be inactive. It never
// grants permission. The claim checks the locked registry state again.
const dueSchedulesSQL = `SELECT ` + scheduleColumns + `,
    (SELECT GREATEST(s.next_due,t.resumed_at) FROM execution_triggers t
     WHERE t.tenant=s.tenant AND t.trigger_id=s.trigger_id AND t.lifecycle='active'
     AND t.active_revision=s.revision) AS eligible_from
    FROM execution_schedules s
    WHERE tenant=$1 AND blocked_at IS NULL AND COALESCE(retry_at,next_due) <= $2
    ORDER BY COALESCE(retry_at,next_due),schedule_id LIMIT $3`

// Release the connection before authorization, even with a one-connection pool.
func (s *Scheduler) due(ctx context.Context, tenant string, limit int, now time.Time) ([]scheduleWork, error) {
	rows, err := s.store.db.QueryContext(ctx, dueSchedulesSQL, tenant, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []scheduleWork
	for rows.Next() {
		var eligible sql.NullTime
		cfg, err := scanSchedule(rows, &eligible)
		if err != nil {
			return nil, err
		}
		list = append(list, scheduleWork{ScheduleStatus: cfg, now: now, eligibleFrom: eligible})
	}

	return list, rows.Err()
}

func (cfg ScheduleStatus) gap(ctx context.Context, tx *sql.Tx, start, end time.Time, reason string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO execution_schedule_gaps
        (tenant,schedule_id,generation,revision,gap_start,gap_end,reason) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		cfg.Tenant, cfg.ID, cfg.Generation, cfg.Revision, start, end, reason)

	return err
}

func (cfg ScheduleStatus) accept(ctx context.Context, tx *sql.Tx, at time.Time) ([]RunID, error) {
	res, err := tx.ExecContext(ctx, `INSERT INTO execution_occurrences
        (tenant,schedule_id,intended_at,generation,revision) VALUES ($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`,
		cfg.Tenant, cfg.ID, at, cfg.Generation, cfg.Revision)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return nil, err
	}
	in, err := cfg.input(at)
	if err != nil {
		return nil, err
	}
	receipt, err := AcceptInTx(ctx, tx, in, []string{cfg.TriggerID})
	if err != nil {
		return nil, err
	}
	if receipt.Duplicate || len(receipt.Runs) != 1 {
		return nil, ErrReceiptConflict
	}

	return receipt.Runs, nil
}

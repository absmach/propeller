package execution_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/stretchr/testify/require"
)

func TestScheduleDST(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, _, _, cfg := scheduleFixture(t)
	m := scheduler(t, db, cfg)
	cfg.Zone, cfg.Cron = "America/New_York", "30 2 * * *"
	spring := time.Date(2026, 3, 8, 5, 0, 0, 0, time.UTC)
	status := saveSchedule(t, m, cfg, spring)
	// The spring transition jumps straight to 03:00 local.
	require.Equal(t, time.Date(2026, 3, 9, 6, 30, 0, 0, time.UTC), status.NextDue)
	require.Zero(t, tick(t, m, cfg, spring.Add(10*time.Hour)).Selected)
	cfg.Policy, cfg.CatchUpLimit, cfg.Cron = execution.BoundedCatchUp, 2, "30 1 * * *"
	fall := time.Date(2026, 11, 1, 4, 0, 0, 0, time.UTC)
	status, err := m.Save(ctx, cfg, status.Generation, fall)
	require.NoError(t, err)
	require.Equal(t, fall.Add(90*time.Minute), status.NextDue)
	repeated := tick(t, m, cfg, fall.Add(3*time.Hour))
	require.Len(t, repeated.Accepted, 2)
	runs := store(t, db)
	require.Equal(t, "occurrence:2026-11-01T05:30:00Z", get(t, runs, repeated.Accepted[0]).EventID)
	require.Equal(t, "occurrence:2026-11-01T06:30:00Z", get(t, runs, repeated.Accepted[1]).EventID)
	require.Zero(t, tick(t, m, cfg, fall.Add(3*time.Hour)).Selected)
}

func TestScheduleRejectInvalid(t *testing.T) {
	t.Parallel()
	db, _, _, cfg := scheduleFixture(t)
	m := scheduler(t, db, cfg)
	for _, change := range []func(*execution.Schedule){
		func(s *execution.Schedule) { s.Zone = "Mars/Olympus" },
		func(s *execution.Schedule) { s.Zone = "Local" },
		func(s *execution.Schedule) { s.Zone = "localtime" },
		func(s *execution.Schedule) { s.Zone = "./localtime" },
		func(s *execution.Schedule) { s.Zone = "posix/localtime" },
		func(s *execution.Schedule) { s.Zone = "posixrules" },
		func(s *execution.Schedule) { s.Zone = "right/UTC" },
		func(s *execution.Schedule) { s.Zone = "" },
		func(s *execution.Schedule) { s.Cron = "TZ=UTC 0 8 * * *" },
		func(s *execution.Schedule) { s.Cron = "CRON_TZ=UTC" },
		func(s *execution.Schedule) { s.Cron = "0 0 30 2 *" },
		func(s *execution.Schedule) { s.Cron = "60 8 * * *" },
		func(s *execution.Schedule) { s.Policy = "other" },
		func(s *execution.Schedule) { s.Policy = execution.BoundedCatchUp },
		func(s *execution.Schedule) {
			s.Policy = execution.BoundedCatchUp
			s.CatchUpLimit = execution.MaxCatchUp + 1
		},
		func(s *execution.Schedule) { s.CatchUpLimit = 1 },
		func(s *execution.Schedule) { s.Window = 0 },
		func(s *execution.Schedule) { s.Window = time.Millisecond },
		func(s *execution.Schedule) { s.Actor = "" },
	} {
		bad := cfg
		change(&bad)
		_, err := m.Save(t.Context(), bad, 0, eight())
		require.ErrorIs(t, err, execution.ErrInvalid)
	}
	_, err := m.Tick(t.Context(), cfg.Tenant, execution.MaxBatch+1, eight())
	require.ErrorIs(t, err, execution.ErrInvalid)
}

func TestScheduleAuthorization(t *testing.T) {
	t.Parallel()
	ctx, at := t.Context(), eight()
	db, _, _, cfg := scheduleFixture(t)
	_, err := execution.NewScheduler(db, nil)
	require.ErrorIs(t, err, execution.ErrUnapproved)
	m := scheduler(t, db, cfg)
	for _, change := range []func(*execution.Schedule){
		func(s *execution.Schedule) { s.Tenant = "warehouse-b" },
		func(s *execution.Schedule) { s.Principal = "admin" },
		func(s *execution.Schedule) { s.ID = "forged-source" },
		func(s *execution.Schedule) { s.Revision++ },
	} {
		forged := cfg
		change(&forged)
		_, err := m.Save(ctx, forged, 0, at)
		require.ErrorIs(t, err, execution.ErrUnapproved)
	}
	initial := saveSchedule(t, m, cfg, at.Add(-time.Minute))
	_, err = m.Status(ctx, "warehouse-b", cfg.ID)
	require.ErrorIs(t, err, execution.ErrUnapproved)
	_, err = m.Tick(ctx, "warehouse-b", 1, at)
	require.ErrorIs(t, err, execution.ErrUnapproved)

	// The authorizer needs the only connection. A call under a transaction
	// or an unclosed scan would time out.
	db.SetMaxOpenConns(1)
	decision := errors.New("private upstream detail")
	guarded, err := execution.NewScheduler(db, scheduleAuth(func(ctx context.Context, req execution.ScheduleAccess) error {
		if req.Operation == execution.PollSchedules {
			return nil
		}
		require.Equal(t, execution.InvokeSchedule, req.Operation)
		require.Equal(t, cfg, req.Schedule)
		require.Equal(t, at, req.IntendedAt)
		require.NoError(t, db.PingContext(ctx))

		return decision
	}))
	require.NoError(t, err)
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	deferred, err := guarded.Tick(bounded, cfg.Tenant, 1, at)
	require.Equal(t, 1, deferred.Deferred)
	require.ErrorIs(t, err, execution.ErrNotReady)
	require.NotContains(t, err.Error(), "private")
	got, err := m.Status(ctx, cfg.Tenant, cfg.ID)
	require.NoError(t, err)
	initial.RetryAt = at.Add(5 * time.Second)
	require.Equal(t, initial, got)
	require.Zero(t, tick(t, m, cfg, got.RetryAt.Add(-time.Microsecond)).Selected)
	decision = execution.ErrUnapproved
	denied, err := guarded.Tick(bounded, cfg.Tenant, 1, got.RetryAt)
	require.NoError(t, err)
	require.Equal(t, 1, denied.Denied)
	require.Equal(t, 1, denied.Gaps)
	require.Zero(t, tick(t, m, cfg, at).Selected)
	var count int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM execution_receipts").Scan(&count))
	require.Zero(t, count)
}

func TestScheduleEditDuringAuthorization(t *testing.T) {
	t.Parallel()
	ctx, at := t.Context(), eight()
	db, r, s, cfg := scheduleFixture(t)
	m := scheduler(t, db, cfg)
	initial := saveSchedule(t, m, cfg, at.Add(-time.Minute))
	racing, err := execution.NewScheduler(db, scheduleAuth(func(ctx context.Context, req execution.ScheduleAccess) error {
		if req.Operation == execution.InvokeSchedule {
			edit := cfg
			edit.Cron = "30 8 * * *"
			_, err := m.Save(ctx, edit, initial.Generation, at)

			return err
		}

		return nil
	}))
	require.NoError(t, err)
	require.Zero(t, tick(t, racing, cfg, at).Claimed)
	st, err := r.Status(ctx, cfg.Key)
	require.NoError(t, err)
	s.Trigger.Revision++
	publish(t, r, st.Generation, s)
	stale := tick(t, m, cfg, at.Add(30*time.Minute))
	require.Empty(t, stale.Accepted)
	require.Equal(t, 1, stale.Gaps)
	var reasons string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT string_agg(reason,',' ORDER BY gap_start) FROM execution_schedule_gaps`).Scan(&reasons))
	require.Equal(t, "edited,superseded", reasons)
}

func TestSchedulePlanAndLongOutage(t *testing.T) {
	t.Parallel()
	ctx, at := t.Context(), eight()
	db, _, _, cfg := scheduleFixture(t)
	cfg.Cron, cfg.Policy, cfg.CatchUpLimit = "* * * * *", execution.BoundedCatchUp, 3
	m := scheduler(t, db, cfg)
	saveSchedule(t, m, cfg, at.AddDate(-20, 0, 0))
	// Earlier quarantined, deferred and future deadlines must stay out
	// of the bounded index scan for this tenant.
	_, err := db.ExecContext(ctx, `INSERT INTO execution_schedules
        (tenant,schedule_id,trigger_id,revision,actor,principal,zone,recurrence,policy,catch_up_limit,window_seconds,
         evaluated_at,next_due,retry_at,blocked_at,blocked_reason)
        SELECT tenant,n::text,trigger_id,revision,actor,principal,zone,recurrence,policy,catch_up_limit,window_seconds,
            evaluated_at - interval '1 day', CASE WHEN n<0 THEN next_due - interval '1 day'
                ELSE $1::timestamptz + n * interval '1 minute' END,
            CASE WHEN n < -12000 THEN $1::timestamptz + interval '5 seconds' END,
            CASE WHEN n BETWEEN -12000 AND -1 THEN $1::timestamptz END,
            CASE WHEN n BETWEEN -12000 AND -1 THEN 'invalid_schedule' ELSE '' END
        FROM execution_schedules CROSS JOIN generate_series(-24000,12000) n WHERE n<>0`, at)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "ANALYZE execution_schedules")
	require.NoError(t, err)
	explain(t, db, "execution_schedules_due", execution.DueSchedulesSQL, cfg.Tenant, at, 4)
	batch := tick(t, m, cfg, at)
	require.Equal(t, 1, batch.Gaps)
	require.Len(t, batch.Accepted, 3)
	for i, id := range batch.Accepted {
		require.Equal(t, "occurrence:"+at.Add(time.Duration(i-2)*time.Minute).Format(time.RFC3339), get(t, store(t, db), id).EventID)
	}
	require.Zero(t, tick(t, m, cfg, at).Selected)
}

func TestScheduleLoop(t *testing.T) {
	t.Parallel()
	db, _, _, cfg := scheduleFixture(t)
	m := scheduler(t, db, cfg)
	cfg.Policy = execution.Skip
	saveSchedule(t, m, cfg, eight().Add(-time.Minute))
	batch := tick(t, m, cfg, eight().Add(59*time.Second))
	require.Len(t, batch.Accepted, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	called := false
	err := m.Start(ctx, cfg.Tenant, 1, time.Hour, func(_ execution.ScheduleBatch, err error) {
		require.NoError(t, err)
		called = true
		cancel()
	})
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, called)
}

func TestScheduleTransitionRestart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		zone, expr, first, second string
	}{
		{"America/Santiago", "0 8 * * 6", "2026-09-05T12:00:00Z", "2026-09-12T11:00:00Z"},
		{"Australia/Lord_Howe", "0 8 * * *", "2026-04-03T21:00:00Z", "2026-04-04T21:30:00Z"},
		{"Europe/Paris", "0 8 * * *", "1900-01-01T07:50:39Z", "1900-01-02T07:50:39Z"},
	} {
		t.Run(tc.zone, func(t *testing.T) {
			t.Parallel()
			db, _, _, cfg := scheduleFixture(t)
			cfg.Zone, cfg.Cron = tc.zone, tc.expr
			m := scheduler(t, db, cfg)
			first, err := time.Parse(time.RFC3339, tc.first)
			require.NoError(t, err)
			second, err := time.Parse(time.RFC3339, tc.second)
			require.NoError(t, err)
			saved := saveSchedule(t, m, cfg, first.Add(-time.Minute))
			require.Equal(t, first, saved.NextDue)
			require.Len(t, tick(t, m, cfg, first).Accepted, 1)
			restart := scheduler(t, db, cfg)
			status, err := restart.Status(t.Context(), cfg.Tenant, cfg.ID)
			require.NoError(t, err)
			require.Equal(t, second, status.NextDue)
			require.Zero(t, tick(t, restart, cfg, second.Add(-time.Second)).Selected)
			batch := tick(t, restart, cfg, second)
			require.Len(t, batch.Accepted, 1)
			require.Equal(t, "occurrence:"+tc.second, get(t, store(t, db), batch.Accepted[0]).EventID)
		})
	}
}

func TestScheduleRejectStaleDeadline(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, _, _, cfg := scheduleFixture(t)
	cfg.Zone, cfg.Cron = "America/Santiago", "0 8 * * 6"
	m := scheduler(t, db, cfg)
	first := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	saveSchedule(t, m, cfg, first)
	// An older iterator stored Sunday for a Saturday-only schedule.
	invalid := time.Date(2026, 9, 6, 11, 0, 0, 0, time.UTC)
	_, err := db.ExecContext(ctx, "UPDATE execution_schedules SET next_due=$1 WHERE tenant=$2 AND schedule_id=$3", invalid, cfg.Tenant, cfg.ID)
	require.NoError(t, err)
	batch, err := m.Tick(ctx, cfg.Tenant, 1, invalid)
	require.ErrorIs(t, err, execution.ErrInvalid)
	require.Empty(t, batch.Accepted)
	require.Zero(t, batch.Claimed)
}

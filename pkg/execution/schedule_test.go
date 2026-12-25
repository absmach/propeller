package execution_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/stretchr/testify/require"
)

type scheduleAuth func(context.Context, execution.ScheduleAccess) error

func (a scheduleAuth) AuthorizeSchedule(ctx context.Context, req execution.ScheduleAccess) error {
	return a(ctx, req)
}

func scheduleFixture(t *testing.T) (*sql.DB, *execution.PostgresRegistry, execution.Snapshot, execution.Schedule) {
	t.Helper()
	db, s := database(t), example(t)
	s.Trigger.Source = execution.Source{Type: "schedule", Binding: "daily"}
	s.Trigger.Filter = nil
	s.Function.Inputs = []execution.Parameter{{Name: "start", Type: execution.String}, {Name: "end", Type: execution.String}}
	s.Trigger.Inputs = map[string]execution.Mapping{"start": {From: "event.windowStart"}, "end": {From: "event.windowEnd"}}
	a := approval(s)
	a.Fields = map[string]execution.ValueType{"event.windowStart": execution.String, "event.windowEnd": execution.String}
	reg := registry(t, db, catalog{s.Trigger.Key: a}, ready)
	publish(t, reg, 0, s)
	cfg := execution.Schedule{
		Key: s.Trigger.Key, ID: s.Trigger.Source.Binding, Revision: s.Trigger.Revision,
		Actor: "report-owner", Principal: s.Trigger.RunAs, Zone: "UTC", Cron: "0 8 * * *", Policy: execution.CatchUpOnce, Window: 24 * time.Hour,
	}

	return db, reg, s, cfg
}

func scheduler(t *testing.T, db *sql.DB, cfg execution.Schedule) *execution.Scheduler {
	t.Helper()
	manager, err := execution.NewScheduler(db, scheduleAuth(func(_ context.Context, req execution.ScheduleAccess) error {
		if req.Schedule.Tenant != cfg.Tenant {
			return execution.ErrUnapproved
		}
		if req.Operation == execution.InvokeSchedule && (req.Schedule.Actor != cfg.Actor || req.Schedule.Principal != cfg.Principal || req.IntendedAt.IsZero()) {
			return execution.ErrUnapproved
		}

		return nil
	}))
	require.NoError(t, err)

	return manager
}

func eight() time.Time { return time.Date(2026, 1, 2, 8, 0, 0, 0, time.UTC) }

func saveSchedule(t *testing.T, m *execution.Scheduler, cfg execution.Schedule, from time.Time) execution.ScheduleStatus {
	t.Helper()
	status, err := m.Save(t.Context(), cfg, 0, from)
	require.NoError(t, err)
	got, err := m.Status(t.Context(), cfg.Tenant, cfg.ID)
	require.NoError(t, err)
	require.Equal(t, status, got)

	return status
}

func tick(t *testing.T, m *execution.Scheduler, cfg execution.Schedule, at time.Time) execution.ScheduleBatch {
	t.Helper()
	batch, err := m.Tick(t.Context(), cfg.Tenant, 1, at)
	require.NoError(t, err)

	return batch
}

func TestScheduleCrashAndRace(t *testing.T) {
	t.Parallel()
	ctx, at := t.Context(), eight()
	db, _, _, cfg := scheduleFixture(t)
	first, second := scheduler(t, db, cfg), scheduler(t, db, cfg)
	before := saveSchedule(t, first, cfg, at.Add(-time.Minute))
	require.Equal(t, at, before.NextDue)
	// Abort advancement *after* receipt and run insertion.
	_, err := db.ExecContext(ctx, `CREATE FUNCTION abort_advance() RETURNS trigger LANGUAGE plpgsql AS $$
        BEGIN
            IF NOT EXISTS (SELECT 1 FROM execution_runs) THEN RAISE EXCEPTION 'too early'; END IF;
            RAISE EXCEPTION 'crash before commit';
        END $$;
        CREATE TRIGGER stop_update BEFORE UPDATE ON execution_schedules FOR EACH ROW EXECUTE FUNCTION abort_advance()`)
	require.NoError(t, err)
	batch, err := first.Tick(ctx, cfg.Tenant, 1, at)
	require.ErrorContains(t, err, "crash before commit")
	require.Empty(t, batch.Accepted)
	var n int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM execution_occurrences) +
        (SELECT count(*) FROM execution_receipts) + (SELECT count(*) FROM execution_runs)`).Scan(&n))
	require.Zero(t, n)
	unchanged, err := second.Status(ctx, cfg.Tenant, cfg.ID)
	require.NoError(t, err)
	require.Equal(t, before, unchanged)
	_, err = db.ExecContext(ctx, "DROP TRIGGER stop_update ON execution_schedules")
	require.NoError(t, err)

	type result struct {
		batch execution.ScheduleBatch
		err   error
	}
	// Force both Managers to observe the same deadline before either can claim it.
	racingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	readyToClaim, start, done := make(chan struct{}, 2), make(chan struct{}), make(chan result, 2)
	for range 2 {
		manager, err := execution.NewScheduler(db, scheduleAuth(func(ctx context.Context, req execution.ScheduleAccess) error {
			if req.Operation == execution.InvokeSchedule {
				readyToClaim <- struct{}{}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-start:
				}
			}

			return nil
		}))
		require.NoError(t, err)
		go func() {
			b, err := manager.Tick(racingCtx, cfg.Tenant, 1, at)
			done <- result{b, err}
		}()
	}
	for range 2 {
		select {
		case <-racingCtx.Done():
			t.Fatal(racingCtx.Err())
		case <-readyToClaim:
		}
	}
	close(start)
	a, b := <-done, <-done
	require.NoError(t, a.err)
	require.NoError(t, b.err)
	require.Equal(t, 1, a.batch.Claimed+b.batch.Claimed)
	require.Equal(t, 1, len(a.batch.Accepted)+len(b.batch.Accepted))
	// Simulate a lost commit response, then a replay of the same deadline.
	restart := scheduler(t, db, cfg)
	require.Zero(t, tick(t, restart, cfg, at).Selected)
	_, err = db.ExecContext(ctx, `UPDATE execution_schedules SET evaluated_at=$1,next_due=$2`, at.Add(-time.Minute), at)
	require.NoError(t, err)
	require.Empty(t, tick(t, restart, cfg, at).Accepted)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM execution_runs").Scan(&n))
	require.Equal(t, 1, n)
}

func TestScheduleDowntime(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		policy      execution.MissedPolicy
		limit, days int
		want        []int
		gap         string
	}{
		{"skip", execution.Skip, 0, 0, nil, "skip"},
		{"once", execution.CatchUpOnce, 0, 0, []int{0}, ""},
		{"bounded", execution.BoundedCatchUp, 2, 0, []int{0}, ""},
		{"days-skip", execution.Skip, 0, 4, nil, "skip"},
		{"days-once", execution.CatchUpOnce, 0, 4, []int{4}, "older"},
		{"days-bounded", execution.BoundedCatchUp, 2, 4, []int{3, 4}, "older"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, at := t.Context(), eight()
			db, _, _, cfg := scheduleFixture(t)
			cfg.Policy, cfg.CatchUpLimit = tc.policy, tc.limit
			saveSchedule(t, scheduler(t, db, cfg), cfg, at.Add(-time.Minute))
			m := scheduler(t, db, cfg)
			now := at.AddDate(0, 0, tc.days).Add(5 * time.Minute)
			batch := tick(t, m, cfg, now)
			require.Equal(t, at, batch.OldestDue)
			require.Len(t, batch.Accepted, len(tc.want))
			for i, day := range tc.want {
				run := get(t, store(t, db), batch.Accepted[i])
				require.Equal(t, "occurrence:"+at.AddDate(0, 0, day).Format(time.RFC3339), run.EventID)
			}
			if tc.gap == "" {
				require.Zero(t, batch.Gaps)
			} else {
				require.Equal(t, 1, batch.Gaps)
				var from, until time.Time
				var reason string
				require.NoError(t, db.QueryRowContext(ctx, "SELECT gap_start,gap_end,reason FROM execution_schedule_gaps").Scan(&from, &until, &reason))
				require.Equal(t, tc.gap, reason)
				require.Equal(t, at, from.UTC())
				if len(tc.want) > 0 {
					require.Equal(t, at.AddDate(0, 0, tc.want[0]), until.UTC())
				} else {
					require.True(t, until.After(now))
				}
			}
			saved, err := m.Status(ctx, cfg.Tenant, cfg.ID)
			require.NoError(t, err)
			require.Equal(t, at.AddDate(0, 0, tc.days+1), saved.NextDue)
			require.Zero(t, tick(t, m, cfg, now).Selected)
		})
	}
}

func TestSchedulePinnedRetryAndDisablement(t *testing.T) {
	t.Parallel()
	ctx, at := t.Context(), eight()
	db, r, s, cfg := scheduleFixture(t)
	m := scheduler(t, db, cfg)
	initial := saveSchedule(t, m, cfg, at.Add(-time.Minute))
	accepted := tick(t, m, cfg, at.Add(5*time.Minute)).Accepted
	require.Len(t, accepted, 1)
	runs := store(t, db)
	tok := claim(t, runs, accepted[0], execution.Compute)
	work, err := runs.Work(ctx, tok)
	require.NoError(t, err)
	require.Equal(t, cfg.Actor, work.Actor)
	require.Equal(t, cfg.Principal, work.Principal)
	require.True(t, work.Input.EventTime.Equal(at))
	require.Equal(t, `"2026-01-01T08:00:00Z"`, string(work.Arguments[0].Value))
	require.Equal(t, `"2026-01-02T08:00:00Z"`, string(work.Arguments[1].Value))
	require.NoError(t, runs.Fail(ctx, tok, execution.Assignment{}, execution.Unavailable))
	st, err := r.Status(ctx, cfg.Key)
	require.NoError(t, err)
	s.Trigger.Revision++
	st = publish(t, r, st.Generation, s)
	cfg.Revision = s.Trigger.Revision
	cfg.Window, cfg.Cron = time.Hour, "0 9 * * *"
	updated, err := m.Save(ctx, cfg, initial.Generation, at.Add(10*time.Minute))
	require.NoError(t, err)
	require.Equal(t, at.Add(time.Hour), updated.NextDue)
	_, err = m.Save(ctx, cfg, initial.Generation, at.Add(15*time.Minute))
	require.ErrorIs(t, err, execution.ErrConflict)
	due(t, db, tok.RunID)
	retry := claim(t, runs, tok.RunID, execution.Compute)
	again, err := runs.Work(ctx, retry)
	require.NoError(t, err)
	require.Equal(t, work.Arguments, again.Arguments)
	require.Equal(t, work.Input, again.Input)
	require.Equal(t, initial.Revision, again.Revision)
	st, err = r.SetLifecycle(ctx, cfg.Key, st.Generation, execution.Paused)
	require.NoError(t, err)
	require.ErrorIs(t, runs.Assign(ctx, retry, assignment(s)), execution.ErrInactive)
	disabled := tick(t, m, cfg, updated.NextDue)
	require.Empty(t, disabled.Accepted)
	require.Equal(t, 1, disabled.Gaps)
	require.NoError(t, runs.Cancel(ctx, retry.RunID, retry.Generation))
	_, err = r.SetLifecycle(ctx, cfg.Key, st.Generation, execution.Active)
	require.NoError(t, err)
	require.ErrorIs(t, runs.Assign(ctx, retry, assignment(s)), execution.ErrConflict)
	// Align the database lifecycle cutoff with this test's synthetic clock.
	_, err = db.ExecContext(ctx, `UPDATE execution_triggers SET resumed_at=$3
        WHERE tenant=$1 AND trigger_id=$2`, cfg.Tenant, cfg.TriggerID, updated.NextDue.Add(time.Minute))
	require.NoError(t, err)
	require.Zero(t, tick(t, m, cfg, updated.NextDue).Selected)
	require.Len(t, tick(t, m, cfg, updated.NextDue.AddDate(0, 0, 1)).Accepted, 1)
}

func TestSchedulePendingActionFence(t *testing.T) {
	t.Parallel()
	ctx, at := t.Context(), eight()
	db, r, s, cfg := scheduleFixture(t)
	m := scheduler(t, db, cfg)
	saveSchedule(t, m, cfg, at.Add(-time.Minute))
	batch := tick(t, m, cfg, at)
	require.Len(t, batch.Accepted, 1)
	runs := store(t, db)
	action, key := apply(t, runs, s, batch.Accepted[0])
	st, err := r.Status(ctx, cfg.Key)
	require.NoError(t, err)
	_, err = r.SetLifecycle(ctx, cfg.Key, st.Generation, execution.Paused)
	require.NoError(t, err)
	require.ErrorIs(t, runs.BeginAction(ctx, action, key), execution.ErrInactive)
	require.NoError(t, runs.Cancel(ctx, action.RunID, action.Generation))
	require.Equal(t, execution.ActionCanceled, get(t, runs, action.RunID).Action.State)
}

func TestSchedulePauseAcrossRestart(t *testing.T) {
	t.Parallel()
	ctx, at := t.Context(), eight()
	db, reg, s, cfg := scheduleFixture(t)
	m := scheduler(t, db, cfg)
	saveSchedule(t, m, cfg, at.Add(-time.Minute))
	runs := store(t, db)
	batch := tick(t, m, cfg, at)
	require.Len(t, batch.Accepted, 1)
	first := batch.Accepted[0]
	tok := claim(t, runs, first, execution.Compute)
	require.NoError(t, runs.Assign(ctx, tok, assignment(s)))
	require.NoError(t, runs.Complete(ctx, tok, assignment(s), []byte("true")))
	batch = tick(t, m, cfg, at.AddDate(0, 0, 1))
	require.Len(t, batch.Accepted, 1)
	second := batch.Accepted[0]
	action, queued := get(t, runs, first), get(t, runs, second)
	require.Equal(t, execution.Applying, action.State)
	require.Equal(t, execution.ActionPending, action.Action.State)
	require.Equal(t, execution.Queued, queued.State)
	st, err := reg.Status(ctx, cfg.Key)
	require.NoError(t, err)
	st, err = reg.SetLifecycle(ctx, cfg.Key, st.Generation, execution.Paused)
	require.NoError(t, err)
	runs.StopClaims()
	restarted := store(t, db)
	for range execution.MaxAttempts + 1 {
		claims, err := restarted.Claim(ctx, cfg.Tenant, 2, time.Minute)
		require.NoError(t, err)
		require.Empty(t, claims)
	}
	require.Equal(t, action, get(t, restarted, first))
	require.Equal(t, queued, get(t, restarted, second))
	_, err = reg.SetLifecycle(ctx, cfg.Key, st.Generation, execution.Active)
	require.NoError(t, err)
	send := claim(t, restarted, first, execution.Apply)
	require.NoError(t, restarted.BeginAction(ctx, send, action.Action.Key))
	require.NoError(t, restarted.FinishAction(ctx, send, action.Action.Key, execution.Confirmed))
	compute := claim(t, restarted, second, execution.Compute)
	require.NoError(t, restarted.Assign(ctx, compute, assignment(s)))
	require.NoError(t, restarted.Complete(ctx, compute, assignment(s), []byte("false")))
}

func TestScheduleResumeAfterOfflinePause(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, reg, _, cfg := scheduleFixture(t)
	m := scheduler(t, db, cfg)
	cfg.Cron = "* * * * *"
	cfg.Policy, cfg.CatchUpLimit = execution.BoundedCatchUp, 4
	var now time.Time
	require.NoError(t, db.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now))
	minute := now.UTC().Truncate(time.Minute)
	saveSchedule(t, m, cfg, minute.Add(-2*time.Minute))
	st, err := reg.Status(ctx, cfg.Key)
	require.NoError(t, err)
	st, err = reg.SetLifecycle(ctx, cfg.Key, st.Generation, execution.Paused)
	require.NoError(t, err)
	// No tick between pausing and resuming. Earlier backlog is also
	// deliberately discarded at the cutoff so it cannot leak through.
	_, err = reg.SetLifecycle(ctx, cfg.Key, st.Generation, execution.Active)
	require.NoError(t, err)
	var cutoff time.Time
	require.NoError(t, db.QueryRowContext(ctx, `SELECT resumed_at FROM execution_triggers WHERE tenant=$1 AND trigger_id=$2`, cfg.Tenant, cfg.TriggerID).Scan(&cutoff))
	require.False(t, cutoff.Before(now))
	next := cutoff.UTC().Truncate(time.Minute).Add(time.Minute)
	got := tick(t, m, cfg, next)
	require.Len(t, got.Accepted, 1)
	require.GreaterOrEqual(t, got.Gaps, 2)
	runs := store(t, db)
	work, err := runs.Work(ctx, claim(t, runs, got.Accepted[0], execution.Compute))
	require.NoError(t, err)
	require.True(t, work.Input.EventTime.Equal(next))
	require.Zero(t, tick(t, m, cfg, next).Selected)
}

package execution_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/stretchr/testify/require"
)

func TestScheduleAuthorizationBacklog(t *testing.T) {
	t.Parallel()
	ctx, at := t.Context(), eight()
	db, _, template, healthy := scheduleFixture(t)
	old := healthy
	old.Cron = "59 7 * * *"
	for i := range execution.MaxBatch {
		old.ID = fmt.Sprintf("old-%02d", i)
		old.TriggerID = old.ID
		addBatchSchedule(t, db, template, old, false)
	}
	healthy.Policy = execution.Skip
	saveSchedule(t, scheduler(t, db, healthy), healthy, at.Add(-time.Minute))
	outage := scheduleAuth(func(_ context.Context, a execution.ScheduleAccess) error {
		if a.Operation == execution.InvokeSchedule && a.Schedule.ID != healthy.ID {
			return errors.New("unavailable provider")
		}

		return nil
	})
	m, err := execution.NewScheduler(db, outage)
	require.NoError(t, err)
	batch, err := m.Tick(ctx, healthy.Tenant, execution.MaxBatch, at)
	require.ErrorIs(t, err, execution.ErrNotReady)
	require.Equal(t, execution.MaxBatch, batch.Deferred)
	require.Empty(t, batch.Accepted)
	require.Zero(t, batch.Gaps)
	// Even when the retry delay is shorter than the poll interval, the
	// original healthy deadline sorts ahead of all the provider retries.
	restart, err := execution.NewScheduler(db, outage)
	require.NoError(t, err)
	batch, err = restart.Tick(ctx, healthy.Tenant, execution.MaxBatch, at.Add(10*time.Second))
	require.ErrorIs(t, err, execution.ErrNotReady)
	require.Equal(t, execution.MaxBatch-1, batch.Deferred)
	require.Len(t, batch.Accepted, 1)
	runs := store(t, db)
	require.Equal(t, healthy.TriggerID, get(t, runs, batch.Accepted[0]).TriggerID)
	// All 64 recover at the original intended instant, including the one
	// that did not fit into the second poll.
	recovered := scheduler(t, db, healthy)
	batch, err = recovered.Tick(ctx, healthy.Tenant, execution.MaxBatch, at.Add(20*time.Second))
	require.NoError(t, err)
	require.Len(t, batch.Accepted, execution.MaxBatch)
	for _, id := range batch.Accepted {
		require.Equal(t, "occurrence:2026-01-02T07:59:00Z", get(t, runs, id).EventID)
	}
	st, err := recovered.Status(ctx, old.Tenant, old.ID)
	require.NoError(t, err)
	require.True(t, st.RetryAt.IsZero())
	require.Zero(t, tick(t, recovered, healthy, at.Add(time.Minute)).Selected)
}

func TestScheduleLifecycleDuringOutage(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"paused", "superseded"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx, at := t.Context(), eight()
			db, r, s, cfg := scheduleFixture(t)
			saveSchedule(t, scheduler(t, db, cfg), cfg, at.Add(-time.Minute))
			st, err := r.Status(ctx, cfg.Key)
			require.NoError(t, err)
			reason := "superseded"
			m, err := execution.NewScheduler(db, scheduleAuth(func(ctx context.Context, a execution.ScheduleAccess) error {
				if a.Operation != execution.InvokeSchedule {
					return nil
				}
				// The unlocked hint said active. The locked state must win.
				if mode == "paused" {
					_, err := r.SetLifecycle(ctx, cfg.Key, st.Generation, execution.Paused)
					require.NoError(t, err)
					reason = "inactive"
				} else {
					s.Trigger.Revision++
					draft, err := r.Save(ctx, cfg.Key, st.Generation, s)
					require.NoError(t, err)
					_, err = r.Activate(ctx, cfg.Key, draft.Generation, s.Trigger.Revision)
					require.NoError(t, err)
				}

				return errors.New("provider down")
			}))
			require.NoError(t, err)
			batch := tick(t, m, cfg, at)
			require.Equal(t, 1, batch.Gaps)
			require.Zero(t, batch.Deferred)
			require.Empty(t, batch.Accepted)
			var gap string
			require.NoError(t, db.QueryRowContext(ctx, "SELECT reason FROM execution_schedule_gaps").Scan(&gap))
			require.Equal(t, reason, gap)
			// A new poll already sees the pause or supersession. It must
			// advance without consulting the provider again.
			require.Equal(t, 1, tick(t, m, cfg, at.AddDate(0, 0, 1)).Gaps)
		})
	}
}

func TestScheduleResumeDuringOutage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, r, _, cfg := scheduleFixture(t)
	var now time.Time
	require.NoError(t, db.QueryRowContext(ctx, "SELECT clock_timestamp()").Scan(&now))
	minute := now.UTC().Truncate(time.Minute)
	cfg.Cron, cfg.Policy, cfg.CatchUpLimit = "* * * * *", execution.BoundedCatchUp, 4
	saveSchedule(t, scheduler(t, db, cfg), cfg, minute.Add(-2*time.Minute))
	var cutoff time.Time
	var earlier, later int
	m, err := execution.NewScheduler(db, scheduleAuth(func(ctx context.Context, a execution.ScheduleAccess) error {
		if a.Operation != execution.InvokeSchedule {
			return nil
		}
		if cutoff.IsZero() {
			st, err := r.Status(ctx, cfg.Key)
			require.NoError(t, err)
			st, err = r.SetLifecycle(ctx, cfg.Key, st.Generation, execution.Paused)
			require.NoError(t, err)
			_, err = r.SetLifecycle(ctx, cfg.Key, st.Generation, execution.Active)
			require.NoError(t, err)
			require.NoError(t, db.QueryRowContext(ctx, "SELECT resumed_at FROM execution_triggers").Scan(&cutoff))
		}
		if a.IntendedAt.Before(cutoff) {
			earlier++

			return errors.New("old grant unavailable")
		}
		later++

		return nil
	}))
	require.NoError(t, err)
	batch := tick(t, m, cfg, minute.Add(2*time.Minute))
	require.Positive(t, earlier)
	require.Positive(t, later)
	require.Equal(t, earlier, batch.Gaps)
	require.Len(t, batch.Accepted, later)
	require.Zero(t, batch.Deferred)
}

func TestScheduleRetryFencesStaleGrant(t *testing.T) {
	t.Parallel()
	ctx, at := t.Context(), eight()
	db, _, _, cfg := scheduleFixture(t)
	saveSchedule(t, scheduler(t, db, cfg), cfg, at.Add(-time.Minute))
	failing, err := execution.NewScheduler(db, scheduleAuth(func(_ context.Context, a execution.ScheduleAccess) error {
		if a.Operation == execution.InvokeSchedule {
			return errors.New("temporarily unavailable")
		}

		return nil
	}))
	require.NoError(t, err)
	first, err := execution.NewScheduler(db, scheduleAuth(func(ctx context.Context, a execution.ScheduleAccess) error {
		if a.Operation == execution.InvokeSchedule {
			batch, err := failing.Tick(ctx, cfg.Tenant, 1, at)
			require.ErrorIs(t, err, execution.ErrNotReady)
			require.Equal(t, 1, batch.Deferred)
		}

		return nil
	}))
	require.NoError(t, err)
	// An authorization result prepared against the old retry deadline
	// cannot override the second Manager's freshly committed deferral.
	batch := tick(t, first, cfg, at)
	require.Zero(t, batch.Claimed)
	require.Empty(t, batch.Accepted)
	saved, err := first.Status(ctx, cfg.Tenant, cfg.ID)
	require.NoError(t, err)
	require.Equal(t, at, saved.NextDue)
	require.Equal(t, at.Add(5*time.Second), saved.RetryAt)
	require.Len(t, tick(t, scheduler(t, db, cfg), cfg, saved.RetryAt).Accepted, 1)
}

func TestScheduleNewlyEligibleNeedsDecision(t *testing.T) {
	t.Parallel()
	ctx, at := t.Context(), eight()
	db, r, s, cfg := scheduleFixture(t)
	first := cfg
	first.ID, first.TriggerID, first.Cron = "earlier", "earlier", "59 7 * * *"
	addBatchSchedule(t, db, s, first, false)
	saveSchedule(t, scheduler(t, db, cfg), cfg, at.Add(-time.Minute))
	st, err := r.Status(ctx, cfg.Key)
	require.NoError(t, err)
	s.Trigger.Revision++
	st = publish(t, r, st.Generation, s)
	// The scan skipped the superseded binding. Roll back the registry
	// before its claim. Missing authorization must not become a grant.
	calls := 0
	m, err := execution.NewScheduler(db, scheduleAuth(func(ctx context.Context, a execution.ScheduleAccess) error {
		if a.Operation != execution.InvokeSchedule {
			return nil
		}
		if a.Schedule.ID == first.ID {
			_, err := r.Activate(ctx, cfg.Key, st.Generation, cfg.Revision)

			return err
		}
		calls++

		return execution.ErrUnapproved
	}))
	require.NoError(t, err)
	batch, err := m.Tick(ctx, cfg.Tenant, 2, at)
	require.ErrorIs(t, err, execution.ErrNotReady)
	require.Len(t, batch.Accepted, 1)
	require.Equal(t, first.TriggerID, get(t, store(t, db), batch.Accepted[0]).TriggerID)
	require.Equal(t, 1, batch.Deferred)
	require.Zero(t, calls)
	retry := tick(t, m, cfg, at.Add(5*time.Second))
	require.Equal(t, 1, calls)
	require.Equal(t, 1, retry.Denied)
	require.Empty(t, retry.Accepted)
}

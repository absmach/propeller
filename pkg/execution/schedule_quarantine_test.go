package execution_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/stretchr/testify/require"
)

func addBatchSchedule(t *testing.T, db *sql.DB, s execution.Snapshot, cfg execution.Schedule, retire bool) {
	t.Helper()
	s.Trigger.Key = cfg.Key
	s.Trigger.Source.Binding = cfg.ID
	a := approval(s)
	a.Fields = map[string]execution.ValueType{"event.windowStart": execution.String, "event.windowEnd": execution.String}
	reg := registry(t, db, catalog{cfg.Key: a}, ready)
	st := publish(t, reg, 0, s)
	saveSchedule(t, scheduler(t, db, cfg), cfg, eight().Add(-2*time.Hour))
	if retire {
		_, err := reg.SetLifecycle(t.Context(), cfg.Key, st.Generation, execution.Retired)
		require.NoError(t, err)
	}
}

func TestScheduleBlockedBatch(t *testing.T) {
	t.Parallel()
	for _, reason := range []execution.ScheduleBlock{execution.ScheduleInvalid, execution.ScheduleRetired} {
		t.Run(string(reason), func(t *testing.T) {
			t.Parallel()
			ctx, at := t.Context(), eight()
			db, _, template, healthy := scheduleFixture(t)
			m := scheduler(t, db, healthy)
			stale := healthy
			for i := range execution.MaxBatch {
				stale.ID = fmt.Sprintf("old-%02d", i)
				stale.TriggerID = stale.ID
				addBatchSchedule(t, db, template, stale, reason == execution.ScheduleRetired)
			}
			// Emulate an offset change without depending on host tzdata.
			original := at.Add(-time.Hour)
			_, err := db.ExecContext(ctx, "UPDATE execution_schedules SET next_due=$1 WHERE tenant=$2", original, healthy.Tenant)
			require.NoError(t, err)
			saveSchedule(t, m, healthy, at.Add(-time.Minute))
			other := stale
			other.Tenant = "warehouse-b"
			addBatchSchedule(t, db, template, other, false)
			batch, err := m.Tick(ctx, healthy.Tenant, execution.MaxBatch, at)
			if reason == execution.ScheduleRetired {
				require.NoError(t, err)
				require.Equal(t, execution.MaxBatch, batch.Retired)
			} else {
				require.ErrorIs(t, err, execution.ErrInvalid)
				require.Equal(t, execution.MaxBatch, batch.Quarantined)
			}
			require.Equal(t, execution.MaxBatch, batch.Selected)
			require.Equal(t, execution.MaxBatch, batch.Gaps)
			require.Empty(t, batch.Accepted)
			// A restarted Manager reaches the later row even at the same instant.
			restart := scheduler(t, db, healthy)
			next, err := restart.Tick(ctx, healthy.Tenant, execution.MaxBatch, at)
			require.NoError(t, err)
			require.Equal(t, 1, next.Selected)
			require.Len(t, next.Accepted, 1)
			require.Equal(t, healthy.TriggerID, get(t, store(t, db), next.Accepted[0]).TriggerID)
			require.Zero(t, tick(t, restart, healthy, at).Selected)
			foreign := scheduler(t, db, other)
			require.Len(t, tick(t, foreign, other, at).Accepted, 1)
			status, err := restart.Status(ctx, stale.Tenant, stale.ID)
			require.NoError(t, err)
			require.Equal(t, reason, status.BlockedReason)
			require.Equal(t, at, status.BlockedAt)
			require.Equal(t, original, status.NextDue)
			require.Equal(t, stale, status.Schedule)
			require.Equal(t, int64(1), status.Generation)

			repairAt := at.Add(time.Minute)
			repaired, err := restart.Save(ctx, stale, status.Generation, repairAt)
			if reason == execution.ScheduleRetired {
				require.ErrorIs(t, err, execution.ErrInactive)

				return
			}
			require.NoError(t, err)
			require.Equal(t, status.Generation+1, repaired.Generation)
			require.Empty(t, repaired.BlockedReason)
			require.Equal(t, at.AddDate(0, 0, 1), repaired.NextDue)
			var end time.Time
			require.NoError(t, db.QueryRowContext(ctx, `SELECT gap_end FROM execution_schedule_gaps
                WHERE tenant=$1 AND schedule_id=$2 AND generation=$3 AND gap_start=$4 AND reason='invalid_schedule'`,
				stale.Tenant, stale.ID, status.Generation, original).Scan(&end))
			require.Equal(t, repairAt.Add(time.Microsecond), end.UTC())
			require.Zero(t, tick(t, restart, healthy, repairAt).Selected)
			after, err := m.Tick(ctx, healthy.Tenant, execution.MaxBatch, repaired.NextDue)
			require.NoError(t, err)
			require.Len(t, after.Accepted, 2)
			require.ElementsMatch(t, []string{healthy.TriggerID, stale.TriggerID}, []string{
				get(t, store(t, db), after.Accepted[0]).TriggerID, get(t, store(t, db), after.Accepted[1]).TriggerID,
			})
		})
	}
}

func TestScheduleQuarantineRollback(t *testing.T) {
	t.Parallel()
	ctx, at := t.Context(), eight()
	db, _, _, cfg := scheduleFixture(t)
	m := scheduler(t, db, cfg)
	before := saveSchedule(t, m, cfg, at.Add(-time.Minute))
	// Simulate a zone disappearing from the installation. Abort the
	// block update to verify its gap rolls back with it.
	_, err := db.ExecContext(ctx, `UPDATE execution_schedules SET zone='Missing/Zone';
        ALTER TABLE execution_schedules ADD CONSTRAINT reject_block CHECK (blocked_at IS NULL)`)
	require.NoError(t, err)
	batch, err := m.Tick(ctx, cfg.Tenant, 1, at)
	require.ErrorContains(t, err, "reject_block")
	require.Zero(t, batch.Quarantined)
	require.Zero(t, batch.Gaps)
	_, err = db.ExecContext(ctx, "ALTER TABLE execution_schedules DROP CONSTRAINT reject_block")
	require.NoError(t, err)
	batch, err = m.Tick(ctx, cfg.Tenant, 1, at)
	require.ErrorIs(t, err, execution.ErrInvalid)
	require.Equal(t, 1, batch.Quarantined)
	require.Equal(t, 1, batch.Gaps)
	require.Zero(t, tick(t, m, cfg, at).Selected)
	_, err = m.Save(ctx, cfg, before.Generation, at.Add(-time.Second))
	require.ErrorIs(t, err, execution.ErrConflict)
	_, err = m.Save(ctx, cfg, before.Generation+1, at)
	require.ErrorIs(t, err, execution.ErrConflict)
	forged := cfg
	forged.Principal = "other"
	_, err = m.Save(ctx, forged, before.Generation, at.Add(time.Hour))
	require.ErrorIs(t, err, execution.ErrUnapproved)
	blocked, err := m.Status(ctx, cfg.Tenant, cfg.ID)
	require.NoError(t, err)
	require.Equal(t, execution.ScheduleInvalid, blocked.BlockedReason)
	repaired, err := m.Save(ctx, cfg, before.Generation, at)
	require.NoError(t, err)
	require.Len(t, tick(t, m, cfg, repaired.NextDue).Accepted, 1)
}

func TestScheduleQuarantineFencesPreparedWork(t *testing.T) {
	t.Parallel()
	ctx, at := t.Context(), eight()
	db, _, _, cfg := scheduleFixture(t)
	other := scheduler(t, db, cfg)
	saveSchedule(t, other, cfg, at.Add(-time.Minute))
	// The first Manager has a valid calendar. Model a different zone
	// installation on the second Manager without changing generation or
	// deadline. It quarantines during the first Manager's permission check.
	first, err := execution.NewScheduler(db, scheduleAuth(func(ctx context.Context, req execution.ScheduleAccess) error {
		if req.Operation == execution.InvokeSchedule {
			_, err := db.ExecContext(ctx, "UPDATE execution_schedules SET zone='Missing/Zone' WHERE tenant=$1 AND schedule_id=$2", cfg.Tenant, cfg.ID)
			require.NoError(t, err)
			batch, err := other.Tick(ctx, cfg.Tenant, 1, at)
			require.ErrorIs(t, err, execution.ErrInvalid)
			require.Equal(t, 1, batch.Quarantined)
		}

		return nil
	}))
	require.NoError(t, err)
	batch := tick(t, first, cfg, at)
	require.Zero(t, batch.Claimed)
	require.Empty(t, batch.Accepted)
	blocked, err := other.Status(ctx, cfg.Tenant, cfg.ID)
	require.NoError(t, err)
	require.Equal(t, execution.ScheduleInvalid, blocked.BlockedReason)
	require.Equal(t, at, blocked.NextDue)
}

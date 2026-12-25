package execution_test

import (
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestClaimSkipsHeldRunsBeforeLimit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, s, first := setup(t)
	other := example(t)
	other.Trigger.TriggerID = "other"
	key := s.Trigger.Key
	reg := registry(t, db, catalog{key: approval(s), other.Trigger.Key: approval(other)}, ready)
	publish(t, reg, 0, other)
	runs := store(t, db)
	in := event(other)
	in.EventID = "later"
	got, err := runs.Accept(ctx, in, []string{other.Trigger.TriggerID})
	require.NoError(t, err)
	require.Len(t, got.Runs, 1)
	st, err := reg.Status(ctx, key)
	require.NoError(t, err)
	_, err = reg.SetLifecycle(ctx, key, st.Generation, execution.Paused)
	require.NoError(t, err)
	tok := claim(t, runs, got.Runs[0], execution.Compute)
	require.NoError(t, runs.Cancel(ctx, tok.RunID, tok.Generation))
	require.Zero(t, get(t, runs, first).Generation)
}

func TestManagedAdmissionHolds(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, s, id := setup(t)
	runs := store(t, db)
	key := s.Trigger.Key
	reg := registry(t, db, catalog{key: approval(s)}, ready)
	_, err := db.ExecContext(ctx, `INSERT INTO execution_atom_bindings
		(tenant,trigger_id,binding,model,key_field,failure)
		VALUES ($1,$2,'source','Rule','id','')`, id.Tenant, key.TriggerID)
	require.NoError(t, err)
	observe := func(failure, until string) {
		t.Helper()
		_, err := db.ExecContext(ctx, `WITH observed AS (
			UPDATE execution_atom_bindings SET failure=$1 RETURNING tenant, trigger_id
		) UPDATE execution_triggers SET atom_until=$2::timestamptz FROM observed
		WHERE (execution_triggers.tenant, execution_triggers.trigger_id)=(observed.tenant, observed.trigger_id)`,
			failure, until)
		require.NoError(t, err)
	}
	for _, failure := range []string{"", "not_ready", "unavailable", "changed"} {
		tok := claim(t, runs, id, execution.Compute)
		observe(failure, "2000-01-01T00:00:00Z")
		_, err := reg.Active(ctx, key)
		require.ErrorIs(t, err, execution.ErrHeld)
		require.ErrorIs(t, runs.Assign(ctx, tok, assignment(s)), execution.ErrHeld)
		require.NoError(t, runs.Release(ctx, tok, execution.Assignment{}, uuid.Nil))
		batch, err := runs.Claim(ctx, id.Tenant, 1, time.Minute)
		require.NoError(t, err)
		require.Empty(t, batch)
		observe("", "infinity")

		// If the last authorization probe is unavailable after assignment,
		// the store must still see the hold before charging the attempt.
		tok = claim(t, runs, id, execution.Compute)
		require.NoError(t, runs.Assign(ctx, tok, assignment(s)))
		observe(failure, "-infinity")
		require.NoError(t, runs.FailAdmission(ctx, tok, assignment(s), uuid.Nil))
		require.Equal(t, execution.Queued, get(t, runs, id).State)
		observe("", "infinity")
	}
	// A definite negative observation still closes work, even though the
	// source sets the same expired lease on temporary and permanent failures.
	observe("disabled", "-infinity")
	tok := claim(t, runs, id, execution.Compute)
	err = runs.Assign(ctx, tok, assignment(s))
	require.ErrorIs(t, err, execution.ErrInactive)
	require.NotErrorIs(t, err, execution.ErrHeld)
	require.NoError(t, runs.Fail(ctx, tok, execution.Assignment{}, execution.Denied))
	require.Equal(t, execution.Failed, get(t, runs, id).State)
}

func TestHeldLeasePreservesRetryBudget(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, s, id := setup(t)
	runs := store(t, db)
	tok, key := apply(t, runs, s, id)
	for range execution.MaxAttempts - 1 {
		require.NoError(t, runs.Fail(ctx, tok, execution.Assignment{}, execution.Unavailable))
		due(t, db, id)
		tok = claim(t, runs, id, execution.Apply)
	}
	reg := registry(t, db, catalog{s.Trigger.Key: approval(s)}, ready)
	st, err := reg.Status(ctx, s.Trigger.Key)
	require.NoError(t, err)
	for i := range 5 {
		if i == 2 || i == 4 {
			require.NoError(t, runs.BeginAction(ctx, tok, key))
		}
		st, err = reg.SetLifecycle(ctx, s.Trigger.Key, st.Generation, execution.Paused)
		require.NoError(t, err)
		switch i {
		case 0: // Manager stopped before reservation.
			expire(t, db, tok)
			n, err := runs.ReapExpired(ctx, id.Tenant, 1)
			require.NoError(t, err)
			require.Equal(t, int64(1), n)
		case 1: // Pause wins the reservation, then resume races the release.
			require.ErrorIs(t, runs.BeginAction(ctx, tok, key), execution.ErrHeld)
		case 2: // Final check after reservation, before any submission.
			_, err := reg.Active(ctx, s.Trigger.Key)
			require.ErrorIs(t, err, execution.ErrHeld)
			require.ErrorIs(t, runs.Release(ctx, tok, execution.Assignment{}, uuid.Nil), execution.ErrConflict)
			require.ErrorIs(t, runs.Release(ctx, tok, execution.Assignment{}, uuid.New()), execution.ErrConflict)
			require.NoError(t, runs.Release(ctx, tok, execution.Assignment{}, key))
		case 3: // Temporary authority failure before reservation.
			require.NoError(t, runs.FailAdmission(ctx, tok, execution.Assignment{}, uuid.Nil))
		case 4: // Same outage, but the action already has an unsent intent.
			require.ErrorIs(t, runs.FailAdmission(ctx, tok, execution.Assignment{}, uuid.New()), execution.ErrConflict)
			require.NoError(t, runs.FailAdmission(ctx, tok, execution.Assignment{}, key))
		}
		st, err = reg.SetLifecycle(ctx, s.Trigger.Key, st.Generation, execution.Active)
		require.NoError(t, err)
		if i == 1 {
			require.NoError(t, runs.Release(ctx, tok, execution.Assignment{}, uuid.Nil))
		}
		held := get(t, runs, id)
		require.Equal(t, execution.Applying, held.State)
		require.Equal(t, execution.ActionPending, held.Action.State)
		require.Equal(t, key, held.Action.Key)
		require.NotNil(t, held.DueAt)
		require.ErrorIs(t, runs.Release(ctx, tok, execution.Assignment{}, uuid.Nil), execution.ErrConflict)
		tok = claim(t, runs, id, execution.Apply)
	}
	// The next real failure still exhausts the original five attempts.
	require.NoError(t, runs.Fail(ctx, tok, execution.Assignment{}, execution.Unavailable))
	require.Equal(t, execution.Failed, get(t, runs, id).State)
}

func TestPauseCannotUndoSendIntent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, s, id := setup(t)
	runs := store(t, db)
	tok, key := apply(t, runs, s, id)
	require.NoError(t, runs.BeginAction(ctx, tok, key))
	reg := registry(t, db, catalog{s.Trigger.Key: approval(s)}, ready)
	st, err := reg.Status(ctx, s.Trigger.Key)
	require.NoError(t, err)
	_, err = reg.SetLifecycle(ctx, s.Trigger.Key, st.Generation, execution.Paused)
	require.NoError(t, err)
	expire(t, db, tok)
	n, err := runs.ReapExpired(ctx, id.Tenant, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	require.Equal(t, execution.Uncertain, get(t, runs, id).State)
	require.ErrorIs(t, runs.Release(ctx, tok, execution.Assignment{}, key), execution.ErrConflict)
	require.ErrorIs(t, runs.Retry(ctx, id, tok.Generation), execution.ErrConflict)
}

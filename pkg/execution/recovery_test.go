package execution_test

import (
	"database/sql"
	"encoding/json/jsontext"
	"strings"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func apply(t *testing.T, runs execution.Store, s execution.Snapshot, id execution.RunID) (execution.Token, uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	compute := claim(t, runs, id, execution.Compute)
	w := assignment(s)
	require.NoError(t, runs.Assign(ctx, compute, w))
	require.NoError(t, runs.Complete(ctx, compute, w, jsontext.Value("true")))
	tok := claim(t, runs, id, execution.Apply)
	work, err := runs.Work(ctx, tok)
	require.NoError(t, err)
	require.NotNil(t, work.Action)

	return tok, work.Action.Key
}

func TestPinnedRecoveryAndUncertainSend(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, original, id := setup(t)
	next := example(t)
	next.Trigger.Revision++
	next.Function.ID = "threshold-v4"
	next.Function.Digest = "sha256:" + strings.Repeat("b", 64)
	next.Trigger.FunctionVersion = next.Function.ID
	next.Trigger.Inputs["limit"] = execution.Mapping{Value: jsontext.Value("100")}
	next.Trigger.RunAs = "replacement-principal"
	next.Trigger.OnTrue.OutputID = "different"
	next.TaskID = "replacement"
	grant := approval(next)
	grant.Actions = []execution.Action{*next.Trigger.OnTrue}
	r := registry(t, db, catalog{next.Trigger.Key: grant}, ready)
	status, err := r.Status(ctx, next.Trigger.Key)
	require.NoError(t, err)
	publish(t, r, status.Generation, next)

	first := store(t, db)
	tok := claim(t, first, id, execution.Compute)
	work, err := first.Work(ctx, tok)
	require.NoError(t, err)
	require.Equal(t, original.Trigger.RunAs, work.Principal)
	require.Equal(t, event(original).Actor, work.Actor)
	require.Equal(t, original.Function.ID, work.FunctionVersion)
	require.Equal(t, original.Function.Digest, work.Digest)
	require.Equal(t, original.TaskID, work.TaskID)
	require.Equal(t, original.Trigger.Revision, work.Revision)
	require.Equal(t, "97", string(work.Arguments[0].Value))
	require.Equal(t, "90", string(work.Arguments[1].Value))
	pinned, err := r.Pinned(ctx, original.Trigger.Key, work.Revision)
	require.NoError(t, err)
	require.Equal(t, original, pinned)
	require.ErrorIs(t, first.Assign(ctx, tok, assignment(next)), execution.ErrConflict)
	worker := assignment(original)
	require.NoError(t, first.Assign(ctx, tok, worker))
	require.NoError(t, first.Complete(ctx, tok, worker, jsontext.Value("true")))
	key := get(t, first, id).Action.Key
	first.StopClaims()
	_, err = first.Claim(ctx, id.Tenant, 1, time.Minute)
	require.ErrorIs(t, err, execution.ErrStopped)

	// Simulate a restart after result commit, then an executor dying
	// before beginning the send. The same result and key are reused.
	second := store(t, db)
	tok = claim(t, second, id, execution.Apply)
	expire(t, db, tok)
	n, err := second.ReapExpired(ctx, id.Tenant, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	due(t, db, id)
	sender := claim(t, second, id, execution.Apply)
	work, err = second.Work(ctx, sender)
	require.NoError(t, err)
	require.Equal(t, "true", string(work.Result))
	require.Equal(t, *original.Trigger.OnTrue, work.Action.Action)
	require.Equal(t, key, work.Action.Key)
	require.ErrorIs(t, second.BeginAction(ctx, tok, key), execution.ErrConflict)
	require.ErrorIs(t, second.BeginAction(ctx, sender, uuid.New()), execution.ErrConflict)
	require.NoError(t, second.BeginAction(ctx, sender, key))
	require.ErrorIs(t, second.BeginAction(ctx, sender, key), execution.ErrConflict)
	require.ErrorIs(t, second.Cancel(ctx, id, sender.Generation), execution.ErrConflict)
	require.ErrorIs(t, second.Fail(ctx, sender, execution.Assignment{}, execution.Unavailable), execution.ErrConflict)

	// The destination might have accepted this send. Expiry must never
	// give another process permission to repeat it.
	expire(t, db, sender)
	third := store(t, db)
	n, err = third.ReapExpired(ctx, id.Tenant, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	require.ErrorIs(t, second.FinishAction(ctx, sender, key, execution.Confirmed), execution.ErrConflict)
	require.ErrorIs(t, third.Retry(ctx, id, sender.Generation), execution.ErrConflict)
	batch, err := third.Claim(ctx, id.Tenant, 10, time.Minute)
	require.NoError(t, err)
	require.Empty(t, batch)
	got := get(t, third, id)
	require.Equal(t, execution.Uncertain, got.State)
	require.Equal(t, execution.ActionUncertain, got.Action.State)
	recovered, err := third.UncertainWork(ctx, id, sender.Generation, key)
	require.NoError(t, err)
	require.Equal(t, work.Result, recovered.Result)
	require.Equal(t, work.Input, recovered.Input)
	require.Equal(t, work.Arguments, recovered.Arguments)
	foreign := id
	foreign.Tenant = "warehouse-b"
	_, err = third.UncertainWork(ctx, foreign, sender.Generation, key)
	require.ErrorIs(t, err, execution.ErrConflict)
	_, err = third.UncertainWork(ctx, id, sender.Generation-1, key)
	require.ErrorIs(t, err, execution.ErrConflict)
	_, err = third.UncertainWork(ctx, id, sender.Generation, uuid.New())
	require.ErrorIs(t, err, execution.ErrConflict)
	require.ErrorIs(t, third.BeginAction(ctx, sender, key), execution.ErrConflict)
	require.ErrorIs(t, third.Reconcile(ctx, id, sender.Generation, uuid.New(), execution.Confirmed), execution.ErrConflict)
	require.ErrorIs(t, third.Reconcile(ctx, id, tok.Generation, key, execution.Confirmed), execution.ErrConflict)
	require.NoError(t, third.Reconcile(ctx, id, sender.Generation, key, execution.Confirmed))
	_, err = third.UncertainWork(ctx, id, sender.Generation, key)
	require.ErrorIs(t, err, execution.ErrConflict)
	got = get(t, third, id)
	require.Equal(t, execution.Succeeded, got.State)
	require.Equal(t, execution.ActionConfirmed, got.Action.State)
	require.Equal(t, key, got.Action.Key)
}

func TestDeliveryEvidenceAndExplicitRetry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, s, id := setup(t)
	runs := store(t, db)
	tok, key := apply(t, runs, s, id)
	require.ErrorIs(t, runs.FinishAction(ctx, tok, key, execution.Confirmed), execution.ErrConflict)
	require.NoError(t, runs.BeginAction(ctx, tok, key))
	require.NoError(t, runs.FinishAction(ctx, tok, key, execution.Unknown))
	require.ErrorIs(t, runs.Reconcile(ctx, id, tok.Generation, key, execution.Unknown), execution.ErrInvalid)
	require.NoError(t, runs.Reconcile(ctx, id, tok.Generation, key, execution.NotSent))
	require.ErrorIs(t, runs.Retry(ctx, execution.RunID{Tenant: "other", ID: id.ID}, tok.Generation), execution.ErrConflict)
	require.NoError(t, runs.Retry(ctx, id, tok.Generation))
	require.ErrorIs(t, runs.Retry(ctx, id, tok.Generation), execution.ErrConflict)
	next := claim(t, runs, id, execution.Apply)
	require.NoError(t, runs.BeginAction(ctx, next, key))
	require.NoError(t, runs.FinishAction(ctx, next, key, execution.NotSent))
	require.Equal(t, execution.Retryable, get(t, runs, id).State)
	due(t, db, id)
	next = claim(t, runs, id, execution.Apply)
	require.NoError(t, runs.BeginAction(ctx, next, key))
	require.NoError(t, runs.FinishAction(ctx, next, key, execution.Confirmed))
	got := get(t, runs, id)
	require.Equal(t, execution.Succeeded, got.State)
	require.Equal(t, execution.ActionConfirmed, got.Action.State)
	require.Equal(t, key, got.Action.Key)
	require.ErrorIs(t, runs.Retry(ctx, id, next.Generation), execution.ErrConflict)
}

func TestRetryLimitAndCancellation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, s, id := setup(t)
	runs := store(t, db)
	for i := 1; i <= execution.MaxAttempts; i++ {
		tok := claim(t, runs, id, execution.Compute)
		require.NoError(t, runs.Fail(ctx, tok, execution.Assignment{}, execution.Unavailable))
		got := get(t, runs, id)
		if i == execution.MaxAttempts {
			require.Equal(t, execution.Failed, got.State)
			require.Nil(t, got.DueAt)
			require.NoError(t, runs.Retry(ctx, id, tok.Generation))

			break
		}
		require.Equal(t, execution.Retryable, got.State)
		previous, err := runs.Attempts(ctx, id, tok.Generation-1, 1)
		require.NoError(t, err)
		require.Len(t, previous, 1)
		delay := got.DueAt.Sub(*previous[0].FinishedAt)
		maxDelay := time.Second << i
		require.GreaterOrEqual(t, delay, maxDelay/2)
		require.Less(t, delay, maxDelay+time.Second)
		due(t, db, id)
	}
	tok := claim(t, runs, id, execution.Compute)
	w := assignment(s)
	require.NoError(t, runs.Assign(ctx, tok, w))
	require.ErrorIs(t, runs.Cancel(ctx, id, tok.Generation-1), execution.ErrConflict)
	require.NoError(t, runs.Cancel(ctx, id, tok.Generation))
	require.ErrorIs(t, runs.Complete(ctx, tok, w, jsontext.Value("true")), execution.ErrConflict)
	require.ErrorIs(t, runs.Retry(ctx, id, tok.Generation), execution.ErrConflict)
	require.Equal(t, execution.Canceled, get(t, runs, id).State)
}

func TestPausePreventsNewIntents(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, s, id := setup(t)
	runs := store(t, db)
	key := s.Trigger.Key
	reg := registry(t, db, catalog{key: approval(s)}, ready)
	status, err := reg.Status(ctx, key)
	require.NoError(t, err)
	tok := claim(t, runs, id, execution.Compute)
	st, err := reg.SetLifecycle(ctx, key, status.Generation, execution.Paused)
	require.NoError(t, err)
	worker := assignment(s)
	require.ErrorIs(t, runs.Assign(ctx, tok, worker), execution.ErrInactive)
	st, err = reg.SetLifecycle(ctx, key, st.Generation, execution.Active)
	require.NoError(t, err)
	require.NoError(t, runs.Assign(ctx, tok, worker))
	require.NoError(t, runs.Complete(ctx, tok, worker, jsontext.Value("true")))
	action := claim(t, runs, id, execution.Apply)
	_, err = reg.SetLifecycle(ctx, key, st.Generation, execution.Retired)
	require.NoError(t, err)
	require.ErrorIs(t, runs.BeginAction(ctx, action, get(t, runs, id).Action.Key), execution.ErrInactive)
	require.NoError(t, runs.Cancel(ctx, id, action.Generation))
	got := get(t, runs, id)
	require.Equal(t, execution.ActionCanceled, got.Action.State)
}

func TestBoundedHistoryAndRetention(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, s, id := setup(t)
	runs := store(t, db)
	tok, key := apply(t, runs, s, id)
	require.NoError(t, runs.BeginAction(ctx, tok, key))
	require.NoError(t, runs.FinishAction(ctx, tok, key, execution.Unknown))
	in := event(s)
	for _, name := range []string{"one", "two", "three"} {
		in.EventID = name
		_, err := runs.Accept(ctx, in, []string{s.Trigger.TriggerID})
		require.NoError(t, err)
	}
	_, err := runs.Claim(ctx, id.Tenant, execution.MaxBatch+1, time.Minute)
	require.ErrorIs(t, err, execution.ErrInvalid)
	_, err = runs.Claim(ctx, id.Tenant, 1, execution.MaxLease+time.Second)
	require.ErrorIs(t, err, execution.ErrInvalid)
	batch, err := runs.Claim(ctx, id.Tenant, 2, time.Minute)
	require.NoError(t, err)
	require.Len(t, batch, 2)
	for _, c := range batch {
		require.NoError(t, runs.Assign(ctx, c.Token, assignment(s)))
		require.NoError(t, runs.Complete(ctx, c.Token, assignment(s), jsontext.Value("false")))
		require.Nil(t, get(t, runs, c.RunID).Action)
	}
	h := execution.History{Limit: 1, TriggerID: s.Trigger.TriggerID, State: execution.Succeeded}
	seen := map[uuid.UUID]bool{}
	for range 2 {
		page, err := runs.List(ctx, id.Tenant, h)
		require.NoError(t, err)
		require.Len(t, page, 1)
		require.False(t, seen[page[0].ID])
		seen[page[0].ID] = true
		h.Before = &execution.Cursor{CreatedAt: page[0].CreatedAt, ID: page[0].ID}
	}
	page, err := runs.List(ctx, id.Tenant, h)
	require.NoError(t, err)
	require.Empty(t, page)
	n, err := runs.Cleanup(ctx, id.Tenant, 10)
	require.NoError(t, err)
	require.Zero(t, n)
	_, err = db.ExecContext(ctx, `UPDATE execution_receipts SET accepted_at = accepted_at - interval '60 days',
		purge_after = purge_after - interval '31 days'`)
	require.NoError(t, err)
	n, err = runs.Cleanup(ctx, "other", 5)
	require.NoError(t, err)
	require.Zero(t, n)
	for range 2 {
		n, err := runs.Cleanup(ctx, id.Tenant, 1)
		require.NoError(t, err)
		require.Equal(t, int64(1), n)
	}
	n, err = runs.Cleanup(ctx, id.Tenant, 1)
	require.NoError(t, err)
	require.Zero(t, n)
	got, err := runs.Accept(ctx, event(s), nil)
	require.NoError(t, err)
	require.True(t, got.Duplicate)
	require.Equal(t, key, get(t, runs, id).Action.Key)
	page, err = runs.List(ctx, id.Tenant, execution.History{Limit: 5})
	require.NoError(t, err)
	require.Len(t, page, 2)
	for _, c := range batch {
		_, err := runs.Get(ctx, c.RunID)
		require.ErrorIs(t, err, execution.ErrNotFound)
	}
}

func TestSkipLocked(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, _, id := setup(t)
	runs := store(t, db)
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, "SELECT run_id FROM execution_runs FOR UPDATE")
	require.NoError(t, err)
	batch, err := runs.Claim(ctx, id.Tenant, 1, time.Minute)
	require.NoError(t, err)
	require.Empty(t, batch)
}

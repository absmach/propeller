package runner

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func database(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("PROPELLER_EXECUTION_TEST_DSN")
	if dsn == "" {
		t.Skip("set PROPELLER_EXECUTION_TEST_DSN for isolated PostgreSQL tests")
	}
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	schema := "runner_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	cfg.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_, err := db.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE")
		require.NoError(t, err)
	})
	require.NoError(t, execution.Migrate(t.Context(), db))

	return db
}

func publish(t *testing.T, reg execution.Registry, cfg config) execution.Snapshot {
	t.Helper()
	g := cfg.Tenants[0].Approvals[0]
	s := execution.Snapshot{TaskID: g.TaskID, Function: g.Function, Trigger: execution.Trigger{
		Tenant: cfg.Tenants[0].ID, TriggerID: g.TriggerID, FunctionVersion: g.Function.ID, Revision: 1, Source: g.Source,
		RunAs: g.RunAs, OnTrue: &g.Actions[0], Inputs: map[string]execution.Mapping{
			"reading": {From: "event.value"}, "limit": {Value: []byte("1")},
		},
	}}
	st, err := reg.Save(t.Context(), s.Trigger.Key, 0, s)
	require.NoError(t, err)
	_, err = reg.Activate(t.Context(), s.Trigger.Key, st.Generation, 1)
	require.NoError(t, err)

	return s
}

func accept(t *testing.T, store execution.Store, s execution.Snapshot, event string) execution.RunID {
	t.Helper()
	rec, err := store.Accept(t.Context(), execution.Input{
		Tenant: s.Trigger.Tenant, Source: s.Trigger.Source, EventID: event, Actor: "origin", EventTime: time.Unix(1000, 0),
		Payload: []byte(`{"value":2}`),
	}, []string{s.Trigger.TriggerID})
	require.NoError(t, err)
	require.Len(t, rec.Runs, 1)

	return rec.Runs[0]
}

func start(t *testing.T, r *Runner) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- r.Start(ctx) }()
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-done:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(5 * time.Second):
			t.Fatal("runner did not stop")
		}
	})
	t.Cleanup(stop)

	return stop
}

func waitFor(t *testing.T, store execution.Store, id execution.RunID, state execution.RunState) execution.Run {
	t.Helper()
	var run execution.Run
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		v, err := store.Get(t.Context(), id)
		require.NoError(c, err)
		require.Equal(c, state, v.State)
		run = v
	}, 5*time.Second, 10*time.Millisecond)

	return run
}

type ready struct{}

func (ready) Check(_ context.Context, _, task string, fn execution.FunctionVersion) (execution.Confirmation, error) {
	return execution.Confirmation{Ready: true, TaskID: task, Digest: fn.Digest, Export: fn.Export, Pool: fn.Pool, InterfaceVersion: fn.InterfaceVersion}, nil
}

type offlineRegistry struct{ execution.Registry }

func (offlineRegistry) Pinned(context.Context, execution.Key, int64) (execution.Snapshot, error) {
	return execution.Snapshot{}, execution.ErrNotReady
}

func TestCompetingRunnersAndRecovery(t *testing.T) {
	t.Parallel()
	ctx, db, dir := t.Context(), database(t), t.TempDir()
	cfg, _ := fixture(t, dir, []byte("component"))
	path := save(t, dir, cfg)
	d, err := load(path)
	require.NoError(t, err)
	reg, err := execution.NewPostgresRegistry(db, d.catalog, ready{})
	require.NoError(t, err)
	s := publish(t, reg, cfg)
	store, err := execution.NewPostgresStore(db)
	require.NoError(t, err)

	// Prepare a real pending action and abandon a second computation after
	// assignment. No live worker is required for denial or lease recovery.
	applyID := accept(t, store, s, "apply")
	worker := execution.Assignment{WorkerID: "worker-1", TaskID: s.TaskID, Digest: s.Function.Digest}
	claim := func() execution.Claim {
		cs, err := store.Claim(ctx, s.Trigger.Tenant, 1, time.Minute)
		require.NoError(t, err)
		require.Len(t, cs, 1)
		require.NoError(t, store.Assign(ctx, cs[0].Token, worker))

		return cs[0]
	}
	initial := claim()
	recoverID := accept(t, store, s, "recompute")
	abandoned := claim()
	require.NoError(t, store.Complete(ctx, initial.Token, worker, []byte("true")))
	expire := func(id execution.RunID) {
		_, err := db.ExecContext(ctx, "UPDATE execution_runs SET lease_until=clock_timestamp() WHERE tenant=$1 AND run_id=$2", id.Tenant, id.ID)
		require.NoError(t, err)
	}
	expire(recoverID)
	var calls, checks atomic.Int32
	authorize := func(context.Context, execution.Run, string) error {
		checks.Add(1)

		return errors.New("private policy failure")
	}
	sent := make(chan struct{}, 2)
	process := func(ctx context.Context, c execution.Claim) error {
		calls.Add(1)
		w, err := store.Work(ctx, c.Token)
		if err != nil {
			return err
		}
		if err := store.BeginAction(ctx, c.Token, w.Action.Key); err != nil {
			return err
		}
		sent <- struct{}{}

		return errors.New("private transport failure")
	}
	run := func() func() {
		q, err := execution.NewPostgresStore(db)
		require.NoError(t, err)
		r, err := New(db, q, path, authorize, process)
		require.NoError(t, err)

		return start(t, r)
	}
	first, second := run(), run()
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("missing send intent")
	}
	recovered := waitFor(t, store, recoverID, execution.Retryable)
	require.Equal(t, "reply_unknown", recovered.Reason)
	first()
	second()
	pending, err := store.Get(ctx, applyID)
	require.NoError(t, err)
	require.Equal(t, execution.ActionSending, pending.Action.State)
	expire(applyID)
	_, err = db.ExecContext(ctx, "UPDATE execution_runs SET due_at=clock_timestamp() WHERE tenant=$1 AND run_id=$2", recoverID.Tenant, recoverID.ID)
	require.NoError(t, err)
	stop := run()
	uncertain := waitFor(t, store, applyID, execution.Uncertain)
	require.Equal(t, pending.Action.Key, uncertain.Action.Key)
	require.ErrorIs(t, store.Retry(ctx, applyID, uncertain.Generation), execution.ErrConflict)
	denied := waitFor(t, store, recoverID, execution.Failed)
	require.Equal(t, "denied", denied.Reason)
	require.Greater(t, denied.Generation, abandoned.Generation)
	require.ErrorIs(t, store.Complete(ctx, abandoned.Token, worker, []byte("true")), execution.ErrConflict)
	stop()
	require.Equal(t, int32(1), calls.Load())
	require.Equal(t, int32(1), checks.Load())

	// The original publication remains in storage. Removing a reviewed
	// output prevents both placement and handoff of an already pending action.
	queued := accept(t, store, s, "queued")
	prepared := claim()
	require.NoError(t, store.Complete(ctx, prepared.Token, worker, []byte("true")))
	// A read outage is not evidence of revocation. The pending action
	// survives until lease recovery and can then be checked under new grants.
	batch, err := store.Claim(ctx, s.Trigger.Tenant, 1, time.Minute)
	require.NoError(t, err)
	require.Len(t, batch, 1)
	outage := reviewed{offlineRegistry{}, d.catalog}
	require.ErrorIs(t, outage.checkAction(ctx, store, batch[0]), execution.ErrNotReady)
	expire(queued)
	_, err = store.ReapExpired(ctx, s.Trigger.Tenant, 1)
	require.NoError(t, err)
	require.Equal(t, execution.ActionPending, waitFor(t, store, queued, execution.Retryable).Action.State)
	_, err = db.ExecContext(ctx, "UPDATE execution_runs SET due_at=clock_timestamp() WHERE tenant=$1 AND run_id=$2", queued.Tenant, queued.ID)
	require.NoError(t, err)
	cfg.Tenants[0].Approvals[0].Actions = []execution.Action{}
	save(t, dir, cfg)
	removed := accept(t, store, s, "removed")
	stop = run()
	require.Equal(t, "denied", waitFor(t, store, removed, execution.Failed).Reason)
	withdrawn := waitFor(t, store, queued, execution.Failed)
	require.Equal(t, "denied", withdrawn.Reason)
	require.Equal(t, execution.ActionFailed, withdrawn.Action.State)
	stop()
	require.Equal(t, int32(1), checks.Load())
	require.Equal(t, int32(1), calls.Load())
}

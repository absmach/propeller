//nolint:testpackage // Exercise generation races between observation and commit.
package atomsource

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
)

type catalog map[execution.Key]execution.Approval

func (c catalog) Lookup(_ context.Context, k execution.Key, _ string) (execution.Approval, error) {
	return c[k], nil
}

type ready struct{ before func(context.Context) }

func (r ready) Check(ctx context.Context, _, task string, f execution.FunctionVersion) (execution.Confirmation, error) {
	if r.before != nil {
		r.before(ctx)
	}

	return execution.Confirmation{Ready: true, TaskID: task, Digest: f.Digest, Export: f.Export, InterfaceVersion: f.InterfaceVersion, Pool: f.Pool}, nil
}

func allow(s execution.Snapshot) execution.Approval {
	t := s.Trigger

	return execution.Approval{
		Key: t.Key, TaskID: s.TaskID, Function: s.Function, Source: t.Source, RunAs: t.RunAs,
		Fields:  map[string]execution.ValueType{"event.temperature": execution.F64, "event.unit": execution.String},
		Actions: []execution.Action{*t.OnTrue},
	}
}

func database(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("PROPELLER_EXECUTION_TEST_DSN")
	if dsn == "" {
		t.Skip("set PROPELLER_EXECUTION_TEST_DSN for PostgreSQL tests")
	}
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	schema := "source_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	cfg.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := db.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE")
		require.NoError(t, err)
	})
	require.NoError(t, execution.Migrate(t.Context(), db))

	return db
}

// Storage tests supply synthetic observations directly. Use the same
// PostgreSQL clock as the real pre-hydration generation read.
func (s *Service) publish(ctx context.Context, m mapping, generation int64, o observation) error {
	var observedAt time.Time
	if err := s.db.QueryRowContext(ctx, "SELECT clock_timestamp()").Scan(&observedAt); err != nil {
		return err
	}

	return s.commitObservation(ctx, m, generation, observedAt, o)
}

func example(t *testing.T) execution.Snapshot {
	t.Helper()
	data, err := os.ReadFile("../../pkg/execution/example.json")
	require.NoError(t, err)
	snap, err := execution.DecodeSnapshot(data)
	require.NoError(t, err)
	snap.Trigger.Tenant = uuid.NewString()

	return snap
}

func TestEnvelope(t *testing.T) {
	t.Parallel()
	m := mapping{Tenant: uuid.NewString(), Model: "Setting", Rule: &rule{ID: uuid.NewString()}}
	cfg := config{Exchange: "changes", RoutingKey: "atom.change", Mappings: []mapping{m}}
	e := event{
		Schema: 1, ID: uuid.NewString(), Source: "atom", Kind: "app_record", Target: m.Rule.ID, Tenant: m.Tenant,
		Actor: uuid.NewString(), Outcome: "allow", Name: created, At: time.Now(),
	}
	e.Details.Model = m.Model
	d := amqp.Delivery{Exchange: cfg.Exchange, RoutingKey: cfg.RoutingKey, ContentType: "application/json", DeliveryMode: 2}
	for _, edit := range []func(*event){
		func(e *event) { e.Source = "foreign" }, func(e *event) { e.Outcome = "deny" }, func(e *event) { e.Kind = "other" },
		func(e *event) { e.Schema++ }, func(e *event) { e.Name = "app.record.read" }, func(e *event) { e.Details.Model = "Other" },
		func(e *event) { e.Actor = "" }, func(e *event) { e.Tenant = uuid.NewString() }, func(e *event) { e.Target = uuid.NewString() },
		func(e *event) { e.ID = "" }, func(e *event) { e.At = time.Time{} },
	} {
		invalid := e
		edit(&invalid)
		d.Body, _ = json.Marshal(invalid)
		_, _, ok := cfg.route(d)
		require.False(t, ok)
	}
	for _, op := range []string{created, "app.record.update", "app.record.delete"} {
		e.Name = op
		d.Body, _ = json.Marshal(e)
		_, _, ok := cfg.route(d)
		require.True(t, ok)
	}
	d.Exchange = ""
	_, _, ok := cfg.route(d)
	require.False(t, ok)
	m.Rule = nil
	m.Command = &command{}
	cfg.Mappings = []mapping{m}
	d.Exchange = cfg.Exchange
	e.Name = "app.record.update"
	d.Body, _ = json.Marshal(e)
	_, _, ok = cfg.route(d)
	require.False(t, ok, "status feedback must be ignored")
}

func TestSourceFences(t *testing.T) {
	t.Parallel()
	ctx, db, snap := t.Context(), database(t), example(t)
	key := snap.Trigger.Key
	registry, err := execution.NewPostgresRegistry(db, catalog{key: allow(snap)}, ready{})
	require.NoError(t, err)
	svc := Service{db: db, registry: registry, log: slog.Default()}
	m := mapping{Key: key, Binding: "rules", Model: "Setting", Rule: &rule{ID: uuid.NewString()}}
	svc.cfg.Mappings = []mapping{m}
	require.NoError(t, svc.Reserve(ctx))
	require.NoError(t, svc.Reserve(ctx))
	_, err = registry.Active(ctx, key)
	require.ErrorIs(t, err, execution.ErrInactive)
	_, err = registry.Save(ctx, key, 0, snap)
	require.ErrorIs(t, err, execution.ErrConflict)
	install, err := registry.PrepareAtom(ctx, snap)
	require.NoError(t, err)
	obs := observation{snapshot: snap, revision: 7, install: install}
	svc.cfg.Interval = 1
	var now, until time.Time
	require.NoError(t, db.QueryRowContext(ctx, "SELECT clock_timestamp()").Scan(&now))
	require.ErrorIs(t, svc.commitObservation(ctx, m, 0, now.Add(-time.Hour), obs), errExpiredObservation)
	_, err = registry.Status(ctx, key)
	require.ErrorIs(t, err, execution.ErrNotFound)
	require.NoError(t, svc.commitObservation(ctx, m, 0, now.Add(-5*time.Second), obs))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT atom_until FROM execution_triggers").Scan(&until))
	require.Equal(t, now.Add(28*time.Second), until)
	require.NoError(t, svc.Reserve(ctx))
	require.NoError(t, svc.publish(ctx, m, 1, observation{failure: "unavailable"}))
	require.ErrorIs(t, svc.publish(ctx, m, 1, obs), execution.ErrConflict)
	_, err = registry.Active(ctx, key)
	require.ErrorIs(t, err, execution.ErrInactive)
	state, err := Status(ctx, db, key)
	require.NoError(t, err)
	require.Equal(t, State{DesiredRevision: 7, Failure: "unavailable"}, state)
	st, err := registry.Status(ctx, key)
	require.NoError(t, err)
	_, err = registry.Activate(ctx, key, st.Generation, 7)
	require.ErrorIs(t, err, execution.ErrConflict)
	st, err = registry.SetLifecycle(ctx, key, st.Generation, execution.Paused)
	require.NoError(t, err)
	_, err = registry.SetLifecycle(ctx, key, st.Generation, execution.Active)
	require.ErrorIs(t, err, execution.ErrConflict)
	require.NoError(t, svc.publish(ctx, m, 2, obs))
	_, err = registry.Active(ctx, key)
	require.ErrorIs(t, err, execution.ErrInactive)
	st, err = registry.Status(ctx, key)
	require.NoError(t, err)
	st, err = registry.SetLifecycle(ctx, key, st.Generation, execution.Active)
	require.NoError(t, err)
	st, err = registry.SetLifecycle(ctx, key, st.Generation, execution.Paused)
	require.NoError(t, err)
	expireDuringWait(t, db, nil, func() { _, err = registry.SetLifecycle(ctx, key, st.Generation, execution.Active) })
	require.ErrorIs(t, err, execution.ErrConflict)
	st, err = registry.Status(ctx, key)
	require.NoError(t, err)
	require.Equal(t, execution.Paused, st.Lifecycle)
	_, err = registry.Active(ctx, key)
	require.ErrorIs(t, err, execution.ErrInactive)
	state, err = Status(ctx, db, key)
	require.NoError(t, err)
	require.Equal(t, "expired", state.Failure)
}

func TestPreexistingBinding(t *testing.T) {
	t.Parallel()
	ctx, db, snap := t.Context(), database(t), example(t)
	key := snap.Trigger.Key
	reg, err := execution.NewPostgresRegistry(db, catalog{key: allow(snap)}, ready{})
	require.NoError(t, err)
	st, err := reg.Save(ctx, key, 0, snap)
	require.NoError(t, err)
	_, err = reg.Activate(ctx, key, st.Generation, 7)
	require.NoError(t, err)
	svc := Service{db: db, registry: reg}
	svc.cfg.Mappings = []mapping{{Key: key, Rule: &rule{ID: uuid.NewString()}}}
	require.NoError(t, svc.Reserve(ctx))
	first, err := reg.Status(ctx, key)
	require.NoError(t, err)
	require.NoError(t, svc.Reserve(ctx))
	again, err := reg.Status(ctx, key)
	require.NoError(t, err)
	require.Equal(t, first, again)
	state, err := Status(ctx, db, key)
	require.NoError(t, err)
	require.Equal(t, "conflict", state.Failure)
	_, err = reg.Active(ctx, key)
	require.ErrorIs(t, err, execution.ErrInactive)
}

func TestSourceHoldFencesDispatchAndEffects(t *testing.T) {
	t.Parallel()
	ctx, db, snap := t.Context(), database(t), example(t)
	key := snap.Trigger.Key
	reg, err := execution.NewPostgresRegistry(db, catalog{key: allow(snap)}, ready{})
	require.NoError(t, err)
	svc := Service{db: db, registry: reg}
	m := mapping{Key: key, Rule: &rule{ID: uuid.NewString()}}
	require.NoError(t, svc.register(ctx, m))
	install, err := reg.PrepareAtom(ctx, snap)
	require.NoError(t, err)
	require.NoError(t, svc.publish(ctx, m, 0, observation{snapshot: snap, revision: 7, install: install}))
	store, err := execution.NewPostgresStore(db)
	require.NoError(t, err)
	in := execution.Input{Tenant: key.Tenant, Actor: "actor", Source: snap.Trigger.Source, EventTime: time.Now(), Payload: []byte(`{"unit":"C","temperature":97}`)}
	for range 2 {
		in.EventID = uuid.NewString()
		r, err := store.Accept(ctx, in, []string{key.TriggerID})
		require.NoError(t, err)
		require.Len(t, r.Runs, 1)
	}
	batch, err := store.Claim(ctx, key.Tenant, 2, time.Minute)
	require.NoError(t, err)
	require.Len(t, batch, 2)
	worker := execution.Assignment{WorkerID: "worker", TaskID: snap.TaskID, Digest: snap.Function.Digest}
	require.NoError(t, store.Assign(ctx, batch[0].Token, worker))
	require.NoError(t, store.Complete(ctx, batch[0].Token, worker, []byte("true")))
	effects, err := store.Claim(ctx, key.Tenant, 1, time.Minute)
	require.NoError(t, err)
	require.Len(t, effects, 1)
	run, err := store.Get(ctx, effects[0].RunID)
	require.NoError(t, err)
	require.NotNil(t, run.Action)
	in.EventID = uuid.NewString()
	var delayed execution.Receipt
	var assignErr, sendErr, activeErr, acceptErr error
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	expireDuringWait(t, db, nil,
		func() { assignErr = store.Assign(ctx, batch[1].Token, worker) },
		func() { sendErr = store.BeginAction(ctx, effects[0].Token, run.Action.Key) },
		func() { _, activeErr = execution.ActiveInTx(ctx, tx, key) },
		func() { delayed, acceptErr = store.Accept(ctx, in, []string{key.TriggerID}) })
	require.NoError(t, tx.Rollback())
	require.ErrorIs(t, assignErr, execution.ErrInactive)
	require.ErrorIs(t, sendErr, execution.ErrInactive)
	require.ErrorIs(t, activeErr, execution.ErrInactive)
	require.NoError(t, acceptErr)
	require.NotEqual(t, uuid.Nil, delayed.ID)
	require.Empty(t, delayed.Runs)
	var dispatched int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM execution_attempts
 WHERE finished_at IS NULL AND dispatched_at IS NOT NULL`).Scan(&dispatched))
	require.Zero(t, dispatched)
	// Restore the lease before testing an independent invalidation.
	require.NoError(t, svc.publish(ctx, m, 1, observation{snapshot: snap, revision: 7, install: install}))
	require.NoError(t, svc.publish(ctx, m, 2, observation{revision: 8, failure: invalid}))
	require.ErrorIs(t, store.Assign(ctx, batch[1].Token, worker), execution.ErrInactive)
	require.ErrorIs(t, store.BeginAction(ctx, effects[0].Token, run.Action.Key), execution.ErrInactive)
	in.EventID = uuid.NewString()
	receipt, err := store.Accept(ctx, in, []string{key.TriggerID})
	require.NoError(t, err)
	require.Empty(t, receipt.Runs)
}

func TestConfigTrust(t *testing.T) {
	t.Parallel()
	path := t.TempDir() + "/url"
	c := config{URLFile: path}
	for _, bad := range []string{"amqp://user:pw@outside", "amqps://outside", "amqps://user:pw@outside/?verify=false", "amqp://guest@127.0.0.1"} {
		require.NoError(t, os.WriteFile(path, []byte(bad), 0o600))
		_, err := c.broker()
		require.ErrorIs(t, err, errConfig)
	}
	require.NoError(t, os.WriteFile(path, []byte("amqps://user:pw@broker/%2f"), 0o600))
	_, err := c.broker()
	require.NoError(t, err)
	m := mapping{Tenant: uuid.NewString(), TriggerID: "command", Binding: "jobs", Actor: "creator", Model: "Job", Command: &command{Key: "request", State: "status", Pending: "new"}}
	c.Mappings = []mapping{m, m}
	require.ErrorIs(t, c.validate(path), errConfig)
	svc := Service{cfg: c}
	require.Equal(t, []string{m.Tenant}, svc.Tenants())
}

// Assert that every operation is actually blocked before expiry. Release
// the row only after the database clock crosses the lease boundary.
func expireDuringWait(t *testing.T, db *sql.DB, blocked func(), ops ...func()) {
	t.Helper()
	ctx := t.Context()
	_, err := db.ExecContext(ctx, `UPDATE execution_triggers SET atom_until=clock_timestamp()+interval '1 second'`)
	require.NoError(t, err)
	guard, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer func() { _ = guard.Rollback() }()
	var pid int
	require.NoError(t, guard.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM execution_triggers FOR UPDATE`).Scan(&pid))
	for _, op := range ops {
		wg.Go(op)
	}
	require.Eventually(t, func() bool {
		var count int

		return db.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity CROSS JOIN execution_triggers
 WHERE $1=ANY(pg_blocking_pids(pid)) AND query_start < atom_until`, pid).Scan(&count) == nil && count == len(ops)
	}, 2*time.Second, 10*time.Millisecond)
	if blocked != nil {
		blocked()
	}
	require.Eventually(t, func() bool {
		var expired bool

		return db.QueryRowContext(ctx, `SELECT clock_timestamp()>=atom_until FROM execution_triggers`).Scan(&expired) == nil && expired
	}, 2*time.Second, 10*time.Millisecond)
	require.NoError(t, guard.Commit())
}

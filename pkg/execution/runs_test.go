package execution_test

import (
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/storage"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	migrate "github.com/rubenv/sql-migrate"
	"github.com/stretchr/testify/require"
)

func store(t *testing.T, db *sql.DB) *execution.PostgresStore {
	t.Helper()
	s, err := execution.NewPostgresStore(db)
	require.NoError(t, err)

	return s
}

func event(s execution.Snapshot) execution.Input {
	return execution.Input{
		Tenant: s.Trigger.Tenant, Source: s.Trigger.Source, Actor: "device-12", EventID: "stream:0:123",
		EventTime: time.Date(2026, 1, 2, 9, 15, 0, 0, time.UTC), TraceID: "trace-12",
		Payload: jsontext.Value(`{"temperature":97,"unit":"C"}`),
	}
}

func setup(t *testing.T) (*sql.DB, execution.Snapshot, execution.RunID) {
	t.Helper()
	db, s := database(t), example(t)
	r := registry(t, db, catalog{s.Trigger.Key: approval(s)}, ready)
	publish(t, r, 0, s)
	got, err := store(t, db).Accept(t.Context(), event(s), []string{s.Trigger.TriggerID})
	require.NoError(t, err)
	require.Len(t, got.Runs, 1)

	return db, s, got.Runs[0]
}

func assignment(s execution.Snapshot) execution.Assignment {
	return execution.Assignment{WorkerID: "worker-1", TaskID: s.TaskID, Digest: s.Function.Digest}
}

func claim(t *testing.T, runs execution.Store, id execution.RunID, stage execution.Stage) execution.Token {
	t.Helper()
	got, err := runs.Claim(t.Context(), id.Tenant, 1, time.Minute)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, id, got[0].RunID)
	require.Equal(t, stage, got[0].Stage)
	require.NotEqual(t, uuid.Nil, got[0].AttemptID)

	return got[0].Token
}

func get(t *testing.T, runs execution.Store, id execution.RunID) execution.Run {
	t.Helper()
	r, err := runs.Get(t.Context(), id)
	require.NoError(t, err)

	return r
}

func expire(t *testing.T, db *sql.DB, tok execution.Token) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `UPDATE execution_runs SET lease_until = clock_timestamp() - interval '1 second'
		WHERE tenant = $1 AND run_id = $2 AND generation = $3`, tok.Tenant, tok.ID, tok.Generation)
	require.NoError(t, err)
}

func due(t *testing.T, db *sql.DB, id execution.RunID) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `UPDATE execution_runs SET due_at = clock_timestamp()
		WHERE tenant = $1 AND run_id = $2`, id.Tenant, id.ID)
	require.NoError(t, err)
}

func TestStorageOptIn(t *testing.T) {
	t.Parallel()
	for _, backend := range []string{"memory", "sqlite", "badger", "other"} {
		_, err := storage.NewRepositories(storage.Config{Type: backend, DurableExecution: true})
		require.ErrorContains(t, err, "requires MANAGER_STORAGE_TYPE=postgres")
	}
	repos, err := storage.NewRepositories(storage.Config{Type: "memory"})
	require.NoError(t, err)
	require.Nil(t, repos.Execution)
	require.Nil(t, repos.ExecutionDB)
	require.NotNil(t, repos.Tasks)
	_, err = execution.NewPostgresStore(nil)
	require.ErrorIs(t, err, execution.ErrInvalid)
}

func TestRegistryOnlyUpgrade(t *testing.T) {
	t.Parallel()
	ctx, db, s := t.Context(), emptySchema(t), example(t)
	set := migrate.MigrationSet{TableName: "execution_migrations"}
	n, err := set.ExecMaxContext(ctx, db, "postgres", &migrate.FileMigrationSource{Dir: "migrations"}, migrate.Up, 1)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	r := registry(t, db, catalog{s.Trigger.Key: approval(s)}, ready)
	publish(t, r, 0, s)
	// A failure in the middle of 002 must leave the ledger and schema
	// at 001, so a corrected restart can safely resume the upgrade.
	_, err = db.ExecContext(ctx, "CREATE TABLE execution_runs (blocking_column integer)")
	require.NoError(t, err)
	require.Error(t, execution.Migrate(ctx, db))
	var partial bool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT to_regclass('execution_receipts') IS NOT NULL").Scan(&partial))
	require.False(t, partial)
	_, err = db.ExecContext(ctx, "DROP TABLE execution_runs")
	require.NoError(t, err)
	require.NoError(t, execution.Migrate(ctx, db))
	require.NoError(t, execution.Migrate(ctx, db))
	got, err := store(t, db).Accept(ctx, event(s), []string{s.Trigger.TriggerID})
	require.NoError(t, err)
	require.Len(t, got.Runs, 1)
}

func TestConcurrentAcceptanceAndScopes(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), database(t)
	a, b, other := example(t), example(t), example(t)
	b.Trigger.TriggerID = "rule-b"
	other.Trigger.Tenant = "warehouse-b"
	r := registry(t, db, catalog{
		a.Trigger.Key: approval(a), b.Trigger.Key: approval(b), other.Trigger.Key: approval(other),
	}, ready)
	st := publish(t, r, 0, a)
	publish(t, r, 0, b)
	publish(t, r, 0, other)
	in := event(a)
	ids := []string{b.Trigger.TriggerID, a.Trigger.TriggerID, b.Trigger.TriggerID}
	type response struct {
		receipt execution.Receipt
		err     error
	}
	start, done := make(chan struct{}), make(chan response, 8)
	for range cap(done) {
		manager := store(t, db)
		go func() {
			<-start
			got, err := manager.Accept(ctx, in, ids)
			done <- response{got, err}
		}()
	}
	close(start)
	var first execution.Receipt
	winners := 0
	for range cap(done) {
		got := <-done
		require.NoError(t, got.err)
		if !got.receipt.Duplicate {
			winners++
		}
		require.Len(t, got.receipt.Runs, 2)
		if first.ID == uuid.Nil {
			first = got.receipt
		}
		require.Equal(t, first.ID, got.receipt.ID)
		require.Equal(t, first.Runs, got.receipt.Runs)
	}
	require.Equal(t, 1, winners)
	runs := store(t, db)
	_, err := r.SetLifecycle(ctx, a.Trigger.Key, st.Generation, execution.Paused)
	require.NoError(t, err)
	in.TraceID = "redelivery"
	got, err := runs.Accept(ctx, in, nil)
	require.NoError(t, err)
	require.True(t, got.Duplicate)
	require.Equal(t, first.Runs, got.Runs)
	for _, edit := range []func(*execution.Input){
		func(i *execution.Input) { i.Actor = "other" },
		func(i *execution.Input) { i.EventTime = i.EventTime.Add(time.Second) },
		func(i *execution.Input) { i.Payload = jsontext.Value(`{"private":"different"}`) },
	} {
		changed := in
		edit(&changed)
		_, err := runs.Accept(ctx, changed, ids)
		require.ErrorIs(t, err, execution.ErrReceiptConflict)
		require.NotContains(t, err.Error(), "private")
	}
	in.Source.Channel = "elsewhere"
	got, err = runs.Accept(ctx, in, ids)
	require.NoError(t, err)
	require.NotEqual(t, first.ID, got.ID)
	require.Empty(t, got.Runs)
	got, err = runs.Accept(ctx, event(other), ids)
	require.NoError(t, err)
	require.Len(t, got.Runs, 1)
	require.NotEqual(t, first.ID, got.ID)
	foreign := execution.RunID{Tenant: other.Trigger.Tenant, ID: first.Runs[0].ID}
	_, err = runs.Get(ctx, foreign)
	require.ErrorIs(t, err, execution.ErrNotFound)
	require.ErrorIs(t, runs.Cancel(ctx, foreign, 0), execution.ErrConflict)
	list, err := runs.List(ctx, a.Trigger.Tenant, execution.History{Limit: 10})
	require.NoError(t, err)
	require.Len(t, list, 2)

	// Closing a sibling must never make an open run eligible for purge.
	for i, run := range first.Runs {
		require.NoError(t, runs.Cancel(ctx, run, 0))
		var open int
		var scheduled bool
		require.NoError(t, db.QueryRowContext(ctx, `SELECT open_runs, purge_after IS NOT NULL
			FROM execution_receipts WHERE tenant = $1 AND receipt_id = $2`, run.Tenant, first.ID).Scan(&open, &scheduled))
		require.Equal(t, 1-i, open)
		require.Equal(t, i == 1, scheduled)
	}
}

func TestTransactionalAcceptance(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, s, _ := setup(t)
	runs := store(t, db)
	in := event(s)
	in.EventID = "next"
	ids := []string{s.Trigger.TriggerID}
	_, err := db.ExecContext(ctx, "CREATE TABLE adapter_offsets (position BIGINT PRIMARY KEY)")
	require.NoError(t, err)
	for _, commit := range []bool{false, true} {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		require.NoError(t, err)
		got, err := execution.AcceptInTx(ctx, tx, in, ids)
		require.NoError(t, err)
		require.False(t, got.Duplicate)
		require.Len(t, got.Runs, 1)
		_, err = tx.ExecContext(ctx, "INSERT INTO adapter_offsets VALUES (2)")
		require.NoError(t, err)
		if commit {
			require.NoError(t, tx.Commit())
		} else {
			require.NoError(t, tx.Rollback())
		}
	}
	got, err := runs.Accept(ctx, in, ids)
	require.NoError(t, err)
	require.True(t, got.Duplicate)
	in.EventID = "invalid"
	in.Payload = nil
	_, err = runs.Accept(ctx, in, ids)
	require.ErrorIs(t, err, execution.ErrInvalid)
	for _, raw := range []string{"null", `{"unit":"C","temperature":"invalid"}`, `{"unit":"C","unit":"F"}`, strings.Repeat(" ", execution.MaxEventBytes+1)} {
		in.Payload = jsontext.Value(raw)
		_, err := runs.Accept(ctx, in, ids)
		require.ErrorIs(t, err, execution.ErrInvalid)
	}
	in.Payload = event(s).Payload
	_, err = runs.Accept(ctx, in, []string{s.Trigger.TriggerID, "z!"})
	require.ErrorIs(t, err, execution.ErrInvalid)
	// Even if an outer transaction commits other bookkeeping, a validation
	// failure on the second candidate must not retain the first match.
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = execution.AcceptInTx(ctx, tx, in, []string{s.Trigger.TriggerID, "z!"})
	require.ErrorIs(t, err, execution.ErrInvalid)
	require.NoError(t, tx.Commit())
	got, err = runs.Accept(ctx, in, ids)
	require.NoError(t, err)
	require.False(t, got.Duplicate)
}

func TestLeaseRaceAndRecovery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, s, id := setup(t)
	a, b := store(t, db), store(t, db)
	type response struct {
		claims []execution.Claim
		err    error
	}
	start, done := make(chan struct{}), make(chan response, 2)
	for _, manager := range []execution.Store{a, b} {
		go func() {
			<-start
			batch, err := manager.Claim(ctx, id.Tenant, 1, time.Minute)
			done <- response{batch, err}
		}()
	}
	close(start)
	claims := make([]execution.Claim, 0, 2)
	for range 2 {
		got := <-done
		require.NoError(t, got.err)
		claims = append(claims, got.claims...)
	}
	require.Len(t, claims, 1)
	old := claims[0].Token
	expire(t, db, old)
	worker := assignment(s)
	require.ErrorIs(t, a.Assign(ctx, old, worker), execution.ErrConflict)
	n, err := b.ReapExpired(ctx, id.Tenant, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	due(t, db, id)
	second := claim(t, b, id, execution.Compute)
	require.Greater(t, second.Generation, old.Generation)
	require.NotEqual(t, second.AttemptID, old.AttemptID)
	require.NoError(t, b.Assign(ctx, second, worker))
	expire(t, db, second)
	truth := jsontext.Value("true")
	require.ErrorIs(t, a.Complete(ctx, second, worker, truth), execution.ErrConflict)
	n, err = a.ReapExpired(ctx, id.Tenant, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	due(t, db, id)
	third := claim(t, a, id, execution.Compute)
	require.ErrorIs(t, b.Complete(ctx, second, worker, truth), execution.ErrConflict)
	require.ErrorIs(t, a.Complete(ctx, third, worker, truth), execution.ErrConflict)
	require.NoError(t, a.Assign(ctx, third, worker))
	require.ErrorIs(t, b.Assign(ctx, third, worker), execution.ErrConflict)
	for _, edit := range []func(*execution.Token, *execution.Assignment){
		func(tok *execution.Token, _ *execution.Assignment) { tok.Tenant = "foreign" },
		func(tok *execution.Token, _ *execution.Assignment) { tok.AttemptID = second.AttemptID },
		func(_ *execution.Token, w *execution.Assignment) { w.WorkerID = "other" },
		func(_ *execution.Token, w *execution.Assignment) { w.TaskID = "other" },
		func(_ *execution.Token, w *execution.Assignment) { w.Digest = "other" },
	} {
		bad, wrong := third, worker
		edit(&bad, &wrong)
		require.ErrorIs(t, b.Complete(ctx, bad, wrong, truth), execution.ErrConflict)
	}
	require.ErrorIs(t, b.Complete(ctx, third, worker, jsontext.Value(`{"url":"private"}`)), execution.ErrInvalid)
	require.NoError(t, b.Complete(ctx, third, worker, truth))
	require.ErrorIs(t, a.Complete(ctx, third, worker, truth), execution.ErrConflict)
	r := get(t, b, id)
	require.Equal(t, execution.Applying, r.State)
	require.NotNil(t, r.Action)
	require.Equal(t, *s.Trigger.OnTrue, r.Action.Action)
	attempts, err := b.Attempts(ctx, id, 0, 5)
	require.NoError(t, err)
	require.Len(t, attempts, 3)
	require.Equal(t, "lease_expired", attempts[0].Outcome)
	require.Equal(t, "reply_unknown", attempts[1].Outcome)
	require.NotNil(t, attempts[2].DispatchedAt)
	require.NotNil(t, attempts[2].FinishedAt)
	current := claim(t, store(t, db), id, execution.Apply)
	work, err := b.Work(ctx, current)
	require.NoError(t, err)
	require.Equal(t, r.Action.Key, work.Action.Key)
	require.Equal(t, truth, work.Result)
	require.JSONEq(t, string(event(s).Payload), string(work.Input.Payload))
	data, err := json.Marshal(work)
	require.NoError(t, err)
	require.NotContains(t, string(data), "temperature")
	require.NotContains(t, string(data), "reading")
}

// The factory accepts separate connection fields. Use only a local test
// socket here, with the new schema as the entire search path on every connection.
func TestPostgresStorageOptIn(t *testing.T) {
	ctx, db := t.Context(), emptySchema(t)
	cfg, err := pgx.ParseConfig(os.Getenv("PROPELLER_EXECUTION_TEST_DSN"))
	require.NoError(t, err)
	if !strings.HasPrefix(cfg.Host, "/") || cfg.Password != "" {
		t.Skip("factory test requires a local passwordless test socket")
	}
	var schema string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT current_schema()").Scan(&schema))
	require.True(t, strings.HasPrefix(schema, "registry_"))
	t.Setenv("PGOPTIONS", "-c search_path="+schema)
	conn := storage.Config{
		Type: "postgres", PostgresHost: cfg.Host, PostgresPort: strconv.Itoa(int(cfg.Port)),
		PostgresDB: cfg.Database, PostgresUser: cfg.User, PostgresPass: "''", PostgresSSLMode: "disable",
	}
	ordinary, err := storage.NewRepositoriesContext(ctx, conn)
	require.NoError(t, err)
	require.Nil(t, ordinary.Execution)
	require.NoError(t, ordinary.Closer.Close())
	var tasks, runs bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT to_regclass('tasks') IS NOT NULL,
		to_regclass('execution_runs') IS NOT NULL`).Scan(&tasks, &runs))
	require.True(t, tasks)
	require.False(t, runs)
	conn.DurableExecution = true
	enabled, err := storage.NewRepositoriesContext(ctx, conn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, enabled.Closer.Close()) })
	require.NotNil(t, enabled.Execution)
	require.NotNil(t, enabled.ExecutionDB)
	page, err := enabled.Execution.List(ctx, "test", execution.History{Limit: 1})
	require.NoError(t, err)
	require.Empty(t, page)
	var actual string
	require.NoError(t, enabled.ExecutionDB.QueryRowContext(ctx, "SELECT current_schema()").Scan(&actual))
	require.Equal(t, schema, actual)
}

// Switching active bindings must not interleave with selection and leave a
// durable, empty receipt when at least one of the two always matched.
func TestAcceptLocksPausedCandidateUntilHandoff(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), database(t)
	a, z := example(t), example(t)
	a.Trigger.TriggerID, z.Trigger.TriggerID = "a", "z"
	r := registry(t, db, catalog{a.Trigger.Key: approval(a), z.Trigger.Key: approval(z)}, ready)
	first, last := publish(t, r, 0, a), publish(t, r, 0, z)
	paused, err := r.SetLifecycle(ctx, a.Trigger.Key, first.Generation, execution.Paused)
	require.NoError(t, err)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	in := event(a)
	ids := []string{"z", "a", "missing"}
	receipt, err := execution.AcceptInTx(ctx, tx, in, ids)
	require.NoError(t, err)
	require.Len(t, receipt.Runs, 1)
	// Probe with a second connection before committing the offset. A resume
	// of the paused candidate must wait just like an edit of the active one.
	for _, id := range []string{"a", "z"} {
		_, err = db.ExecContext(ctx, `SELECT generation FROM execution_triggers
			WHERE tenant = $1 AND trigger_id = $2 FOR UPDATE NOWAIT`, in.Tenant, id)
		var lockErr *pgconn.PgError
		require.ErrorAs(t, err, &lockErr, "candidate %s must remain locked", id)
		require.Equal(t, "55P03", lockErr.Code)
	}
	require.NoError(t, tx.Commit())
	_, err = r.SetLifecycle(ctx, a.Trigger.Key, paused.Generation, execution.Active)
	require.NoError(t, err)
	_, err = r.SetLifecycle(ctx, z.Trigger.Key, last.Generation, execution.Paused)
	require.NoError(t, err)
	queue := store(t, db)
	replay, err := queue.Accept(ctx, in, ids)
	require.NoError(t, err)
	require.True(t, replay.Duplicate)
	require.Equal(t, receipt.Runs, replay.Runs)
	require.Equal(t, "z", get(t, queue, replay.Runs[0]).TriggerID)
	in.EventID = "fresh"
	next, err := queue.Accept(ctx, in, ids)
	require.NoError(t, err)
	require.Len(t, next.Runs, 1)
	require.Equal(t, "a", get(t, queue, next.Runs[0]).TriggerID)
}

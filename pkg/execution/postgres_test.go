package execution_test

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
)

// Each test gets a new empty schema. No writes to the caller's search path.
func emptySchema(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("PROPELLER_EXECUTION_TEST_DSN")
	if dsn == "" {
		t.Skip("set PROPELLER_EXECUTION_TEST_DSN to run the PostgreSQL registry tests")
	}
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	schema := "registry_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	cfg.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := db.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE")
		require.NoError(t, err)
	})

	return db
}

func database(t *testing.T) *sql.DB {
	t.Helper()
	db := emptySchema(t)
	require.NoError(t, execution.Migrate(t.Context(), db))
	require.NoError(t, execution.Migrate(t.Context(), db))

	return db
}

type catalog map[execution.Key]execution.Approval

func (c catalog) Lookup(_ context.Context, key execution.Key, version string) (execution.Approval, error) {
	a, ok := c[key]
	if !ok || a.Function.ID != version {
		return execution.Approval{}, errors.New("private catalog error")
	}

	return a, nil
}

type probe func(context.Context, string, string, execution.FunctionVersion) (execution.Confirmation, error)

func (p probe) Check(ctx context.Context, tenant, taskID string, f execution.FunctionVersion) (execution.Confirmation, error) {
	return p(ctx, tenant, taskID, f)
}

func ready(_ context.Context, _, taskID string, f execution.FunctionVersion) (execution.Confirmation, error) {
	return execution.Confirmation{
		Ready: true, TaskID: taskID, Digest: f.Digest, Export: f.Export, InterfaceVersion: f.InterfaceVersion, Pool: f.Pool,
	}, nil
}

func registry(t *testing.T, db *sql.DB, c catalog, check probe) *execution.PostgresRegistry {
	t.Helper()
	r, err := execution.NewPostgresRegistry(db, c, check)
	require.NoError(t, err)

	return r
}

func publish(t *testing.T, r execution.Registry, generation int64, s execution.Snapshot) execution.Status {
	t.Helper()
	st, err := r.Save(t.Context(), s.Trigger.Key, generation, s)
	require.NoError(t, err)
	require.Equal(t, execution.ActivationDraft, st.Activation)
	st, err = r.Activate(t.Context(), s.Trigger.Key, st.Generation, s.Trigger.Revision)
	require.NoError(t, err)
	require.Equal(t, execution.ActivationReady, st.Activation)
	require.Equal(t, s.Trigger.Revision, st.ActiveRevision)

	return st
}

func TestPostgresTenantIsolationAndRollback(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), database(t)
	a, b := example(t), example(t)
	key := a.Trigger.Key
	b.Trigger.Tenant = "warehouse-b"
	b.Trigger.Inputs["limit"] = execution.Mapping{Value: jsontext.Value("95")}
	c := catalog{key: approval(a), b.Trigger.Key: approval(b)}
	r := registry(t, db, c, ready)
	_, err := r.Save(ctx, key, 0, b)
	require.ErrorIs(t, err, execution.ErrUnapproved)
	st := publish(t, r, 0, a)
	publish(t, r, 0, b)
	first, err := r.Active(ctx, key)
	require.NoError(t, err)
	args, matched, err := first.Resolve(key.Tenant, a.Trigger.Source, reading())
	require.NoError(t, err)
	require.True(t, matched)

	a.Trigger.Revision++
	a.Trigger.Inputs["limit"] = execution.Mapping{Value: jsontext.Value("100")}
	st = publish(t, r, st.Generation, a)
	// A new registry sees the same pointers and immutable snapshots.
	r = registry(t, db, c, ready)
	current, err := r.Active(ctx, key)
	require.NoError(t, err)
	require.Equal(t, a, current)
	other, err := r.Active(ctx, b.Trigger.Key)
	require.NoError(t, err)
	require.Equal(t, b, other)
	_, err = r.Pinned(ctx, b.Trigger.Key, a.Trigger.Revision)
	require.ErrorIs(t, err, execution.ErrNotFound)
	original, err := r.Pinned(ctx, key, first.Trigger.Revision)
	require.NoError(t, err)
	require.Equal(t, first, original)
	require.Equal(t, "90", string(args[1].Value))

	st, err = r.Activate(ctx, key, st.Generation, first.Trigger.Revision)
	require.NoError(t, err)
	require.Equal(t, a.Trigger.Revision, st.LatestRevision)
	require.Equal(t, first.Trigger.Revision, st.DesiredRevision)
	current, err = r.Active(ctx, key)
	require.NoError(t, err)
	require.Equal(t, first, current)
	outstanding, err := r.Pinned(ctx, key, a.Trigger.Revision)
	require.NoError(t, err)
	require.Equal(t, a, outstanding)
	_, err = r.Save(ctx, key, st.Generation, a)
	require.ErrorIs(t, err, execution.ErrConflict)

	// A changed deployment reference is legal, a changed manifest under
	// the same function version must roll back the pointer update too.
	a.Trigger.Revision++
	a.Function.Export = "different"
	c[key] = approval(a)
	_, err = r.Save(ctx, key, st.Generation, a)
	require.ErrorIs(t, err, execution.ErrConflict)
	unchanged, err := r.Status(ctx, key)
	require.NoError(t, err)
	require.Equal(t, st, unchanged)
	a.Function = first.Function
	a.TaskID = "replacement"
	c[key] = approval(a)
	publish(t, r, st.Generation, a)
	original, err = r.Pinned(ctx, key, first.Trigger.Revision)
	require.NoError(t, err)
	require.Equal(t, first.TaskID, original.TaskID)
}

func TestPostgresReadinessAndAuthority(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), database(t)
	s := example(t)
	key := s.Trigger.Key
	c := catalog{key: approval(s)}
	r := registry(t, db, c, ready)
	st, err := r.Save(ctx, key, 0, s)
	require.NoError(t, err)
	require.Equal(t, execution.Draft, st.Lifecycle)
	_, err = r.Active(ctx, key)
	require.ErrorIs(t, err, execution.ErrInactive)
	_, err = r.Pinned(ctx, key, st.LatestRevision)
	require.ErrorIs(t, err, execution.ErrNotFound)
	first := st.LatestRevision
	st, err = r.Activate(ctx, key, st.Generation, first)
	require.NoError(t, err)
	s.Trigger.Revision++
	st, err = r.Save(ctx, key, st.Generation, s)
	require.NoError(t, err)
	for _, tc := range []struct {
		confirmation execution.Confirmation
		err          error
		code         string
	}{
		{execution.Confirmation{}, execution.ErrNotReady, "not_ready"},
		{execution.Confirmation{
			Ready: true, TaskID: s.TaskID, Digest: "wrong", Export: s.Function.Export,
			InterfaceVersion: s.Function.InterfaceVersion, Pool: s.Function.Pool,
		}, execution.ErrMismatch, "artifact_mismatch"},
	} {
		failed := registry(t, db, c, func(context.Context, string, string, execution.FunctionVersion) (execution.Confirmation, error) {
			if !tc.confirmation.Ready {
				return tc.confirmation, errors.New("private worker information")
			}

			return tc.confirmation, nil
		})
		st, err = failed.Activate(ctx, key, st.Generation, s.Trigger.Revision)
		require.ErrorIs(t, err, tc.err)
		require.Equal(t, execution.ActivationFailed, st.Activation)
		require.Equal(t, tc.code, st.Failure)
		require.Equal(t, first, st.ActiveRevision)
		got, err := r.Status(ctx, key)
		require.NoError(t, err)
		require.Equal(t, st, got)
	}
	delete(c, key)
	st, err = r.Activate(ctx, key, st.Generation, s.Trigger.Revision)
	require.ErrorIs(t, err, execution.ErrUnapproved)
	require.Equal(t, "unapproved", st.Failure)
	c[key] = approval(s)
	unverified := s.Trigger.Revision
	s.Trigger.Revision++
	st = publish(t, r, st.Generation, s)
	_, err = r.Activate(ctx, key, st.Generation, unverified)
	require.ErrorIs(t, err, execution.ErrConflict)
	delete(c, key)
	st, err = r.Activate(ctx, key, st.Generation, first)
	require.ErrorIs(t, err, execution.ErrUnapproved)
	require.Equal(t, s.Trigger.Revision, st.ActiveRevision)
}

func TestPostgresCompetingEdits(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), database(t)
	s := example(t)
	key := s.Trigger.Key
	c := catalog{key: approval(s)}
	r := registry(t, db, c, ready)
	st := publish(t, r, 0, s)
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, limit := range []string{"99", "100"} {
		edit := example(t)
		edit.Trigger.Revision++
		edit.Trigger.Inputs["limit"] = execution.Mapping{Value: jsontext.Value(limit)}
		manager := registry(t, db, c, ready)
		go func() {
			<-start
			_, err := manager.Save(ctx, key, st.Generation, edit)
			results <- err
		}()
	}
	close(start)
	require.ElementsMatch(t, []error{nil, execution.ErrConflict}, []error{<-results, <-results})
	latest, err := r.Status(ctx, key)
	require.NoError(t, err)
	require.Equal(t, st.Generation+1, latest.Generation)
	require.Equal(t, st.ActiveRevision, latest.ActiveRevision)
	_, err = r.Activate(ctx, key, st.Generation, latest.LatestRevision)
	require.ErrorIs(t, err, execution.ErrConflict)
}

// Return only after the durable pending state is visible and the worker check
// is in flight. The test decides when to deliver its response.
func pendingCheck(t *testing.T, db *sql.DB, c catalog, key execution.Key, st execution.Status) func() error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	started, release := make(chan struct{}), make(chan struct{})
	result := make(chan error, 1)
	manager := registry(t, db, c, func(ctx context.Context, tenant, taskID string, f execution.FunctionVersion) (execution.Confirmation, error) {
		close(started)
		select {
		case <-release:
			return ready(ctx, tenant, taskID, f)
		case <-ctx.Done():
			return execution.Confirmation{}, ctx.Err()
		}
	})
	go func() {
		_, err := manager.Activate(ctx, key, st.Generation, st.LatestRevision)
		result <- err
	}()
	select {
	case <-started:
	case err := <-result:
		t.Fatalf("activation finished before readiness check: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	return func() error {
		close(release)

		return <-result
	}
}

func TestPostgresPendingActivationFencing(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), database(t)
	s := example(t)
	key := s.Trigger.Key
	c := catalog{key: approval(s)}
	r := registry(t, db, c, ready)
	st, err := r.Save(ctx, key, 0, s)
	require.NoError(t, err)
	release := pendingCheck(t, db, c, key, st)
	st, err = r.Status(ctx, key)
	require.NoError(t, err)
	require.Equal(t, execution.ActivationPending, st.Activation)
	_, err = r.Active(ctx, key)
	require.ErrorIs(t, err, execution.ErrInactive)
	// Another Manager can retry a pending activation, fencing the first.
	st, err = r.Activate(ctx, key, st.Generation, st.DesiredRevision)
	require.NoError(t, err)
	require.ErrorIs(t, release(), execution.ErrConflict)

	s.Trigger.Revision++
	st, err = r.Save(ctx, key, st.Generation, s)
	require.NoError(t, err)
	release = pendingCheck(t, db, c, key, st)
	st, err = r.Status(ctx, key)
	require.NoError(t, err)
	current, err := r.Active(ctx, key)
	require.NoError(t, err)
	require.Equal(t, st.ActiveRevision, current.Trigger.Revision)
	stale := s.Trigger.Revision
	s.Trigger.Revision++
	st = publish(t, r, st.Generation, s)
	require.ErrorIs(t, release(), execution.ErrConflict)
	_, err = r.Pinned(ctx, key, stale)
	require.ErrorIs(t, err, execution.ErrNotFound)
	got, err := r.Status(ctx, key)
	require.NoError(t, err)
	require.Equal(t, st, got)
}

func TestPostgresPauseRefreshAndRetirement(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), database(t)
	s := example(t)
	key := s.Trigger.Key
	c := catalog{key: approval(s)}
	r := registry(t, db, c, ready)
	st := publish(t, r, 0, s)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	pinned, err := execution.ActiveInTx(ctx, tx, key)
	require.NoError(t, err)
	require.Equal(t, s, pinned)
	// A second connection cannot change the pointer until acceptance commits.
	_, err = db.ExecContext(ctx, `SELECT generation FROM execution_triggers
		WHERE tenant = $1 AND trigger_id = $2 FOR UPDATE NOWAIT`, key.Tenant, key.TriggerID)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "55P03", pgErr.Code)
	require.NoError(t, tx.Commit())

	s.Trigger.Revision++
	st, err = r.Save(ctx, key, st.Generation, s)
	require.NoError(t, err)
	release := pendingCheck(t, db, c, key, st)
	st, err = r.Status(ctx, key)
	require.NoError(t, err)
	_, err = r.SetLifecycle(ctx, key, st.Generation, execution.Paused)
	require.NoError(t, err)
	require.NoError(t, release())
	st, err = r.Status(ctx, key)
	require.NoError(t, err)
	require.Equal(t, execution.Paused, st.Lifecycle)
	require.Equal(t, s.Trigger.Revision, st.ActiveRevision)
	s.Trigger.Revision++
	st = publish(t, r, st.Generation, s)
	require.Equal(t, execution.Paused, st.Lifecycle)
	assertInactive(t, db, r, key)
	delete(c, key)
	_, err = r.SetLifecycle(ctx, key, st.Generation, execution.Active)
	require.ErrorIs(t, err, execution.ErrUnapproved)
	assertInactive(t, db, r, key)
	c[key] = approval(s)
	st, err = r.SetLifecycle(ctx, key, st.Generation, execution.Active)
	require.NoError(t, err)
	active, err := r.Active(ctx, key)
	require.NoError(t, err)
	require.Equal(t, s, active)
	release = pendingCheck(t, db, c, key, st)
	st, err = r.Status(ctx, key)
	require.NoError(t, err)
	st, err = r.SetLifecycle(ctx, key, st.Generation, execution.Retired)
	require.NoError(t, err)
	require.ErrorIs(t, release(), execution.ErrConflict)
	assertInactive(t, db, r, key)
	_, err = r.SetLifecycle(ctx, key, st.Generation, execution.Active)
	require.ErrorIs(t, err, execution.ErrConflict)
	_, err = r.Activate(ctx, key, st.Generation, s.Trigger.Revision)
	require.ErrorIs(t, err, execution.ErrConflict)
	s.Trigger.Revision++
	_, err = r.Save(ctx, key, st.Generation, s)
	require.ErrorIs(t, err, execution.ErrConflict)
	old, err := r.Pinned(ctx, key, pinned.Trigger.Revision)
	require.NoError(t, err)
	require.Equal(t, pinned, old)
}

func assertInactive(t *testing.T, db *sql.DB, r execution.Registry, key execution.Key) {
	t.Helper()
	_, err := r.Active(t.Context(), key)
	require.ErrorIs(t, err, execution.ErrInactive)
	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = execution.ActiveInTx(t.Context(), tx, key)
	require.ErrorIs(t, err, execution.ErrInactive)
}

func TestActiveRechecksSourceAfterVersionRead(t *testing.T) {
	t.Parallel()
	t.Run("expired", func(t *testing.T) {
		t.Parallel()
		_, err := readAcrossSourceChange(t, "UPDATE execution_triggers SET atom_until='-infinity'")
		require.ErrorIs(t, err, execution.ErrInactive)
	})
	t.Run("paused", func(t *testing.T) {
		t.Parallel()
		_, err := readAcrossSourceChange(t, "UPDATE execution_triggers SET lifecycle='paused'")
		require.ErrorIs(t, err, execution.ErrHeld)
	})
	t.Run("rollback", func(t *testing.T) {
		t.Parallel()
		current, err := readAcrossSourceChange(t, "UPDATE execution_triggers SET active_revision=active_revision-1")
		require.NoError(t, err)
		require.Equal(t, example(t), current)
	})
}

func readAcrossSourceChange(t *testing.T, update string) (execution.Snapshot, error) {
	t.Helper()
	ctx, db, s := t.Context(), database(t), example(t)
	key := s.Trigger.Key
	r := registry(t, db, catalog{key: approval(s)}, ready)
	first := publish(t, r, 0, s)
	s.Trigger.Revision++
	s.Trigger.Inputs["limit"] = execution.Mapping{Value: jsontext.Value("100")}
	publish(t, r, first.Generation, s)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	var pid int
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	_, err = tx.ExecContext(ctx, "LOCK TABLE execution_trigger_versions IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)
	done := make(chan error, 1)
	var snapshot execution.Snapshot
	go func() {
		var err error
		snapshot, err = r.Active(ctx, key)
		done <- err
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)))", pid).Scan(&waiting)

		return err == nil && waiting
	}, 3*time.Second, 10*time.Millisecond)
	_, err = tx.ExecContext(ctx, update)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	err = <-done

	return snapshot, err
}

func TestAcceptAfterSourceLeaseExpiresDuringVersionRead(t *testing.T) {
	t.Parallel()
	ctx, db, s := t.Context(), database(t), example(t)
	key := s.Trigger.Key
	r := registry(t, db, catalog{key: approval(s)}, ready)
	publish(t, r, 0, s)
	runs := store(t, db)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	var pid int
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	_, err = tx.ExecContext(ctx, "LOCK TABLE execution_trigger_versions IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "UPDATE execution_triggers SET atom_until=clock_timestamp()+interval '1 second'")
	require.NoError(t, err)
	done := make(chan error, 1)
	var receipt execution.Receipt
	go func() {
		var acceptErr error
		receipt, acceptErr = runs.Accept(ctx, event(s), []string{key.TriggerID})
		done <- acceptErr
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity, execution_triggers
			WHERE $1=ANY(pg_blocking_pids(pid)) AND clock_timestamp()<atom_until)`, pid).Scan(&waiting)

		return err == nil && waiting
	}, time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		var expired bool
		err := db.QueryRowContext(ctx, "SELECT clock_timestamp()>=atom_until FROM execution_triggers").Scan(&expired)

		return err == nil && expired
	}, 2*time.Second, 20*time.Millisecond)
	require.NoError(t, tx.Commit())
	require.NoError(t, <-done)
	require.Empty(t, receipt.Runs)
}

func TestPostgresZeroValuesAndSecretReferences(t *testing.T) {
	t.Parallel()
	db := database(t)
	s := example(t)
	key := s.Trigger.Key
	s.Function.Inputs = []execution.Parameter{
		{Name: "flag", Type: execution.Bool},
		{Name: "name", Type: execution.String},
		{Name: "count", Type: execution.F64},
		{Name: "private", Type: execution.String, Secret: true},
	}
	s.Trigger.Inputs = map[string]execution.Mapping{
		"flag":    {Value: jsontext.Value("false")},
		"name":    {Value: jsontext.Value(`""`)},
		"count":   {Value: jsontext.Value("0")},
		"private": {SecretRef: "grant-1"},
	}
	a := approval(s)
	a.Secrets = map[string]string{"private": "grant-1"}
	r := registry(t, db, catalog{key: a}, ready)
	publish(t, r, 0, s)
	stored, err := r.Active(t.Context(), key)
	require.NoError(t, err)
	require.Equal(t, s, stored)
	args, match, err := stored.Resolve(key.Tenant, s.Trigger.Source, reading())
	require.NoError(t, err)
	require.True(t, match)
	require.Equal(t, jsontext.Value(`""`), args[1].Value)
	require.Nil(t, args[3].Value)
	require.Equal(t, "grant-1", args[3].SecretRef)
}

func TestPostgresRollbackAcrossFunctionVersions(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), database(t)
	first, next := example(t), example(t)
	key := first.Trigger.Key
	c := catalog{key: approval(first)}
	r := registry(t, db, c, ready)
	st := publish(t, r, 0, first)
	next.Trigger.Revision++
	next.Function.ID = "threshold-v4"
	next.Trigger.FunctionVersion = next.Function.ID
	next.Function.Digest = "sha256:" + strings.Repeat("b", 64)
	next.TaskID = "deployment-v4"
	next.Trigger.Inputs["limit"] = execution.Mapping{Value: jsontext.Value("100")}
	c[key] = approval(next)
	st = publish(t, r, st.Generation, next)
	c[key] = approval(first)
	_, err := r.Activate(ctx, key, st.Generation, first.Trigger.Revision)
	require.NoError(t, err)
	current, err := r.Active(ctx, key)
	require.NoError(t, err)
	require.Equal(t, first, current)
	outstanding, err := r.Pinned(ctx, key, next.Trigger.Revision)
	require.NoError(t, err)
	require.Equal(t, next, outstanding)
}

func TestApprovalRevokedDuringReadiness(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), database(t)
	first, next := example(t), example(t)
	key := first.Trigger.Key
	c := catalog{key: approval(first)}
	r := registry(t, db, c, ready)
	st := publish(t, r, 0, first)

	next.Trigger.Revision++
	next.Trigger.OnTrue.OutputID = "alarm-2"
	grants := approval(first)
	grants.Actions = append(grants.Actions, *next.Trigger.OnTrue)
	c[key] = grants
	st, err := r.Save(ctx, key, st.Generation, next)
	require.NoError(t, err)
	finish := pendingCheck(t, db, c, key, st)
	c[key] = approval(first)
	require.ErrorIs(t, finish(), execution.ErrUnapproved)
	st, err = r.Status(ctx, key)
	require.NoError(t, err)
	require.Equal(t, first.Trigger.Revision, st.ActiveRevision)
	require.Equal(t, execution.ActivationFailed, st.Activation)
	require.Equal(t, "unapproved", st.Failure)

	st, err = r.SetLifecycle(ctx, key, st.Generation, execution.Paused)
	require.NoError(t, err)
	revoking := registry(t, db, c, func(ctx context.Context, tenant, taskID string, f execution.FunctionVersion) (execution.Confirmation, error) {
		delete(c, key)

		return ready(ctx, tenant, taskID, f)
	})
	_, err = revoking.SetLifecycle(ctx, key, st.Generation, execution.Active)
	require.ErrorIs(t, err, execution.ErrUnapproved)
	_, err = r.Active(ctx, key)
	require.ErrorIs(t, err, execution.ErrInactive)
}

func TestPostgresRejectsNULBeforePersistence(t *testing.T) {
	t.Parallel()
	s := example(t)
	key := s.Trigger.Key
	s.Function.Inputs[0].Type = execution.String
	s.Trigger.Inputs["reading"] = execution.Mapping{Value: jsontext.Value(`"private-field\u0000"`)}
	r := registry(t, database(t), catalog{key: approval(s)}, ready)
	_, err := r.Save(t.Context(), key, 0, s)
	require.ErrorIs(t, err, execution.ErrInvalid)
	require.NotContains(t, err.Error(), "private-field")
	_, err = r.Status(t.Context(), key)
	require.ErrorIs(t, err, execution.ErrNotFound)
}

package streamsource

import (
	"context"
	"database/sql"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
)

func database(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("PROPELLER_EXECUTION_TEST_DSN")
	if dsn == "" {
		t.Skip("set PROPELLER_EXECUTION_TEST_DSN for temporary PostgreSQL schemas")
	}
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	schema := "stream_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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
	require.NoError(t, execution.Migrate(t.Context(), db))
	require.NoError(t, execution.Migrate(t.Context(), db))

	return db
}

func query(t *testing.T, db *sql.DB, statement string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.QueryRowContext(t.Context(), statement).Scan(&n))

	return n
}

func fixture(tb testing.TB, c Config) execution.Snapshot {
	tb.Helper()
	raw, err := os.ReadFile("../../pkg/execution/example.json")
	require.NoError(tb, err)
	s, err := execution.DecodeSnapshot(raw)
	require.NoError(tb, err)
	s.TaskID = "compute"
	s.Trigger.Tenant = c.Tenant
	s.Trigger.Source = c.source()
	s.Trigger.TriggerID = "reading"
	s.Trigger.OnTrue = nil

	return s
}

type catalog struct{ approval execution.Approval }

func (a catalog) Lookup(context.Context, execution.Key, string) (execution.Approval, error) {
	return a.approval, nil
}

func (catalog) Check(_ context.Context, _, id string, f execution.FunctionVersion) (execution.Confirmation, error) {
	return execution.Confirmation{Ready: true, TaskID: id, Digest: f.Digest, Export: f.Export, InterfaceVersion: f.InterfaceVersion, Pool: f.Pool}, nil
}

func publish(t *testing.T, db *sql.DB, s execution.Snapshot, generation int64) (registry *execution.PostgresRegistry, updated int64) {
	t.Helper()
	grant := catalog{execution.Approval{
		Key: s.Trigger.Key, Source: s.Trigger.Source, TaskID: s.TaskID, RunAs: s.Trigger.RunAs, Function: s.Function,
		Fields: map[string]execution.ValueType{"event.unit": execution.String, "event.temperature": execution.F64, "event.limit": execution.F64},
	}}
	r, err := execution.NewPostgresRegistry(db, grant, grant)
	require.NoError(t, err)
	state, err := r.Save(t.Context(), s.Trigger.Key, generation, s)
	require.NoError(t, err)
	state, err = r.Activate(t.Context(), s.Trigger.Key, state.Generation, s.Trigger.Revision)
	require.NoError(t, err)

	return r, state.Generation
}

func TestFluxMQ(t *testing.T) {
	t.Parallel()
	dir := os.Getenv("PROPELLER_STREAM_TEST_DIR")
	if dir == "" {
		t.Skip("use tools/ci/test-stream-source.py")
	}
	db := database(t)
	cfg, err := Load(filepath.Join(dir, "source.json"))
	require.NoError(t, err)
	a, err := authz.Load(t.Context(), filepath.Join(dir, "policy.json"), slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	principal, err := os.ReadFile(filepath.Join(dir, "principal"))
	require.NoError(t, err)
	s := fixture(t, cfg)
	s.Trigger.RunAs = string(principal)
	publish(t, db, s, 0)
	run := func(c Config, want int64) []Decision {
		t.Helper()
		m, err := New(c, db, a)
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- m.Start(ctx) }()
		var decisions []Decision
		for d := range m.Decisions() {
			decisions = append(decisions, d)
			if d.Offset == want {
				cancel()
			}
		}
		err = <-done
		t.Logf("%s stream %+v", c.Mode, m.Status())
		if want < 0 {
			require.ErrorIs(t, err, ErrGap)
			require.ErrorContains(t, err, "expected offset 0, received 128")
			require.Zero(t, query(t, db, "SELECT next_offset FROM execution_stream_positions"))

			return nil
		}
		require.NoError(t, err)
		require.Equal(t, want+1, m.Status().NextOffset)
		require.False(t, m.Status().Connected)

		return decisions
	}
	if os.Getenv("STREAM_RETENTION_TEST") == "1" {
		run(cfg, -1)

		return
	}
	shadow := cfg
	shadow.Mode = Shadow
	shadow.Service = "comparison"
	shadow.CertFile = filepath.Join(dir, "comparison.crt")
	shadow.KeyFile = filepath.Join(dir, "comparison.key")
	shadow.SecretFile = filepath.Join(dir, "comparison.secret")
	comparison := run(shadow, 3)
	require.Zero(t, query(t, db, "SELECT count(*) FROM execution_stream_positions"))
	require.Zero(t, query(t, db, "SELECT count(*) FROM execution_receipts"))
	require.Zero(t, query(t, db, "SELECT count(*) FROM execution_stream_rejections"))
	decisions := run(cfg, 0)
	decisions = append(decisions, run(cfg, 3)...)
	require.Equal(t, comparison, decisions)
	require.Len(t, decisions, 4)
	require.Equal(t, []Match{{TriggerID: "reading", Revision: 7}}, decisions[0].Matches)
	require.Equal(t, "payload", decisions[1].Reason)
	require.Equal(t, "route", decisions[2].Reason)
	require.Equal(t, decisions[0].Matches, decisions[3].Matches)
	require.EqualValues(t, 2, query(t, db, "SELECT count(*) FROM execution_runs"))
	require.EqualValues(t, 2, query(t, db, "SELECT count(*) FROM execution_stream_rejections"))
	require.EqualValues(t, 2, query(t, db, "SELECT count(*) FROM execution_stream_origins WHERE protocol='mqtt' AND subtopic='readings/test'"))
}

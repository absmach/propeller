package execution_test

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/stretchr/testify/require"
)

func explain(t *testing.T, db *sql.DB, index, query string, args ...any) {
	t.Helper()
	ctx := t.Context()
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, "EXPLAIN (ANALYZE, BUFFERS, COSTS OFF, TIMING OFF) "+query, args...)
	require.NoError(t, err)
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		plan.WriteString(line)
		plan.WriteByte('\n')
	}
	require.NoError(t, rows.Err())
	t.Logf("%s\n%s", index, plan.String())
	require.Contains(t, plan.String(), index)
}

func TestPlansAndCleanupUnderBacklog(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, s, id := setup(t)
	// Large open backlog with only a handful due, expired and purgeable.
	// Keep default planner settings. EXPLAIN executes each real statement
	// inside its own rollback so all four see the same population.
	_, err := db.ExecContext(ctx, `WITH inputs AS (
		INSERT INTO execution_receipts
			(tenant, source_type, binding, channel, event_id, actor, event_time, trace_id,
				payload_digest, payload, open_runs, purge_after)
		SELECT tenant, source_type, binding, channel, n::text, actor, event_time, trace_id,
			payload_digest, payload, CASE WHEN n <= 16 THEN 0 ELSE 1 END,
			CASE WHEN n <= 16 THEN clock_timestamp() - interval '1 day' END
		FROM execution_receipts CROSS JOIN generate_series(1, 12000) n
		RETURNING tenant, receipt_id, event_id::int AS n
	)
	INSERT INTO execution_runs
		(tenant, receipt_id, trigger_id, revision, principal, arguments, state, generation, tries,
			due_at, lease_until, created_at)
	SELECT i.tenant, i.receipt_id, r.trigger_id, r.revision, r.principal, r.arguments,
		CASE WHEN i.n <= 6016 THEN 'running' ELSE 'queued' END,
		CASE WHEN i.n <= 6016 THEN 1 ELSE 0 END, CASE WHEN i.n <= 6016 THEN 1 ELSE 0 END,
		CASE WHEN i.n > 6016 THEN statement_timestamp() +
			(CASE WHEN i.n <= 6032 THEN -1 ELSE 1 END) * interval '1 day' END,
		CASE WHEN i.n <= 6016 THEN statement_timestamp() +
			(CASE WHEN i.n <= 32 THEN -1 ELSE 1 END) * interval '1 day' END,
		statement_timestamp() - i.n * interval '1 second'
	FROM inputs i CROSS JOIN execution_runs r WHERE i.n > 16`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO execution_attempts (tenant, run_id, generation, stage, lease_until)
		SELECT tenant, run_id, generation, 'compute', lease_until FROM execution_runs WHERE state = 'running'`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "ANALYZE execution_receipts; ANALYZE execution_runs; ANALYZE execution_attempts")
	require.NoError(t, err)
	explain(t, db, "execution_runs_due", execution.ClaimSQL, id.Tenant, 4, 60000)
	explain(t, db, "execution_runs_expiry", execution.ExpiredSQL, id.Tenant, 4)
	explain(t, db, "execution_runs_history", execution.HistorySQL, id.Tenant, nil, nil, nil, nil, "", "", 4)
	explain(t, db, "execution_receipts_cleanup", execution.CleanupSQL, id.Tenant, 4)
	runs := store(t, db)
	n, err := runs.Cleanup(ctx, id.Tenant, 4)
	require.NoError(t, err)
	require.Equal(t, int64(4), n)
	n, err = runs.ReapExpired(ctx, id.Tenant, 4)
	require.NoError(t, err)
	require.Equal(t, int64(4), n)
	got, err := runs.Accept(ctx, event(s), nil)
	require.NoError(t, err)
	require.True(t, got.Duplicate)
	require.Equal(t, []execution.RunID{id}, got.Runs)
}

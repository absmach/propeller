package execution

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"

	"github.com/google/uuid"
)

const runColumns = `r.tenant, r.run_id, r.receipt_id, i.event_id, i.trace_id, i.actor, r.principal,
	r.trigger_id, r.revision, v.function_version, f.manifest->>'digest', v.task_id,
	r.state, r.generation, r.reason, r.created_at, r.due_at, r.lease_until, r.finished_at,
	p.action_key, COALESCE(p.template, ''), COALESCE(p.output_id, ''), COALESCE(p.state, '')`

const runTables = ` FROM execution_runs r
	JOIN execution_receipts i USING (tenant, receipt_id)
	JOIN execution_trigger_versions v USING (tenant, trigger_id, revision)
	JOIN execution_functions f ON f.tenant = v.tenant AND f.version = v.function_version
	LEFT JOIN execution_actions p ON p.tenant = r.tenant AND p.run_id = r.run_id `

func scanRun(row interface{ Scan(dest ...any) error }, run *Run, extra ...any) error {
	var action PendingAction
	fields := make([]any, 0, 23+len(extra))
	fields = append(fields,
		&run.Tenant, &run.ID, &run.ReceiptID, &run.EventID, &run.TraceID, &run.Actor, &run.Principal,
		&run.TriggerID, &run.Revision, &run.FunctionVersion, &run.Digest, &run.TaskID, &run.State,
		&run.Generation, &run.Reason, &run.CreatedAt, &run.DueAt, &run.LeaseUntil, &run.FinishedAt,
		&action.Key, &action.ActionTemplate, &action.OutputID, &action.State,
	)
	if err := row.Scan(append(fields, extra...)...); err != nil {
		return err
	}
	if action.Key != uuid.Nil {
		run.Action = &action
	}

	return nil
}

func (s *PostgresStore) Get(ctx context.Context, id RunID) (Run, error) {
	var r Run
	err := scanRun(s.db.QueryRowContext(ctx, "SELECT "+runColumns+runTables+
		"WHERE r.tenant = $1 AND r.run_id = $2", id.Tenant, id.ID), &r)
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, ErrNotFound
	}

	return r, err
}

const workColumns = runColumns + `,
		i.source_type, i.binding, i.channel, i.event_time, i.payload, r.arguments, r.result`

func (s *PostgresStore) Work(ctx context.Context, tok Token) (Work, error) {
	return scanWork(s.db.QueryRowContext(ctx, "SELECT "+workColumns+runTables+`
		JOIN execution_attempts a ON a.tenant = r.tenant AND a.run_id = r.run_id AND a.generation = r.generation
		WHERE r.tenant = $1 AND r.run_id = $2 AND r.generation = $3 AND a.attempt_id = $4
		AND r.lease_until > clock_timestamp() AND a.finished_at IS NULL`,
		tok.Tenant, tok.ID, tok.Generation, tok.AttemptID))
}

// UncertainWork provides the original inputs for authorized read-back only.
// It neither renews a lease nor authorizes a new send.
func (s *PostgresStore) UncertainWork(ctx context.Context, id RunID, generation int64, key uuid.UUID) (Work, error) {
	return scanWork(s.db.QueryRowContext(ctx, "SELECT "+workColumns+runTables+`
		WHERE r.tenant = $1 AND r.run_id = $2 AND r.generation = $3 AND p.action_key = $4
		AND r.state = 'uncertain' AND p.state = 'uncertain'`, id.Tenant, id.ID, generation, key))
}

func scanWork(row *sql.Row) (Work, error) {
	var w Work
	var args, result, payload []byte
	in := &w.Input
	err := scanRun(row, &w.Run, &in.Source.Type, &in.Source.Binding, &in.Source.Channel,
		&in.EventTime, &payload, &args, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return Work{}, ErrConflict
	}
	if err != nil {
		return Work{}, err
	}
	if json.Unmarshal(args, &w.Arguments) != nil {
		return Work{}, ErrInvalid
	}
	in.Tenant, in.EventID, in.Actor, in.TraceID = w.Tenant, w.EventID, w.Actor, w.TraceID
	in.Payload, w.Result = payload, result

	return w, nil
}

// Select page keys before joining history so private blobs are never loaded
// and a large tenant cannot force an unbounded sort on the joined data.
const historySQL = `WITH page AS MATERIALIZED (
	SELECT tenant, run_id FROM execution_runs
	WHERE tenant = $1 AND (created_at, run_id) < (COALESCE($2::timestamptz, 'infinity'), $3::uuid)
		AND created_at >= COALESCE($4::timestamptz, '-infinity')
		AND created_at < COALESCE($5::timestamptz, 'infinity')
		AND ($6 = '' OR trigger_id = $6) AND ($7 = '' OR state = $7)
	ORDER BY created_at DESC, run_id DESC LIMIT $8
) SELECT ` + runColumns + runTables + `
	JOIN page ON page.tenant = r.tenant AND page.run_id = r.run_id
	ORDER BY r.created_at DESC, r.run_id DESC`

func (s *PostgresStore) List(ctx context.Context, tenant string, h History) ([]Run, error) {
	if !validBatch(tenant, h.Limit) {
		return nil, ErrInvalid
	}
	var before, id, from, until any
	if h.Before != nil {
		before, id = h.Before.CreatedAt, h.Before.ID
	}
	if !h.From.IsZero() {
		from = h.From
	}
	if !h.Until.IsZero() {
		until = h.Until
	}
	rows, err := s.db.QueryContext(ctx, historySQL, tenant, before, id, from, until, h.TriggerID, h.State, h.Limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var page []Run
	for rows.Next() {
		var r Run
		if err := scanRun(rows, &r); err != nil {
			return nil, err
		}
		page = append(page, r)
	}

	return page, rows.Err()
}

func (s *PostgresStore) Attempts(ctx context.Context, id RunID, after int64, limit int) ([]Attempt, error) {
	if !validBatch(id.Tenant, limit) || after < 0 {
		return nil, ErrInvalid
	}
	rows, err := s.db.QueryContext(ctx, `SELECT generation, attempt_id, stage, lease_until,
		worker_id, started_at, dispatched_at, finished_at, outcome FROM execution_attempts
		WHERE tenant = $1 AND run_id = $2 AND generation > $3 ORDER BY generation LIMIT $4`, id.Tenant, id.ID, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var page []Attempt
	for rows.Next() {
		var a Attempt
		a.RunID = id
		if err := rows.Scan(&a.Generation, &a.AttemptID, &a.Stage, &a.LeaseUntil, &a.WorkerID, &a.StartedAt,
			&a.DispatchedAt, &a.FinishedAt, &a.Outcome); err != nil {
			return nil, err
		}
		page = append(page, a)
	}

	return page, rows.Err()
}

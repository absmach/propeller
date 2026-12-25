package execution

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
)

// Cancel fences replies and pending actions. It cannot undo a send that has
// already started, including when its outcome is unknown.
func (s *PostgresStore) Cancel(ctx context.Context, id RunID, generation int64) error {
	return s.transact(ctx, func(tx *sql.Tx) error {
		var receipt uuid.UUID
		var hasResult bool
		err := tx.QueryRowContext(ctx, `UPDATE execution_runs SET state = 'canceled', reason = '',
			lease_until = NULL, due_at = NULL, finished_at = clock_timestamp()
			WHERE tenant = $1 AND run_id = $2 AND generation = $3
			AND state IN ('queued','running','retryable','applying') RETURNING receipt_id, result IS NOT NULL`,
			id.Tenant, id.ID, generation).Scan(&receipt, &hasResult)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		if hasResult {
			if err := changed(tx.ExecContext(ctx, `UPDATE execution_actions SET state = 'canceled'
				WHERE tenant = $1 AND run_id = $2 AND state = 'pending'`, id.Tenant, id.ID)); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE execution_attempts SET finished_at = clock_timestamp(), outcome = 'canceled'
			WHERE tenant = $1 AND run_id = $2 AND generation = $3 AND finished_at IS NULL`,
			id.Tenant, id.ID, generation); err != nil {
			return err
		}

		return closeRun(ctx, tx, id.Tenant, receipt)
	})
}

// Retry explicitly reopens only a known failure, preserving the pinned
// arguments, result (if any), action key and generation high-water mark.
func (s *PostgresStore) Retry(ctx context.Context, id RunID, generation int64) error {
	return s.transact(ctx, func(tx *sql.Tx) error {
		// Lock the parent before reopening a closed group, in cleanup order.
		var receipt uuid.UUID
		var source string
		err := tx.QueryRowContext(ctx, `UPDATE execution_receipts SET open_runs = open_runs + 1, purge_after = NULL
			WHERE tenant = $1 AND receipt_id = (SELECT receipt_id FROM execution_runs
				WHERE tenant = $1 AND run_id = $2 AND generation = $3 AND state = 'failed')
			RETURNING receipt_id, source_type`, id.Tenant, id.ID, generation).Scan(&receipt, &source)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		if source == "stream" {
			if err := CheckStreamCapacity(ctx, tx, id.Tenant, receipt); err != nil {
				if errors.Is(err, ErrStreamCapacity) {
					// A busy ordering key or full backlog conflicts with
					// this retry. Preserve the specific cause for callers.
					return errors.Join(ErrConflict, err)
				}

				return err
			}
		}
		err = changed(tx.ExecContext(ctx, `UPDATE execution_runs SET tries = 0, reason = '',
			due_at = clock_timestamp(), finished_at = NULL,
			state = CASE WHEN result IS NULL THEN 'queued' ELSE 'applying' END
			WHERE tenant = $1 AND run_id = $2 AND generation = $3 AND state = 'failed'`, id.Tenant, id.ID, generation))
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE execution_actions SET state = 'pending'
			WHERE tenant = $1 AND run_id = $2 AND state = 'failed'`, id.Tenant, id.ID)

		return err
	})
}

const cleanupSQL = `WITH expired AS (
	SELECT tenant, receipt_id FROM execution_receipts WHERE tenant = $1 AND purge_after <= statement_timestamp()
	ORDER BY purge_after, receipt_id LIMIT $2 FOR UPDATE SKIP LOCKED
)
DELETE FROM execution_receipts i USING expired
	WHERE i.tenant = expired.tenant AND i.receipt_id = expired.receipt_id`

// Cleanup removes up to limit settled receipt groups including their runs,
// attempts and actions. The replay window starts at the last terminal outcome.
func (s *PostgresStore) Cleanup(ctx context.Context, tenant string, limit int) (int64, error) {
	if !validBatch(tenant, limit) {
		return 0, ErrInvalid
	}
	result, err := s.db.ExecContext(ctx, cleanupSQL, tenant, limit)
	if err != nil {
		return 0, err
	}

	return result.RowsAffected()
}

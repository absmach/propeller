package execution

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
)

var ErrStreamCapacity = errors.New("stream backlog or state key busy")

// CheckStreamCapacity checks a newly admitted or reopened receipt after its
// open_runs change, before commit. The caller must roll back on failure. Take
// the tenant lock in a separate statement so READ COMMITTED observes prior
// admissions and retries. Sibling runs from one input may work concurrently.
func CheckStreamCapacity(ctx context.Context, tx *sql.Tx, tenant string, receipt uuid.UUID) error {
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,334))`, tenant); err != nil {
		return err
	}
	var full, busy bool
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(sum(r.open_runs)>min(o.max_pending),false),
        COALESCE(bool_or(current_input.state_key<>'' AND current_input.state_key=o.state_key
            AND o.receipt_id<>current_input.receipt_id),false)
        FROM execution_stream_origins current_input
        JOIN execution_stream_origins o ON o.tenant=current_input.tenant
        JOIN execution_receipts r ON r.tenant=o.tenant AND r.receipt_id=o.receipt_id
        WHERE current_input.tenant=$1 AND current_input.receipt_id=$2
            AND r.source_type='stream' AND r.open_runs>0`, tenant, receipt).Scan(&full, &busy)
	if err != nil {
		return err
	}
	if full || busy {
		return ErrStreamCapacity
	}

	return nil
}

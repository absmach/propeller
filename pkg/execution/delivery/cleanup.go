package delivery

import (
	"context"
	"errors"
	"os"

	"github.com/absmach/propeller/pkg/execution"
)

func (a *Artifact) discard(ctx context.Context, o object) error {
	res, err := a.db.ExecContext(ctx, `UPDATE execution_artifacts SET state='orphan'
		WHERE tenant=$1 AND destination=$2 AND object_id=$3 AND state='temporary'`,
		a.cfg.Tenant, a.cfg.Name, o.id)
	if err != nil {
		return ErrUnavailable
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrUnavailable
	}

	return a.remove(ctx, o)
}

func (a *Artifact) remove(ctx context.Context, o object) error {
	if err := a.root.Remove(o.name()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return ErrUnavailable
	}
	// Even a missing file can be the result of an earlier unsynced unlink.
	if err := a.syncBucket(); err != nil {
		return err
	}
	_, err := a.db.ExecContext(ctx, `DELETE FROM execution_artifacts
		WHERE tenant=$1 AND destination=$2 AND object_id=$3 AND state='orphan'`,
		a.cfg.Tenant, a.cfg.Name, o.id)
	if err != nil {
		return ErrUnavailable
	}

	return nil
}

// Cleanup claims bounded batches of abandoned uploads. Orphans stay
// discoverable across a crash between database, unlink and final deletion.
func (a *Artifact) Cleanup(ctx context.Context, limit int) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	if limit < 1 || limit > execution.MaxBatch {
		return 0, execution.ErrInvalid
	}
	rows, err := a.db.QueryContext(ctx, `WITH expired AS (
		SELECT object_id FROM execution_artifacts WHERE tenant=$1 AND destination=$2
			AND state<>'winner' AND expires_at<=statement_timestamp()
		ORDER BY expires_at LIMIT $3 FOR UPDATE SKIP LOCKED
	) UPDATE execution_artifacts a SET state='orphan' FROM expired
		WHERE a.object_id=expired.object_id RETURNING a.attempt,a.object_id`,
		a.cfg.Tenant, a.cfg.Name, limit)
	if err != nil {
		return 0, ErrUnavailable
	}
	defer rows.Close()
	var batch []object
	for rows.Next() {
		var o object
		if rows.Scan(&o.attempt, &o.id) != nil {
			return 0, ErrUnavailable
		}
		batch = append(batch, o)
	}
	if rows.Err() != nil {
		return 0, ErrUnavailable
	}
	for i := range batch {
		if err := a.remove(ctx, batch[i]); err != nil {
			return i, err
		}
	}

	return len(batch), nil
}

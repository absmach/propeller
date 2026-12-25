package streamsource

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/absmach/propeller/pkg/execution"
)

var (
	ErrGap          = errors.New("stream retention gap")
	ErrBackpressure = errors.New("stream backlog or state key busy")
)

const position = `tenant=$1 AND binding=$2 AND channel=$3 AND group_name=$4`

// Always seek numerically. FluxMQ can silently clamp a seek to the oldest
// retained offset. Never infer a fresh start from the first delivery.
func (m *Manager) resume(ctx context.Context) (int64, error) {
	c := m.cfg
	if c.Mode == Shadow {
		return m.Status().NextOffset, nil
	}
	_, err := m.db.ExecContext(ctx, `INSERT INTO execution_stream_positions
        (tenant,binding,channel,group_name,stream_id,queue_name,subtopic,state_key,start_offset,next_offset)
        VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$9) ON CONFLICT DO NOTHING`,
		c.Tenant, c.Binding, c.Channel, c.group(), c.StreamID, c.Queue, c.Subtopic, c.StateKey, c.StartOffset)
	if err != nil {
		return 0, err
	}
	var n int64
	err = m.db.QueryRowContext(ctx, `SELECT next_offset FROM execution_stream_positions WHERE `+position+`
        AND stream_id=$5 AND queue_name=$6 AND subtopic=$7 AND state_key=$8 AND start_offset=$9`,
		c.Tenant, c.Binding, c.Channel, c.group(), c.StreamID, c.Queue, c.Subtopic, c.StateKey, c.StartOffset).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrPosition
	}

	return n, err
}

func (e *event) fence(ctx context.Context, tx *sql.Tx) error {
	if e.input.Tenant == "" {
		return nil
	}
	epoch, now, err := generation(ctx, tx, e.input.Tenant)
	if err != nil {
		return err
	}
	if epoch != e.epoch || !e.until.IsZero() && !e.until.After(now) {
		return errChanged
	}

	return nil
}

// Serialize the capacity check across groups and Managers for this tenant.
// A state key orders successive inputs, including action and retry stages.
// Never hold a transaction open while waiting for a predecessor to settle.
func (c Config) capacity(ctx context.Context, tx *sql.Tx, n int) error {
	if n == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,334))`, c.Tenant); err != nil {
		return err
	}
	var pending int
	var busy bool
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(sum(r.open_runs),0),
        COALESCE(bool_or($2<>'' AND o.state_key=$2),false)
        FROM execution_receipts r JOIN execution_stream_origins o USING (tenant,receipt_id)
        WHERE r.tenant=$1 AND r.source_type='stream' AND r.open_runs>0`, c.Tenant, c.StateKey).Scan(&pending, &busy)
	if err != nil {
		return err
	}
	if busy || pending+n > c.MaxPending {
		return ErrBackpressure
	}

	return nil
}

func (c Config) record(ctx context.Context, tx *sql.Tx, e *event) (bool, error) {
	if e.reason != "" {
		_, err := tx.ExecContext(ctx, `INSERT INTO execution_stream_rejections
            (tenant,binding,channel,group_name,stream_offset,reason) VALUES ($1,$2,$3,$4,$5,$6)`,
			c.Tenant, c.Binding, c.Channel, c.group(), e.offset, e.reason)

		return false, err
	}
	ids := make([]string, len(e.matches))
	for i, match := range e.matches {
		ids[i] = match.TriggerID
	}
	receipt, err := execution.AcceptInTx(ctx, tx, e.input, ids)
	if err != nil {
		return false, err
	}
	if receipt.Duplicate {
		// Separate replay groups may overlap. Never relabel old work with
		// newly selected revisions or a different physical input route.
		var same bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM execution_stream_origins WHERE tenant=$1 AND receipt_id=$2
            AND stream_id=$3 AND queue_name=$4 AND stream_offset=$5 AND subtopic=$6 AND state_key=$7)`,
			c.Tenant, receipt.ID, c.StreamID, c.Queue, e.offset, c.Subtopic, c.StateKey).Scan(&same)
		if err != nil {
			return false, err
		}
		if !same {
			return false, ErrPosition
		}

		return true, nil
	}
	if len(receipt.Runs) != len(ids) {
		return false, errChanged
	}
	if err := c.capacity(ctx, tx, len(e.matches)); err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO execution_stream_origins
        (tenant,receipt_id,stream_id,queue_name,stream_offset,subtopic,protocol,trace_parent,state_key)
        VALUES ($1,$2,$3,$4,$5,$6,'mqtt',$7,$8)`, c.Tenant, receipt.ID, c.StreamID, c.Queue, e.offset, c.Subtopic, e.parent, c.StateKey)

	return false, err
}

func gap(want, got int64) error {
	return fmt.Errorf("%w: expected offset %d, received %d. Restore missing records before resuming", ErrGap, want, got)
}

func (m *Manager) commit(ctx context.Context, e *event) (next int64, duplicate bool, err error) {
	c := m.cfg
	tx, err := m.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: c.Mode == Shadow})
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if c.Mode == Shadow {
		if err := e.fence(ctx, tx); err != nil {
			return 0, false, err
		}

		return e.offset + 1, false, tx.Commit()
	}
	err = tx.QueryRowContext(ctx, `SELECT next_offset FROM execution_stream_positions WHERE `+position+` FOR UPDATE`,
		c.Tenant, c.Binding, c.Channel, c.group()).Scan(&next)
	if err != nil {
		return 0, false, err
	}
	if e.offset < next {
		return next, true, nil
	}
	if e.offset > next {
		return 0, false, gap(next, e.offset)
	}
	duplicate, err = c.record(ctx, tx, e)
	if err != nil {
		return 0, false, err
	}
	// AcceptInTx locks the selected revisions. Also fence new activations,
	// changed filters and empty matches before publishing the checkpoint.
	if err := e.fence(ctx, tx); err != nil {
		return 0, false, err
	}
	err = tx.QueryRowContext(ctx, `UPDATE execution_stream_positions SET next_offset=next_offset+1,updated_at=clock_timestamp()
        WHERE `+position+` AND next_offset=$5 RETURNING next_offset`, c.Tenant, c.Binding, c.Channel, c.group(), e.offset).Scan(&next)
	if err != nil {
		return 0, false, err
	}

	return next, duplicate, tx.Commit()
}

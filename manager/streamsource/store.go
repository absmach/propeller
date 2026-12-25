package streamsource

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/google/uuid"
)

var (
	ErrGap          = errors.New("stream retention gap")
	ErrBackpressure = execution.ErrStreamCapacity
	ErrRulePending  = errors.New("stream waiting for Atom rule reconciliation")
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
	if e.input.Tenant == "" || e.receipt != uuid.Nil {
		return nil
	}
	v, err := generation(ctx, tx, e.input.Tenant)
	if err != nil {
		return err
	}
	if v.epoch != e.epoch || !e.until.IsZero() && !e.until.After(v.now) {
		return errChanged
	}
	if expiry := e.index.firstExpiry; expiry.Valid && !expiry.Time.After(v.now) {
		if err := e.checkHolds(ctx, tx, v); err != nil {
			return err
		}
	}
	if v.refresh != e.index.refresh {
		return e.checkRenewals(ctx, tx, v)
	}

	return nil
}

// A transient hold must not turn a reading into a permanent empty or
// partial receipt. The failure can change while atom_until stays at
// -infinity, so consult the current binding before moving this cursor.
// Read its generation in the same statement snapshot. A renewal between
// generation() and this query can clear the hold and restore a missing rule.
func (e *event) checkHolds(ctx context.Context, tx *sql.Tx, v version) error {
	src := e.input.Source
	var current, waiting bool
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(epoch,0)=$4 AND COALESCE(refresh,0)=$5,
        EXISTS(SELECT 1 `+activeRoute+`
        AND t.atom_until <= $6::timestamptz AND EXISTS (
            SELECT FROM execution_atom_bindings b
            WHERE b.tenant=t.tenant AND b.trigger_id=t.trigger_id
            AND b.failure IN ('','unavailable','changed','not_ready')
        )) FROM (SELECT $1::text AS tenant) AS route LEFT JOIN execution_stream_epochs USING(tenant)`,
		e.input.Tenant, src.Binding, src.Channel, v.epoch, v.refresh, v.now).Scan(&current, &waiting)
	if err != nil {
		return err
	}
	if !current {
		return errChanged
	}
	if waiting {
		return ErrRulePending
	}

	return nil
}

// An extension can commit after the previous lease expired. A reader in
// that interval may have skipped the rule or loaded an index without it.
// Recheck the route only on refresh. An extension of a still-eligible
// rule or a renewal on a different route does not require reauthorization.
func (e *event) checkRenewals(ctx context.Context, tx *sql.Tx, v version) error {
	seen := make([]string, 0, len(e.index.entries))
	for i := range e.index.entries {
		item := &e.index.entries[i]
		if !item.until.Valid || item.until.Time.After(e.asOf) {
			seen = append(seen, item.Trigger.TriggerID)
		}
	}
	// Use the same eligibility instant as the hold check. A subsequent
	// refresh or invalidation must not hide a newly eligible rule.
	var changed bool
	src := e.input.Source
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(epoch,0)<>$5 OR COALESCE(refresh,0)<>$6 OR
        EXISTS(SELECT 1 `+activeRoute+`
        AND COALESCE((to_jsonb(t)->>'atom_until')::timestamptz > $7::timestamptz, true)
        AND NOT (t.trigger_id=ANY($4::text[])))
        FROM (SELECT $1::text AS tenant) AS route LEFT JOIN execution_stream_epochs USING(tenant)`,
		e.input.Tenant, src.Binding, src.Channel, seen, v.epoch, v.refresh, v.now).Scan(&changed)
	if err != nil {
		return err
	}
	if changed {
		return errChanged
	}

	return nil
}

func (c Config) record(ctx context.Context, tx *sql.Tx, e *event) (bool, error) {
	if e.receipt != uuid.Nil || e.reason != "" {
		if err := c.confirm(ctx, tx, e); err != nil {
			return false, err
		}
		if e.reason == "" {
			return true, nil
		}
	}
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
	// A newly published revision may reject the old selection's arguments.
	// AcceptInTx rolls back to its savepoint on validation failure.
	if errors.Is(err, execution.ErrInvalid) {
		if changed := e.fence(ctx, tx); changed != nil {
			return false, changed
		}
	}
	if err != nil {
		return false, err
	}
	// A competing group may have won after prepare. Reselect locally
	// so its exact pins pass the same replay authorization.
	if receipt.Duplicate {
		return false, errChanged
	}
	if len(receipt.Runs) != len(ids) {
		return false, errChanged
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO execution_stream_origins
        (tenant,receipt_id,stream_id,queue_name,stream_offset,subtopic,protocol,trace_parent,state_key,max_pending)
        VALUES ($1,$2,$3,$4,$5,$6,'mqtt',$7,$8,$9)`, c.Tenant, receipt.ID, c.StreamID, c.Queue, e.offset, c.Subtopic, e.parent, c.StateKey, c.MaxPending)
	if err == nil && len(e.matches) > 0 {
		err = execution.CheckStreamCapacity(ctx, tx, c.Tenant, receipt.ID)
	}

	return false, err
}

// GapError contains only numeric offsets, safe for operator diagnostics.
type GapError struct {
	Expected int64
	Received int64
}

func (g *GapError) Unwrap() error { return ErrGap }

func (g *GapError) Error() string {
	return fmt.Sprintf("%s: expected offset %d, received %d. Restore missing records before resuming", ErrGap, g.Expected, g.Received)
}

func gap(want, got int64) error {
	return &GapError{Expected: want, Received: got}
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
		if err := c.confirmEarlier(ctx, tx, e); err != nil {
			return 0, false, err
		}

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

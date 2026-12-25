package streamsource

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"errors"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/google/uuid"
)

const receiptKey = `r.tenant=$1 AND r.source_type='stream' AND r.binding=$2 AND r.channel=$3 AND r.event_id=$4`

// Check retained identity before consulting current filters or recording a
// rejection. The input has already passed through the broker metadata decoder.
// A malformed replacement for a previously accepted offset is a conflict.
func (m *Manager) replay(ctx context.Context, e *event) (bool, error) {
	c, in := m.cfg, e.input
	digest := sha256.Sum256(in.Payload)
	var same bool
	err := m.db.QueryRowContext(ctx, `SELECT r.receipt_id,
        r.actor=$5 AND r.event_time=$6 AND r.payload_digest=$7 AND r.trace_id=$8 AND EXISTS (
            SELECT FROM execution_stream_origins o WHERE o.tenant=r.tenant AND o.receipt_id=r.receipt_id
                AND o.stream_id=$9 AND o.queue_name=$10 AND o.stream_offset=$11 AND o.subtopic=$12
                AND o.protocol='mqtt' AND o.trace_parent=$13 AND o.state_key=$14)
        FROM execution_receipts r WHERE `+receiptKey, c.Tenant, c.Binding, c.Channel, in.EventID,
		in.Actor, in.EventTime, digest[:], in.TraceID, c.StreamID, c.Queue, e.offset, c.Subtopic, e.parent, c.StateKey).Scan(&e.receipt, &same)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !same || e.reason != "" {
		return false, execution.ErrReceiptConflict
	}

	// No authorization RPC under database locks. Authorize the original
	// versions, even if they have since been replaced, paused or retired.
	pinned, err := m.pinned(ctx, e.receipt)
	if err != nil {
		return false, err
	}
	for i := range pinned {
		if err := m.authority.AuthorizeInput(ctx, pinned[i], in); err != nil {
			return false, err
		}
	}

	return true, nil
}

func (m *Manager) pinned(ctx context.Context, receipt uuid.UUID) ([]execution.Trigger, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT v.definition FROM execution_runs r
        LEFT JOIN execution_trigger_versions v ON (r.tenant,r.trigger_id,r.revision)=(v.tenant,v.trigger_id,v.revision)
            AND v.verified AND v.definition->>'runAs'=r.principal
        WHERE r.tenant=$1 AND r.receipt_id=$2 ORDER BY r.trigger_id COLLATE "C" LIMIT $3`,
		m.cfg.Tenant, receipt, execution.MaxCandidates+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pinned []execution.Trigger
	for rows.Next() {
		var raw []byte
		var t execution.Trigger
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if len(pinned) >= execution.MaxCandidates || json.Unmarshal(raw, &t) != nil ||
			t.Tenant != m.cfg.Tenant || t.Source != m.cfg.source() {
			return nil, execution.ErrReceiptConflict
		}
		pinned = append(pinned, t)
	}

	return pinned, rows.Err()
}

// Recheck the immutable receipt identity under the position lock. Cleanup
// must not replace the authorized receipt between the lookup and commit.
func (c Config) confirm(ctx context.Context, tx *sql.Tx, e *event) error {
	var id uuid.UUID
	err := tx.QueryRowContext(ctx, `SELECT r.receipt_id FROM execution_receipts r WHERE `+receiptKey+` FOR KEY SHARE`,
		c.Tenant, c.Binding, c.Channel, e.input.EventID).Scan(&id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if e.receipt != uuid.Nil && id != e.receipt {
		return execution.ErrReceiptConflict
	}
	if id != e.receipt {
		return errChanged
	}

	return nil
}

// A redelivery below the cursor must have durable evidence. Previously
// rejected offsets have no retained payload or execution receipt.
func (c Config) confirmEarlier(ctx context.Context, tx *sql.Tx, e *event) error {
	if err := c.confirm(ctx, tx, e); err != nil || e.receipt != uuid.Nil {
		return err
	}
	var rejected bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM execution_stream_rejections WHERE `+position+` AND stream_offset=$5)`,
		c.Tenant, c.Binding, c.Channel, c.group(), e.offset).Scan(&rejected)
	if err != nil {
		return err
	}
	if !rejected {
		return ErrPosition
	}

	return nil
}

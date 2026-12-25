package delivery

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/actions"
	"github.com/google/uuid"
)

// A reservation survives a crash, even if the host never learns whether
// it committed. Only a positively unaccepted send may be attempted again.
func (b binding) reserve(ctx context.Context, e actions.Effect, digest []byte) (bool, execution.Delivery) {
	// A pool wait cannot have submitted the reservation. Once the query
	// starts, an error can also mean that its commit reply was lost.
	conn, err := b.db.Conn(ctx)
	if err != nil {
		return false, execution.NotSent
	}
	var attempt uuid.UUID
	err = conn.QueryRowContext(ctx, `INSERT INTO execution_deliveries
		(tenant,delivery_key,request_digest,attempt,outcome) VALUES ($1,$2,$3,$4,'unknown')
		ON CONFLICT (tenant,delivery_key) DO UPDATE SET attempt=$4,outcome='unknown',updated_at=clock_timestamp()
		WHERE execution_deliveries.request_digest=$3 AND execution_deliveries.attempt<>$4
			AND execution_deliveries.outcome IN ('not_sent','refused')
		RETURNING attempt`, e.Tenant, e.Key, digest, e.AttemptID).Scan(&attempt)
	_ = conn.Close() // Release before recorded, including on single-connection pools.
	if errors.Is(err, sql.ErrNoRows) {
		outcome, _ := b.recorded(ctx, e, digest)

		return false, outcome
	}
	if err != nil || attempt != e.AttemptID {
		return false, execution.Unknown
	}

	return true, execution.Unknown
}

func (b binding) recorded(ctx context.Context, e actions.Effect, digest []byte) (execution.Delivery, bool) {
	var (
		attempt uuid.UUID
		got     []byte
		outcome execution.Delivery
	)
	err := b.db.QueryRowContext(ctx, `SELECT request_digest,outcome,attempt FROM execution_deliveries
		WHERE tenant=$1 AND delivery_key=$2`, e.Tenant, e.Key).Scan(&got, &outcome, &attempt)
	if err != nil {
		return execution.Unknown, false
	}
	if !bytes.Equal(got, digest) {
		return execution.Refused, false
	}

	// Proof of non-acceptance covers only the recorded attempt.
	if (outcome == execution.NotSent || outcome == execution.Refused) && attempt != e.AttemptID {
		return execution.Unknown, false
	}

	return outcome, true
}

type result struct {
	outcome execution.Delivery
	receipt string
}

func (b binding) dispatch(ctx context.Context, e actions.Effect, digest []byte, access Access, submit func(context.Context) result) execution.Delivery {
	if err := b.check(ctx, access); err != nil {
		return before(err)
	}
	if reserved, outcome := b.reserve(ctx, e, digest); !reserved {
		return outcome
	}

	// Leave a fraction of the remaining budget for durable completion.
	deadline, _ := ctx.Deadline()
	send, cancel := context.WithTimeout(ctx, time.Until(deadline)*4/5)
	defer cancel()
	var r result
	if err := b.check(send, access); err != nil {
		r.outcome = before(err)
	} else {
		r = submit(send)
	}
	var receipt []byte
	switch r.outcome {
	case execution.Confirmed:
		if r.receipt == "" {
			return execution.Unknown
		}
		sum := sha256.Sum256([]byte(r.receipt))
		receipt = sum[:]
	case execution.NotSent, execution.Refused:
	case execution.Unknown:
		return execution.Unknown
	default:
		return execution.Unknown
	}
	res, err := b.db.ExecContext(ctx, `UPDATE execution_deliveries SET outcome=$5,receipt_digest=$6,updated_at=clock_timestamp()
		WHERE tenant=$1 AND delivery_key=$2 AND request_digest=$3 AND attempt=$4 AND outcome='unknown'`,
		e.Tenant, e.Key, digest, e.AttemptID, r.outcome, receipt)
	if err != nil {
		return execution.Unknown
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return execution.Unknown
	}

	return r.outcome
}

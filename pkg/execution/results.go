package execution

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"

	"github.com/google/uuid"
)

// Assign commits dispatch intent before publication. Placement, readiness
// and authorization are the caller's responsibility, outside this transaction.
func (s *PostgresStore) Assign(ctx context.Context, tok Token, worker Assignment) error {
	return s.withLease(ctx, tok, func(tx *sql.Tx, a current) error {
		if a.stage != Compute || a.WorkerID != "" || !identifier.MatchString(worker.WorkerID) ||
			a.TaskID != worker.TaskID || a.Digest != worker.Digest {
			return ErrConflict
		}

		return a.dispatch(ctx, tx, worker.WorkerID)
	})
}

func (a current) dispatch(ctx context.Context, tx *sql.Tx, worker string) error {
	// An edit does not invalidate historical versions. Pause or retirement
	// prevents new dispatch intent for every revision of the binding.
	var active bool
	err := tx.QueryRowContext(ctx, `SELECT lifecycle = 'active' FROM execution_triggers
		WHERE tenant = $1 AND trigger_id = $2 FOR SHARE`, a.Tenant, a.key.TriggerID).Scan(&active)
	if err != nil {
		return err
	}
	if !active {
		return ErrInactive
	}

	return changed(tx.ExecContext(ctx, `UPDATE execution_attempts SET worker_id = $4, dispatched_at = clock_timestamp()
		WHERE tenant = $1 AND run_id = $2 AND generation = $3 AND dispatched_at IS NULL
		AND lease_until > clock_timestamp()`, a.Tenant, a.ID, a.Generation, worker))
}

func changed(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConflict
	}

	return nil
}

// Complete validates against the verified historical snapshot. Only a true
// boolean selecting a reviewed output enters the application queue.
func (s *PostgresStore) Complete(ctx context.Context, tok Token, worker Assignment, result jsontext.Value) error {
	return s.withLease(ctx, tok, func(tx *sql.Tx, a current) error {
		if a.stage != Compute || a.WorkerID == "" || a.Assignment != worker {
			return ErrConflict
		}
		// Same verified lookup as Registry.Pinned, on this transaction.
		pinned, err := version(ctx, tx, a.key, a.revision, false)
		if err != nil {
			return err
		}
		action, selected, err := pinned.ResultAction(result)
		if err != nil {
			return err
		}
		a.result = result
		if !selected {
			return a.finish(ctx, tx, Succeeded, "")
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO execution_actions (tenant, run_id, template, output_id)
			VALUES ($1,$2,$3,$4)`, a.Tenant, a.ID, action.ActionTemplate, action.OutputID); err != nil {
			return err
		}

		return a.finish(ctx, tx, Applying, "")
	})
}

// Fail closes a computation or a pre-send failure. Supply an empty assignment
// before dispatch. Once sending, the sole completion path is FinishAction.
func (s *PostgresStore) Fail(ctx context.Context, tok Token, worker Assignment, why Failure) error {
	return s.withLease(ctx, tok, func(tx *sql.Tx, a current) error {
		if a.actionState == ActionSending || (a.WorkerID == "" && worker != (Assignment{})) ||
			(a.WorkerID != "" && a.Assignment != worker) {
			return ErrConflict
		}
		switch why {
		case Unavailable, WorkerTimeout:
			if why == WorkerTimeout && (a.stage != Compute || a.WorkerID == "") {
				return ErrInvalid
			}

			return a.finish(ctx, tx, Retryable, string(why))
		case Denied, InvalidResult, Rejected:
			return a.finish(ctx, tx, Failed, string(why))
		default:
			return ErrInvalid
		}
	})
}

// BeginAction reserves a single send. Recheck present permissions and any
// stricter destination guards separately. Never send if this returns an error.
func (s *PostgresStore) BeginAction(ctx context.Context, tok Token, key uuid.UUID) error {
	return s.withLease(ctx, tok, func(tx *sql.Tx, a current) error {
		if a.stage != Apply || a.actionKey != key || a.actionState != ActionPending {
			return ErrConflict
		}
		if err := changed(tx.ExecContext(ctx, `UPDATE execution_actions SET state = 'sending'
			WHERE tenant = $1 AND run_id = $2 AND action_key = $3`, tok.Tenant, tok.ID, key)); err != nil {
			return err
		}

		return a.dispatch(ctx, tx, "")
	})
}

// FinishAction records a delivery outcome. NotSent requires positive
// evidence of non-acceptance. A lost acknowledgement is Unknown.
func (s *PostgresStore) FinishAction(ctx context.Context, tok Token, key uuid.UUID, delivery Delivery) error {
	return s.withLease(ctx, tok, func(tx *sql.Tx, a current) error {
		if a.stage != Apply || a.actionKey != key || a.actionState != ActionSending {
			return ErrConflict
		}
		switch delivery {
		case Confirmed:
			return a.finish(ctx, tx, Succeeded, "")
		case NotSent:
			return a.finish(ctx, tx, Retryable, "not_sent")
		case Refused:
			return a.finish(ctx, tx, Failed, "refused")
		case Unknown:
			return a.finish(ctx, tx, Uncertain, "delivery_unknown")
		default:
			return ErrInvalid
		}
	})
}

// Reconcile requires independent evidence for the original key. NotSent
// resolves to failed so a new send still requires an authorized explicit Retry.
func (s *PostgresStore) Reconcile(ctx context.Context, id RunID, generation int64, key uuid.UUID, evidence Delivery) error {
	state, next, reason := Succeeded, ActionConfirmed, ""
	switch evidence {
	case Confirmed:
	case NotSent:
		state, next, reason = Failed, ActionFailed, "not_sent"
	case Refused, Unknown:
		return ErrInvalid
	default:
		return ErrInvalid
	}

	return s.transact(ctx, func(tx *sql.Tx) error {
		var receipt uuid.UUID
		err := tx.QueryRowContext(ctx, `UPDATE execution_runs SET state = $4, reason = $5, finished_at = clock_timestamp()
			WHERE tenant = $1 AND run_id = $2 AND generation = $3 AND state = 'uncertain' RETURNING receipt_id`,
			id.Tenant, id.ID, generation, state, reason).Scan(&receipt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		if err := changed(tx.ExecContext(ctx, `UPDATE execution_actions SET state = $4
			WHERE tenant = $1 AND run_id = $2 AND action_key = $3 AND state = 'uncertain'`,
			id.Tenant, id.ID, key, next)); err != nil {
			return err
		}

		return closeRun(ctx, tx, id.Tenant, receipt)
	})
}

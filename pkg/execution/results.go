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

// CheckAssignment is the final local check before invocation. Check both
// the current attempt and the source in one snapshot after transport setup.
// A newer active revision does not change a run's immutable pins.
func (s *PostgresStore) CheckAssignment(ctx context.Context, tok Token, workerID string) error {
	var active, hold bool
	err := s.db.QueryRowContext(ctx, `SELECT `+eligible+`, `+held+`
		FROM execution_attempts a JOIN execution_runs r USING (tenant,run_id,generation)
		JOIN execution_triggers t USING (tenant,trigger_id)
		WHERE r.tenant=$1 AND r.run_id=$2 AND r.generation=$3 AND a.attempt_id=$4
			AND a.worker_id=$5 AND a.stage='compute' AND a.dispatched_at IS NOT NULL
			AND a.finished_at IS NULL AND r.state='running' AND r.lease_until>clock_timestamp()`,
		tok.Tenant, tok.ID, tok.Generation, tok.AttemptID, workerID).Scan(&active, &hold)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	if hold {
		return ErrHeld
	}
	if !active {
		return ErrInactive
	}

	return nil
}

func (a current) dispatch(ctx context.Context, tx *sql.Tx, worker string) error {
	// A lock wait can outlive either lease. Lock the binding and attempt
	// before sampling the exact dispatch time used for both comparisons.
	// Use a fresh statement snapshot for the source failure after a wait
	// behind a refresh that may have updated both tables.
	if _, err := tx.ExecContext(ctx, `SELECT FROM execution_triggers t JOIN execution_attempts a ON a.tenant=t.tenant
		WHERE t.tenant=$1 AND t.trigger_id=$2 AND a.run_id=$3 AND a.generation=$4
		FOR SHARE OF t FOR UPDATE OF a`, a.Tenant, a.key.TriggerID, a.ID, a.Generation); err != nil {
		return err
	}
	var active, hold, sent bool
	err := tx.QueryRowContext(ctx, `WITH intent AS MATERIALIZED (
			SELECT t.tenant, t.trigger_id, t.lifecycle, t.atom_until, a.lease_until, clock_timestamp() AS at
			FROM execution_triggers t JOIN execution_attempts a ON a.tenant=t.tenant
			WHERE t.tenant=$1 AND t.trigger_id=$2 AND a.run_id=$3 AND a.generation=$4
		), decision AS MATERIALIZED (
			SELECT at, lease_until, `+held+` AS hold, lifecycle='active' AND (atom_until IS NULL OR atom_until > at) AS active
			FROM intent t
		), dispatched AS (
			UPDATE execution_attempts a SET worker_id=$5, dispatched_at=d.at FROM decision d
			WHERE a.tenant=$1 AND a.run_id=$3 AND a.generation=$4 AND a.dispatched_at IS NULL
			  AND d.active AND NOT d.hold AND d.lease_until > d.at RETURNING 1
		) SELECT active, hold, EXISTS(SELECT FROM dispatched) FROM decision`,
		a.Tenant, a.key.TriggerID, a.ID, a.Generation, worker).Scan(&active, &hold, &sent)
	if err != nil {
		return err
	}
	if hold {
		return ErrHeld
	}
	if !active {
		return ErrInactive
	}
	if !sent {
		return ErrConflict
	}

	return nil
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

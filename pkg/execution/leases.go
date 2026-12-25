package execution

import (
	"context"
	"database/sql"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/google/uuid"
)

// Match the temporary observations in atomsource.Service.observed. A failed
// manual activation is independent of the last published revision. Only a
// managed binding can hold that revision, and a definite refusal must still
// reach admission so the run closes with its denial.
const held = `(t.lifecycle = 'paused' OR (t.lifecycle = 'active' AND EXISTS (
	SELECT FROM execution_atom_bindings b WHERE b.tenant = t.tenant AND b.trigger_id = t.trigger_id
	AND (b.failure IN ('not_ready','unavailable','changed')
		OR (b.failure = '' AND t.atom_until <= clock_timestamp()))
)))`

const claimSQL = `WITH ready AS (
	SELECT r.tenant, r.run_id FROM execution_runs r JOIN execution_triggers t USING (tenant, trigger_id)
	WHERE r.tenant = $1 AND r.due_at <= statement_timestamp() AND NOT ` + held + `
	ORDER BY r.due_at, r.run_id LIMIT $2 FOR UPDATE OF r SKIP LOCKED
), leased AS (
	UPDATE execution_runs r SET due_at = NULL,
		lease_until = clock_timestamp() + $3 * interval '1 millisecond',
		state = CASE WHEN result IS NULL THEN 'running' ELSE 'applying' END,
		generation = generation + 1, tries = tries + 1, reason = ''
	FROM ready WHERE (r.tenant, r.run_id) = (ready.tenant, ready.run_id)
	RETURNING r.tenant, r.run_id, r.generation, r.state, r.lease_until
)
INSERT INTO execution_attempts (tenant, run_id, generation, stage, lease_until)
	SELECT tenant, run_id, generation,
		CASE WHEN state = 'running' THEN 'compute' ELSE 'apply' END, lease_until FROM leased
	RETURNING run_id, generation, attempt_id, stage, lease_until`

func (s *PostgresStore) Claim(ctx context.Context, tenant string, limit int, ttl time.Duration) ([]Claim, error) {
	if !validBatch(tenant, limit) || ttl < time.Second || ttl > MaxLease {
		return nil, ErrInvalid
	}
	s.gate.RLock()
	defer s.gate.RUnlock()
	if s.stopped {
		return nil, ErrStopped
	}
	var batch []Claim
	err := s.transact(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, claimSQL, tenant, limit, ttl.Milliseconds())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c Claim
			c.Tenant = tenant
			if err := rows.Scan(&c.ID, &c.Generation, &c.AttemptID, &c.Stage, &c.LeaseUntil); err != nil {
				return err
			}
			batch = append(batch, c)
		}

		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	return batch, nil
}

// StopClaims waits for in-progress claims to commit or roll back. Cancel the
// claim loop context first. Existing assignments can still report results.
func (s *PostgresStore) StopClaims() {
	s.gate.Lock()
	defer s.gate.Unlock()
	s.stopped = true
}

// Select by expiry, then visit receipt counters in a common lock order
// when two reapers close different runs in the same receipt groups.
const expiredSQL = `WITH expired AS (
	SELECT run_id, generation, receipt_id FROM execution_runs
	WHERE tenant = $1 AND lease_until <= statement_timestamp()
	ORDER BY lease_until, run_id LIMIT $2 FOR UPDATE SKIP LOCKED
) SELECT run_id, generation FROM expired ORDER BY receipt_id, run_id`

// ReapExpired closes a bounded batch. A published computation is safe to
// recompute. A possibly sent effect must wait for explicit reconciliation.
func (s *PostgresStore) ReapExpired(ctx context.Context, tenant string, limit int) (int64, error) {
	if !validBatch(tenant, limit) {
		return 0, ErrInvalid
	}
	var expired []Token
	err := s.transact(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, expiredSQL, tenant, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var tok Token
			tok.Tenant = tenant
			if err := rows.Scan(&tok.ID, &tok.Generation); err != nil {
				return err
			}
			expired = append(expired, tok)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, tok := range expired {
			a, err := loadAttempt(ctx, tx, tok)
			if err != nil {
				return err
			}
			a.expired = true
			if err := a.expire(ctx, tx); err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		return 0, err
	}

	return int64(len(expired)), nil
}

// All mutations lock the run first, then read its attempt in a fresh
// statement. This also serializes cancellation with dispatch and sending.
type current struct {
	Token
	Assignment

	key         Key
	result      []byte
	stage       Stage
	tries       int
	revision    int64
	actionKey   uuid.UUID
	actionState ActionState
	expired     bool
}

func loadAttempt(ctx context.Context, tx *sql.Tx, tok Token) (current, error) {
	var a current
	a.Token = tok
	a.key.Tenant = tok.Tenant
	err := tx.QueryRowContext(ctx, `SELECT a.attempt_id, a.stage, a.worker_id, r.tries, r.trigger_id,
			r.revision, v.task_id, f.manifest->>'digest', p.action_key, COALESCE(p.state, '')
		FROM execution_runs r JOIN execution_attempts a USING (tenant, run_id, generation)
		JOIN execution_trigger_versions v USING (tenant, trigger_id, revision)
		JOIN execution_functions f ON f.tenant = v.tenant AND f.version = v.function_version
		LEFT JOIN execution_actions p ON p.tenant = r.tenant AND p.run_id = r.run_id
		WHERE r.tenant = $1 AND r.run_id = $2 AND r.generation = $3 AND a.finished_at IS NULL`,
		tok.Tenant, tok.ID, tok.Generation).Scan(&a.AttemptID, &a.stage, &a.WorkerID, &a.tries,
		&a.key.TriggerID, &a.revision, &a.TaskID, &a.Digest, &a.actionKey, &a.actionState)
	if errors.Is(err, sql.ErrNoRows) {
		return current{}, ErrConflict
	}

	return a, err
}

func (s *PostgresStore) withLease(ctx context.Context, tok Token, fn func(*sql.Tx, current) error) error {
	return s.transact(ctx, func(tx *sql.Tx) error {
		var live bool
		err := tx.QueryRowContext(ctx, `SELECT lease_until > clock_timestamp() FROM execution_runs
			WHERE tenant = $1 AND run_id = $2 AND generation = $3 AND lease_until IS NOT NULL FOR UPDATE`,
			tok.Tenant, tok.ID, tok.Generation).Scan(&live)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		if !live {
			return ErrConflict
		}
		a, err := loadAttempt(ctx, tx, tok)
		if err != nil {
			return err
		}
		if a.AttemptID != tok.AttemptID {
			return ErrConflict
		}

		return fn(tx, a)
	})
}

func (a current) expire(ctx context.Context, tx *sql.Tx) error {
	switch {
	case a.actionState == ActionSending:
		return a.finish(ctx, tx, Uncertain, "delivery_unknown")
	case a.WorkerID != "":
		return a.finish(ctx, tx, Retryable, "reply_unknown")
	}
	// Without an intent, a crash during a hold is safe to release. Never
	// infer non-publication from the current trigger after an intent.
	return a.retryUnsent(ctx, tx, "lease_expired")
}

// A temporary admission failure can precede the usual lifecycle check.
// Check the durable hold before spending the retry, even on the final try.
func (a current) retryUnsent(ctx context.Context, tx *sql.Tx, reason string) error {
	var hold bool
	if err := tx.QueryRowContext(ctx, `SELECT `+held+` FROM execution_triggers t
		WHERE tenant=$1 AND trigger_id=$2`, a.Tenant, a.key.TriggerID).Scan(&hold); err != nil {
		return err
	}
	if hold {
		return a.release(ctx, tx)
	}

	return a.finish(ctx, tx, Retryable, reason)
}

// Release closes an attempt stopped by ErrHeld before any application bytes
// were sent. Supply the exact committed intent, or zero values before intent.
// A lost reply or ambiguous publication must never use this path.
func (s *PostgresStore) Release(ctx context.Context, tok Token, worker Assignment, reservedKey uuid.UUID) error {
	return s.closeUnsent(ctx, tok, worker, reservedKey, true)
}

// FailAdmission records a temporary failure before transmission. A durable
// hold refunds this lease. Otherwise normal retry accounting applies.
// A worker response or possible send must instead use Fail or FinishAction.
func (s *PostgresStore) FailAdmission(ctx context.Context, tok Token, worker Assignment, reservedKey uuid.UUID) error {
	return s.closeUnsent(ctx, tok, worker, reservedKey, false)
}

func (s *PostgresStore) closeUnsent(ctx context.Context, tok Token, worker Assignment, reservedKey uuid.UUID, observedHold bool) error {
	return s.withLease(ctx, tok, func(tx *sql.Tx, a current) error {
		if (a.WorkerID == "" && worker != (Assignment{})) || (a.WorkerID != "" && a.Assignment != worker) ||
			(a.actionState == ActionSending && a.actionKey != reservedKey) ||
			(a.actionState != ActionSending && reservedKey != uuid.Nil) {
			return ErrConflict
		}
		if observedHold {
			return a.release(ctx, tx)
		}
		if a.actionState == ActionSending {
			return a.retryUnsent(ctx, tx, "not_sent")
		}

		return a.retryUnsent(ctx, tx, string(Unavailable))
	})
}

// Keep the generation and attempt history, but refund exactly this lease.
// The result, action key and receipt stay open through arbitrarily many holds.
func (a current) release(ctx context.Context, tx *sql.Tx) error {
	if a.actionState == ActionSending {
		if err := changed(tx.ExecContext(ctx, `UPDATE execution_actions SET state='pending'
			WHERE tenant=$1 AND run_id=$2 AND action_key=$3 AND state='sending'`,
			a.Tenant, a.ID, a.actionKey)); err != nil {
			return err
		}
	}
	if err := changed(tx.ExecContext(ctx, `UPDATE execution_attempts SET finished_at=clock_timestamp(), outcome='held'
		WHERE tenant=$1 AND run_id=$2 AND generation=$3 AND finished_at IS NULL`,
		a.Tenant, a.ID, a.Generation)); err != nil {
		return err
	}

	return changed(tx.ExecContext(ctx, `UPDATE execution_runs SET lease_until=NULL, due_at=clock_timestamp(),
		tries=tries-1, state=CASE WHEN result IS NULL THEN 'queued' ELSE 'applying' END
		WHERE tenant=$1 AND run_id=$2 AND generation=$3 AND ($4 OR lease_until>clock_timestamp())`,
		a.Tenant, a.ID, a.Generation, a.expired))
}

func (a current) finish(ctx context.Context, tx *sql.Tx, state RunState, reason string) error {
	var delay time.Duration
	if state == Retryable {
		if a.tries >= MaxAttempts {
			state = Failed
		} else {
			// Equal jitter between half and all of the exponential delay.
			maximum := time.Second << a.tries
			delay = maximum/2 + rand.N(maximum/2)
		}
	}
	if a.stage == Apply {
		next := map[RunState]ActionState{
			Retryable: ActionPending, Failed: ActionFailed,
			Succeeded: ActionConfirmed, Uncertain: ActionUncertain,
		}
		if _, err := tx.ExecContext(ctx, `UPDATE execution_actions SET state = $3
			WHERE tenant = $1 AND run_id = $2`, a.Tenant, a.ID, next[state]); err != nil {
			return err
		}
	}
	outcome := reason
	if outcome == "" {
		outcome = string(state)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE execution_attempts SET finished_at = clock_timestamp(), outcome = $4
		WHERE tenant = $1 AND run_id = $2 AND generation = $3`, a.Tenant, a.ID, a.Generation, outcome); err != nil {
		return err
	}
	var receipt uuid.UUID
	err := tx.QueryRowContext(ctx, `UPDATE execution_runs SET state = $4, reason = $5, lease_until = NULL, result = COALESCE($8::bytea, result),
		tries = CASE WHEN $4 = 'applying' THEN 0 ELSE tries END,
		due_at = CASE WHEN $4 IN ('retryable','applying') THEN clock_timestamp() + $6 * interval '1 millisecond' END,
		finished_at = CASE WHEN $4 IN ('succeeded','failed') THEN clock_timestamp() END
		WHERE tenant = $1 AND run_id = $2 AND generation = $3 AND ($7 OR lease_until > clock_timestamp())
		RETURNING receipt_id`, a.Tenant, a.ID, a.Generation, state, reason, delay.Milliseconds(), a.expired, a.result).Scan(&receipt)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	if state == Succeeded || state == Failed {
		return closeRun(ctx, tx, a.Tenant, receipt)
	}

	return nil
}

// Track only fully settled receipt groups in the cleanup index. Uncertain
// actions remain open, even when the source event is far outside its window.
func closeRun(ctx context.Context, tx *sql.Tx, tenant string, receipt uuid.UUID) error {
	_, err := tx.ExecContext(ctx, `UPDATE execution_receipts SET open_runs = open_runs - 1,
		purge_after = CASE WHEN open_runs = 1 THEN clock_timestamp() + interval '720 hours' END
		WHERE tenant = $1 AND receipt_id = $2`, tenant, receipt)

	return err
}

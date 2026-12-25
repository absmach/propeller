package execution

import (
	"context"
	"errors"
)

// ErrApprovalUnavailable identifies a transient publication check failure.
var ErrApprovalUnavailable = errors.New("publication approval unavailable")

type publicationCheckKey struct{}

// WithPublicationCheck binds the requesting operator's authorization to this
// activation or resume. Worker readiness may take long enough for that grant
// to change. The registry repeats the check without holding a database lock.
func WithPublicationCheck(ctx context.Context, check func(context.Context, Key) error) context.Context {
	return context.WithValue(ctx, publicationCheckKey{}, check)
}

// Activate publishes the latest draft or rolls back to a previously verified
// revision. A pending attempt can be retried after a crash with the current
// generation. A newer save, activation or retirement fences old replies.
func (r *PostgresRegistry) Activate(ctx context.Context, key Key, expectedGeneration, revision int64) (Status, error) {
	pending, err := scanStatus(r.db.QueryRowContext(ctx, `UPDATE execution_triggers t
		SET generation = generation + 1, pending_generation = generation + 1,
			desired_revision = $4, activation = 'pending', failure = ''
		WHERE tenant = $1 AND trigger_id = $2 AND generation = $3 AND lifecycle <> 'retired'
			AND (latest_revision = $4 OR EXISTS (
				SELECT 1 FROM execution_trigger_versions v
				WHERE v.tenant = t.tenant AND v.trigger_id = t.trigger_id AND v.revision = $4 AND v.verified
			)) RETURNING `+statusColumns, key.Tenant, key.TriggerID, expectedGeneration, revision), ErrConflict)
	if err != nil {
		return Status{}, err
	}

	// No transaction or row lock spans the catalog and worker checks.
	s, err := version(ctx, r.db, key, revision, true)
	if err != nil {
		return pending, err
	}
	if err := r.check(ctx, key, s); err != nil {
		status, storeErr := scanStatus(r.db.QueryRowContext(ctx, `UPDATE execution_triggers
			SET generation = generation + 1, pending_generation = NULL, activation = 'failed', failure = $4
			WHERE tenant = $1 AND trigger_id = $2 AND pending_generation = $3 RETURNING `+statusColumns,
			key.Tenant, key.TriggerID, pending.Generation, failureCode(err)), ErrConflict)
		if storeErr != nil {
			return Status{}, storeErr
		}

		return status, err
	}

	// The verified flag and pointer become visible in the same statement.
	// A pause only changes the lifecycle and never gets cleared here.
	return scanStatus(r.db.QueryRowContext(ctx, `WITH published AS (
		UPDATE execution_triggers SET generation = generation + 1, pending_generation = NULL,
			active_revision = desired_revision, activation = 'ready',
			lifecycle = CASE WHEN lifecycle = 'draft' THEN 'active' ELSE lifecycle END
		WHERE tenant = $1 AND trigger_id = $2 AND pending_generation = $3
		RETURNING `+statusColumns+`
	), verified AS (
		UPDATE execution_trigger_versions v SET verified = TRUE FROM published p
		WHERE v.tenant = $1 AND v.trigger_id = $2 AND v.revision = p.active_revision
	) SELECT `+statusColumns+` FROM published`, key.Tenant, key.TriggerID, pending.Generation), ErrConflict)
}

// A shared task can have distinct worker grants for different triggers.
// Carry the key through every probe, including resume and Atom publication.
type triggerReadiness interface {
	CheckTrigger(ctx context.Context, key Key, taskID string, function FunctionVersion) (Confirmation, error)
}

func (r *PostgresRegistry) probe(ctx context.Context, key Key, s Snapshot) (Confirmation, error) {
	if scoped, ok := r.readiness.(triggerReadiness); ok {
		return scoped.CheckTrigger(ctx, key, s.TaskID, s.Function)
	}

	return r.readiness.Check(ctx, key.Tenant, s.TaskID, s.Function)
}

func (r *PostgresRegistry) check(ctx context.Context, key Key, s Snapshot) error {
	if err := r.validate(ctx, key, s); err != nil {
		return err
	}
	f := s.Function
	observed, err := r.probe(ctx, key, s)
	if err != nil || !observed.Ready {
		return ErrNotReady
	}
	if observed.TaskID != s.TaskID || observed.Digest != f.Digest || observed.Export != f.Export ||
		observed.InterfaceVersion != f.InterfaceVersion || observed.Pool != f.Pool {
		return ErrMismatch
	}

	// The worker check may outlive a catalog grant. Both publication and
	// resume must still be approved when the readiness response arrives.
	if err := r.validate(ctx, key, s); err != nil {
		return err
	}
	if check, ok := ctx.Value(publicationCheckKey{}).(func(context.Context, Key) error); ok {
		if check == nil {
			return ErrUnapproved
		}

		return check(ctx, key)
	}

	return nil
}

// Persist only stable reason codes, never provider errors or arguments.
func failureCode(err error) string {
	switch {
	case errors.Is(err, ErrMismatch):
		return "artifact_mismatch"
	case errors.Is(err, ErrNotReady):
		return "not_ready"
	case errors.Is(err, ErrApprovalUnavailable):
		return "unavailable"
	case errors.Is(err, ErrUnapproved):
		return "unapproved"
	default:
		return "invalid"
	}
}

// SetLifecycle pauses independently of refreshes, explicitly resumes a paused
// publication, or retires the key permanently. Resume rechecks the exact
// paused revision before the conditional update, without holding a lock.
func (r *PostgresRegistry) SetLifecycle(ctx context.Context, key Key, expectedGeneration int64, state Lifecycle) (Status, error) {
	if state == Active {
		st, err := r.Status(ctx, key)
		if err != nil {
			return Status{}, err
		}
		if st.Generation != expectedGeneration || st.Lifecycle != Paused || st.ActiveRevision == 0 {
			return Status{}, ErrConflict
		}
		s, err := r.Pinned(ctx, key, st.ActiveRevision)
		if err != nil {
			return Status{}, err
		}
		if err := r.check(ctx, key, s); err != nil {
			return st, err
		}
	}

	// A resume can wait behind a concurrent refresh. Evaluate the source
	// lease only after locking the expected generation.
	return scanStatus(r.db.QueryRowContext(ctx, `WITH locked AS MATERIALIZED (
			SELECT atom_until FROM execution_triggers
			WHERE tenant=$1 AND trigger_id=$2 AND generation=$3 FOR UPDATE
		) UPDATE execution_triggers
		SET generation = generation + 1, lifecycle = $4,
			pending_generation = CASE WHEN $4 = 'retired' THEN NULL ELSE pending_generation END,
			activation = CASE WHEN $4 = 'retired' AND activation = 'pending' THEN 'draft' ELSE activation END
		WHERE tenant = $1 AND trigger_id = $2 AND generation = $3 AND (
			($4 = 'paused' AND lifecycle IN ('draft', 'active')) OR
			($4 = 'active' AND lifecycle = 'paused' AND active_revision IS NOT NULL
				AND (SELECT atom_until IS NULL OR atom_until > clock_timestamp() FROM locked)) OR
			($4 = 'retired' AND lifecycle <> 'retired')
		) RETURNING `+statusColumns, key.Tenant, key.TriggerID, expectedGeneration, state), ErrConflict)
}

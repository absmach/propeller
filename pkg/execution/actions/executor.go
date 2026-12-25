package actions

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/google/uuid"
)

func (e *Executor) fail(ctx context.Context, c execution.Claim, err error) error {
	why := execution.Rejected
	switch {
	case errors.Is(err, execution.ErrHeld):
		return errors.Join(err, e.store.Release(ctx, c.Token, execution.Assignment{}, uuid.Nil))
	case errors.Is(err, authz.ErrUnavailable), errors.Is(err, execution.ErrNotReady):
		return errors.Join(err, e.store.FailAdmission(ctx, c.Token, execution.Assignment{}, uuid.Nil))
	case errors.Is(err, execution.ErrUnapproved), errors.Is(err, authz.ErrUnauthorized), errors.Is(err, execution.ErrInactive):
		why = execution.Denied
	case errors.Is(err, execution.ErrInvalid):
		why = execution.InvalidResult
	}

	return errors.Join(err, e.store.Fail(ctx, c.Token, execution.Assignment{}, why))
}

// Apply consumes one current Apply lease from a trusted Manager loop. Use
// the loop's plain context. A fresh tenant background session is created here.
func (e *Executor) Apply(ctx context.Context, c execution.Claim) error {
	if c.Stage != execution.Apply {
		return execution.ErrInvalid
	}
	w, err := e.store.Work(ctx, c.Token)
	if err != nil {
		return err
	}
	if w.RunID != c.RunID || w.Generation != c.Generation || w.State != execution.Applying ||
		w.LeaseUntil == nil || !w.LeaseUntil.Equal(c.LeaseUntil) || w.Action == nil || w.Action.State != execution.ActionPending {
		return execution.ErrConflict
	}
	ctx, cancel := context.WithDeadline(ctx, c.LeaseUntil)
	defer cancel()
	p, err := e.prepare(ctx, w)
	if err != nil {
		return e.fail(ctx, c, err)
	}
	bg, err := e.authority.Background(ctx, c.Tenant)
	if err != nil {
		return e.fail(ctx, c, err)
	}
	body, duplicate, err := e.preflight(bg, p)
	if err != nil {
		return e.fail(ctx, c, err)
	}
	// Reject known failures while cancellation can still win. Do not carry
	// this credential across a potentially blocking reservation.
	if _, err := e.authority.AuthorizeAction(bg, w.Run); err != nil {
		return e.fail(ctx, c, err)
	}
	// The store serializes this exact token and action key with cancellation,
	// expiry and pause. A failed or ambiguous reservation never permits a send.
	if err := e.store.BeginAction(ctx, c.Token, w.Action.Key); err != nil {
		if errors.Is(err, execution.ErrHeld) {
			return errors.Join(err, e.store.Release(ctx, c.Token, execution.Assignment{}, uuid.Nil))
		}
		if errors.Is(err, execution.ErrInactive) {
			return e.fail(ctx, c, err)
		}

		return err
	}
	outcome, cause := e.deliver(bg, c, p, body, duplicate)
	if outcome == execution.NotSent && errors.Is(cause, execution.ErrHeld) {
		return errors.Join(cause, e.store.Release(ctx, c.Token, execution.Assignment{}, w.Action.Key))
	}
	if outcome == execution.NotSent && errors.Is(cause, authz.ErrUnavailable) {
		return errors.Join(cause, e.store.FailAdmission(ctx, c.Token, execution.Assignment{}, w.Action.Key))
	}
	if err := e.store.FinishAction(ctx, c.Token, w.Action.Key, outcome); err != nil {
		// ReapExpired will fence a lost completion as uncertain.
		return errors.Join(cause, err)
	}
	if outcome == execution.Unknown {
		// Persist uncertainty first. A restart or an unavailable read path
		// can resume the same independent lookup through Scan.
		return e.Reconcile(ctx, w.Run)
	}

	return cause
}

func (e *Executor) preflight(ctx context.Context, p *plan) (body []byte, duplicate bool, err error) {
	if p.adapter != nil {
		body = literal(p.payload)
		if len(body) == 0 || len(body) > maxBody {
			return nil, false, execution.ErrInvalid
		}

		return nil, false, nil
	}
	if slices.ContainsFunc(p.Writes, func(op operation) bool { return op.Op == update }) {
		// A handoff may have already changed the guarded state. In that
		// case verify the original effect before evaluating a new update.
		if err := e.verify(ctx, p); !errors.Is(err, errMissing) {
			return nil, err == nil, err
		}
		if err := e.observe(ctx, p); err != nil {
			return nil, false, err
		}
	}
	body = literal(map[string]any{"tenant_id": p.Tenant, "writes": p.writes})
	if len(body) == 0 || len(body) > maxBody {
		return nil, false, execution.ErrInvalid
	}

	return body, false, nil
}

func (e *Executor) deliver(ctx context.Context, c execution.Claim, p *plan, body []byte, duplicate bool) (execution.Delivery, error) {
	// Grants can change while BeginAction waits on the store. Check the
	// current catalog, actor, runner and writer again for either destination.
	if err := e.review(ctx, p.snapshot); err != nil {
		return authorizationFailure(err)
	}
	access, err := e.authority.AuthorizeAction(ctx, p.work.Run)
	if err != nil {
		return authorizationFailure(err)
	}
	// A source hold or expired lease can make a trigger ineligible while
	// its operator lifecycle is still active. Check after the remote grants.
	active, err := e.registry.Active(ctx, p.Key)
	if errors.Is(err, execution.ErrHeld) {
		return execution.NotSent, err
	}
	if errors.Is(err, execution.ErrInactive) || errors.Is(err, execution.ErrNotFound) {
		return execution.Refused, execution.ErrInactive
	}
	if err != nil {
		return authorizationFailure(registryFailure(err))
	}
	if p.guard != nil && active.Trigger.Revision != p.work.Revision {
		return execution.Refused, execution.ErrInactive
	}
	if duplicate {
		return execution.Confirmed, nil
	}
	if p.adapter == nil {
		return e.send(ctx, p, access, body)
	}
	switch p.adapter.Send(ctx, p.effect(c.Token)) {
	case execution.Confirmed:
		return execution.Confirmed, nil
	case execution.NotSent:
		return execution.NotSent, execution.ErrNotReady
	case execution.Refused:
		return execution.Refused, ErrRejected
	case execution.Unknown:
		return execution.Unknown, ErrUnknown
	default:
		return execution.Unknown, ErrUnknown
	}
}

// Nothing has been submitted yet. Only an outage can safely defer the send.
func authorizationFailure(err error) (execution.Delivery, error) {
	if errors.Is(err, authz.ErrUnavailable) {
		return execution.NotSent, err
	}

	return execution.Refused, err
}

// Reconcile looks up a potentially committed effect. It never sends, clears
// an ambiguous absence or depends on the current active trigger revision.
func (e *Executor) Reconcile(ctx context.Context, run execution.Run) error {
	if run.Action == nil {
		return execution.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	w, err := e.store.UncertainWork(ctx, run.RunID, run.Generation, run.Action.Key)
	if err != nil {
		return err
	}
	if w.RunID != run.RunID || w.Generation != run.Generation || w.State != execution.Uncertain ||
		w.Action == nil || w.Action.Key != run.Action.Key || w.Action.State != execution.ActionUncertain {
		return execution.ErrConflict
	}
	p, err := e.prepare(ctx, w)
	if err != nil {
		return err
	}
	bg, err := e.authority.Background(ctx, w.Tenant)
	if err != nil {
		return err
	}
	evidence, err := e.lookup(bg, p)
	if err != nil {
		return err
	}

	return e.store.Reconcile(ctx, w.RunID, w.Generation, w.Action.Key, evidence)
}

func (e *Executor) lookup(ctx context.Context, p *plan) (execution.Delivery, error) {
	if p.adapter == nil {
		if err := e.verify(ctx, p); err != nil {
			if errors.Is(err, errMissing) {
				return execution.Unknown, ErrUnknown
			}

			return execution.Unknown, err
		}

		return execution.Confirmed, nil
	}
	w := p.work
	attempts, err := e.store.Attempts(ctx, w.RunID, w.Generation-1, 1)
	if err != nil {
		return execution.Unknown, err
	}
	if len(attempts) != 1 || attempts[0].Generation != w.Generation || attempts[0].Stage != execution.Apply {
		return execution.Unknown, execution.ErrConflict
	}
	if _, err := e.authority.AuthorizeAction(ctx, w.Run); err != nil {
		return execution.Unknown, err
	}
	result := p.adapter.Lookup(ctx, p.effect(attempts[0].Token))
	if result == execution.Confirmed || result == execution.NotSent {
		return result, nil
	}

	return execution.Unknown, ErrUnknown
}

// Scan processes one page of uncertain effects. Advance the cursor even when
// a lookup fails so a permanently unresolved item cannot starve older work.
func (e *Executor) Scan(ctx context.Context, tenant string, before *execution.Cursor, limit int) (*execution.Cursor, error) {
	if limit < 1 || limit > execution.MaxBatch {
		return nil, execution.ErrInvalid
	}
	page, err := e.store.List(ctx, tenant, execution.History{Before: before, State: execution.Uncertain, Limit: limit})
	if err != nil {
		return nil, err
	}
	var next *execution.Cursor
	var failures []error
	for i := range page {
		r := page[i]
		if ctx.Err() != nil {
			return next, errors.Join(ctx.Err(), errors.Join(failures...))
		}
		if r.Tenant != tenant || r.State != execution.Uncertain {
			return next, execution.ErrConflict
		}
		if err := e.Reconcile(ctx, r); err != nil {
			failures = append(failures, err)
		}
		next = &execution.Cursor{CreatedAt: r.CreatedAt, ID: r.ID}
	}
	if len(page) < limit {
		next = nil
	}

	return next, errors.Join(failures...)
}

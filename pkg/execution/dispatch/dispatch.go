package dispatch

import (
	"context"
	"encoding/json/v2"
	"errors"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/google/uuid"
)

// Authorize checks current authority for actor, execution principal, revision,
// task and proposed placement. Return execution.ErrNotReady for a temporary
// authority outage. Every other error is a denial. Neither permits dispatch.
type Authorize func(ctx context.Context, run execution.Run, workerID string) error

// Dispatcher handles only fenced computations. It cannot send an action.
type Dispatcher struct {
	fleet     *Fleet
	store     execution.Store
	registry  execution.Registry
	authorize Authorize
}

func New(fleet *Fleet, store execution.Store, registry execution.Registry, authorize Authorize) (*Dispatcher, error) {
	if fleet == nil || store == nil || registry == nil || authorize == nil {
		return nil, execution.ErrInvalid
	}

	return &Dispatcher{fleet: fleet, store: store, registry: registry, authorize: authorize}, nil
}

// Dispatch is shared by a synchronous caller and a background claim loop. In
// either case callers first Accept and Claim, and never retry the same token.
// After ErrReplyUnknown, leave the assignment intact for ReapExpired.
func (d *Dispatcher) Dispatch(ctx context.Context, c execution.Claim) error {
	if c.Stage != execution.Compute {
		return execution.ErrInvalid
	}
	work, err := d.store.Work(ctx, c.Token)
	if err != nil {
		return err
	}
	if work.State != execution.Running || work.LeaseUntil == nil || !work.LeaseUntil.Equal(c.LeaseUntil) {
		return execution.ErrConflict
	}
	ctx, stop := context.WithDeadline(ctx, *work.LeaseUntil)
	defer stop()
	dep, err := pinned(ctx, d.registry.Pinned, work.Run)
	if err != nil {
		return d.beforeSend(ctx, c, err)
	}
	args, err := json.Marshal(work.Arguments)
	if err != nil || int64(len(args)) > dep.Function.Limits.InputBytes {
		return d.beforeSend(ctx, c, execution.ErrInvalid)
	}
	previous, err := d.previousWorker(ctx, c)
	if err != nil {
		return d.beforeSend(ctx, c, err)
	}
	allowed := func(w Worker) error {
		err := d.authorize(ctx, work.Run, w.ID)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, execution.ErrNotReady):
			return execution.ErrNotReady
		default:
			return execution.ErrUnapproved
		}
	}
	w, _, err := d.fleet.place(ctx, dep, previous, allowed)
	if err != nil {
		return d.beforeSend(ctx, c, err)
	}
	// Revalidate after a potentially slow fetch or compilation.
	if err := allowed(w); err != nil {
		return d.beforeSend(ctx, c, err)
	}
	assignment := execution.Assignment{WorkerID: w.ID, TaskID: dep.TaskID, Digest: dep.Function.Digest}
	if err := d.store.Assign(ctx, c.Token, assignment); err != nil {
		if errors.Is(err, execution.ErrHeld) {
			return errors.Join(err, d.store.Release(ctx, c.Token, execution.Assignment{}, uuid.Nil))
		}
		if errors.Is(err, execution.ErrInactive) {
			return d.beforeSend(ctx, c, err)
		}

		return err
	}

	return d.invokeAssigned(ctx, c, work.Run, dep, w, assignment, args)
}

// Cancel is for an already authorized operator. Fence first, then interrupt
// only the original assignment. ErrCancelUnknown never undoes the durable
// cancellation. An unassigned or already finished attempt needs no signal.
func (d *Dispatcher) Cancel(ctx context.Context, id execution.RunID, generation int64) error {
	if err := d.store.Cancel(ctx, id, generation); err != nil || generation == 0 {
		return err
	}
	a, err := d.current(ctx, id, generation)
	if err != nil {
		return ErrCancelUnknown
	}
	if a.Stage != execution.Compute || a.DispatchedAt == nil || a.Outcome != "canceled" {
		return nil
	}
	r, err := d.store.Get(ctx, id)
	if err != nil {
		return ErrCancelUnknown
	}
	lookup := d.registry.Pinned
	if history, ok := d.registry.(cancellationHistory); ok {
		lookup = history.PinnedForCancel
	}
	dep, err := pinned(ctx, lookup, r)
	if err != nil {
		return ErrCancelUnknown
	}
	correlation := bind(a, dep, r.TraceID)
	for i := range d.fleet.workers {
		w := d.fleet.workers[i]
		if w.Tenant != id.Tenant || w.ID != a.WorkerID || w.Pool != dep.Function.Pool {
			continue
		}
		ctx, stop := context.WithTimeout(ctx, checkTimeout)
		resp, _, err := d.fleet.exchange(ctx, w, w.request(cancel, dep, &correlation), nil)
		stop()
		if err == nil && resp.Status == "cancelled" {
			return nil
		}

		break
	}

	return ErrCancelUnknown
}

func (d *Dispatcher) invokeAssigned(ctx context.Context, c execution.Claim, run execution.Run, dep deployment,
	w Worker, assignment execution.Assignment, args []byte,
) error {
	// Use the committed database timestamp, not a caller-supplied budget.
	a, err := d.current(ctx, c.RunID, c.Generation)
	if err != nil {
		return errors.Join(err, d.store.FailAdmission(ctx, c.Token, assignment, uuid.Nil))
	}
	if a.Token != c.Token || a.WorkerID != w.ID || a.DispatchedAt == nil || a.FinishedAt != nil {
		return execution.ErrConflict
	}
	correlation := bind(a, dep, run.TraceID)
	until := time.UnixMilli(correlation.ExpiresAtMS)
	if !time.Now().Before(until) {
		return errors.Join(execution.ErrNotReady, d.store.FailAdmission(ctx, c.Token, assignment, uuid.Nil))
	}
	call, done := context.WithDeadline(ctx, until)
	defer done()
	// Assignment and TLS setup may have waited. No application bytes
	// have been written if this synchronous check refuses the invocation.
	var refused error
	var admitted bool
	w.beforeInvoke = func() error {
		refused = d.checkInvocation(call, c.Token, run, w.ID)
		admitted = refused == nil

		return refused
	}
	resp, result, err := d.fleet.exchange(call, w, w.request(invoke, dep, &correlation), args)
	if refused != nil {
		if errors.Is(refused, execution.ErrHeld) {
			return errors.Join(refused, d.store.Release(ctx, c.Token, assignment, uuid.Nil))
		}
		if errors.Is(refused, execution.ErrNotReady) {
			return errors.Join(refused, d.store.FailAdmission(ctx, c.Token, assignment, uuid.Nil))
		}

		return d.fail(ctx, c.Token, assignment, execution.Denied, refused)
	}
	if err != nil {
		// Dial, TLS and header failures precede beforeInvoke. After it
		// succeeds even a failed first write can have reached the worker.
		if !admitted {
			return errors.Join(err, d.store.FailAdmission(ctx, c.Token, assignment, uuid.Nil))
		}

		return errors.Join(ErrReplyUnknown, err)
	}
	if call.Err() != nil || !time.Now().Before(until) {
		d.fleet.rejected.Add(1)

		return errors.Join(ErrReplyUnknown, ErrStale)
	}

	return d.finish(ctx, c.Token, assignment, resp.Status, result)
}

// A deployment can withdraw permission for new dispatches while an old
// assignment is still running. Its verified snapshot remains necessary for
// the cancellation frame, after tenant authorization and durable fencing.
type cancellationHistory interface {
	PinnedForCancel(ctx context.Context, key execution.Key, revision int64) (execution.Snapshot, error)
}

type snapshotLookup func(context.Context, execution.Key, int64) (execution.Snapshot, error)

func pinned(ctx context.Context, lookup snapshotLookup, r execution.Run) (deployment, error) {
	key := execution.Key{Tenant: r.Tenant, TriggerID: r.TriggerID}
	s, err := lookup(ctx, key, r.Revision)
	if err != nil {
		return deployment{}, err
	}
	if s.Trigger.Key != key || s.Trigger.Revision != r.Revision || s.Trigger.RunAs != r.Principal ||
		s.TaskID != r.TaskID || s.Function.ID != r.FunctionVersion || s.Function.Digest != r.Digest {
		return deployment{}, execution.ErrMismatch
	}
	for _, p := range s.Function.Inputs {
		// The reviewed Wasmtime profile does not grant secret resolution.
		if p.Secret {
			return deployment{}, execution.ErrUnapproved
		}
	}

	return deployment{Tenant: r.Tenant, TaskID: r.TaskID, Function: s.Function}, nil
}

// An expired lease can have no assignment. Look back through at most one
// retry budget to find the most recent worker with committed dispatch intent.
func (d *Dispatcher) previousWorker(ctx context.Context, c execution.Claim) (string, error) {
	if c.Generation <= 1 {
		return "", nil
	}
	after := max(0, c.Generation-1-execution.MaxAttempts)
	rows, err := d.store.Attempts(ctx, c.RunID, after, execution.MaxAttempts)
	if err != nil {
		return "", err
	}
	for i := len(rows) - 1; i >= 0; i-- {
		a := &rows[i]
		if a.Generation < c.Generation && a.Stage == execution.Compute && a.WorkerID != "" {
			return a.WorkerID, nil
		}
	}

	return "", nil
}

// current also works after the lease was canceled or the Manager restarted.
func (d *Dispatcher) current(ctx context.Context, id execution.RunID, generation int64) (execution.Attempt, error) {
	rows, err := d.store.Attempts(ctx, id, generation-1, 1)
	if err != nil {
		return execution.Attempt{}, err
	}
	if len(rows) != 1 || rows[0].Generation != generation {
		return execution.Attempt{}, execution.ErrConflict
	}

	return rows[0], nil
}

func bind(a execution.Attempt, dep deployment, traceID string) attempt {
	start := a.DispatchedAt.UnixMilli()
	budget := min(dep.Function.Limits.DeadlineMS, a.LeaseUntil.UnixMilli()-start)

	return attempt{
		RunID: a.ID.String(), AttemptID: a.AttemptID.String(), Generation: a.Generation,
		BudgetMS: budget, ExpiresAtMS: start + budget, TraceID: traceID,
	}
}

func (d *Dispatcher) checkInvocation(ctx context.Context, tok execution.Token, run execution.Run, worker string) error {
	if err := d.authorize(ctx, run, worker); err != nil {
		if errors.Is(err, execution.ErrNotReady) {
			return execution.ErrNotReady
		}

		return execution.ErrUnapproved
	}
	err := d.store.CheckAssignment(ctx, tok, worker)
	if err != nil && !errors.Is(err, execution.ErrInactive) && !errors.Is(err, execution.ErrConflict) {
		return execution.ErrNotReady
	}

	return err
}

func (d *Dispatcher) beforeSend(ctx context.Context, c execution.Claim, err error) error {
	var why execution.Failure
	switch {
	case errors.Is(err, execution.ErrUnapproved), errors.Is(err, execution.ErrInactive):
		why = execution.Denied
	case errors.Is(err, execution.ErrInvalid), errors.Is(err, execution.ErrMismatch), errors.Is(err, ErrIncompatible):
		why = execution.Rejected
	default:
		return errors.Join(err, d.store.FailAdmission(ctx, c.Token, execution.Assignment{}, uuid.Nil))
	}

	return d.fail(ctx, c.Token, execution.Assignment{}, why, err)
}

func (d *Dispatcher) fail(ctx context.Context, t execution.Token, a execution.Assignment, why execution.Failure, outcome error) error {
	if err := d.store.Fail(ctx, t, a, why); err != nil {
		return err
	}

	return outcome
}

// exchange already required an authenticated worker and an exact match of
// every reply field. The store independently checks the live assignment under
// a row lock, including the winning attempt's generation and database lease.
func (d *Dispatcher) finish(ctx context.Context, t execution.Token, a execution.Assignment, status string, result []byte) error {
	var err error
	switch status {
	case "completed":
		err = d.store.Complete(ctx, t, a, result)
		if errors.Is(err, execution.ErrInvalid) {
			err = d.fail(ctx, t, a, execution.InvalidResult, execution.ErrInvalid)
		}
	case "deadline", "host_timeout":
		err = d.fail(ctx, t, a, execution.WorkerTimeout, execution.ErrNotReady)
	case workerBusy, missingCode, "cancelled":
		// Cache loss between check and invoke is a fresh attempt, never a
		// second publication of this intent. The next placement reloads.
		err = d.fail(ctx, t, a, execution.Unavailable, execution.ErrNotReady)
	case "invalid_result", "result_limit":
		err = d.fail(ctx, t, a, execution.InvalidResult, execution.ErrInvalid)
	case "denied":
		err = d.fail(ctx, t, a, execution.Denied, execution.ErrUnapproved)
	case "unsupported", "invalid_profile", "invalid_component", "digest_mismatch", "signature_mismatch",
		deploymentMismatch, "invalid_input", "input_limit", "memory_limit", "table_limit", "resource_limit", "trap":
		err = d.fail(ctx, t, a, execution.Rejected, ErrIncompatible)
	default:
		d.fleet.rejected.Add(1)

		return errors.Join(ErrReplyUnknown, ErrStale)
	}
	if errors.Is(err, execution.ErrConflict) {
		d.fleet.rejected.Add(1)
	}

	return err
}

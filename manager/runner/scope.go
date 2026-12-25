package runner

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/absmach/propeller/pkg/execution"
)

// Registry also supports installation of a snapshot after an authorized
// Atom refresh. The regular registry and the source share the same scope.
type Registry interface {
	execution.Registry
	PrepareAtom(ctx context.Context, snapshot execution.Snapshot) (func(context.Context, *sql.Tx) error, error)
}

// Save already checks the deployment catalog before making changes. The
// other registry methods can access persisted rows without that lookup.
type scopedRegistry struct {
	Registry

	tenants []string
}

func (s scopedRegistry) PrepareAtom(ctx context.Context, snapshot execution.Snapshot) (func(context.Context, *sql.Tx) error, error) {
	if !slices.Contains(s.tenants, snapshot.Trigger.Tenant) {
		return nil, execution.ErrUnapproved
	}

	return s.Registry.PrepareAtom(ctx, snapshot)
}

func (s scopedRegistry) Activate(ctx context.Context, key execution.Key, generation, revision int64) (execution.Status, error) {
	if !slices.Contains(s.tenants, key.Tenant) {
		return execution.Status{}, execution.ErrUnapproved
	}

	return s.Registry.Activate(ctx, key, generation, revision)
}

func (s scopedRegistry) SetLifecycle(ctx context.Context, key execution.Key, generation int64, state execution.Lifecycle) (execution.Status, error) {
	if !slices.Contains(s.tenants, key.Tenant) {
		return execution.Status{}, execution.ErrUnapproved
	}

	return s.Registry.SetLifecycle(ctx, key, generation, state)
}

func (s scopedRegistry) Status(ctx context.Context, key execution.Key) (execution.Status, error) {
	if !slices.Contains(s.tenants, key.Tenant) {
		return execution.Status{}, execution.ErrUnapproved
	}

	return s.Registry.Status(ctx, key)
}

func (s scopedRegistry) Active(ctx context.Context, key execution.Key) (execution.Snapshot, error) {
	if !slices.Contains(s.tenants, key.Tenant) {
		return execution.Snapshot{}, execution.ErrUnapproved
	}

	return s.Registry.Active(ctx, key)
}

func (s scopedRegistry) Pinned(ctx context.Context, key execution.Key, revision int64) (execution.Snapshot, error) {
	if !slices.Contains(s.tenants, key.Tenant) {
		return execution.Snapshot{}, execution.ErrUnapproved
	}

	return s.Registry.Pinned(ctx, key, revision)
}

// Recheck the full grant before placement, even on a warm worker that
// already has the deployment and would never open the artifact again.
type reviewed struct {
	execution.Registry

	catalog catalog
}

// PinnedForCancel keeps the tenant fence and original verified deployment.
// A withdrawn grant blocks new work but must not prevent interruption.
func (r reviewed) PinnedForCancel(ctx context.Context, key execution.Key, revision int64) (execution.Snapshot, error) {
	return r.Registry.Pinned(ctx, key, revision)
}

func (r reviewed) Pinned(ctx context.Context, key execution.Key, revision int64) (execution.Snapshot, error) {
	s, err := r.Registry.Pinned(ctx, key, revision)
	if err != nil {
		return execution.Snapshot{}, err
	}
	a, err := r.catalog.Lookup(ctx, key, s.Function.ID)
	if err != nil || s.Validate(a) != nil {
		return execution.Snapshot{}, execution.ErrUnapproved
	}

	return s, nil
}

// A pending action can outlive a grant. Only a definite mismatch closes it
// before handoff. Failed reads leave the lease for ordinary recovery.
func (r reviewed) checkAction(ctx context.Context, store execution.Store, c execution.Claim) error {
	w, err := store.Work(ctx, c.Token)
	if err != nil {
		return err
	}
	if w.RunID != c.RunID || w.Generation != c.Generation || w.State != execution.Applying ||
		w.LeaseUntil == nil || !w.LeaseUntil.Equal(c.LeaseUntil) || w.Action == nil || w.Action.State != execution.ActionPending {
		return execution.ErrConflict
	}
	key := execution.Key{Tenant: c.Tenant, TriggerID: w.TriggerID}
	s, err := r.Pinned(ctx, key, w.Revision)
	if err != nil && !errors.Is(err, execution.ErrUnapproved) {
		return err
	}
	if err == nil && s.Trigger.Key == key && s.Trigger.Revision == w.Revision && s.Trigger.RunAs == w.Principal &&
		s.TaskID == w.TaskID && s.Function.ID == w.FunctionVersion && s.Function.Digest == w.Digest &&
		s.Trigger.OnTrue != nil && *s.Trigger.OnTrue == w.Action.Action {
		return ctx.Err()
	}
	if err := store.Fail(ctx, c.Token, execution.Assignment{}, execution.Denied); err != nil {
		return err
	}

	return execution.ErrUnapproved
}

// These are the dispatcher's first operations on both public entry points.
// Check scope before loading any private data or fencing a run.
type scopedStore struct {
	execution.Store

	tenants []string
}

func (s scopedStore) Work(ctx context.Context, token execution.Token) (execution.Work, error) {
	if !slices.Contains(s.tenants, token.Tenant) {
		return execution.Work{}, execution.ErrUnapproved
	}

	return s.Store.Work(ctx, token)
}

func (s scopedStore) Cancel(ctx context.Context, run execution.RunID, generation int64) error {
	if !slices.Contains(s.tenants, run.Tenant) {
		return execution.ErrUnapproved
	}

	return s.Store.Cancel(ctx, run, generation)
}

// Package runner connects the opt-in Manager's durable queue to reviewed
// compute deployments and the application's authorized action processor.
package runner

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/absmach/propeller/pkg/execution/dispatch"
)

type Runner struct {
	store      execution.Store
	catalog    catalog
	registry   Registry
	dispatcher *dispatch.Dispatcher
	apply      func(context.Context, execution.Claim) error
	ready      func(string) bool

	tenants     []string
	reapLimits  map[string]int
	poll, lease time.Duration
	concurrency int
	started     atomic.Bool
	failures    atomic.Uint64
}

// New uses the already migrated execution database and its store. Both
// callbacks are required. The action processor owns all current permission
// checks, send intent and outcome recording. Both must honor cancellation.
func New(db *sql.DB, store execution.Store, deploymentPath string, authorize dispatch.Authorize, apply func(context.Context, execution.Claim) error) (*Runner, error) {
	return newRunner(db, store, deploymentPath, authorize, apply, nil)
}

// NewWithAuthority uses the same policy for activation probes and current
// dispatch decisions. A mismatched deployment fails before any publication.
func NewWithAuthority(db *sql.DB, store execution.Store, deploymentPath string, authority *authz.Authority, apply func(context.Context, execution.Claim) error) (*Runner, error) {
	if authority == nil {
		return nil, execution.ErrInvalid
	}

	return newRunner(db, store, deploymentPath, authority.AuthorizeBackgroundDispatch, apply, authority)
}

func newRunner(db *sql.DB, store execution.Store, deploymentPath string, authorize dispatch.Authorize, apply func(context.Context, execution.Claim) error, authority *authz.Authority) (*Runner, error) {
	if db == nil || store == nil || authorize == nil || apply == nil {
		return nil, execution.ErrInvalid
	}
	d, err := load(deploymentPath)
	if err != nil {
		return nil, err
	}
	var readiness execution.Readiness = d.fleet
	if authority != nil {
		readiness, err = d.readiness(authority)
		if err != nil {
			return nil, err
		}
	}
	reg, err := execution.NewPostgresRegistry(db, d.catalog, readiness)
	if err != nil {
		return nil, err
	}
	registry := scopedRegistry{Registry: reg, tenants: d.tenants}
	current := reviewed{registry, d.catalog}
	dispatcher, err := dispatch.New(d.fleet, scopedStore{store, d.tenants}, current, authorize)
	if err != nil {
		return nil, err
	}

	return &Runner{
		store: store, catalog: d.catalog, registry: registry, dispatcher: dispatcher,
		apply: func(ctx context.Context, c execution.Claim) error {
			if err := current.checkAction(ctx, store, c); err != nil {
				return err
			}

			return apply(ctx, c)
		},
		tenants: d.tenants, poll: d.poll, lease: d.lease, concurrency: d.concurrency,
	}, nil
}

// Catalog, Registry and Dispatcher are for trusted Manager adapters. Callers must
// independently authorize each operation, including reads and cancellation.
func (r *Runner) Catalog() execution.Catalog       { return r.catalog }
func (r *Runner) Registry() Registry               { return r.registry }
func (r *Runner) Dispatcher() *dispatch.Dispatcher { return r.dispatcher }
func (r *Runner) Tenants() []string                { return slices.Clone(r.tenants) }

// CheckApprovals verifies each deployed version against other startup
// configuration without exposing mutable entries in the live catalog.
func (r *Runner) CheckApprovals(ctx context.Context, check func(execution.Approval) error) error {
	for key := range r.catalog {
		a, err := r.catalog.Lookup(ctx, key.Key, key.version)
		if err != nil {
			return err
		}
		if err := check(a); err != nil {
			return err
		}
	}

	return nil
}

// Failures counts polling and processor errors without exposing payloads or
// guessing whether an effect committed. The store has the durable outcomes.
func (r *Runner) Failures() uint64 { return r.failures.Load() }

// Start runs once, immediately and then on each tick. Canceling ctx stops
// acquisition, cancels in-flight calls and waits for them before returning.
func (r *Runner) Start(ctx context.Context) error {
	return r.StartWhenReady(ctx, nil)
}

// StartWhenReady skips claims for tenants awaiting their first configuration
// refresh. The predicate must not block other tenants or lease recovery.
func (r *Runner) StartWhenReady(ctx context.Context, ready func(string) bool) error {
	if !r.started.CompareAndSwap(false, true) {
		return execution.ErrStopped
	}
	r.ready = ready
	ticker := time.NewTicker(r.poll)
	defer ticker.Stop()
	var active sync.WaitGroup
	defer active.Wait()
	defer r.store.StopClaims()
	ctx, stop := context.WithCancel(ctx)
	defer stop()

	slots := make(chan struct{}, r.concurrency)
	next := 0
	for ctx.Err() == nil {
		r.reap(ctx)

		var err error
		next, err = r.pollClaims(ctx, next, slots, &active)
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}

	return ctx.Err()
}

func (r *Runner) pollClaims(ctx context.Context, next int, slots chan struct{}, active *sync.WaitGroup) (int, error) {
	// With multiple claims per tenant, move the first served tenant to
	// the back for the next tick. Always advancing past the last visit
	// can leave the same tenant with only the remainder of every batch.
	available := cap(slots) - len(slots)
	free, cursor := available, next
	share := (r.concurrency + len(r.tenants) - 1) / len(r.tenants)
	for range r.tenants {
		if free == 0 || ctx.Err() != nil {
			break
		}
		tenantID := r.tenants[cursor]
		cursor = (cursor + 1) % len(r.tenants)
		if free == available || share == 1 {
			next = cursor
		}
		limit := min(share, free)
		claims, err := r.claim(ctx, tenantID, limit)
		if err != nil {
			return next, err
		}
		for _, c := range claims {
			if c.Tenant != tenantID {
				r.failures.Add(1)

				continue
			}
			free--
			slots <- struct{}{}
			active.Go(func() {
				defer func() { <-slots }()
				if r.process(ctx, c) != nil && ctx.Err() == nil {
					r.failures.Add(1)
				}
			})
		}
	}

	return next, ctx.Err()
}

func (r *Runner) claim(ctx context.Context, tenantID string, limit int) ([]execution.Claim, error) {
	if r.ready != nil && !r.ready(tenantID) {
		return nil, nil
	}
	query, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	claims, err := r.store.Claim(query, tenantID, limit, r.lease)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if errors.Is(err, execution.ErrStopped) {
		return nil, execution.ErrStopped
	}
	if err != nil || len(claims) > limit {
		r.failures.Add(1)

		return nil, nil
	}

	return claims, nil
}

// Reap independently of available processors, even under saturation.
func (r *Runner) reap(ctx context.Context) {
	if r.reapLimits == nil {
		r.reapLimits = make(map[string]int, len(r.tenants))
	}
	for _, tenantID := range r.tenants {
		if ctx.Err() != nil {
			return
		}
		limit, ok := r.reapLimits[tenantID]
		if !ok {
			limit = execution.MaxBatch
		}
		query, cancel := context.WithTimeout(ctx, 3*time.Second)
		n, err := r.store.ReapExpired(query, tenantID, limit)
		cancel()
		if ctx.Err() != nil {
			return
		}
		// The entire batch rolls back on failure. Reduce the next batch
		// even for driver-specific timeout errors, then grow cautiously on
		// full commits. One slow tenant must not shrink everyone else's batch.
		if err != nil {
			r.reapLimits[tenantID] = max(1, limit/2)
			r.failures.Add(1)
		} else if n == int64(limit) && limit < execution.MaxBatch {
			r.reapLimits[tenantID] = limit + 1
		}
	}
}

// Never retry a token or infer delivery from the callback error. Expired
// attempts are recovered by the store, including uncertain send intents.
func (r *Runner) process(ctx context.Context, c execution.Claim) error {
	ctx, cancel := context.WithDeadline(ctx, c.LeaseUntil)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	switch c.Stage {
	case execution.Compute:
		return r.dispatcher.Dispatch(ctx, c)
	case execution.Apply:
		return r.apply(ctx, c)
	default:
		return execution.ErrInvalid
	}
}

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
	"github.com/absmach/propeller/pkg/execution/dispatch"
)

type Runner struct {
	store      execution.Store
	registry   execution.Registry
	dispatcher *dispatch.Dispatcher
	apply      func(context.Context, execution.Claim) error

	tenants     []string
	poll, lease time.Duration
	concurrency int
	started     atomic.Bool
	failures    atomic.Uint64
}

// New uses the already migrated execution database and its store. Both
// callbacks are required. The action processor owns all current permission
// checks, send intent and outcome recording. Both must honor cancellation.
func New(db *sql.DB, store execution.Store, deploymentPath string, authorize dispatch.Authorize, apply func(context.Context, execution.Claim) error) (*Runner, error) {
	if db == nil || store == nil || authorize == nil || apply == nil {
		return nil, execution.ErrInvalid
	}
	d, err := load(deploymentPath)
	if err != nil {
		return nil, err
	}
	reg, err := execution.NewPostgresRegistry(db, d.catalog, d.fleet)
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
		store: store, registry: registry, dispatcher: dispatcher,
		apply: func(ctx context.Context, c execution.Claim) error {
			if err := current.checkAction(ctx, store, c); err != nil {
				return err
			}

			return apply(ctx, c)
		},
		tenants: d.tenants, poll: d.poll, lease: d.lease, concurrency: d.concurrency,
	}, nil
}

// Registry and Dispatcher are for trusted Manager adapters. Callers must
// independently authorize each operation, including reads and cancellation.
func (r *Runner) Registry() execution.Registry     { return r.registry }
func (r *Runner) Dispatcher() *dispatch.Dispatcher { return r.dispatcher }
func (r *Runner) Tenants() []string                { return slices.Clone(r.tenants) }

// Failures counts polling and processor errors without exposing payloads or
// guessing whether an effect committed. The store has the durable outcomes.
func (r *Runner) Failures() uint64 { return r.failures.Load() }

// Start runs once, immediately and then on each tick. Canceling ctx stops
// acquisition, cancels in-flight calls and waits for them before returning.
func (r *Runner) Start(ctx context.Context) error {
	if !r.started.CompareAndSwap(false, true) {
		return execution.ErrStopped
	}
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

		// Rotate past the last tenant considered. Only lease work that can
		// start now, with at most one share per tenant and one wave per tick.
		free := cap(slots) - len(slots)
		share := (r.concurrency + len(r.tenants) - 1) / len(r.tenants)
		for range r.tenants {
			if free == 0 || ctx.Err() != nil {
				break
			}
			tenantID := r.tenants[next]
			next = (next + 1) % len(r.tenants)
			limit := min(share, free)
			query, cancel := context.WithTimeout(ctx, 3*time.Second)
			claims, err := r.store.Claim(query, tenantID, limit, r.lease)
			cancel()
			if errors.Is(err, execution.ErrStopped) {
				return execution.ErrStopped
			}
			if err != nil || len(claims) > limit {
				r.failures.Add(1)

				continue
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
					if r.process(ctx, c) != nil {
						r.failures.Add(1)
					}
				})
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}

	return ctx.Err()
}

// Reap independently of available processors, even under saturation.
func (r *Runner) reap(ctx context.Context) {
	for _, tenantID := range r.tenants {
		if ctx.Err() != nil {
			return
		}
		query, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, err := r.store.ReapExpired(query, tenantID, execution.MaxBatch)
		cancel()
		if err != nil {
			r.failures.Add(1)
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

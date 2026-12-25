// Package engine assembles the opt-in Manager execution services. Each
// component uses the same deployment scope and migrated execution database.
package engine

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	"github.com/absmach/propeller/manager/atomsource"
	"github.com/absmach/propeller/manager/runner"
	"github.com/absmach/propeller/manager/streamsource"
	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/actions"
	"github.com/absmach/propeller/pkg/execution/authz"
	"golang.org/x/sync/errgroup"
)

var ErrConfig = errors.New("invalid Manager execution configuration")

type config struct {
	Version    int      `json:"version"`
	Deployment string   `json:"deploymentFile"`
	Actions    string   `json:"actionsFile"`
	Atom       string   `json:"atomSourceFile,omitempty"`
	Streams    []string `json:"streamFiles,omitempty"`
	Schedules  []string `json:"scheduleTenants,omitempty"`
}

func load(path string) (config, error) {
	f, err := os.Open(path)
	if err != nil {
		return config{}, ErrConfig
	}
	defer f.Close()
	const limit = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	var c config
	if err != nil || len(raw) > limit || json.Unmarshal(raw, &c, json.RejectUnknownMembers(true)) != nil ||
		c.Version != 1 || c.Deployment == "" || c.Actions == "" || len(c.Streams) > execution.MaxCandidates || len(c.Schedules) > execution.MaxBatch {
		return config{}, ErrConfig
	}
	resolve := func(s string) string {
		if s == "" || filepath.IsAbs(s) {
			return s
		}

		return filepath.Join(filepath.Dir(path), s)
	}
	c.Deployment = resolve(c.Deployment)
	c.Actions = resolve(c.Actions)
	c.Atom = resolve(c.Atom)
	for i, s := range c.Streams {
		if s == "" {
			return config{}, ErrConfig
		}
		c.Streams[i] = resolve(s)
	}
	for i, s := range c.Schedules {
		if s == "" || slices.Contains(c.Schedules[:i], s) {
			return config{}, ErrConfig
		}
	}

	return c, nil
}

type Engine struct {
	runner    *runner.Runner
	db        *sql.DB
	store     execution.Store
	executor  *actions.Executor
	source    *atomsource.Service
	streams   []*streamsource.Manager
	schedules []string
	scheduler *execution.Scheduler
	authority *authz.Authority
	logger    *slog.Logger
	started   atomic.Bool
}

// Load validates the complete deployment before reserving any source keys.
// A caller must finish configuration before exposing HTTP or starting loops.
func Load(ctx context.Context, path string, db *sql.DB, store execution.Store, authority *authz.Authority, logger *slog.Logger, extra ...actions.Registration) (*Engine, error) {
	c, err := load(path)
	if err != nil || db == nil || store == nil || authority == nil || logger == nil {
		return nil, ErrConfig
	}
	e := &Engine{db: db, store: store, logger: logger, authority: authority, schedules: c.Schedules}
	e.runner, err = runner.New(db, store, c.Deployment, authority.AuthorizeBackgroundDispatch, func(ctx context.Context, claim execution.Claim) error {
		return e.executor.Apply(ctx, claim)
	})
	if err != nil {
		return nil, ErrConfig
	}
	tenants := e.runner.Tenants()
	for _, tenant := range tenants {
		if _, err = authority.Background(ctx, tenant); err != nil {
			return nil, ErrConfig
		}
	}
	e.executor, err = actions.Load(c.Actions, store, e.runner.Registry(), e.runner.Catalog(), authority, extra...)
	if err != nil || e.runner.CheckApprovals(ctx, e.executor.CheckApproval) != nil {
		return nil, ErrConfig
	}
	if c.Atom != "" {
		e.source, err = atomsource.Load(c.Atom, db, e.runner.Registry(), authority, logger)
		if err != nil {
			return nil, ErrConfig
		}
		for _, tenant := range e.source.Tenants() {
			if !slices.Contains(tenants, tenant) {
				return nil, ErrConfig
			}
		}
	}
	for _, tenant := range e.schedules {
		if !slices.Contains(tenants, tenant) {
			return nil, ErrConfig
		}
	}
	if len(e.schedules) > 0 {
		e.scheduler, err = execution.NewScheduler(db, authority)
		if err != nil {
			return nil, ErrConfig
		}
	}
	if err := e.addStreams(c.Streams, tenants); err != nil {
		return nil, err
	}
	if e.source != nil {
		if err := e.source.Reserve(ctx); err != nil {
			return nil, err
		}
	}

	return e, nil
}

func (e *Engine) Runner() *runner.Runner { return e.runner }

// Replays reports live stream duplicates since startup. No stream is
// distinct from a configured consumer that has observed zero duplicates.
func (e *Engine) Replays(tenant string) (count uint64, observed bool) {
	for _, m := range e.streams {
		s := m.Status()
		if s.Tenant == tenant {
			count += s.Replayed
			observed = true
		}
	}

	return count, observed
}

// Start supervises acquisition and drains in-flight claims before returning.
// Transport errors reaching this boundary are terminal (e.g. a retention gap).
func (e *Engine) Start(ctx context.Context) error {
	if !e.started.CompareAndSwap(false, true) {
		return execution.ErrStopped
	}
	group, ctx := errgroup.WithContext(ctx)
	if e.source != nil {
		group.Go(func() error { return e.source.Start(ctx) })
	}
	for _, m := range e.streams {
		group.Go(func() error {
			status := m.Status()
			if err := e.waitForRules(ctx, status.Tenant); err != nil {
				return err
			}
			err := m.Start(ctx)
			if ctx.Err() != nil {
				return ctx.Err()
			}

			return streamError(status, err)
		})
	}
	for _, tenant := range e.schedules {
		group.Go(func() error {
			if err := e.waitForRules(ctx, tenant); err != nil {
				return err
			}

			return e.schedule(ctx, tenant)
		})
	}
	for _, tenant := range e.runner.Tenants() {
		group.Go(func() error { return e.recover(ctx, tenant) })
	}
	group.Go(func() error { return e.runner.StartWhenReady(ctx, e.rulesReady) })

	return group.Wait()
}

func (e *Engine) rulesReady(tenant string) bool {
	return e.source == nil || e.source.RulesReady(tenant)
}

func (e *Engine) waitForRules(ctx context.Context, tenant string) error {
	if e.rulesReady(tenant) {
		return nil
	}
	select {
	case <-e.source.InitialRules(tenant):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func streamError(status streamsource.Status, err error) error {
	if gap, ok := errors.AsType[*streamsource.GapError](err); ok {
		return fmt.Errorf("application stream group %q binding %q: %w", status.Group, status.Binding, gap)
	}

	return errors.New("application stream stopped")
}

func (e *Engine) recover(ctx context.Context, tenant string) error {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	var before *execution.Cursor
	for ctx.Err() == nil {
		next, err := e.executor.Scan(ctx, tenant, before, 16)
		before = next
		if err != nil && ctx.Err() == nil {
			e.logger.WarnContext(ctx, "execution reconciliation incomplete")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}

	return ctx.Err()
}

func (e *Engine) schedule(ctx context.Context, tenant string) error {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		bg, err := e.authority.Background(ctx, tenant)
		if err == nil {
			_, err = e.scheduler.Tick(bg, tenant, 16, time.Now())
		}
		if err != nil && ctx.Err() == nil {
			e.logger.WarnContext(ctx, "execution schedule poll incomplete")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}

	return ctx.Err()
}

func conflictingRoutes(a, b streamsource.Config) bool {
	// Each group has one cursor. Assign a single epoch to a physical
	// queue, since changing the epoch also changes every event ID.
	if a.Queue == b.Queue && ((a.StreamID == b.StreamID && a.Group == b.Group) ||
		(a.Address == b.Address && a.StreamID != b.StreamID)) {
		return true
	}

	// The position primary key in migration 005 includes the group, but
	// excludes the queue and subtopic. Also reject mirrored live routes.
	sameChannel := a.Tenant == b.Tenant && a.Binding == b.Binding && a.Channel == b.Channel

	return sameChannel && (a.Group == b.Group || a.Subtopic == b.Subtopic)
}

func (e *Engine) addStreams(files, tenants []string) error {
	routes := make([]streamsource.Config, 0, len(files))
	for _, file := range files {
		cfg, err := streamsource.Load(file)
		if err != nil || cfg.Mode != streamsource.Live || !slices.Contains(tenants, cfg.Tenant) {
			return ErrConfig
		}
		if slices.ContainsFunc(routes, func(prev streamsource.Config) bool { return conflictingRoutes(prev, cfg) }) {
			return ErrConfig
		}
		m, err := streamsource.New(cfg, e.db, e.authority)
		if err != nil {
			return ErrConfig
		}
		routes = append(routes, cfg)
		e.streams = append(e.streams, m)
	}

	return nil
}

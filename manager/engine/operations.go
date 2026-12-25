package engine

import (
	"context"

	"github.com/absmach/propeller/manager/atomsource"
	"github.com/absmach/propeller/manager/operator"
	"github.com/absmach/propeller/pkg/execution"
)

// Operations binds the private operator API to the running deployment.
func (e *Engine) Operations() operator.Config {
	r := e.runner

	return operator.Config{
		Registry: r.Registry(), Catalog: r.Catalog(), Dispatcher: r.Dispatcher(),
		DB: e.db, Store: e.store, Authority: e.authority, Logger: e.authority.AuditLogger(), Tenants: r.Tenants(),
		Source: func(ctx context.Context, k execution.Key) (operator.SourceState, error) {
			s, err := atomsource.Status(ctx, e.db, k)

			return operator.SourceState{DesiredRevision: s.DesiredRevision, ActiveRevision: s.ActiveRevision, Failure: s.Failure}, err
		},
		Observe: func(_ context.Context, tenant string) (operator.Observations, error) {
			var obs operator.Observations
			if count, ok := r.Dispatcher().ReadyWorkers(tenant); ok {
				obs.ReadyWorkers = &count
			}
			if count, ok := e.Replays(tenant); ok {
				obs.Duplicates = &count
			}

			return obs, nil
		},
	}
}

package dispatch

import (
	"context"
	"slices"

	"github.com/absmach/propeller/pkg/execution"
)

// Placement identifies the worker pool for one approved trigger and task.
type Placement struct {
	execution.Key

	TaskID, Pool string
}

type placedFleet struct {
	fleet   *Fleet
	workers map[Placement][]string
}

// ForPlacements verifies that each grant has a route in its own tenant and
// pool. Live probes share the dispatcher's fleet and readiness observations.
func (f *Fleet) ForPlacements(grants map[Placement][]string) (execution.Readiness, error) {
	p := placedFleet{fleet: f, workers: make(map[Placement][]string, len(grants))}
	for k, ids := range grants {
		for i := range f.workers {
			w := &f.workers[i]
			if w.Tenant == k.Tenant && w.Pool == k.Pool && slices.Contains(ids, w.ID) {
				p.workers[k] = append(p.workers[k], w.ID)
			}
		}
		if len(p.workers[k]) == 0 {
			return nil, execution.ErrUnapproved
		}
	}

	return p, nil
}

// A tenant and task alone cannot identify a trigger's grant.
func (placedFleet) Check(context.Context, string, string, execution.FunctionVersion) (execution.Confirmation, error) {
	return execution.Confirmation{}, execution.ErrUnapproved
}

func (p placedFleet) CheckTrigger(ctx context.Context, key execution.Key, taskID string, fn execution.FunctionVersion) (execution.Confirmation, error) {
	ids := p.workers[Placement{Key: key, TaskID: taskID, Pool: fn.Pool}]
	d := deployment{Tenant: key.Tenant, TaskID: taskID, Function: fn}
	_, observed, err := p.fleet.place(ctx, d, "", func(w Worker) error {
		if !slices.Contains(ids, w.ID) {
			return execution.ErrUnapproved
		}

		return nil
	})

	return observed, err
}

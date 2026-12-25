package runner

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/stretchr/testify/require"
)

type queue struct {
	execution.Store

	reaped, claimed []string
	stopped         bool
}

func (q *queue) StopClaims() { q.stopped = true }

func (q *queue) ReapExpired(_ context.Context, tenantID string, limit int) (int64, error) {
	if limit != execution.MaxBatch {
		panic("unbounded reap")
	}
	q.reaped = append(q.reaped, tenantID)

	return 0, errors.New("private polling failure")
}

func (q *queue) Claim(_ context.Context, tenantID string, limit int, ttl time.Duration) ([]execution.Claim, error) {
	if limit != 1 || ttl != time.Minute {
		panic("unexpected claim limits")
	}
	q.claimed = append(q.claimed, tenantID)
	c := execution.Claim{Tenant: tenantID, Generation: int64(len(q.claimed)), Stage: execution.Apply, LeaseUntil: time.Now().Add(ttl)}
	switch len(q.claimed) {
	case 1:
		return nil, errors.New("private claim failure")
	case 2:
		c.Tenant = "foreign"
	case 3:
		c.Stage = "invalid"
	case 4:
		c.LeaseUntil = time.Now().Add(-time.Second)
	}

	return []execution.Claim{c}, nil
}

func TestFairnessAndShutdown(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		q := new(queue)
		r := &Runner{store: q, tenants: []string{"a", "b", "c"}, poll: time.Second, lease: time.Minute, concurrency: 1}
		started := make(chan execution.Claim, 1)
		release := make(chan struct{})
		r.apply = func(ctx context.Context, c execution.Claim) error {
			if deadline, ok := ctx.Deadline(); !ok || !deadline.Equal(c.LeaseUntil) {
				panic("missing lease deadline")
			}
			started <- c
			select {
			case <-release:
			case <-ctx.Done():
			}

			return errors.New("private processor failure")
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- r.Start(ctx) }()
		synctest.Wait()
		require.ErrorIs(t, r.Start(ctx), execution.ErrStopped)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		require.Len(t, started, 1)
		first := <-started
		require.Equal(t, "b", first.Tenant)
		require.Equal(t, int64(5), first.Generation)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		release <- struct{}{}
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		require.Len(t, started, 1)
		require.Equal(t, "c", (<-started).Tenant)
		cancel()
		err := <-done
		require.ErrorIs(t, err, context.Canceled)
		require.NotContains(t, err.Error(), "private")
		require.True(t, q.stopped)
		require.Equal(t, []string{"a", "b", "c", "a", "b", "c"}, q.claimed)
		require.Len(t, q.reaped, 18)
		require.Equal(t, []string{"a", "b", "c"}, q.reaped[:3])
		require.Positive(t, r.Failures())
	})
}

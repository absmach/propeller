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
	if limit < 1 || limit > execution.MaxBatch {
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

func TestClaimWaitsOnlyForAffectedTenant(t *testing.T) {
	t.Parallel()
	q := &queue{}
	r := Runner{store: q, lease: time.Minute, ready: func(tenant string) bool { return tenant != "recovering" }}
	_, err := r.claim(t.Context(), "recovering", 1)
	require.NoError(t, err)
	require.Empty(t, q.claimed)
	_, err = r.claim(t.Context(), "other", 1)
	require.NoError(t, err)
	require.Equal(t, []string{"other"}, q.claimed)
	r.ready = func(string) bool { return true }
	_, err = r.claim(t.Context(), "recovering", 1)
	require.NoError(t, err)
	require.Equal(t, []string{"other", "recovering"}, q.claimed)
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

type slowRecovery struct {
	execution.Store

	remaining int
	limits    map[string][]int
}

func (s *slowRecovery) ReapExpired(ctx context.Context, tenantID string, limit int) (int64, error) {
	s.limits[tenantID] = append(s.limits[tenantID], limit)
	if tenantID == "fast" {
		return 0, nil
	}
	n := min(limit, s.remaining)
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-time.After(time.Duration(n) * 75 * time.Millisecond):
		s.remaining -= n

		return int64(n), nil
	}
}

func TestReapAfterTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		q := &slowRecovery{remaining: 64, limits: make(map[string][]int)}
		r := &Runner{store: q, tenants: []string{"slow", "fast"}}
		for range 3 {
			r.reap(t.Context())
		}
		require.Equal(t, []int{64, 32, 33}, q.limits["slow"])
		require.Equal(t, []int{64, 64, 64}, q.limits["fast"])
		require.Equal(t, uint64(1), r.Failures())
		require.Zero(t, q.remaining)
	})
}

type backlog struct {
	execution.Store

	count map[string]int
}

func (*backlog) StopClaims() {}

func (*backlog) ReapExpired(context.Context, string, int) (int64, error) {
	return 0, nil
}

func (q *backlog) Claim(_ context.Context, tenantID string, limit int, ttl time.Duration) ([]execution.Claim, error) {
	batch := make([]execution.Claim, limit)
	for i := range batch {
		q.count[tenantID]++
		batch[i] = execution.Claim{
			Tenant: tenantID, Generation: int64(q.count[tenantID]), Stage: execution.Apply, LeaseUntil: time.Now().Add(ttl),
		}
	}

	return batch, nil
}

func TestUnevenTenantShares(t *testing.T) {
	t.Parallel()
	// Cover a partial final share after both a full and a partial traversal.
	for _, capacity := range []int{57, 11, 3} {
		synctest.Test(t, func(t *testing.T) {
			q := &backlog{count: make(map[string]int)}
			tenants := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
			r := &Runner{
				store: q, tenants: tenants, poll: time.Second, lease: time.Minute, concurrency: capacity,
				apply: func(context.Context, execution.Claim) error { return nil },
			}
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			done := make(chan error, 1)
			go func() { done <- r.Start(ctx) }()
			synctest.Wait()
			for range len(tenants) - 1 {
				time.Sleep(time.Second)
				synctest.Wait()
			}
			stop()
			require.ErrorIs(t, <-done, context.Canceled)
			for _, id := range tenants {
				require.Equal(t, capacity, q.count[id], "claims for tenant %s", id)
			}
			require.Zero(t, r.Failures())
		})
	}
}

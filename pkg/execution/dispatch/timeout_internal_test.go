package dispatch

import (
	"testing"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/stretchr/testify/require"
)

func TestWorkerTimeoutReplies(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status string
		reason execution.Failure
	}{
		{"deadline", execution.WorkerTimeout},
		{"host_timeout", execution.WorkerTimeout},
		{workerBusy, execution.Unavailable},
	} {
		t.Run(tc.status, func(t *testing.T) {
			t.Parallel()
			ctx, db := t.Context(), database(t)
			d := manager(t, db, worker(t, "worker-a", func(r request, _ []byte) (reply, []byte) {
				if r.Method == invoke {
					return reply{Request: r, Status: tc.status}, nil
				}

				return reply{Request: r, Status: "ready"}, nil
			}))
			c := begin(t, d)
			require.ErrorIs(t, d.Dispatch(ctx, c), execution.ErrNotReady)
			run, err := d.store.Get(ctx, c.RunID)
			require.NoError(t, err)
			require.Equal(t, execution.Retryable, run.State)
			require.NotNil(t, run.DueAt)
			require.Equal(t, string(tc.reason), run.Reason)
			attempt, err := d.current(ctx, c.RunID, c.Generation)
			require.NoError(t, err)
			require.Equal(t, run.Reason, attempt.Outcome)
			require.NotNil(t, attempt.FinishedAt)
		})
	}
}

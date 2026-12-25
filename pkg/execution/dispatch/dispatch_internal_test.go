package dispatch

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
)

type catalog struct{ approved execution.Snapshot }

func (c catalog) Lookup(_ context.Context, k execution.Key, v string) (execution.Approval, error) {
	s := c.approved
	if k != s.Trigger.Key || v != s.Function.ID {
		return execution.Approval{}, execution.ErrUnapproved
	}

	return execution.Approval{
		Key: k, Function: s.Function, TaskID: s.TaskID, RunAs: s.Trigger.RunAs, Source: s.Trigger.Source,
		Actions: []execution.Action{*s.Trigger.OnTrue}, Fields: map[string]execution.ValueType{"event.temperature": execution.F64, "event.unit": execution.String},
	}, nil
}

func database(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("PROPELLER_EXECUTION_TEST_DSN")
	if dsn == "" {
		t.Skip("set PROPELLER_EXECUTION_TEST_DSN to an isolated PostgreSQL test database")
	}
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	schema := "dispatch_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	cfg.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_, err := db.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE")
		require.NoError(t, err)
	})
	require.NoError(t, execution.Migrate(t.Context(), db))

	return db
}

func permit(_ context.Context, r execution.Run, w string) error {
	if r.Actor != "device-12" || r.Principal != "rule-evaluator" || r.Tenant != "warehouse-a" || w == "" {
		return execution.ErrUnapproved
	}

	return nil
}

func manager(t *testing.T, db *sql.DB, w Worker) *Dispatcher {
	t.Helper()
	f, err := NewFleet([]Worker{w}, artifact(nil))
	require.NoError(t, err)
	raw, err := os.ReadFile("../example.json")
	require.NoError(t, err)
	s, err := execution.DecodeSnapshot(raw)
	require.NoError(t, err)
	registry, err := execution.NewPostgresRegistry(db, catalog{s}, f)
	require.NoError(t, err)
	store, err := execution.NewPostgresStore(db)
	require.NoError(t, err)
	d, err := New(f, store, registry, permit)
	require.NoError(t, err)

	return d
}

type holdAfterAssignment struct {
	execution.Store

	db *sql.DB
}

func (s holdAfterAssignment) Attempts(ctx context.Context, id execution.RunID, after int64, limit int) ([]execution.Attempt, error) {
	if _, err := s.db.ExecContext(ctx, `UPDATE execution_triggers SET atom_until='-infinity'
		WHERE EXISTS(SELECT FROM execution_attempts WHERE dispatched_at IS NOT NULL)`); err != nil {
		return nil, err
	}

	return s.Store.Attempts(ctx, id, after, limit)
}

func TestSourceHoldDuringAssignment(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), database(t)
	var invoked atomic.Int32
	d := manager(t, db, worker(t, "worker-a", func(r request, _ []byte) (reply, []byte) {
		if r.Method == invoke {
			invoked.Add(1)

			return reply{Request: r, Status: "completed"}, []byte("false")
		}

		return reply{Request: r, Status: "ready"}, nil
	}))
	c := begin(t, d)
	d.store = holdAfterAssignment{Store: d.store, db: db}
	require.ErrorIs(t, d.Dispatch(ctx, c), execution.ErrInactive)
	r, err := d.store.Get(ctx, c.RunID)
	require.NoError(t, err)
	require.Equal(t, execution.Failed, r.State)
	require.Equal(t, "denied", r.Reason)
	require.Zero(t, invoked.Load())
}

type interruptAssignment struct {
	execution.Store

	interrupt func() error
}

func (s interruptAssignment) Attempts(ctx context.Context, id execution.RunID, after int64, limit int) ([]execution.Attempt, error) {
	if err := s.interrupt(); err != nil {
		return nil, err
	}

	return s.Store.Attempts(ctx, id, after, limit)
}

func TestPauseDuringConnectionSetup(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"lookup", "dial"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			ctx, db := t.Context(), database(t)
			var calls atomic.Int32
			w, stop := stoppableWorker(t, "worker-a", func(r request, _ []byte) (reply, []byte) {
				if r.Method == invoke {
					calls.Add(1)
				}

				return reply{Request: r, Status: "ready"}, nil
			})
			d := manager(t, db, w)
			c := begin(t, d)
			store := d.store
			d.store = interruptAssignment{store, func() error {
				_, err := db.ExecContext(ctx, "UPDATE execution_triggers SET lifecycle='paused'")
				require.NoError(t, err)
				if stage == "lookup" {
					return context.DeadlineExceeded
				}
				stop()

				return nil
			}}
			err := d.Dispatch(ctx, c)
			require.Error(t, err)
			require.NotErrorIs(t, err, ErrReplyUnknown)
			require.Zero(t, calls.Load())
			r, err := store.Get(ctx, c.RunID)
			require.NoError(t, err)
			require.Equal(t, execution.Queued, r.State)
			require.Nil(t, r.LeaseUntil)
			attempts, err := store.Attempts(ctx, c.RunID, 0, 1)
			require.NoError(t, err)
			require.Len(t, attempts, 1)
			require.Equal(t, "held", attempts[0].Outcome)
		})
	}
}

func TestPauseBeforePublication(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), database(t)
	var invoked atomic.Int32
	d := manager(t, db, worker(t, "worker-a", func(r request, _ []byte) (reply, []byte) {
		if r.Method == invoke {
			invoked.Add(1)

			return reply{Request: r, Status: "completed"}, []byte("false")
		}

		return reply{Request: r, Status: "ready"}, nil
	}))
	c := begin(t, d)
	run, err := d.store.Get(ctx, c.RunID)
	require.NoError(t, err)
	key := execution.Key{Tenant: c.Tenant, TriggerID: run.TriggerID}
	st, err := d.registry.Status(ctx, key)
	require.NoError(t, err)
	// Interrupt placement, assignment and the final check after TLS setup.
	// Temporary authorization failure can mask the hold at each boundary.
	for _, tc := range []struct {
		pauseAt int
		outage  bool
	}{
		{2, false}, {3, false}, {1, true}, {2, true}, {3, true},
	} {
		checks := 0
		d.authorize = func(ctx context.Context, run execution.Run, worker string) error {
			checks++
			if checks == tc.pauseAt {
				st, err = d.registry.SetLifecycle(ctx, key, st.Generation, execution.Paused)
				require.NoError(t, err)
				if tc.outage {
					return execution.ErrNotReady
				}
			}

			return permit(ctx, run, worker)
		}
		want := execution.ErrHeld
		if tc.outage {
			want = execution.ErrNotReady
		}
		require.ErrorIs(t, d.Dispatch(ctx, c), want)
		require.Zero(t, invoked.Load())
		held, err := d.store.Get(ctx, c.RunID)
		require.NoError(t, err)
		require.Equal(t, execution.Queued, held.State)
		require.NotNil(t, held.DueAt)
		require.Nil(t, held.LeaseUntil)
		a, err := d.current(ctx, c.RunID, c.Generation)
		require.NoError(t, err)
		require.Equal(t, "held", a.Outcome)
		require.NotNil(t, a.FinishedAt)
		require.Equal(t, tc.pauseAt == 3, a.DispatchedAt != nil)
		st, err = d.registry.SetLifecycle(ctx, key, st.Generation, execution.Active)
		require.NoError(t, err)
		next := claim(t, d, c.RunID)
		require.Greater(t, next.Generation, c.Generation)
		require.ErrorIs(t, d.Dispatch(ctx, c), execution.ErrConflict)
		c = next
	}
	d.authorize = permit
	require.NoError(t, d.Dispatch(ctx, c))
	require.Equal(t, int32(1), invoked.Load())
}

func begin(t *testing.T, d *Dispatcher) execution.Claim {
	t.Helper()
	ctx := t.Context()
	raw, err := os.ReadFile("../example.json")
	require.NoError(t, err)
	s, err := execution.DecodeSnapshot(raw)
	require.NoError(t, err)
	st, err := d.registry.Save(ctx, s.Trigger.Key, 0, s)
	require.NoError(t, err)
	_, err = d.registry.Activate(ctx, s.Trigger.Key, st.Generation, s.Trigger.Revision)
	require.NoError(t, err)
	r, err := d.store.Accept(ctx, execution.Input{
		Tenant: s.Trigger.Tenant, Source: s.Trigger.Source, Actor: "device-12",
		EventID: "r-81", EventTime: time.Now(), TraceID: "trace-42", Payload: []byte(`{"temperature":97,"unit":"C"}`),
	}, []string{s.Trigger.TriggerID})
	require.NoError(t, err)
	require.Len(t, r.Runs, 1)

	return claim(t, d, r.Runs[0])
}

func claim(t *testing.T, d *Dispatcher, id execution.RunID) execution.Claim {
	t.Helper()
	batch, err := d.store.Claim(t.Context(), id.Tenant, 2, time.Minute)
	require.NoError(t, err)
	require.Len(t, batch, 1)
	require.Equal(t, id, batch[0].RunID)

	return batch[0]
}

func TestRestartReassignmentAndDuplicateCompletion(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), database(t)
	received := make(chan request, 1)
	first := manager(t, db, worker(t, "worker-a", func(r request, _ []byte) (reply, []byte) {
		if r.Method == invoke {
			received <- r

			return reply{}, nil // Drop the reply after publication.
		}

		return reply{Request: r, Status: "ready"}, nil
	}))
	c := begin(t, first)
	require.ErrorIs(t, first.Dispatch(ctx, c), ErrReplyUnknown)
	sent := <-received
	require.Equal(t, c.AttemptID.String(), sent.Attempt.AttemptID)
	require.Equal(t, c.Generation, sent.Attempt.Generation)
	require.Equal(t, "trace-42", sent.Attempt.TraceID)
	require.Equal(t, "worker-a", sent.WorkerID)
	require.ErrorIs(t, first.Dispatch(ctx, c), execution.ErrConflict)
	first.store.StopClaims()

	var count atomic.Int32
	replacement := worker(t, "worker-b", func(r request, _ []byte) (reply, []byte) {
		if r.Method == invoke {
			count.Add(1)

			return reply{Request: r, Status: "completed"}, []byte("true")
		}

		return reply{Request: r, Status: "ready"}, nil
	})
	second := manager(t, db, replacement)
	_, err := db.ExecContext(ctx, `UPDATE execution_runs SET lease_until=clock_timestamp() WHERE tenant=$1 AND run_id=$2`, c.Tenant, c.ID)
	require.NoError(t, err)
	n, err := second.store.ReapExpired(ctx, c.Tenant, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	a, err := second.current(ctx, c.RunID, c.Generation)
	require.NoError(t, err)
	require.Equal(t, "worker-a", a.WorkerID)
	require.Equal(t, "reply_unknown", a.Outcome)
	_, err = db.ExecContext(ctx, `UPDATE execution_runs SET due_at=clock_timestamp() WHERE tenant=$1 AND run_id=$2`, c.Tenant, c.ID)
	require.NoError(t, err)
	next := claim(t, second, c.RunID)
	require.NotEqual(t, c.AttemptID, next.AttemptID)
	require.Greater(t, next.Generation, c.Generation)
	old := execution.Assignment{WorkerID: "worker-a", TaskID: sent.Deployment.TaskID, Digest: sent.Deployment.Function.Digest}
	require.ErrorIs(t, second.finish(ctx, c.Token, old, "completed", []byte("true")), execution.ErrConflict)
	require.NoError(t, second.Dispatch(ctx, next))
	current := old
	current.WorkerID = "worker-b"
	require.ErrorIs(t, second.finish(ctx, next.Token, current, "completed", []byte("false")), execution.ErrConflict)
	require.Equal(t, uint64(2), second.fleet.RejectedReplies())
	require.Equal(t, int32(1), count.Load())
	run, err := second.store.Get(ctx, c.RunID)
	require.NoError(t, err)
	require.Equal(t, execution.Applying, run.State)
	require.NotNil(t, run.Action)
	require.Equal(t, execution.ActionPending, run.Action.State)

	third := manager(t, db, replacement)
	apply := claim(t, third, c.RunID)
	require.Equal(t, execution.Apply, apply.Stage)
	require.ErrorIs(t, third.Dispatch(ctx, apply), execution.ErrInvalid)
	work, err := third.store.Work(ctx, apply.Token)
	require.NoError(t, err)
	require.Equal(t, run.Action, work.Action)
	require.Equal(t, "true", string(work.Result))
}

func TestCancellationSurvivesRestart(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), database(t)
	started := make(chan request, 1)
	signal := make(chan request, 1)
	resume := make(chan struct{})
	w := worker(t, "worker-a", func(r request, _ []byte) (reply, []byte) {
		switch r.Method {
		case invoke:
			started <- r
			<-resume

			return reply{Request: r, Status: "completed"}, []byte("true")
		case cancel:
			signal <- r

			return reply{Request: r, Status: "cancelled"}, nil
		case release:
			return reply{Request: r, Status: "released"}, nil
		case check, load:
			return reply{Request: r, Status: "ready"}, nil
		default:
			return reply{}, nil
		}
	})
	d := manager(t, db, w)
	c := begin(t, d)
	result := make(chan error, 1)
	go func() { result <- d.Dispatch(ctx, c) }()
	var req request
	select {
	case req = <-started:
	case err := <-result:
		t.Fatalf("dispatch before cancellation: %v", err)
	}
	next := manager(t, db, w)
	err := next.Cancel(ctx, c.RunID, c.Generation)
	close(resume)
	require.NoError(t, err)
	require.Equal(t, req.Attempt, (<-signal).Attempt)
	require.ErrorIs(t, <-result, execution.ErrConflict)
	run, err := next.store.Get(ctx, c.RunID)
	require.NoError(t, err)
	require.Equal(t, execution.Canceled, run.State)
	require.Nil(t, run.Action)
}

func TestTemporaryAuthorityOutage(t *testing.T) {
	t.Parallel()
	for _, failAt := range []int{1, 2, 3} {
		var calls atomic.Int32
		d := manager(t, database(t), worker(t, "worker-a", func(r request, _ []byte) (reply, []byte) {
			if r.Method == invoke {
				calls.Add(1)
			}

			return reply{Request: r, Status: "ready"}, nil
		}))
		c := begin(t, d)
		checks := 0
		d.authorize = func(context.Context, execution.Run, string) error {
			checks++
			if checks == failAt {
				return fmt.Errorf("private lookup: %w", execution.ErrNotReady)
			}

			return nil
		}
		err := d.Dispatch(t.Context(), c)
		require.ErrorIs(t, err, execution.ErrNotReady)
		require.NotContains(t, err.Error(), "private")
		run, err := d.store.Get(t.Context(), c.RunID)
		require.NoError(t, err)
		require.Equal(t, execution.Retryable, run.State)
		require.Equal(t, "unavailable", run.Reason)
		require.Zero(t, calls.Load())
		require.Nil(t, run.Action)
	}
}

func TestDeniedAfterProbeAndInvalidResult(t *testing.T) {
	t.Parallel()
	for _, deny := range []bool{true, false} {
		var calls atomic.Int32
		d := manager(t, database(t), worker(t, "worker-a", func(r request, _ []byte) (reply, []byte) {
			if r.Method == invoke {
				calls.Add(1)

				return reply{Request: r, Status: "completed"}, []byte(`"private-return"`)
			}

			return reply{Request: r, Status: "ready"}, nil
		}))
		c := begin(t, d)
		if deny {
			var allowed bool
			d.authorize = func(context.Context, execution.Run, string) error {
				if allowed {
					return errors.New("private authorization error")
				}
				allowed = true

				return nil
			}
		}
		err := d.Dispatch(t.Context(), c)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "private")
		run, err := d.store.Get(t.Context(), c.RunID)
		require.NoError(t, err)
		require.Equal(t, execution.Failed, run.State)
		require.Nil(t, run.Action)
		if deny {
			require.Zero(t, calls.Load())
			require.Equal(t, "denied", run.Reason)
		} else {
			require.Equal(t, "invalid_result", run.Reason)
		}
	}
}

// Lose the Manager between authenticated reply receipt and Complete's commit.
type interruptedStore struct{ execution.Store }

var errInterrupted = errors.New("simulated restart")

func (interruptedStore) Complete(context.Context, execution.Token, execution.Assignment, jsontext.Value) error {
	return errInterrupted
}

func TestRecomputeAfterReplyBeforeCommit(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), database(t)
	var calls atomic.Int32
	respond := func(r request, _ []byte) (reply, []byte) {
		if r.Method == invoke {
			calls.Add(1)

			return reply{Request: r, Status: "completed"}, []byte("true")
		}

		return reply{Request: r, Status: "ready"}, nil
	}
	w := worker(t, "worker-a", respond)
	first := manager(t, db, w)
	c := begin(t, first)
	first.store = interruptedStore{first.store}
	require.ErrorIs(t, first.Dispatch(ctx, c), errInterrupted)
	run, err := first.store.Get(ctx, c.RunID)
	require.NoError(t, err)
	require.Nil(t, run.Action)
	require.Equal(t, execution.Running, run.State)
	second := manager(t, db, w)
	second.fleet, err = NewFleet([]Worker{w, worker(t, "worker-b", respond)}, artifact(nil))
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE execution_runs SET lease_until=clock_timestamp() WHERE tenant=$1 AND run_id=$2`, c.Tenant, c.ID)
	require.NoError(t, err)
	n, err := second.store.ReapExpired(ctx, c.Tenant, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	_, err = db.ExecContext(ctx, `UPDATE execution_runs SET due_at=clock_timestamp() WHERE tenant=$1 AND run_id=$2`, c.Tenant, c.ID)
	require.NoError(t, err)
	next := claim(t, second, c.RunID)
	require.NoError(t, second.Dispatch(ctx, next))
	a, err := second.current(ctx, c.RunID, next.Generation)
	require.NoError(t, err)
	require.Equal(t, "worker-b", a.WorkerID)
	require.Equal(t, int32(2), calls.Load())
	require.Equal(t, execution.Apply, claim(t, second, c.RunID).Stage)
}

func TestRetryRotatesPastLastAssignmentInMixedPool(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), database(t)
	var skipped, busy, healthy atomic.Int32
	var workers []Worker
	for i := range execution.MaxAttempts - 1 {
		workers = append(workers, worker(t, fmt.Sprintf("old-%d", i), func(r request, _ []byte) (reply, []byte) {
			if r.Method != check {
				skipped.Add(1)
			}
			r.Version++

			return reply{Request: r, Status: "ready"}, nil
		}))
	}
	saturated := worker(t, "busy", func(r request, _ []byte) (reply, []byte) {
		if r.Method == invoke {
			busy.Add(1)

			return reply{Request: r, Status: "busy"}, nil
		}

		return reply{Request: r, Status: "ready"}, nil
	})
	denied := worker(t, "denied", func(r request, _ []byte) (reply, []byte) {
		skipped.Add(1)

		return reply{Request: r, Status: "ready"}, nil
	})
	available := worker(t, "available", func(r request, _ []byte) (reply, []byte) {
		if r.Method == invoke {
			healthy.Add(1)

			return reply{Request: r, Status: "completed"}, []byte("true")
		}

		return reply{Request: r, Status: "ready"}, nil
	})
	workers = append(workers, saturated, denied, available)
	restart := func() *Dispatcher {
		d := manager(t, db, saturated)
		f, err := NewFleet(workers, artifact(nil))
		require.NoError(t, err)
		d.fleet = f
		d.authorize = func(ctx context.Context, r execution.Run, id string) error {
			if id == "denied" {
				return execution.ErrUnapproved
			}

			return permit(ctx, r, id)
		}

		return d
	}
	first := restart()
	c := begin(t, first)
	require.ErrorIs(t, first.Dispatch(ctx, c), execution.ErrNotReady)
	_, err := db.ExecContext(ctx, `UPDATE execution_runs SET due_at=clock_timestamp() WHERE tenant=$1 AND run_id=$2`, c.Tenant, c.ID)
	require.NoError(t, err)
	second := restart()
	next := claim(t, second, c.RunID)
	require.NotEqual(t, c.AttemptID, next.AttemptID)
	require.ErrorIs(t, second.Dispatch(ctx, c), execution.ErrConflict)
	require.NoError(t, second.Dispatch(ctx, next))
	require.Equal(t, execution.Apply, claim(t, second, c.RunID).Stage)
	require.Zero(t, skipped.Load())
	require.Equal(t, int32(1), busy.Load())
	require.Equal(t, int32(1), healthy.Load())
}

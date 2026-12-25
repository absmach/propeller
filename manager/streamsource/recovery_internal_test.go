package streamsource

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
)

func TestSharedQueueExactRoutes(t *testing.T) {
	t.Parallel()
	for _, order := range []string{"accept-first", "reject-first"} {
		t.Run(order, func(t *testing.T) {
			t.Parallel()
			ctx, db, c := t.Context(), database(t), config()
			publish(t, db, fixture(t, c), 0)
			other := c
			other.Group, other.Subtopic, other.StateKey = "second", "sensors/second", "another"
			a, b := reader(t, c, db, &gate{}), reader(t, other, db, &gate{})
			d := delivery(c, 0)
			d.Headers["group-id"] = other.group()
			if order == "reject-first" {
				require.NoError(t, b.process(ctx, d))
			}
			require.NoError(t, a.process(ctx, delivery(c, 0)))
			require.NoError(t, b.process(ctx, d))
			require.Equal(t, "route", (<-b.Decisions()).Reason)
			require.NoError(t, b.process(ctx, d))
			require.EqualValues(t, 1, query(t, db, "SELECT count(*) FROM execution_stream_rejections"))
			require.NoError(t, b.process(ctx, delivery(other, 1)))
			require.EqualValues(t, 2, b.Status().NextOffset)
			require.EqualValues(t, 2, query(t, db, "SELECT count(*) FROM execution_runs"))
			d.Body = []byte(`{"temperature":1}`)
			require.ErrorIs(t, b.process(ctx, d), execution.ErrReceiptConflict)
			changed := delivery(c, 0)
			changed.Headers["x-source-topic"] = delivery(other, 0).Headers["x-source-topic"]
			require.ErrorIs(t, a.process(ctx, changed), execution.ErrReceiptConflict)
		})
	}
}

func TestRetryRespectsStreamPolicy(t *testing.T) {
	t.Parallel()
	for _, constraint := range []string{"state-key", "tenant-budget"} {
		t.Run(constraint, func(t *testing.T) {
			t.Parallel()
			ctx, db, c := t.Context(), database(t), config()
			if constraint == "state-key" {
				c.StateKey = "sequence"
			} else {
				c.MaxPending = 1
				c.MaxFanOut = 1
			}
			publish(t, db, fixture(t, c), 0)
			m := reader(t, c, db, &gate{})
			store, err := execution.NewPostgresStore(db)
			require.NoError(t, err)
			require.NoError(t, m.process(ctx, delivery(c, 0)))
			claims, err := store.Claim(ctx, c.Tenant, 2, time.Minute)
			require.NoError(t, err)
			require.Len(t, claims, 1)
			old := claims[0]
			require.NoError(t, store.Fail(ctx, old.Token, execution.Assignment{}, execution.Rejected))
			require.NoError(t, m.process(ctx, delivery(c, 1)))
			err = store.Retry(ctx, old.RunID, old.Generation)
			require.ErrorIs(t, err, execution.ErrStreamCapacity)
			require.ErrorIs(t, err, execution.ErrConflict)
			require.EqualValues(t, 1, query(t, db, "SELECT sum(open_runs) FROM execution_receipts"))
			claims, err = store.Claim(ctx, c.Tenant, 2, time.Minute)
			require.NoError(t, err)
			require.Len(t, claims, 1)
			require.NotEqual(t, old.RunID, claims[0].RunID)
			require.NoError(t, store.Cancel(ctx, claims[0].RunID, claims[0].Generation))
			require.NoError(t, store.Retry(ctx, old.RunID, old.Generation))
			claims, err = store.Claim(ctx, c.Tenant, 2, time.Minute)
			require.NoError(t, err)
			require.Len(t, claims, 1)
			require.Equal(t, old.RunID, claims[0].RunID)
		})
	}
}

type admissionGate struct {
	*gate

	check func(execution.Trigger) error
}

func (g *admissionGate) AuthorizeInput(_ context.Context, t execution.Trigger, _ execution.Input) error {
	g.inputs++

	return g.check(t)
}

func TestReplayValidatesOriginalReceipt(t *testing.T) {
	t.Parallel()
	ctx, db, c := t.Context(), database(t), config()
	c.MaxFanOut = 1
	s := fixture(t, c)
	_, gen := publish(t, db, s, 0)
	live := reader(t, c, db, &gate{})
	require.NoError(t, live.process(ctx, delivery(c, 0)))
	s.Trigger.Revision++
	publish(t, db, s, gen)
	s.Trigger.TriggerID = "other"
	publish(t, db, s, 0)
	c.Group = "another"
	m := reader(t, c, db, &gate{})
	for _, change := range []func(*amqp.Delivery){
		func(d *amqp.Delivery) { d.Body = []byte(`{"unit":"C","temperature":"bad"}`) },
		func(d *amqp.Delivery) { d.Body = []byte("not JSON") },
		func(d *amqp.Delivery) { d.Headers["external_id"] = uuid.NewString() },
		func(d *amqp.Delivery) { d.Headers["x-stream-timestamp"] = int64(1700000000000) },
		func(d *amqp.Delivery) { d.Headers["x-source-topic"] = "m/other/c/other/sensors/test" },
		func(d *amqp.Delivery) { d.Headers["_flux.trace_id"] = "1234567890abcdef1234567890abcdef" },
		func(d *amqp.Delivery) { d.Headers["protocol"] = "http" },
	} {
		bad := delivery(c, 0)
		change(&bad)
		require.ErrorIs(t, m.process(ctx, bad), execution.ErrReceiptConflict)
		require.Zero(t, m.Status().NextOffset)
		bad.Headers["group-id"] = live.cfg.group()
		require.ErrorIs(t, live.process(ctx, bad), execution.ErrReceiptConflict)
	}
	gate := &admissionGate{gate: &gate{}}
	m.authority = gate
	gate.check = func(trigger execution.Trigger) error {
		require.Equal(t, "reading", trigger.TriggerID)
		require.EqualValues(t, 7, trigger.Revision)

		return execution.ErrUnapproved
	}
	require.ErrorIs(t, m.process(ctx, delivery(c, 0)), execution.ErrUnapproved)
	require.Zero(t, m.Status().NextOffset)
	gate.check = func(execution.Trigger) error { return nil }
	require.NoError(t, m.process(ctx, delivery(c, 0)))
	require.Equal(t, 2, gate.inputs)
	require.EqualValues(t, 1, m.Status().Replayed)
	require.EqualValues(t, 1, m.Status().NextOffset)
	require.EqualValues(t, 1, query(t, db, "SELECT count(*) FROM execution_runs"))
	require.Zero(t, query(t, db, "SELECT count(*) FROM execution_stream_rejections"))
	require.ErrorIs(t, m.process(ctx, delivery(c, 1)), ErrFanOut)
}

func TestLeaseRenewalAndLocalReselection(t *testing.T) {
	t.Parallel()
	ctx, db, c := t.Context(), database(t), config()
	_, err := db.ExecContext(ctx, "ALTER TABLE execution_triggers ADD COLUMN IF NOT EXISTS atom_until TIMESTAMPTZ")
	require.NoError(t, err)
	s := fixture(t, c)
	registry, gen := publish(t, db, s, 0)
	other := fixture(t, c)
	other.Trigger.TriggerID = "another"
	other.Trigger.Source.Binding = "unrelated"
	publish(t, db, other, 0)
	_, err = db.ExecContext(ctx, "UPDATE execution_triggers SET atom_until=clock_timestamp()+interval '10 minutes' WHERE trigger_id='another'")
	require.NoError(t, err)
	g := &admissionGate{gate: &gate{}}
	m := reader(t, c, db, g.gate)
	m.authority = g
	g.check = func(execution.Trigger) error {
		_, err := db.ExecContext(ctx, "UPDATE execution_triggers SET atom_until=atom_until+interval '1 minute' WHERE trigger_id='another'")

		return err
	}
	require.NoError(t, m.process(ctx, delivery(c, 0)))
	require.Equal(t, 1, g.inputs)
	g.check = func(execution.Trigger) error {
		_, err := registry.SetLifecycle(ctx, s.Trigger.Key, gen, execution.Paused)

		return err
	}
	require.NoError(t, m.process(ctx, delivery(c, 1)))
	require.EqualValues(t, 2, m.Status().NextOffset)
	require.EqualValues(t, 1, query(t, db, "SELECT count(*) FROM execution_runs"))
	require.Zero(t, m.Status().Retries)
}

func TestTransientRuleHoldsCursor(t *testing.T) {
	t.Parallel()
	ctx, db, c := t.Context(), database(t), config()
	publish(t, db, fixture(t, c), 0)
	// A second matching rule must not create a partial receipt.
	second := fixture(t, c)
	second.Trigger.TriggerID = "second"
	publish(t, db, second, 0)
	_, err := db.ExecContext(ctx, `INSERT INTO execution_atom_bindings
        (tenant,trigger_id,binding,model,key_field,failure)
        VALUES ($1,'reading','settings','Rule','name','')`, c.Tenant)
	require.NoError(t, err)
	m := reader(t, c, db, &gate{})
	require.NoError(t, m.process(ctx, delivery(c, 0)))
	_, err = db.ExecContext(ctx, `UPDATE execution_triggers SET atom_until='-infinity' WHERE trigger_id='reading'`)
	require.NoError(t, err)
	for _, reason := range []string{"", "changed", "unavailable", "not_ready"} {
		_, err = db.ExecContext(ctx, "UPDATE execution_atom_bindings SET failure=$1", reason)
		require.NoError(t, err)
		pending := event{offset: 1}
		require.NoError(t, m.prepare(ctx, &pending, delivery(c, 1)))
		_, _, err = m.commit(ctx, &pending)
		require.ErrorIs(t, err, ErrRulePending)
		require.EqualValues(t, 1, query(t, db, "SELECT next_offset FROM execution_stream_positions"))
		require.EqualValues(t, 1, query(t, db, "SELECT count(*) FROM execution_receipts"))
	}
	done := make(chan error, 1)
	go func() { done <- m.process(ctx, delivery(c, 1)) }()
	require.Eventually(t, func() bool { return m.Status().LastError == ErrRulePending.Error() }, 3*time.Second, time.Millisecond)
	_, err = db.ExecContext(ctx, `UPDATE execution_atom_bindings SET failure='';
        UPDATE execution_triggers SET atom_until=now()+interval '1 minute' WHERE trigger_id='reading'`)
	require.NoError(t, err)
	select {
	case err = <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("held delivery did not resume after renewal")
	}
	require.NoError(t, m.process(ctx, delivery(c, 1)))
	require.EqualValues(t, 4, query(t, db, "SELECT count(*) FROM execution_runs"))
	require.EqualValues(t, 2, m.Status().NextOffset)
}

// Interleave one change on another connection at the statement boundary.
// Neither the live nor shadow cursor may advance on the stale selection.
type routeChange struct {
	statement string
	apply     func()
}

func (r *routeChange) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if r.apply != nil && strings.Contains(q.SQL, r.statement) {
		r.apply()
		r.apply = nil
	}

	return ctx
}

func (*routeChange) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func tracedReader(t *testing.T, c Config, db *sql.DB, change *routeChange) *Manager {
	t.Helper()
	cfg, err := pgx.ParseConfig(os.Getenv("PROPELLER_EXECUTION_TEST_DSN"))
	require.NoError(t, err)
	var schema string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT current_schema()").Scan(&schema))
	cfg.RuntimeParams["search_path"] = schema
	cfg.Tracer = change
	pool := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })

	return reader(t, c, pool, &gate{})
}

func TestRenewalDuringHoldCheck(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		second bool
		shadow bool
	}{
		{name: "empty"},
		{name: "partial", second: true},
		{name: "shadow", shadow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			db, c := database(t), config()
			if tc.shadow {
				c.Mode = Shadow
			}
			publish(t, db, fixture(t, c), 0)
			want := 1
			if tc.second {
				second := fixture(t, c)
				second.Trigger.TriggerID = "second"
				publish(t, db, second, 0)
				want++
			}
			_, err := db.ExecContext(ctx, `INSERT INTO execution_atom_bindings
				(tenant,trigger_id,binding,model,key_field,failure)
				VALUES ($1,'reading','settings','Rule','name','not_ready')`, c.Tenant)
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, "UPDATE execution_triggers SET atom_until='-infinity' WHERE trigger_id='reading'")
			require.NoError(t, err)

			tracer := &routeChange{statement: "SELECT FROM execution_atom_bindings b", apply: func() {
				_, err := db.ExecContext(ctx, `UPDATE execution_atom_bindings SET failure='';
					UPDATE execution_triggers SET atom_until=now()+interval '1 minute' WHERE trigger_id='reading'`)
				require.NoError(t, err)
			}}
			m := tracedReader(t, c, db, tracer)
			require.NoError(t, m.process(ctx, delivery(c, 0)))
			require.Nil(t, tracer.apply)
			require.Len(t, (<-m.Decisions()).Matches, want)
			require.NoError(t, m.process(ctx, delivery(c, 0)))
			require.EqualValues(t, 1, m.Status().NextOffset)
			if tc.shadow {
				require.Zero(t, query(t, db, "SELECT count(*) FROM execution_receipts"))
				want = 0
			}
			require.EqualValues(t, want, query(t, db, "SELECT count(*) FROM execution_runs"))
		})
	}
}

type revokeAfterBatch struct{ gate }

func (g *revokeAfterBatch) AuthorizeService(ctx context.Context, op authz.Operation, tenant, binding string) (authz.Access, error) {
	if g.batches > 0 {
		g.serviceErr = authz.ErrUnauthorized
	}

	return g.gate.AuthorizeService(ctx, op, tenant, binding)
}

func TestRevocationDuringSourceHold(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{Live, Shadow} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			db, c := database(t), config()
			c.Mode = mode
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			publish(t, db, fixture(t, c), 0)
			_, err := db.ExecContext(ctx, `INSERT INTO execution_atom_bindings
				(tenant,trigger_id,binding,model,key_field,failure)
				VALUES ($1,'reading','settings','Rule','name','not_ready')`, c.Tenant)
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, "UPDATE execution_triggers SET atom_until='-infinity'")
			require.NoError(t, err)
			m := reader(t, c, db, &gate{})
			m.authority = &revokeAfterBatch{}
			messages := make(chan amqp.Delivery, 1)
			messages <- delivery(c, 0)
			close(messages)
			require.ErrorIs(t, m.consume(ctx, messages), ErrAuthority)
			require.Zero(t, m.Status().NextOffset)
			require.Zero(t, query(t, db, "SELECT count(*) FROM execution_receipts"))
		})
	}
}

func TestDefinitiveRuleDecisionsReleaseCursor(t *testing.T) {
	t.Parallel()
	ctx, db, c := t.Context(), database(t), config()
	publish(t, db, fixture(t, c), 0)
	_, err := db.ExecContext(ctx, `INSERT INTO execution_atom_bindings
        (tenant,trigger_id,binding,model,key_field,failure)
        VALUES ($1,'reading','settings','Rule','name','')`, c.Tenant)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "UPDATE execution_triggers SET atom_until=now()-interval '1 minute'")
	require.NoError(t, err)
	m := reader(t, c, db, &gate{})
	var pending event
	require.NoError(t, m.prepare(ctx, &pending, delivery(c, 0)))
	_, _, err = m.commit(ctx, &pending)
	require.ErrorIs(t, err, ErrRulePending)
	_, err = db.ExecContext(ctx, "UPDATE execution_triggers SET atom_until='-infinity'")
	require.NoError(t, err)
	for offset, reason := range []string{"disabled", "missing_or_hidden", "denied"} {
		_, err = db.ExecContext(ctx, "UPDATE execution_atom_bindings SET failure=$1", reason)
		require.NoError(t, err)
		require.NoError(t, m.process(ctx, delivery(c, int64(offset))))
	}
	_, err = db.ExecContext(ctx, `UPDATE execution_atom_bindings SET failure='not_ready';
        UPDATE execution_triggers SET lifecycle='paused'`)
	require.NoError(t, err)
	require.NoError(t, m.process(ctx, delivery(c, 3)))
	require.EqualValues(t, 4, m.Status().NextOffset)
	require.Zero(t, query(t, db, "SELECT count(*) FROM execution_runs"))
}

func TestLeaseExpiryFence(t *testing.T) {
	t.Parallel()
	ctx, db, c := t.Context(), database(t), config()
	_, err := db.ExecContext(ctx, "ALTER TABLE execution_triggers ADD COLUMN IF NOT EXISTS atom_until TIMESTAMPTZ")
	require.NoError(t, err)
	publish(t, db, fixture(t, c), 0)
	m := reader(t, c, db, &gate{})
	_, err = db.ExecContext(ctx, "UPDATE execution_triggers SET atom_until=clock_timestamp()+interval '500 milliseconds'")
	require.NoError(t, err)
	var pending event
	require.NoError(t, m.prepare(ctx, &pending, delivery(c, 0)))
	require.Len(t, pending.matches, 1)
	_, err = db.ExecContext(ctx, "SELECT pg_sleep(0.51)")
	require.NoError(t, err)
	_, _, err = m.commit(ctx, &pending)
	require.ErrorIs(t, err, errChanged)
	require.Zero(t, query(t, db, "SELECT count(*) FROM execution_receipts"))
	require.NoError(t, m.process(ctx, delivery(c, 0)))
	require.Zero(t, query(t, db, "SELECT count(*) FROM execution_runs"))
}

func TestRenewalBecomesVisibleAfterSelection(t *testing.T) {
	t.Parallel()
	t.Run("renewed", func(t *testing.T) {
		t.Parallel()
		checkRenewal(t, false)
	})
	t.Run("held again during renewal check", func(t *testing.T) {
		t.Parallel()
		checkRenewal(t, true)
	})
}

func checkRenewal(t *testing.T, rehold bool) {
	t.Helper()
	ctx, db, c := t.Context(), database(t), config()
	_, err := db.ExecContext(ctx, "ALTER TABLE execution_triggers ADD COLUMN IF NOT EXISTS atom_until TIMESTAMPTZ")
	require.NoError(t, err)
	publish(t, db, fixture(t, c), 0)
	change := &routeChange{statement: "AND NOT (t.trigger_id=ANY"}
	if rehold {
		_, err = db.ExecContext(ctx, `INSERT INTO execution_atom_bindings
			(tenant,trigger_id,binding,model,key_field,failure)
			VALUES ($1,'reading','settings','Rule','name','')`, c.Tenant)
		require.NoError(t, err)
		change.apply = func() {
			_, err := db.ExecContext(ctx, `UPDATE execution_atom_bindings SET failure='not_ready';
				UPDATE execution_triggers SET atom_until='-infinity'`)
			require.NoError(t, err)
		}
	}
	m := tracedReader(t, c, db, change)
	_, err = db.ExecContext(ctx, "UPDATE execution_triggers SET atom_until=clock_timestamp()+interval '500 milliseconds'")
	require.NoError(t, err)
	// Hold an uncommitted renewal past the visible lease deadline. Its
	// invalidation trigger already classified it as a simple extension.
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, "UPDATE execution_triggers SET atom_until=atom_until+interval '1 minute'")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "SELECT pg_sleep(0.51)")
	require.NoError(t, err)
	var pending event
	require.NoError(t, m.prepare(ctx, &pending, delivery(c, 0)))
	require.Empty(t, pending.matches)
	require.NoError(t, tx.Commit())
	_, _, err = m.commit(ctx, &pending)
	require.ErrorIs(t, err, errChanged)
	require.Zero(t, query(t, db, "SELECT count(*) FROM execution_receipts"))
	require.Nil(t, change.apply)
	if rehold {
		_, err = db.ExecContext(ctx, `UPDATE execution_atom_bindings SET failure='';
			UPDATE execution_triggers SET atom_until=now()+interval '1 minute'`)
		require.NoError(t, err)
	}
	require.NoError(t, m.process(ctx, delivery(c, 0)))
	require.EqualValues(t, 1, query(t, db, "SELECT count(*) FROM execution_runs"))
}

func TestRejectingLeaseExpiresBeforeCommit(t *testing.T) {
	t.Parallel()
	ctx, db, c := t.Context(), database(t), config()
	_, err := db.ExecContext(ctx, "ALTER TABLE execution_triggers ADD COLUMN IF NOT EXISTS atom_until TIMESTAMPTZ")
	require.NoError(t, err)
	strict := fixture(t, c)
	strict.Trigger.TriggerID = "extra"
	strict.Trigger.Inputs["limit"] = execution.Mapping{From: "event.limit"}
	publish(t, db, strict, 0)
	publish(t, db, fixture(t, c), 0)
	m := reader(t, c, db, &gate{})
	_, err = db.ExecContext(ctx, "UPDATE execution_triggers SET atom_until=clock_timestamp()+interval '500 milliseconds' WHERE trigger_id='extra'")
	require.NoError(t, err)
	var pending event
	require.NoError(t, m.prepare(ctx, &pending, delivery(c, 0)))
	require.Equal(t, "payload", pending.reason)
	_, err = db.ExecContext(ctx, "SELECT pg_sleep(0.51)")
	require.NoError(t, err)
	_, _, err = m.commit(ctx, &pending)
	require.ErrorIs(t, err, errChanged)
	require.Zero(t, query(t, db, "SELECT count(*) FROM execution_stream_rejections"))
	require.NoError(t, m.process(ctx, delivery(c, 0)))
	require.Equal(t, []Match{{TriggerID: "reading", Revision: 7}}, (<-m.Decisions()).Matches)
	require.EqualValues(t, 1, query(t, db, "SELECT count(*) FROM execution_runs"))
}

func TestConcurrentAdmissionAndRejectionIdentity(t *testing.T) {
	t.Parallel()
	ctx, db, c := t.Context(), database(t), config()
	publish(t, db, fixture(t, c), 0)
	first, second := reader(t, c, db, &gate{}), reader(t, c, db, &gate{})
	done := make(chan error, 2)
	for _, m := range []*Manager{first, second} {
		go func() { done <- m.process(ctx, delivery(c, 0)) }()
	}
	require.NoError(t, <-done)
	require.NoError(t, <-done)
	require.EqualValues(t, 1, query(t, db, "SELECT count(*) FROM execution_runs"))
	require.EqualValues(t, 1, first.Status().Replayed+second.Status().Replayed)
	third := reader(t, c, db, &gate{})
	bad := delivery(c, 1)
	bad.Body = []byte("malformed")
	require.NoError(t, third.process(ctx, bad))
	require.Equal(t, "fixture-v1:application:0:1", (<-third.Decisions()).EventID)
	require.NoError(t, third.process(ctx, bad))
	require.EqualValues(t, 1, third.Status().Replayed)
	require.EqualValues(t, 1, query(t, db, "SELECT count(*) FROM execution_stream_rejections"))
}

package streamsource

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
)

type gate struct {
	batches, inputs int
	denied          error
	serviceErr      error
}

func (*gate) Background(ctx context.Context, _ string) (context.Context, error) { return ctx, nil }
func (g *gate) AuthorizeService(_ context.Context, op authz.Operation, _, _ string) (authz.Access, error) {
	if op != authz.Consume {
		return authz.Access{}, execution.ErrUnapproved
	}
	g.batches++

	return authz.Access{}, g.serviceErr
}

func (g *gate) AuthorizeInput(context.Context, execution.Trigger, execution.Input) error {
	g.inputs++

	return g.denied
}

func config() Config {
	return Config{
		Mode: Live, Address: "localhost:5671", Service: "reader", CAFile: "ca", CertFile: "cert", KeyFile: "key", SecretFile: "secret",
		Tenant: uuid.NewString(), Channel: uuid.NewString(), Binding: "readings", Subtopic: "sensors/test", Publishers: []string{uuid.NewString()},
		StreamID: "fixture-v1", Queue: "application", Group: uuid.NewString(), BatchSize: 4, MaxBytes: 1024, MaxFanOut: 4, MaxPending: 16, Retries: 2,
	}
}

func delivery(c Config, n int64) amqp.Delivery {
	return amqp.Delivery{DeliveryTag: uint64(n + 1), Body: []byte(`{"temperature":97,"unit":"C"}`), Headers: amqp.Table{
		"queue": c.Queue, "group-id": c.group(), "offset": strconv.FormatInt(n, 10), "x-stream-offset": n,
		"protocol": "mqtt", "external_id": c.Publishers[0], "x-stream-timestamp": int64(1700000000123),
		"x-source-topic": "m/" + c.Tenant + "/c/" + c.Channel + "/" + c.Subtopic,
	}}
}

func TestLoadAndBoundaries(t *testing.T) {
	t.Parallel()
	c := config()
	path := filepath.Join(t.TempDir(), "input.json")
	b, err := json.Marshal(c)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, b, 0o600))
	got, err := Load(path)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(filepath.Dir(path), "key"), got.KeyFile)
	_, err = New(got, &sql.DB{}, &authz.Authority{})
	require.ErrorIs(t, err, ErrConfig)
	for _, bad := range []string{`"mode":"shadow"`, `"Unknown":true`, `"Password":"raw"`} {
		require.NoError(t, os.WriteFile(path, []byte("{"+bad+","+string(b[1:])), 0o600))
		_, err = Load(path)
		require.ErrorIs(t, err, ErrConfig)
	}
	for _, change := range []func(*Config){
		func(c *Config) { c.Mode = "" }, func(c *Config) { c.Address = "amqp://broker:5671" },
		func(c *Config) { c.Group = "*" }, func(c *Config) { c.Queue = "$queue/control" },
		func(c *Config) { c.Tenant = "client" }, func(c *Config) { c.Publishers = nil },
		func(c *Config) { c.Publishers = []string{"device-name"} }, func(c *Config) { c.StartOffset = -1 },
		func(c *Config) { c.MaxPending = 1 }, func(c *Config) { c.Retries = 99 },
		func(c *Config) { c.BatchSize = 0 }, func(c *Config) { c.MaxBytes = execution.MaxEventBytes + 1 },
		func(c *Config) { c.MaxFanOut = execution.MaxCandidates + 1 }, func(c *Config) { c.StateKey = "event.id()" },
	} {
		bad := c
		change(&bad)
		require.False(t, bad.valid())
	}
	for _, topic := range []string{"", "a//b", "control/manager/start", "artifacts/new", "fl/rounds/start", "sensors/#", "outputs", "../sensors"} {
		c.Subtopic = topic
		require.False(t, c.valid())
	}
}

func TestBrokerMetadataOnly(t *testing.T) {
	t.Parallel()
	c := config()
	m := newManager(c, nil, nil)
	const traceID = "1234567890abcdef1234567890abcdef"
	d := delivery(c, 0)
	d.Headers["_flux.traceparent"] = "00-" + traceID + "-0123456789abcdef-01"
	d.Headers["client_id"] = "chosen"
	d.Headers["trace_id"] = "untrusted"
	d.Body = []byte(`{"tenant":"other","source":"control","actor":"other","eventId":"spoof","timestamp":1}`)
	var e event
	require.NotNil(t, m.decode(&e, d))
	require.Equal(t, c.Tenant, e.input.Tenant)
	require.Equal(t, c.source(), e.input.Source)
	require.Equal(t, c.Publishers[0], e.input.Actor)
	require.Equal(t, traceID, e.input.TraceID)
	require.Equal(t, "fixture-v1:application:0:0", e.input.EventID)
	require.Equal(t, time.UnixMilli(1700000000123).UTC(), e.input.EventTime)
	for k, v := range (amqp.Table{"x-stream-offset": int64(-1), "offset": "9", "group-id": "subscriber", "queue": "unknown"}) {
		bad := delivery(c, 0)
		bad.Headers[k] = v
		_, err := c.offset(bad.Headers)
		require.ErrorIs(t, err, ErrPosition)
	}
	d.Headers["x-stream-offset"] = int64(math.MaxInt64)
	_, err := c.offset(d.Headers)
	require.ErrorIs(t, err, ErrPosition)
	for k, v := range (amqp.Table{"protocol": "amqp", "external_id": uuid.NewString(), "x-stream-timestamp": "1234", "_flux.traceparent": "invalid", "_flux.trace_id": strings.Repeat("0", 32), "x-source-topic": "m/other/c/other/sensors/test"}) {
		bad := delivery(c, 0)
		bad.Headers[k] = v
		require.Nil(t, m.decode(&event{}, bad))
	}
	for _, raw := range []string{"null", "[]", `{"x":1,"x":2}`, strings.Repeat(" ", c.MaxBytes) + "{}"} {
		bad := delivery(c, 0)
		bad.Body = []byte(raw)
		require.Nil(t, m.decode(&event{}, bad))
	}
}

func reader(t *testing.T, c Config, db *sql.DB, g *gate) *Manager {
	t.Helper()
	m := newManager(c, db, g)
	n, err := m.resume(t.Context())
	require.NoError(t, err)
	m.status.NextOffset = n

	return m
}

type acknowledger struct {
	amqp.Acknowledger

	ack func(uint64, bool) error
}

func (a acknowledger) Ack(n uint64, multiple bool) error { return a.ack(n, multiple) }

func TestAtomicProgressAndLostAck(t *testing.T) {
	t.Parallel()
	ctx, db, c := t.Context(), database(t), config()
	publish(t, db, fixture(t, c), 0)
	m := reader(t, c, db, &gate{})
	later := event{offset: 1}
	require.NoError(t, m.prepare(ctx, &later, delivery(c, 1)))
	_, _, err := m.commit(ctx, &later)
	require.ErrorIs(t, err, ErrGap)
	require.ErrorIs(t, m.process(ctx, delivery(c, 128)), ErrGap)
	require.Zero(t, query(t, db, "SELECT next_offset FROM execution_stream_positions"))
	_, err = db.ExecContext(ctx, "ALTER TABLE execution_stream_positions ADD CONSTRAINT simulate_failure CHECK (next_offset=0)")
	require.NoError(t, err)
	called := 0
	feed := func() error {
		d := delivery(c, 0)
		d.Acknowledger = acknowledger{ack: func(_ uint64, multi bool) error {
			require.False(t, multi)
			var cursor, runs int64
			require.NoError(t, db.QueryRowContext(ctx, "SELECT next_offset,(SELECT count(*) FROM execution_runs) FROM execution_stream_positions").Scan(&cursor, &runs))
			require.EqualValues(t, 1, cursor)
			require.EqualValues(t, 1, runs)
			called++

			return errors.New("lost ACK")
		}}
		ch := make(chan amqp.Delivery, 1)
		ch <- d
		close(ch)

		return m.consume(ctx, ch)
	}
	require.ErrorIs(t, feed(), ErrStorage)
	require.Zero(t, called)
	require.Zero(t, query(t, db, "SELECT count(*) FROM execution_receipts"))
	_, err = db.ExecContext(ctx, "ALTER TABLE execution_stream_positions DROP CONSTRAINT simulate_failure")
	require.NoError(t, err)
	m = reader(t, c, db, &gate{})
	require.ErrorIs(t, feed(), ErrBroker)
	require.Equal(t, 1, called)
	m = reader(t, c, db, &gate{})
	require.EqualValues(t, 1, m.Status().NextOffset)
	require.NoError(t, m.process(ctx, delivery(c, 0)))
	require.EqualValues(t, 1, m.Status().Replayed)
	require.NoError(t, m.process(ctx, delivery(c, 1)))
	// This selection predates the winner. Re-read and authorize the winner's
	// pins before acknowledging it as a duplicate.
	_, _, err = m.commit(ctx, &later)
	require.ErrorIs(t, err, errChanged)
	require.NoError(t, m.process(ctx, delivery(c, 1)))
	require.EqualValues(t, 2, m.Status().Replayed)
	require.EqualValues(t, 2, query(t, db, "SELECT count(*) FROM execution_runs"))
	c.StreamID = "changed"
	_, err = newManager(c, db, &gate{}).resume(ctx)
	require.ErrorIs(t, err, ErrPosition)
}

func TestFencedSelectionAndRevocation(t *testing.T) {
	t.Parallel()
	ctx, db, c := t.Context(), database(t), config()
	g := &gate{}
	m := reader(t, c, db, g)
	var before event
	require.NoError(t, m.prepare(ctx, &before, delivery(c, 0)))
	require.Empty(t, before.matches)
	s := fixture(t, c)
	_, gen := publish(t, db, s, 0)
	_, _, err := m.commit(ctx, &before)
	require.ErrorIs(t, err, errChanged)
	g.denied = execution.ErrUnapproved
	require.ErrorIs(t, m.process(ctx, delivery(c, 0)), execution.ErrUnapproved)
	require.Zero(t, query(t, db, "SELECT next_offset FROM execution_stream_positions"))
	g.denied = nil
	require.NoError(t, m.process(ctx, delivery(c, 0)))
	pending := event{offset: 1}
	require.NoError(t, m.prepare(ctx, &pending, delivery(c, 1)))
	s.Trigger.Revision++
	s.Trigger.Inputs["limit"] = execution.Mapping{Value: []byte("100")}
	registry, gen := publish(t, db, s, gen)
	_, _, err = m.commit(ctx, &pending)
	require.ErrorIs(t, err, errChanged)
	require.NoError(t, m.process(ctx, delivery(c, 1)))
	state, err := registry.SetLifecycle(ctx, s.Trigger.Key, gen, execution.Paused)
	require.NoError(t, err)
	require.NoError(t, m.process(ctx, delivery(c, 2)))
	require.EqualValues(t, 2, query(t, db, "SELECT count(*) FROM execution_runs"))
	require.EqualValues(t, 7, query(t, db, "SELECT min(revision) FROM execution_runs"))
	require.EqualValues(t, 8, query(t, db, "SELECT max(revision) FROM execution_runs"))
	_, err = registry.SetLifecycle(ctx, s.Trigger.Key, state.Generation, execution.Active)
	require.NoError(t, err)
	require.NoError(t, m.process(ctx, delivery(c, 3)))
	require.EqualValues(t, 3, query(t, db, "SELECT count(*) FROM execution_runs"))
	c.Group = "replay"
	replay := reader(t, c, db, g)
	require.NoError(t, replay.process(ctx, delivery(c, 0)))
	require.EqualValues(t, 1, replay.Status().Replayed)
	different := delivery(c, 1)
	different.Body = []byte(`{"temperature":98,"unit":"C"}`)
	require.ErrorIs(t, replay.process(ctx, different), execution.ErrReceiptConflict)
	require.EqualValues(t, 3, query(t, db, "SELECT count(*) FROM execution_runs"))
}

func TestAtomHoldAndRecovery(t *testing.T) {
	t.Parallel()
	ctx, db, c := t.Context(), database(t), config()
	// Registry-only test databases may not yet have the Atom source migration.
	_, err := db.ExecContext(ctx, "ALTER TABLE execution_triggers ADD COLUMN IF NOT EXISTS atom_until TIMESTAMPTZ")
	require.NoError(t, err)
	s := fixture(t, c)
	publish(t, db, s, 0)
	m := reader(t, c, db, &gate{})
	require.NoError(t, m.process(ctx, delivery(c, 0)))
	_, err = db.ExecContext(ctx, "UPDATE execution_triggers SET atom_until='-infinity'")
	require.NoError(t, err)
	require.NoError(t, m.process(ctx, delivery(c, 1)))
	require.EqualValues(t, 1, query(t, db, "SELECT count(*) FROM execution_runs"))
	_, err = db.ExecContext(ctx, "UPDATE execution_triggers SET atom_until=now()+interval '10 minutes'")
	require.NoError(t, err)
	require.NoError(t, m.process(ctx, delivery(c, 2)))
	require.EqualValues(t, 2, query(t, db, "SELECT count(*) FROM execution_runs"))
}

func TestBoundedFanOutAndStateOrder(t *testing.T) {
	t.Parallel()
	ctx, db, c := t.Context(), database(t), config()
	c.StateKey = "source-sequence"
	c.MaxFanOut = 1
	for n := range 2 {
		s := fixture(t, c)
		s.Trigger.TriggerID = fmt.Sprintf("rule-%d", n)
		publish(t, db, s, 0)
	}
	m := reader(t, c, db, &gate{})
	require.ErrorIs(t, m.process(ctx, delivery(c, 0)), ErrFanOut)
	require.Zero(t, query(t, db, "SELECT next_offset FROM execution_stream_positions"))
	c.MaxFanOut = 2
	m = reader(t, c, db, &gate{})
	require.NoError(t, m.process(ctx, delivery(c, 0)))
	pending := event{offset: 1}
	require.NoError(t, m.prepare(ctx, &pending, delivery(c, 1)))
	_, _, err := m.commit(ctx, &pending)
	require.ErrorIs(t, err, ErrBackpressure)
	require.EqualValues(t, 1, query(t, db, "SELECT next_offset FROM execution_stream_positions"))
	require.EqualValues(t, 2, query(t, db, "SELECT count(*) FROM execution_runs"))
	store, err := execution.NewPostgresStore(db)
	require.NoError(t, err)
	claims, err := store.Claim(ctx, c.Tenant, 2, time.Minute)
	require.NoError(t, err)
	require.Len(t, claims, 2)
	for _, claim := range claims {
		require.NoError(t, store.Cancel(ctx, claim.RunID, claim.Generation))
	}
	require.NoError(t, m.process(ctx, delivery(c, 1)))
	require.EqualValues(t, 4, query(t, db, "SELECT count(*) FROM execution_runs"))
}

func TestNoisyTenantAndBatchAuthority(t *testing.T) {
	t.Parallel()
	ctx, db, c := t.Context(), database(t), config()
	c.BatchSize = 16
	c.MaxFanOut = 1
	c.MaxPending = 1
	publish(t, db, fixture(t, c), 0)
	other := config()
	publish(t, db, fixture(t, other), 0)
	g := &gate{}
	m := reader(t, c, db, g)
	messages := make(chan amqp.Delivery, 128)
	count := 0
	ack := acknowledger{ack: func(_ uint64, _ bool) error {
		count++

		return nil
	}}
	for n := range int64(cap(messages)) {
		d := delivery(c, n)
		d.Acknowledger = ack
		switch n {
		case 0:
			d.Headers["x-source-topic"] = "m/" + other.Tenant + "/c/" + c.Channel + "/" + c.Subtopic
		case 1:
			d.Headers["x-source-topic"] = "m/" + c.Tenant + "/c/" + other.Channel + "/" + c.Subtopic
		case 2:
			d.Headers["x-source-topic"] = "m/" + c.Tenant + "/c/" + c.Channel + "/artifacts/get"
		case 3:
			d.Headers["external_id"] = other.Publishers[0]
		case 4:
			d.Body = []byte(`{"unit":"C","temperature":"private-data"}`)
		case 5:
			d.Headers["_flux.trace_id"] = "1234567890abcdef1234567890abcdef"
		default:
			d.Body = []byte(`{"unit":"K","temperature":97}`)
		}
		messages <- d
	}
	close(messages)
	start := time.Now()
	require.ErrorIs(t, m.consume(ctx, messages), ErrBroker)
	t.Logf("128 PostgreSQL admissions in %s, %d service grants and %d matched origin checks", time.Since(start), g.batches, g.inputs)
	require.Equal(t, 128, count)
	require.Equal(t, 8, g.batches)
	require.Equal(t, 1, g.inputs)
	require.EqualValues(t, 5, m.Status().Rejected)
	require.EqualValues(t, 64, m.Status().Dropped)
	require.EqualValues(t, 128, m.Status().NextOffset)
	require.EqualValues(t, 1, query(t, db, "SELECT count(*) FROM execution_runs"))
	require.EqualValues(t, 1, query(t, db, "SELECT count(*) FROM execution_receipts WHERE trace_id='1234567890abcdef1234567890abcdef'"))
	require.EqualValues(t, 5, query(t, db, "SELECT count(*) FROM execution_stream_rejections"))
	require.Zero(t, query(t, db, "SELECT count(*) FROM execution_receipts WHERE convert_from(payload,'UTF8') LIKE '%private-data%'"))
	busy := event{offset: 128}
	require.NoError(t, m.prepare(ctx, &busy, delivery(c, 128)))
	_, _, err := m.commit(ctx, &busy)
	require.ErrorIs(t, err, ErrBackpressure)
	require.NoError(t, reader(t, other, db, &gate{}).process(ctx, delivery(other, 0)))
	require.EqualValues(t, 2, query(t, db, "SELECT count(DISTINCT tenant) FROM execution_runs"))
	g.serviceErr = authz.ErrUnavailable
	ch := make(chan amqp.Delivery, 1)
	ch <- delivery(c, 128)
	require.ErrorIs(t, m.consume(ctx, ch), ErrAuthority)
	require.EqualValues(t, 128, m.Status().NextOffset)
}

func TestShadowWithReadOnlyDatabase(t *testing.T) {
	t.Parallel()
	ctx, db, c := t.Context(), database(t), config()
	publish(t, db, fixture(t, c), 0)
	db.SetMaxOpenConns(1)
	_, err := db.ExecContext(ctx, "SET default_transaction_read_only=on")
	require.NoError(t, err)
	defer func() { _, _ = db.ExecContext(ctx, "RESET default_transaction_read_only") }()
	c.Mode = Shadow
	m := reader(t, c, db, &gate{})
	require.NoError(t, m.process(ctx, delivery(c, 0)))
	decision := <-m.Decisions()
	require.Equal(t, []Match{{TriggerID: "reading", Revision: 7}}, decision.Matches)
	require.Equal(t, "fixture-v1:application:0:0", decision.EventID)
	require.Zero(t, m.Status().Runs)
	require.Zero(t, query(t, db, "SELECT count(*) FROM execution_stream_positions"))
	require.Zero(t, query(t, db, "SELECT count(*) FROM execution_receipts"))
	require.Zero(t, query(t, db, "SELECT count(*) FROM execution_runs"))
	require.Zero(t, query(t, db, "SELECT count(*) FROM execution_actions"))
}

func TestBoundedRetryAndCancellation(t *testing.T) {
	t.Parallel()
	g := &gate{serviceErr: authz.ErrUnavailable}
	c := config()
	c.Retries = 1
	m := newManager(c, nil, g)
	require.ErrorIs(t, m.Start(t.Context()), ErrAuthority)
	require.Equal(t, ErrAuthority.Error(), m.Status().LastError)
	require.Equal(t, 2, g.batches)
	require.EqualValues(t, 1, m.Status().Retries)
	require.ErrorIs(t, m.Start(t.Context()), execution.ErrConflict)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, newManager(c, nil, g).Start(ctx))
}

func BenchmarkMatch(b *testing.B) {
	for scenario, want := range map[string]int{"sparse": 1, "fanout128": execution.MaxCandidates, "noisyTenant": 0} {
		b.Run(scenario, func(b *testing.B) {
			c := config()
			c.MaxFanOut = execution.MaxCandidates
			m := newManager(c, nil, nil)
			d := delivery(c, 0)
			if scenario == "noisyTenant" {
				d.Headers["x-source-topic"] = delivery(config(), 0).Headers["x-source-topic"]
			}
			for i := range execution.MaxCandidates {
				s := fixture(b, c)
				s.Trigger.TriggerID = fmt.Sprintf("rule-%d", i)
				if scenario == "sparse" && i != 0 {
					s.Trigger.Filter["event.unit"] = []byte(`"K"`)
				}
				m.cache.entries = append(m.cache.entries, candidate{Snapshot: s})
			}
			b.ReportAllocs()
			for b.Loop() {
				var e event
				fields := m.decode(&e, d)
				if fields == nil {
					if scenario != "noisyTenant" {
						b.Fatal("unexpected rejection")
					}

					continue
				}
				got, err := m.selectMatches(&e, fields, time.Now())
				if err != nil || len(got) != want {
					b.Fatal("incorrect fan-out")
				}
			}
		})
	}
}

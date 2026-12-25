package streamsource

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	amqp "github.com/rabbitmq/amqp091-go"
)

var (
	ErrBroker    = errors.New("application stream connection or acknowledgement failed")
	ErrStorage   = errors.New("application stream storage unavailable")
	ErrAuthority = errors.New("application stream authority denied or unavailable")
)

type Match struct {
	TriggerID string
	Revision  int64
}

// Decision identifies the input and reviewed versions for an independent
// simulator. Never expose payloads, arguments, tokens or component results.
type Decision struct {
	Tenant, Binding, Channel, EventID string
	Offset                            int64
	Reason                            string
	Matches                           []Match
}

type Status struct {
	Tenant, Binding, Channel, Group, Mode                string
	NextOffset, LastOffset                               int64
	Connected                                            bool
	Accepted, Rejected, Replayed, Runs, Retries, Dropped uint64
	LastError                                            string
	// FluxMQ 0-9-1 does not report the retention floor on delivery.
	RetentionHeadroomKnown bool
}

type authority interface {
	Background(ctx context.Context, tenant string) (context.Context, error)
	AuthorizeService(ctx context.Context, op authz.Operation, tenant, binding string) (authz.Access, error)
	AuthorizeInput(ctx context.Context, trigger execution.Trigger, in execution.Input) error
}

type Manager struct {
	cfg        Config
	db         *sql.DB
	authority  authority
	broker     amqp.Config
	publishers map[string]bool
	cache      index
	started    atomic.Bool
	decisions  chan Decision
	mu         sync.Mutex
	status     Status
}

// New does no network I/O. Pass the migrated execution pool, never Atom's DB.
func New(c Config, db *sql.DB, a *authz.Authority) (*Manager, error) {
	if !c.valid() || db == nil || a == nil {
		return nil, ErrConfig
	}
	broker, err := c.credentials()
	if err != nil {
		return nil, err
	}
	m := newManager(c, db, a)
	m.broker = broker

	return m, nil
}

func newManager(c Config, db *sql.DB, a authority) *Manager {
	m := &Manager{
		cfg: c, db: db, authority: a, publishers: map[string]bool{}, cache: index{refresh: -1},
		decisions: make(chan Decision, execution.MaxBatch),
		status:    Status{Tenant: c.Tenant, Binding: c.Binding, Channel: c.Channel, Group: c.group(), Mode: c.Mode, NextOffset: c.StartOffset, LastOffset: -1},
	}
	for _, id := range c.Publishers {
		m.publishers[id] = true
	}

	return m
}

func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.status
}

// Decisions is a bounded observation feed. Slow observers never block ACKs.
func (m *Manager) Decisions() <-chan Decision { return m.decisions }

// Start runs once and blocks until canceled or the retry budget is exhausted.
// The caller owns the pool. A canceled admission rolls back without an ACK.
func (m *Manager) Start(ctx context.Context) error {
	if !m.started.CompareAndSwap(false, true) {
		return execution.ErrConflict
	}
	defer close(m.decisions)
	for attempt := 0; ctx.Err() == nil; attempt++ {
		before := m.Status().NextOffset
		err := m.session(ctx)
		m.mu.Lock()
		m.status.Connected = false
		if ctx.Err() != nil {
			m.mu.Unlock()

			return nil
		}
		m.status.LastError = err.Error()
		if m.status.NextOffset > before {
			attempt = 0
		}
		if attempt >= m.cfg.Retries || errors.Is(err, ErrGap) || errors.Is(err, ErrPosition) ||
			errors.Is(err, ErrFanOut) || errors.Is(err, execution.ErrReceiptConflict) {
			m.mu.Unlock()

			return err
		}
		m.status.Retries++
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(100 * time.Millisecond << min(attempt, 5)):
		}
	}

	return nil
}

func (m *Manager) observe(e *event, next int64, replay bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.status.NextOffset = next
	m.status.LastOffset = e.offset
	m.status.LastError = ""
	if replay {
		m.status.Replayed++

		return
	}
	if e.reason != "" {
		m.status.Rejected++
	} else {
		m.status.Accepted++
		if m.cfg.Mode == Live {
			m.status.Runs += uint64(len(e.matches))
		}
	}
	select {
	case m.decisions <- Decision{
		Tenant: m.cfg.Tenant, Binding: m.cfg.Binding, Channel: m.cfg.Channel, Offset: e.offset,
		EventID: e.input.EventID, Reason: e.reason, Matches: e.matches,
	}:
	default:
		m.status.Dropped++
	}
}

func (m *Manager) authorize(ctx context.Context) error {
	_, err := m.authority.AuthorizeService(ctx, authz.Consume, m.cfg.Tenant, m.cfg.Binding)
	if err != nil {
		return ErrAuthority
	}

	return nil
}

func (m *Manager) session(ctx context.Context) error {
	ctx, err := m.authority.Background(ctx, m.cfg.Tenant)
	if err != nil || m.authorize(ctx) != nil {
		return ErrAuthority
	}
	next, err := m.resume(ctx)
	if err != nil {
		return classify(err)
	}
	m.mu.Lock()
	m.status.NextOffset = next
	m.mu.Unlock()
	// Bound TLS, AMQP negotiation, Qos and Consume, including silent peers.
	dialer := net.Dialer{Timeout: 10 * time.Second}
	sock, err := dialer.DialContext(ctx, "tcp", m.cfg.Address)
	if err != nil {
		return ErrBroker
	}
	defer sock.Close()
	closeSocket := func() { _ = sock.Close() }
	stop := context.AfterFunc(ctx, closeSocket)
	defer stop()
	timeout := time.AfterFunc(10*time.Second, closeSocket)
	defer timeout.Stop()
	cfg := m.broker
	cfg.Dial = func(string, string) (net.Conn, error) { return sock, nil }
	conn, err := amqp.DialConfig("amqps://"+m.cfg.Address+"/", cfg)
	if err != nil {
		return ErrBroker
	}
	defer func() { _ = conn.CloseDeadline(time.Now().Add(time.Second)) }()
	channel, err := conn.Channel()
	if err != nil || channel.Qos(m.cfg.BatchSize, 0, false) != nil {
		return ErrBroker
	}
	messages, err := channel.Consume("$queue/"+m.cfg.Queue, "", false, false, false, false, amqp.Table{
		"x-consumer-group": m.cfg.group(), "x-auto-commit": false, "x-stream-offset": next,
	})
	if err != nil || !timeout.Stop() {
		return ErrBroker
	}
	m.mu.Lock()
	m.status.Connected = true
	m.mu.Unlock()

	return m.consume(ctx, messages)
}

// Size and time bound the service grant. FluxMQ may withhold every subsequent
// delivery until the preceding ACK, even with prefetch > 1.
func (m *Manager) consume(ctx context.Context, messages <-chan amqp.Delivery) error {
	remaining := 0
	var expires time.Time
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case d, ok := <-messages:
			if !ok {
				return ErrBroker
			}
			if remaining == 0 || !time.Now().Before(expires) {
				if err := m.authorize(ctx); err != nil {
					return err
				}
				remaining = m.cfg.BatchSize
				expires = time.Now().Add(5 * time.Second)
			}
			remaining--
			if err := m.process(ctx, d); err != nil {
				return classify(err)
			}
			if d.Ack(false) != nil {
				return ErrBroker
			}
		}
	}
}

func classify(err error) error {
	switch {
	case errors.Is(err, ErrGap), errors.Is(err, ErrPosition), errors.Is(err, ErrFanOut),
		errors.Is(err, errChanged), errors.Is(err, ErrBackpressure), errors.Is(err, execution.ErrReceiptConflict):
		return err
	case errors.Is(err, ErrAuthority), errors.Is(err, authz.ErrUnavailable), errors.Is(err, execution.ErrUnapproved), errors.Is(err, authz.ErrUnauthorized):
		return ErrAuthority
	default:
		return ErrStorage
	}
}

func (m *Manager) process(ctx context.Context, d amqp.Delivery) error {
	n, err := m.cfg.offset(d.Headers)
	if err != nil || n < m.cfg.StartOffset {
		return ErrPosition
	}
	next := m.Status().NextOffset
	if n > next && m.cfg.Mode == Live {
		next, err = m.resume(ctx)
		if err != nil {
			return err
		}
	}
	if n > next {
		return gap(next, n)
	}
	if n < next && m.cfg.Mode == Shadow {
		m.observe(&event{offset: n}, next, true)

		return nil
	}
	for stale := 0; ; {
		e := event{offset: n}
		if err := m.prepare(ctx, &e, d); err != nil {
			return err
		}
		after, duplicate, err := m.commit(ctx, &e)
		if errors.Is(err, errChanged) && stale < 2 {
			stale++

			continue
		}
		if !errors.Is(err, ErrBackpressure) && !errors.Is(err, ErrRulePending) {
			if err == nil {
				m.observe(&e, after, duplicate)
			}

			return err
		}
		m.mu.Lock()
		m.status.LastError = ErrBackpressure.Error()
		if errors.Is(err, ErrRulePending) {
			m.status.LastError = ErrRulePending.Error()
		}
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
			if err := m.authorize(ctx); err != nil {
				return err
			}
		}
	}
}

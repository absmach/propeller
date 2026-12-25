package atomsource

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	amqp "github.com/rabbitmq/amqp091-go"
)

type event struct {
	Schema  int       `json:"schema_version"`
	ID      string    `json:"event_id"`
	Source  string    `json:"source"`
	Kind    string    `json:"target_kind"`
	Target  string    `json:"target_id"`
	Tenant  string    `json:"tenant_id"`
	Actor   string    `json:"actor_entity_id"`
	Outcome string    `json:"outcome"`
	Name    string    `json:"event"`
	At      time.Time `json:"occurred_at"`
	Details struct {
		Model string `json:"model"`
	} `json:"details"`
}

const created = "app.record.create"

// The broker ACL must make Atom the only publisher to this exchange.
// Source and actor strings alone cannot authenticate a publisher.
func (c config) route(d amqp.Delivery) ([]mapping, event, bool) {
	var e event
	if d.Exchange != c.Exchange || d.RoutingKey != c.RoutingKey || d.DeliveryMode != amqp.Persistent ||
		d.ContentType != "application/json" || len(d.Body) > 64<<10 || json.Unmarshal(d.Body, &e) != nil ||
		e.Schema != 1 || e.Source != "atom" || e.Kind != "app_record" || e.Outcome != "allow" || e.At.IsZero() ||
		!validID(e.ID) || !validID(e.Actor) || !validID(e.Target) ||
		(e.Name != created && e.Name != "app.record.update" && e.Name != "app.record.delete") {
		return nil, event{}, false
	}
	var matches []mapping
	for _, m := range c.Mappings {
		if m.Tenant == e.Tenant && m.Model == e.Details.Model &&
			((m.Rule != nil && (m.Rule.ID == "" || m.Rule.ID == e.Target)) || (m.Command != nil && e.Name == created)) {
			matches = append(matches, m)
		}
	}

	return matches, e, len(matches) > 0
}

func (s *Service) handle(ctx context.Context, d amqp.Delivery) error {
	matches, e, ok := s.cfg.route(d)
	if !ok {
		return nil
	}
	var done bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM execution_atom_events WHERE tenant=$1 AND event_id=$2)`, e.Tenant, e.ID).Scan(&done)
	if err != nil || done {
		return err
	}
	for _, m := range matches {
		if m.Rule != nil {
			err = s.refresh(ctx, m, e.Target)
		} else {
			err = s.submit(ctx, m, e.Target, e.Actor)
			// The pending row is independently recoverable, including after a
			// pause or denial. Do not let a bad command poison the shared queue.
			if errors.Is(err, execution.ErrInvalid) || errors.Is(err, execution.ErrInactive) || errors.Is(err, execution.ErrNotFound) ||
				errors.Is(err, execution.ErrUnapproved) || errors.Is(err, authz.ErrUnauthorized) || errors.Is(err, errHidden) || errors.Is(err, errOversized) {
				s.log.WarnContext(ctx, "Atom command refused", "reason", reason(err))
				err = nil
			}
		}
		if err != nil {
			return err
		}
	}
	// Progress (including holds or a command tombstone) has committed.
	// A crash before this marker can only repeat an idempotent refresh.
	_, err = s.db.ExecContext(ctx, `INSERT INTO execution_atom_events VALUES($1,$2) ON CONFLICT DO NOTHING`, e.Tenant, e.ID)

	return err
}

type initialRules struct {
	done chan struct{}
	once sync.Once
}

func startupRules(c config) map[string]*initialRules {
	gates := make(map[string]*initialRules)
	for _, m := range c.Mappings {
		if m.Rule != nil && gates[m.Tenant] == nil {
			gates[m.Tenant] = &initialRules{done: make(chan struct{})}
		}
	}

	return gates
}

// InitialRules closes after the first complete observation of the tenant's
// rules. A nil channel means this tenant has no managed rules to wait for.
func (s *Service) InitialRules(tenant string) <-chan struct{} {
	if gate := s.initial[tenant]; gate != nil {
		return gate.done
	}

	return nil
}

// RulesReady reports whether this tenant can admit work on startup.
func (s *Service) RulesReady(tenant string) bool {
	done := s.InitialRules(tenant)
	if done == nil {
		return true
	}
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func (s *Service) observed(ctx context.Context, tenant string) bool {
	for _, m := range s.cfg.Mappings {
		if m.Rule == nil || m.Tenant != tenant {
			continue
		}
		st, err := Status(ctx, s.db, m.Key)
		if err != nil {
			return false
		}
		// A disabled or denied rule is a completed negative observation.
		// An unavailable checker or worker is not a decision on the rule.
		switch st.Failure {
		case "expired", "unavailable", changed, "not_ready":
			return false
		}
	}

	return true
}

func (s *Service) reconcile(ctx context.Context) {
	// Configuration uses point reads of an explicitly bounded set. Never
	// infer deletion from a partial list. Paginate pending commands separately.
	deferred := make(map[string]bool)
	for _, m := range s.cfg.Mappings {
		if m.Rule != nil && ctx.Err() == nil {
			if err := s.refresh(ctx, m, ""); err != nil {
				deferred[m.Tenant] = true
				s.log.WarnContext(ctx, "Atom refresh deferred")
			}
		}
	}
	for tenant, gate := range s.initial {
		select {
		case <-gate.done:
			continue
		default:
		}
		if !deferred[tenant] && ctx.Err() == nil && s.observed(ctx, tenant) {
			gate.once.Do(func() { close(gate.done) })
		}
	}
	for _, m := range s.cfg.Mappings {
		if m.Command != nil && ctx.Err() == nil && s.RulesReady(m.Tenant) {
			if err := s.commands(ctx, m); err != nil {
				s.log.WarnContext(ctx, "Atom snapshot deferred", "reason", reason(err))
			}
		}
	}
}

func (s *Service) listen(ctx context.Context) error {
	raw, err := s.cfg.broker()
	if err != nil {
		return err
	}
	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, err := amqp.DialConfig(raw, amqp.Config{Dial: func(network, addr string) (net.Conn, error) {
		sock, err := dialer.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if err := sock.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
			_ = sock.Close()

			return nil, err
		}

		return sock, nil
	}})
	if err != nil {
		return err
	}
	closeConn := func() { _ = conn.CloseDeadline(time.Now().Add(time.Second)) }
	stop := context.AfterFunc(ctx, closeConn)
	defer func() {
		if stop() {
			closeConn()
		}
	}()
	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	if err := ch.Qos(8, 0, false); err != nil {
		return err
	}
	deliveries, err := ch.ConsumeWithContext(ctx, s.cfg.Queue, "", false, false, false, false, nil)
	if err != nil {
		return err
	}
	// ConsumeOk precedes the initial scan. The two paths intentionally race.
	loop, cancel := context.WithCancel(ctx)
	finished := make(chan struct{})
	defer func() { cancel(); <-finished }()
	go func() {
		defer close(finished)
		ticker := time.NewTicker(time.Duration(s.cfg.Interval) * time.Second)
		defer ticker.Stop()
		for {
			s.reconcile(loop)
			select {
			case <-loop.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case d, ok := <-deliveries:
			if !ok {
				return amqp.ErrClosed
			}
			if err := s.handle(ctx, d); err != nil {
				return err
			}
			if err := d.Ack(false); err != nil {
				return err
			}
		}
	}
}

// Reserve claims configuration keys without connecting to the broker.
// Call after validating Tenants and before exposing operator routes.
// Repeated calls and retries after a partial reservation are safe.
func (s *Service) Reserve(ctx context.Context) error {
	for _, m := range s.cfg.Mappings {
		if m.Rule != nil {
			if err := s.register(ctx, m); err != nil {
				return errors.New("atom binding registration failed")
			}
		}
	}

	return nil
}

// Start blocks until cancellation. Each reconnect establishes consumption
// before reconciliation. Closing without an ack requeues unfinished work.
func (s *Service) Start(ctx context.Context) error {
	if err := s.Reserve(ctx); err != nil {
		return err
	}
	for ctx.Err() == nil {
		if err := s.listen(ctx); err != nil && ctx.Err() == nil {
			s.log.WarnContext(ctx, "Atom consumer reconnecting")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}

	return ctx.Err()
}

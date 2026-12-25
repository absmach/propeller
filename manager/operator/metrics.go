package operator

import (
	"context"
	"database/sql"
	"time"

	"github.com/absmach/propeller/internal/executionquery"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/prometheus/client_golang/prometheus"
)

// Observations are live, tenant-scoped measurements. A missing observation
// (including a broker that doesn't publish its retention floor) is unknown.
type Observations struct {
	ReadyWorkers      *int64
	Duplicates        *uint64
	RetentionHeadroom *int64
}

// A source hold stops dispatch but preserves an active schedule's deadline.
// Keep those occurrences visible even while the scheduler backs off.
func queueMetrics(managed bool) string {
	// Registry-only schemas do not have Atom leases or bindings.
	ready, held := "TRUE", "FALSE"
	if managed {
		ready = "(t.atom_until IS NULL OR t.atom_until > statement_timestamp())"
		held = executionquery.Held
	}

	return `WITH active AS (
 SELECT tenant,trigger_id,active_revision, ` + ready + ` AS ready, ` + held + ` AS held
 FROM execution_triggers t
 WHERE tenant=$1 AND lifecycle='active'
), due AS (
 SELECT r.receipt_id,r.tenant FROM execution_runs r JOIN active USING(tenant,trigger_id)
 WHERE r.tenant=$1 AND active.ready AND NOT active.held AND r.due_at<=statement_timestamp()
), overdue AS (
 SELECT active.held FROM execution_schedules s JOIN active USING(tenant,trigger_id)
 WHERE s.tenant=$1 AND s.next_due<statement_timestamp() AND s.blocked_at IS NULL
 AND s.revision=active.active_revision AND (active.ready OR active.held)
)
SELECT count(*),
 extract(epoch FROM statement_timestamp()-min(i.event_time)),
 (SELECT extract(epoch FROM min(purge_after)-statement_timestamp()) FROM execution_receipts WHERE tenant=$1 AND purge_after IS NOT NULL),
 (SELECT avg(extract(epoch FROM finished_at-created_at)) FROM execution_runs WHERE tenant=$1 AND finished_at IS NOT NULL),
 (SELECT count(*) FROM execution_actions WHERE tenant=$1 AND state='uncertain'),
 (SELECT count(*) FROM overdue),
 (SELECT count(*) FROM overdue WHERE held),
 (SELECT count(*) FROM execution_schedules WHERE tenant=$1 AND blocked_at IS NOT NULL)
 FROM due JOIN execution_receipts i USING(tenant,receipt_id)`
}

const attemptMetrics = `SELECT
 count(*) FILTER (WHERE outcome='worker_timeout' OR
    (outcome IN ('lease_expired','reply_unknown','delivery_unknown') AND finished_at>=lease_until)),
 count(*) FILTER (WHERE stage='apply' AND outcome='denied'),
 count(DISTINCT worker_id) FILTER (WHERE stage='compute' AND worker_id<>'' AND outcome IN ('succeeded','applying') AND finished_at>=statement_timestamp()-interval '5 minutes')
 FROM execution_attempts WHERE tenant=$1`

const activationMetrics = `SELECT max(abs(desired_revision-COALESCE(active_revision,0)))
 FROM execution_triggers WHERE tenant=$1 AND lifecycle<>'retired'`

const hasBindings = `SELECT to_regclass('execution_atom_bindings') IS NOT NULL`

const sourceLag = `SELECT max(abs(b.desired_revision-CASE WHEN t.atom_until>statement_timestamp() THEN t.active_revision ELSE 0 END))
 FROM execution_atom_bindings b LEFT JOIN execution_triggers t USING (tenant,trigger_id)
 WHERE b.tenant=$1 AND t.lifecycle IS DISTINCT FROM 'retired'`

type measurements struct {
	Observations

	backlog, uncertain, overdue, heldOverdue, blocked int64
	timeouts, denied, responding                      int64
	oldest, retention, latency, lag, upstream         sql.NullFloat64
}

func (s *service) Metrics(ctx context.Context) (prometheus.Gatherer, error) {
	caller, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	tenant := caller.Tenant
	if err := s.cfg.Authority.Authorize(ctx, authz.Admin, tenant, tenant); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var m measurements
	db := s.cfg.DB
	var managed bool
	if err := db.QueryRowContext(ctx, hasBindings).Scan(&managed); err != nil {
		return nil, err
	}
	if err := db.QueryRowContext(ctx, queueMetrics(managed), tenant).Scan(
		&m.backlog, &m.oldest, &m.retention, &m.latency, &m.uncertain, &m.overdue, &m.heldOverdue, &m.blocked,
	); err != nil {
		return nil, err
	}
	if err := db.QueryRowContext(ctx, attemptMetrics, tenant).Scan(&m.timeouts, &m.denied, &m.responding); err != nil {
		return nil, err
	}
	if err := db.QueryRowContext(ctx, activationMetrics, tenant).Scan(&m.lag); err != nil {
		return nil, err
	}
	if managed {
		if err := db.QueryRowContext(ctx, sourceLag, tenant).Scan(&m.upstream); err != nil {
			return nil, err
		}
	}
	if s.cfg.Observe != nil {
		m.Observations, err = s.cfg.Observe(ctx, tenant)
		if err != nil {
			return nil, err
		}
	}

	return m.registry(), nil
}

// A new registry per scrape prevents stale or cross-tenant samples. Durable
// totals are gauges because retention and reconciliation can decrease them.
func (m measurements) registry() *prometheus.Registry {
	reg := prometheus.NewRegistry()
	gauge := func(name, help string, value float64) {
		g := prometheus.NewGauge(prometheus.GaugeOpts{Namespace: "propeller", Subsystem: "execution", Name: name, Help: help})
		g.Set(value)
		reg.MustRegister(g)
	}
	optional := func(name, help string, value sql.NullFloat64) {
		if value.Valid {
			gauge(name, help, value.Float64)
		}
	}
	known := func(name string, ok bool) {
		var value float64
		if ok {
			value = 1
		}
		gauge(name+"_known", "Whether the live adapter reported this measurement.", value)
	}
	optional("activation_lag_revisions", "Largest absolute registry desired to active revision gap.", m.lag)
	optional("upstream_lag_revisions", "Largest absolute Atom desired to effective revision gap.", m.upstream)
	gauge("backlog", "Due unleased runs on active triggers.", float64(m.backlog))
	optional("oldest_unprocessed_event_seconds", "Age by event time of the oldest due input.", m.oldest)
	optional("retention_headroom_seconds", "Time to earliest settled receipt purge eligibility. Negative means overdue.", m.retention)
	optional("run_latency_seconds", "Mean end-to-end duration of retained terminal runs.", m.latency)
	gauge("timeouts", "Retained attempts closed by worker timeout or lease expiration.", float64(m.timeouts))
	gauge("denied_actions", "Retained apply attempts with a denied outcome.", float64(m.denied))
	gauge("uncertain_deliveries", "Actions awaiting independent reconciliation.", float64(m.uncertain))
	gauge("overdue_schedules", "Active unblocked schedules past the intended instant, including retry backoff.", float64(m.overdue))
	gauge("source_held_overdue_schedules", "Overdue schedules waiting for an Atom source lease.", float64(m.heldOverdue))
	gauge("blocked_schedules", "Quarantined schedules requiring attention.", float64(m.blocked))
	gauge("responding_workers", "Distinct workers returning successful computations over the last five minutes.", float64(m.responding))
	known("ready_workers", m.ReadyWorkers != nil)
	if m.ReadyWorkers != nil {
		gauge("ready_workers", "Workers currently ready according to the runner.", float64(*m.ReadyWorkers))
	}
	known("stream_retention_headroom", m.RetentionHeadroom != nil)
	if m.RetentionHeadroom != nil {
		gauge("stream_retention_headroom", "Unread offset minus broker retention floor.", float64(*m.RetentionHeadroom))
	}
	known("duplicates_suppressed", m.Duplicates != nil)
	if m.Duplicates != nil {
		c := prometheus.NewCounter(prometheus.CounterOpts{Name: "propeller_execution_duplicates_suppressed_total", Help: "Replays suppressed by the reporting source since startup."})
		c.Add(float64(*m.Duplicates))
		reg.MustRegister(c)
	}

	return reg
}

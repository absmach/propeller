package streamsource

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
)

var (
	ErrPosition   = errors.New("invalid stream identity or offset")
	ErrFanOut     = errors.New("stream source exceeds configured match budget")
	errChanged    = errors.New("stream registry changed during admission")
	tracePattern  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	parentPattern = regexp.MustCompile(`^00-([0-9a-f]{32})-([0-9a-f]{16})-[0-9a-f]{2}$`)
)

// A missing or ambiguous transport identity is not a poison message. There
// is no safe cursor to advance or acknowledge in that case.
func (c Config) offset(h amqp.Table) (int64, error) {
	n, ok := h["x-stream-offset"].(int64)
	if !ok || n < 0 || n == math.MaxInt64 || h["queue"] != c.Queue || h["group-id"] != c.group() ||
		h["offset"] != strconv.FormatInt(n, 10) {
		return 0, ErrPosition
	}

	return n, nil
}

func trace(h amqp.Table) (id, parent string, valid bool) {
	if v, ok := h["_flux.trace_id"]; ok {
		id, _ = v.(string)
		if !tracePattern.MatchString(id) || strings.Trim(id, "0") == "" {
			return "", "", false
		}
	}
	if v, ok := h["_flux.traceparent"]; ok {
		parent, _ = v.(string)
		parts := parentPattern.FindStringSubmatch(parent)
		if len(parts) != 3 || strings.Trim(parts[1], "0") == "" || strings.Trim(parts[2], "0") == "" || id != "" && id != parts[1] {
			return "", "", false
		}
		id = parts[1]
	}

	return id, parent, true
}

type event struct {
	receipt uuid.UUID
	input   execution.Input
	offset  int64
	parent  string
	reason  string
	matches []Match
	epoch   int64
	index   index
	asOf    time.Time
	until   time.Time
}

// Never merge application fields, client_id or user properties into routing
// metadata. Only trusted-service projection from a subscribe-only queue.
func (m *Manager) decode(e *event, d amqp.Delivery) map[string]jsontext.Value {
	h, c := d.Headers, m.cfg
	e.input.EventID = fmt.Sprintf("%s:%s:0:%d", c.StreamID, c.Queue, e.offset)
	actor, _ := h["external_id"].(string)
	stamp, _ := h["x-stream-timestamp"].(int64)
	id, parent, valid := trace(h)
	switch {
	case h["x-source-topic"] != "m/"+c.Tenant+"/c/"+c.Channel+"/"+c.Subtopic:
		e.reason = "route"
	case h["protocol"] != "mqtt" || !m.publishers[actor]:
		e.reason = "origin"
	case stamp <= 0 || stamp > time.Now().Add(5*time.Minute).UnixMilli() || !valid:
		e.reason = "metadata"
	case len(d.Body) > c.MaxBytes:
		e.reason = "size"
	default:
		var fields map[string]jsontext.Value
		if json.Unmarshal(d.Body, &fields) != nil || fields == nil {
			e.reason = "payload"

			return nil
		}
		e.parent = parent
		e.input = execution.Input{
			Tenant: c.Tenant, Source: c.source(), Actor: actor, EventTime: time.UnixMilli(stamp).UTC(),
			EventID: e.input.EventID, TraceID: id, Payload: d.Body,
		}

		return fields
	}

	return nil
}

type candidate struct {
	execution.Snapshot

	until sql.NullTime
}

// The index is scoped to this instance's exact tenant, binding and channel.
// Epoch equality avoids scanning the registry on cache hits. The final epoch
// fence also catches a first activation when no candidate existed before.
type index struct {
	refresh     int64
	entries     []candidate
	firstExpiry sql.NullTime
}

type version struct {
	epoch, refresh int64
	now            time.Time
}

type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func generation(ctx context.Context, db queryer, tenant string) (version, error) {
	var v version
	err := db.QueryRowContext(ctx, `SELECT COALESCE(epoch,0),COALESCE(refresh,0),statement_timestamp()
        FROM (SELECT $1::text AS tenant) AS route LEFT JOIN execution_stream_epochs USING(tenant)`, tenant).
		Scan(&v.epoch, &v.refresh, &v.now)

	return v, err
}

const activeRoute = `FROM execution_triggers t JOIN execution_trigger_versions v
        ON (t.tenant,t.trigger_id,t.active_revision)=(v.tenant,v.trigger_id,v.revision)
        JOIN execution_functions f ON (v.tenant,v.function_version)=(f.tenant,f.version)
        WHERE t.tenant=$1 AND t.lifecycle='active' AND v.verified
        AND v.definition->'source'->>'type'='stream'
        AND v.definition->'source'->>'binding'=$2 AND v.definition->'source'->>'channel'=$3`

const eligibleRoute = activeRoute + `
        AND COALESCE((to_jsonb(t)->>'atom_until')::timestamptz > statement_timestamp(), true)`

func (m *Manager) refresh(ctx context.Context, revision int64) error {
	if revision == m.cache.refresh {
		return nil
	}
	c := m.cfg
	// The optional Atom validity deadline is absent on registry-only installs.
	// Exclude held rows before scanning. PostgreSQL represents a source hold
	// as -infinity, which cannot be scanned into a Go time.Time.
	rows, err := m.db.QueryContext(ctx, `SELECT f.manifest,v.definition,v.task_id,
        (to_jsonb(t)->>'atom_until')::timestamptz
        `+eligibleRoute+`
        ORDER BY t.trigger_id COLLATE "C" LIMIT $4`, c.Tenant, c.Binding, c.Channel, execution.MaxCandidates+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	next := index{refresh: revision}
	for rows.Next() {
		if len(next.entries) >= execution.MaxCandidates {
			return ErrFanOut
		}
		var item candidate
		var manifest, definition []byte
		if err := rows.Scan(&manifest, &definition, &item.TaskID, &item.until); err != nil {
			return err
		}
		if json.Unmarshal(manifest, &item.Function) != nil || json.Unmarshal(definition, &item.Trigger) != nil ||
			item.Trigger.Tenant != c.Tenant || item.Trigger.Source != c.source() {
			return execution.ErrInvalid
		}
		next.entries = append(next.entries, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// Include held versions omitted above. Clamp -infinity to an already
	// expired timestamp. A healthy cache hit needs no extra registry lookup.
	err = m.db.QueryRowContext(ctx, `SELECT min(GREATEST((to_jsonb(t)->>'atom_until')::timestamptz, 'epoch'::timestamptz))
        `+activeRoute+` AND to_jsonb(t)->>'atom_until' IS NOT NULL`, c.Tenant, c.Binding, c.Channel).Scan(&next.firstExpiry)
	if err != nil {
		return err
	}
	m.cache = next

	return nil
}

func (m *Manager) selectMatches(e *event, fields map[string]jsontext.Value, now time.Time) ([]execution.Trigger, error) {
	var selected []execution.Trigger
	remaining := 16 << 20 // Same aggregate encoded argument ceiling as AcceptInTx.
	for i := range m.cache.entries {
		item := &m.cache.entries[i]
		if item.until.Valid && !item.until.Time.After(now) {
			continue
		}
		args, ok, err := item.Resolve(e.input.Tenant, e.input.Source, fields)
		// Both a match and a validation failure influence the durable
		// decision. If either rule expires behind a lock, select again.
		if (ok || err != nil) && item.until.Valid && (e.until.IsZero() || item.until.Time.Before(e.until)) {
			e.until = item.until.Time
		}
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		encoded, err := json.Marshal(args)
		remaining -= len(encoded)
		if err != nil || remaining < 0 || len(selected) >= m.cfg.MaxFanOut {
			return nil, ErrFanOut
		}
		selected = append(selected, item.Trigger)
	}

	return selected, nil
}

func (m *Manager) prepare(ctx context.Context, e *event, d amqp.Delivery) error {
	fields := m.decode(e, d)
	if m.cfg.Mode == Live {
		replay, err := m.replay(ctx, e, d)
		if err != nil || replay || e.offset < m.Status().NextOffset {
			return err
		}
	}
	if fields == nil {
		return nil
	}
	v, err := generation(ctx, m.db, m.cfg.Tenant)
	if err != nil {
		return err
	}
	if err := m.refresh(ctx, v.refresh); err != nil {
		return err
	}
	e.epoch = v.epoch
	e.index, e.asOf = m.cache, v.now
	selected, err := m.selectMatches(e, fields, v.now)
	if errors.Is(err, execution.ErrInvalid) {
		e.reason = "payload"

		return nil
	}
	if err != nil {
		return err
	}
	for i := range selected {
		t := selected[i]
		if err := m.authority.AuthorizeInput(ctx, t, e.input); err != nil {
			return err
		}
		e.matches = append(e.matches, Match{TriggerID: t.TriggerID, Revision: t.Revision})
	}

	return nil
}

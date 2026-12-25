package reports

import (
	"bytes"
	"context"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/absmach/propeller/manager/engine"
	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/actions"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/absmach/propeller/pkg/execution/delivery"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
)

const (
	first      = "2026-01-01T08:00:00Z"
	second     = "2026-01-02T08:00:00Z"
	third      = "2026-01-03T08:00:00Z"
	fourth     = "2026-01-04T08:00:00Z"
	occurrence = "occurrence:" + second
	regular    = "hour_utc,readings,Wh\n2026-01-01T08:00Z,2,10\n2026-01-01T09:00Z,1,11\ntotal,3,21\n"
)

type sink struct {
	mu      sync.Mutex
	posts   map[string][]delivery.Reference
	lookups int
	lose    string
	receipt bool
	token   string
}

func (s *sink) endpoint(t *testing.T) delivery.Endpoint {
	server := httptest.NewTLSServer(s)
	t.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	return delivery.Endpoint{URL: server.URL, Token: s.token, Lookup: true, Roots: roots}
}

func (s *sink) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := req.Header.Get("Idempotency-Key")
	if req.TLS == nil || req.Header.Get("Authorization") != "Bearer "+s.token || key == "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	switch req.Method {
	case http.MethodPost:
		var message struct {
			DeliveryID, Kind, Recipient, Template string
			File                                  delivery.Reference
			Fields                                record
		}
		dec := json.NewDecoder(io.LimitReader(req.Body, 4096))
		dec.DisallowUnknownFields()
		if dec.Decode(&message) != nil || message.DeliveryID != key || message.Kind != "mail" ||
			message.Recipient != mailbox || message.Template != "energy-v1" || len(message.Fields) != 3 ||
			message.File.MediaType != "application/pdf" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.posts[key] = append(s.posts[key], message.File)
		// Simulate acceptance followed by a connection loss before the reply.
		if key == s.lose {
			panic(http.ErrAbortHandler)
		}
	case http.MethodGet:
		s.lookups++
		if !s.receipt || len(s.posts[key]) != 1 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	_ = json.NewEncoder(w).Encode(record{"deliveryId": key, "outcome": "confirmed", "receipt": "fixture-receipt"})
}

type fixture struct {
	*application
	t       *testing.T
	ctx     context.Context
	db      *sql.DB
	store   execution.Store
	engine  *engine.Engine
	reports map[string]*report
	regs    []actions.Registration
	sink    *sink
	logger  *slog.Logger
	broker  *amqp.Channel
	copies  <-chan amqp.Delivery
	stop    func()
	version int
}

func setup(t *testing.T) *fixture {
	dir := os.Getenv("REPORT_DIR")
	if dir == "" {
		t.Skip("run bash tools/ci/test-reports.sh")
	}
	a := &application{dir: dir}
	f := &fixture{application: a, t: t, ctx: t.Context(), reports: map[string]*report{}, version: 1}
	raw, err := os.ReadFile(filepath.Join(dir, "fixture.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, a))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "private"), 0700))
	require.Contains(t, os.Getenv("REPORT_DSN"), "@127.0.0.1:")
	f.db, err = sql.Open("pgx", os.Getenv("REPORT_DSN"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.db.Close() })
	require.NoError(t, execution.Migrate(t.Context(), f.db))
	f.logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	audit, err := os.OpenFile(filepath.Join(dir, "audit.log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	require.NoError(t, err)
	t.Cleanup(func() { _ = audit.Close() })
	a.authority, err = authz.Load(t.Context(), filepath.Join(dir, "policy.json"), slog.New(slog.NewJSONHandler(audit, nil)))
	require.NoError(t, err)
	url, err := os.ReadFile(filepath.Join(dir, "broker-admin"))
	require.NoError(t, err)
	conn, err := amqp.Dial(string(url))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	f.broker, err = conn.Channel()
	require.NoError(t, err)
	f.copies, err = f.broker.Consume("independent", "", true, false, false, false, nil)
	require.NoError(t, err)
	f.sink = &sink{posts: map[string][]delivery.Reference{}, token: uuid.NewString(), lose: f.key(occurrence)}
	ep := f.sink.endpoint(t)
	for _, trigger := range []string{"demand", "daily"} {
		r, err := a.bind(f.db, trigger, ep)
		require.NoError(t, err)
		t.Cleanup(func() { _ = r.Close() })
		f.reports[trigger] = r
		f.regs = append(f.regs, actions.Registration{Name: trigger, Adapter: r})
	}
	f.load()
	reg := f.engine.Runner().Registry()
	for _, trigger := range []string{"demand", "daily"} {
		raw, err := os.ReadFile(filepath.Join(dir, trigger+".json"))
		require.NoError(t, err)
		s, err := execution.DecodeSnapshot(raw)
		require.NoError(t, err)
		saved, err := reg.Save(f.ctx, s.Trigger.Key, 0, s)
		require.NoError(t, err)
		_, err = reg.Activate(f.ctx, s.Trigger.Key, saved.Generation, 1)
		require.NoError(t, err)
	}
	return f
}

func (f *fixture) load() {
	var err error
	f.store, err = execution.NewPostgresStore(f.db)
	require.NoError(f.t, err)
	f.engine, err = engine.Load(f.ctx, filepath.Join(f.dir, "engine.json"), f.db, f.store, f.authority, f.logger, f.regs...)
	require.NoError(f.t, err)
}

func (f *fixture) start() { f.startWithProjector(f.application) }

func (f *fixture) startWithProjector(writer *application) {
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan error, 1)
	var projector sync.WaitGroup
	projector.Go(func() { writer.projectSettled(ctx, f.store) })
	go func() { done <- f.engine.Start(ctx) }()
	f.stop = sync.OnceFunc(func() {
		cancel()
		err := <-done
		projector.Wait()
		if !errors.Is(err, context.Canceled) {
			f.t.Errorf("engine: %v", err)
		}
	})
	f.t.Cleanup(f.stop)
	require.Eventually(f.t, func() bool {
		q, err := f.broker.QueueDeclarePassive("manager", true, false, false, false, nil)
		return err == nil && q.Consumers == 1
	}, 10*time.Second, 50*time.Millisecond)
}

// Interrupt the projector's writes and conflict readbacks. Checkpoint reads
// still reach real Atom, as do all other application and engine operations.
func (f *fixture) startWithStatusOutage() func(execution.Run) {
	var readbacks sync.Map
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/app/list" {
			var query struct {
				Filters []struct{ Field, Value string }
			}
			if json.NewDecoder(req.Body).Decode(&query) == nil && len(query.Filters) == 1 {
				filter := query.Filters[0]
				switch filter.Field {
				case "requestKey":
					rows, err := f.list(req.Context(), "writer", "Progress", filter.Field, filter.Value)
					if err == nil {
						_ = json.NewEncoder(w).Encode(record{"items": rows})
						return
					}
				case "step":
					readbacks.Store(filter.Value, true)
				}
			}
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	f.t.Cleanup(server.Close)
	offline := *f.application
	offline.URL = server.URL
	f.startWithProjector(&offline)
	return func(run execution.Run) {
		key := step(run.RunID, run.Generation, string(run.State))
		require.Eventually(f.t, func() bool {
			_, ok := readbacks.Load(key)
			return ok
		}, 10*time.Second, 30*time.Millisecond)
		f.stop()
		for _, row := range f.rows("Progress", run.EventID) {
			require.NotEqual(f.t, key, row["step"])
		}
		f.load()
		f.start()
	}
}

func (f *fixture) key(event string) string {
	trigger, source := "demand", execution.Source{Type: "atom", Binding: "requests"}
	if event == occurrence {
		trigger, source = "daily", execution.Source{Type: "schedule", Binding: "morning"}
	}
	return actions.BusinessKey(execution.Input{Tenant: f.Tenant, EventID: event, Source: source}, trigger, "report")
}

func (f *fixture) command(event, start, end string) record {
	values := record{"requestKey": event, "creator": f.IDs["requester"], "definition": f.Definition,
		"windowStart": start, "windowEnd": end, "state": "pending"}
	return record{"tenant_id": f.Tenant, "model": "ReportRequest", "values": values}
}

func (f *fixture) create(event, start, end string) record {
	body := f.command(event, start, end)
	var result record
	require.NoError(f.t, f.post(f.ctx, "requester", "/app/create", body, &result))
	return body
}

func (f *fixture) wait(event string, state execution.RunState) execution.Run {
	f.t.Helper()
	var latest execution.Run
	deadline := time.Now().Add(28 * time.Second)
	for time.Now().Before(deadline) {
		page, err := f.store.List(f.ctx, f.Tenant, execution.History{Limit: 30})
		require.NoError(f.t, err)
		for _, r := range page {
			if r.EventID != event {
				continue
			}
			latest = r
			if r.State == state {
				require.Equal(f.t, f.IDs["runner"], r.Principal)
				require.Equal(f.t, f.IDs["requester"], r.Actor)
				require.Equal(f.t, f.Digest, r.Digest)
				require.Equal(f.t, int64(1), r.Revision)
				f.t.Logf("%s %s generation=%d reason=%s", event, state, r.Generation, r.Reason)
				return r
			}
			if r.State == execution.Failed || r.State == execution.Succeeded {
				f.t.Fatalf("%s unexpectedly %s generation=%d reason=%s", event, r.State, r.Generation, r.Reason)
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	f.t.Fatalf("%s waiting for %s, last %s generation=%d reason=%s", event, state, latest.State, latest.Generation, latest.Reason)
	return latest
}

func (f *fixture) rows(model, event string) []record {
	rows, err := f.list(f.ctx, "requester", model, "requestKey", event)
	require.NoError(f.t, err)
	return rows
}

func (f *fixture) verified(event string) {
	run := f.wait(event, execution.Succeeded)
	attempts, err := f.store.Attempts(f.ctx, run.RunID, 0, 10)
	require.NoError(f.t, err)
	expectedAttempts := 2
	if event == occurrence || event == "error" {
		expectedAttempts++
	}
	require.Len(f.t, attempts, expectedAttempts)
	require.Equal(f.t, "reports", attempts[0].WorkerID)
	require.Equal(f.t, execution.Compute, attempts[0].Stage)
	for _, attempt := range attempts[1:] {
		require.Equal(f.t, execution.Apply, attempt.Stage)
	}
	require.NotNil(f.t, run.Action)
	require.Equal(f.t, execution.ActionConfirmed, run.Action.State)
	files := f.rows("ReportFile", event)
	require.Len(f.t, files, 1)
	f.sink.mu.Lock()
	refs := f.sink.posts[f.key(event)]
	f.sink.mu.Unlock()
	require.Len(f.t, refs, 1)
	require.Equal(f.t, refs[0].ID.String(), files[0]["reference"])
	require.Equal(f.t, refs[0].SHA256, files[0]["digest"])
	require.Equal(f.t, refs[0].MediaType, files[0]["mediaType"])
	require.Equal(f.t, float64(refs[0].Size), files[0]["size"])
	token, err := f.token("requester")
	require.NoError(f.t, err)
	pdf, err := f.reports[run.TriggerID].download(f.ctx, token, refs[0])
	require.NoError(f.t, err)
	require.True(f.t, bytes.HasPrefix(pdf, []byte("%PDF-1.4")))
	require.True(f.t, bytes.HasSuffix(pdf, []byte("%%EOF\n")))
	expected, start, end := regular, first, second
	switch event {
	case "empty":
		expected, start, end = "hour_utc,readings,Wh\ntotal,0,0\n", second, third
	case "large":
		expected, start, end = "hour_utc,readings,Wh\n2026-01-03T08:00Z,1025,2050\ntotal,1025,2050\n", third, fourth
	}
	model := "ReportRequest"
	if event == occurrence {
		model = "ScheduledRequest"
	}
	requests := f.rows(model, event)
	require.Len(f.t, requests, 1)
	require.Equal(f.t, start, requests[0]["windowStart"])
	require.Equal(f.t, end, requests[0]["windowEnd"])
	require.Equal(f.t, f.Definition, requests[0]["definition"])
	require.Equal(f.t, f.IDs["requester"], requests[0]["creator"])
	require.Equal(f.t, f.key(event), files[0]["businessKey"])
	var args []byte
	require.NoError(f.t, f.db.QueryRowContext(f.ctx, "SELECT arguments FROM execution_runs WHERE tenant=$1 AND run_id=$2", f.Tenant, run.ID).Scan(&args))
	var pinned []execution.Argument
	require.NoError(f.t, json.Unmarshal(args, &pinned))
	require.Len(f.t, pinned, 3)
	for i, v := range []string{start, end, f.Definition} {
		require.Equal(f.t, strconv.Quote(v), string(pinned[i].Value))
	}
	var csv delivery.Reference
	require.NoError(f.t, f.db.QueryRowContext(f.ctx, `SELECT reference,media_type,size_bytes,encode(content_digest,'hex')
        FROM execution_artifacts WHERE tenant=$1 AND delivery_key=$2 AND state='winner' AND media_type='text/csv'`, f.Tenant, f.key(event)).
		Scan(&csv.ID, &csv.MediaType, &csv.Size, &csv.SHA256))
	r := f.reports[run.TriggerID]
	data, err := r.csv.Download(f.ctx, f.Tenant, run.Principal, csv)
	require.NoError(f.t, err)
	require.Equal(f.t, expected, string(data))
	_, err = r.csv.Download(f.ctx, f.Tenant, run.Actor, csv)
	require.ErrorIs(f.t, err, delivery.ErrDenied)
	for _, row := range strings.Split(strings.TrimSpace(expected), "\n") {
		require.Contains(f.t, string(pdf), "("+strings.ReplaceAll(row, ",", "    ")+") Tj")
	}
	require.Equal(f.t, 1, f.count("SELECT count(*) FROM execution_artifacts WHERE tenant=$1 AND delivery_key=$2 AND media_type='application/pdf' AND state='winner'", f.Tenant, f.key(event)))
	f.status(run, "Delivery confirmed")
	f.message(event, "Private PDF ready")
	rows := strings.Split(strings.TrimSpace(expected), "\n")
	totals := strings.Split(rows[len(rows)-1], ",")
	f.t.Logf("%s verified rows=%d readings=%s Wh=%s PDF=%d bytes, one mail POST", event, len(rows)-2, totals[1], totals[2], len(pdf))
}

func TestReports(t *testing.T) {
	f := setup(t)
	for _, r := range f.reports {
		r.render = f.renderer
	}
	f.start()
	// Wait for the initial empty scan. The live create must arrive over AMQP.
	require.Eventually(t, func() bool {
		var ready bool
		err := f.db.QueryRowContext(f.ctx, "SELECT EXISTS (SELECT FROM execution_atom_cursors WHERE tenant=$1 AND binding='requests')", f.Tenant).Scan(&ready)
		return err == nil && ready
	}, 10*time.Second, 50*time.Millisecond)
	f.invalidCommands()
	body := f.create("on-demand", first, second)
	require.ErrorIs(t, f.post(f.ctx, "requester", "/app/create", body, nil), execution.ErrConflict)
	values := body["values"].(record)
	values["requestKey"], values["creator"] = "spoof", f.IDs["recipient"]
	require.ErrorIs(t, f.post(f.ctx, "requester", "/app/create", body, nil), delivery.ErrDenied)
	f.verified("on-demand")
	f.replay()
	f.schedule()
	f.create("large", third, fourth)
	f.verified("large")
	f.create("error", first, second)
	f.status(f.wait("error", execution.Retryable), "Attempt interrupted, retry pending")
	f.noPartial("error")
	f.verified("error")
	f.create("bad-range", first, third)
	invalid := f.wait("bad-range", execution.Failed)
	require.Equal(t, "refused", invalid.Reason)
	f.status(invalid, "Request refused, check the window and permissions")
	require.Empty(t, f.rows("ReportFile", invalid.EventID))
	require.Zero(t, f.count("SELECT count(*) FROM execution_artifacts WHERE tenant=$1 AND delivery_key=$2", f.Tenant, f.key(invalid.EventID)))
	require.Zero(t, f.count("SELECT count(*) FROM execution_deliveries WHERE tenant=$1 AND delivery_key=$2", f.Tenant, f.key(invalid.EventID)))
	f.denied()
	f.stop()
	audit, err := os.ReadFile(filepath.Join(f.dir, "audit.log"))
	require.NoError(t, err)
	require.Equal(t, 3, bytes.Count(audit, []byte(`"msg":"report download","decision":"denied"`)))
	require.False(t, bytes.Contains(audit, []byte(mailbox)))
	require.False(t, bytes.Contains(audit, []byte(f.sink.token)))
	require.Equal(t, 8, f.count("SELECT count(*) FROM execution_runs WHERE tenant=$1", f.Tenant))
	require.Equal(t, 5, f.count("SELECT count(*) FROM execution_actions WHERE tenant=$1 AND state='confirmed'", f.Tenant))
	require.Equal(t, 1, f.count("SELECT count(*) FROM execution_deliveries WHERE tenant=$1 AND outcome='unknown'", f.Tenant))
	require.Equal(t, 3, f.count("SELECT count(*) FROM execution_runs WHERE tenant=$1 AND state='failed' AND reason='refused'", f.Tenant))
	f.sink.mu.Lock()
	defer f.sink.mu.Unlock()
	require.Len(t, f.sink.posts, 5)
	for _, posts := range f.sink.posts {
		require.Len(t, posts, 1)
	}
	t.Log("PASS 8 logical runs, 5 confirmed, 2 denied, 1 invalid window, 5 mail POSTs, 1 recovered by GET")
}

func (f *fixture) invalidCommands() {
	for _, test := range [][3]string{
		{"report:1", first, second},
		{"_leading", first, second},
		{strings.Repeat("a", 129), first, second},
		{"milliseconds", "2026-01-01T08:00:00.000Z", second},
		{"offset", first, "2026-01-02T09:00:00+01:00"},
		{"wrong-hour", "2026-01-01T08:05:00Z", "2026-01-02T08:05:00Z"},
	} {
		body := f.command(test[0], test[1], test[2])
		require.ErrorIs(f.t, f.post(f.ctx, "requester", "/app/create", body, nil), execution.ErrInvalid, test[0])
		require.Empty(f.t, f.rows("ReportRequest", test[0]))
	}
	f.t.Log("PASS Atom rejected invalid keys and noncanonical browser timestamps before creation")
}

func (f *fixture) status(run execution.Run, message string) {
	f.t.Helper()
	key := step(run.RunID, run.Generation, string(run.State))
	require.Eventually(f.t, func() bool {
		rows, err := f.list(f.ctx, "requester", "Progress", "step", key)
		return err == nil && len(rows) == 1 && rows[0]["requestKey"] == run.EventID &&
			rows[0]["generation"] == float64(run.Generation) && rows[0]["message"] == message
	}, 10*time.Second, 50*time.Millisecond, "%s: %s", run.EventID, message)
	f.message(run.EventID, message)
}

func (f *fixture) message(event, message string) {
	var messages []string
	for _, row := range f.rows("Progress", event) {
		require.Equal(f.t, f.IDs["requester"], row["actor"])
		require.Equal(f.t, f.IDs["runner"], row["principal"])
		messages = append(messages, row["message"].(string))
	}
	require.Contains(f.t, messages, message)
}

func (f *fixture) count(query string, args ...any) int {
	var n int
	require.NoError(f.t, f.db.QueryRowContext(f.ctx, query, args...).Scan(&n))
	return n
}

// Find Atom's own change envelope on an independent queue. Replaying this
// exact copy and discarding a later test-only notification exercise different
// recovery paths. The engine has no ability to publish or purge.
func (f *fixture) copyOf(id string) amqp.Delivery {
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()
	for {
		select {
		case d, ok := <-f.copies:
			require.True(f.t, ok)
			var e struct {
				Name  string `json:"event"`
				ID    string `json:"target_id"`
				Actor string `json:"actor_entity_id"`
			}
			require.NoError(f.t, json.Unmarshal(d.Body, &e))
			if e.Name == "app.record.create" && e.ID == id && e.Actor == f.IDs["requester"] {
				return d
			}
		case <-timer.C:
			f.t.Fatal("missing Atom create notification")
		}
	}
}

func (f *fixture) schedule() {
	t, ctx := f.t, f.ctx
	token, err := f.token("requester")
	require.NoError(t, err)
	caller, err := f.authority.Authenticate(ctx, token)
	require.NoError(t, err)
	require.ErrorIs(t, f.authority.Authorize(caller, authz.Admin, f.Tenant, f.Tenant), execution.ErrUnapproved)
	who, ok := authz.Caller(caller)
	require.True(t, ok)
	key := execution.Key{Tenant: who.Tenant, TriggerID: "daily"}
	active, err := f.engine.Runner().Registry().Active(ctx, key)
	require.NoError(t, err)
	cfg := execution.Schedule{Key: key, ID: "morning", Revision: active.Trigger.Revision,
		Actor: who.Subject, Principal: active.Trigger.RunAs, Zone: "UTC", Cron: "0 8 * * *",
		Policy: execution.CatchUpOnce, Window: 24 * time.Hour}
	at := time.Date(2026, 1, 2, 8, 0, 0, 0, time.UTC)
	scheduler, err := execution.NewScheduler(f.db, f.authority)
	require.NoError(t, err)
	saved, err := scheduler.Save(caller, cfg, 0, at.Add(-time.Minute))
	require.NoError(t, err)
	require.True(t, saved.NextDue.Equal(at))
	scheduler, err = execution.NewScheduler(f.db, f.authority)
	require.NoError(t, err)
	bg, err := f.authority.Background(ctx, f.Tenant)
	require.NoError(t, err)
	tick := func(when time.Time, n int) {
		batch, err := scheduler.Tick(bg, f.Tenant, 4, when)
		require.NoError(t, err)
		require.Len(t, batch.Accepted, n)
	}
	tick(at.Add(5*time.Minute), 1)
	tick(at.Add(6*time.Minute), 0)
	require.Equal(t, 1, f.count("SELECT count(*) FROM execution_occurrences WHERE tenant=$1 AND schedule_id='morning' AND intended_at=$2", f.Tenant, at))
	run := f.wait(occurrence, execution.Retryable)
	require.Equal(t, "not_sent", run.Reason)
	f.status(run, "Attempt interrupted, retry pending")
	f.stop()
	f.noPartial(occurrence)
	f.load()
	restart := f.startWithStatusOutage()
	run = f.wait(occurrence, execution.Uncertain)
	require.Equal(t, "delivery_unknown", run.Reason)
	restart(run)
	f.status(run, "Delivery unconfirmed, checking receipt")
	require.Eventually(t, func() bool { f.sink.mu.Lock(); defer f.sink.mu.Unlock(); return f.sink.lookups > 0 }, 10*time.Second, 30*time.Millisecond)
	require.ErrorIs(t, f.store.Retry(ctx, run.RunID, run.Generation), execution.ErrConflict)
	f.sink.mu.Lock()
	f.sink.receipt = true
	f.sink.mu.Unlock()
	f.verified(occurrence)
	f.status(run, "Delivery unconfirmed, checking receipt")
	t.Log("PASS recovered interrupted uncertain status, then confirmed in the same generation")
	reg := f.engine.Runner().Registry()
	change := func(state execution.Lifecycle) {
		require.NoError(t, f.authority.Authorize(caller, authz.Pause, f.Tenant, "daily"))
		current, err := reg.Status(ctx, key)
		require.NoError(t, err)
		_, err = reg.SetLifecycle(ctx, key, current.Generation, state)
		require.NoError(t, err)
	}
	change(execution.Paused)
	tick(at.Add(24*time.Hour), 0)
	change(execution.Active)
	tick(at.Add(24*time.Hour+5*time.Minute), 0)
	require.Equal(t, 1, f.count("SELECT count(*) FROM execution_schedule_gaps WHERE tenant=$1 AND schedule_id='morning' AND reason='inactive'", f.Tenant))
	status, err := scheduler.Status(caller, f.Tenant, "morning")
	require.NoError(t, err)
	require.True(t, status.NextDue.Equal(at.Add(48*time.Hour)))
	t.Log("PASS recovered 08:00 at 08:05, one occurrence, pause skipped the next day")
}

func (f *fixture) noPartial(event string) {
	require.Empty(f.t, f.rows("ReportFile", event))
	require.Equal(f.t, 0, f.count("SELECT count(*) FROM execution_artifacts WHERE tenant=$1 AND delivery_key=$2 AND media_type='application/pdf' AND reference IS NOT NULL", f.Tenant, f.key(event)))
}

func (f *fixture) renderer(ctx context.Context, e actions.Effect, data []byte, out io.Writer) error {
	fault := ""
	if e.Generation == 2 {
		switch e.EventID {
		case occurrence:
			fault = "block"
		case "error":
			fault = "error"
		}
	}
	if fault == "" {
		return f.reports[e.TriggerID].writePDF(ctx, data, out)
	}
	cmd := f.worker(ctx, "pdf", fault)
	cmd.Stdin = bytes.NewReader(data)
	if fault != "block" {
		cmd.Stdout = out
		err := cmd.Run()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 3 {
			f.t.Error("expected test renderer failure after PDF header")
		}
		return err
	}
	stream, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	n, copyErr := io.CopyN(out, stream, 9)
	killErr := cmd.Process.Kill()
	waitErr := cmd.Wait()
	if n != 9 || killErr != nil || waitErr == nil || copyErr != nil {
		f.t.Error("failed to kill a live renderer after its PDF header")
	}
	return delivery.ErrUnavailable
}

func (f *fixture) replay() {
	t := f.t
	rows := f.rows("ReportRequest", "on-demand")
	require.Len(t, rows, 1)
	row := rows[0]
	update := record{"tenant_id": f.Tenant, "writes": []record{{"op": "update", "model": "ReportRequest",
		"id": row["id"], "expected_revision": 1, "values": record{"windowEnd": fourth}}}}
	require.ErrorIs(t, f.post(f.ctx, "requester", "/app/write", update, nil), delivery.ErrDenied)
	msg := f.copyOf(row["id"].(string))
	var event struct {
		ID string `json:"event_id"`
	}
	require.NoError(t, json.Unmarshal(msg.Body, &event))
	require.Eventually(t, func() bool {
		var seen bool
		err := f.db.QueryRowContext(f.ctx, "SELECT EXISTS (SELECT FROM execution_atom_events WHERE tenant=$1 AND event_id=$2)", f.Tenant, event.ID).Scan(&seen)
		return err == nil && seen
	}, 10*time.Second, 50*time.Millisecond)
	f.stop()
	f.create("empty", second, third)
	pending := f.rows("ReportRequest", "empty")
	require.Len(t, pending, 1)
	id := pending[0]["id"].(string)
	missed := f.copyOf(id)
	n, err := f.broker.QueuePurge("manager", false)
	require.NoError(t, err)
	require.Positive(t, n)
	require.NoError(t, json.Unmarshal(missed.Body, &event))
	// Queue the original envelope again ahead of restart. Its marker and
	// immutable command key must both survive, including the pending scan.
	require.NoError(t, f.broker.PublishWithContext(f.ctx, msg.Exchange, msg.RoutingKey, false, false, amqp.Publishing{
		ContentType: msg.ContentType, DeliveryMode: msg.DeliveryMode, Body: msg.Body,
	}))

	f.load()
	f.start()
	f.verified("empty")
	require.Eventually(t, func() bool {
		queue, err := f.broker.QueueDeclarePassive("manager", true, false, false, false, nil)
		return err == nil && queue.Messages == 0
	}, 5*time.Second, 50*time.Millisecond)
	require.Equal(t, 0, f.count("SELECT count(*) FROM execution_atom_events WHERE tenant=$1 AND event_id=$2", f.Tenant, event.ID))
	require.Equal(t, 2, f.count("SELECT count(*) FROM execution_atom_commands WHERE tenant=$1", f.Tenant))
	require.Equal(t, 2, f.count("SELECT count(*) FROM execution_runs WHERE tenant=$1", f.Tenant))
	f.verified("on-demand")
}

func (f *fixture) rights(flag string, value bool) {
	body := record{"tenant_id": f.Tenant, "writes": []record{{"op": "update", "model": "Rights",
		"id": f.Rights, "expected_revision": f.version, "values": record{flag: value}}}}
	require.NoError(f.t, f.post(f.ctx, "controller", "/app/write", body, nil))
	f.version++
}

func (f *fixture) denied() {
	t := f.t
	for _, test := range []struct{ event, phase, flag, reason string }{
		{"no-data", "csv", "dataAllowed", "Data access denied"},
		{"no-mail", "mail", "mailAllowed", "Delivery denied"},
	} {
		f.stop()
		// Wait for actual progress before revoking. The controller never
		// gives its credential to the application processor or component.
		reached, release := make(chan struct{}), make(chan struct{})
		f.reports["demand"].before = func(ctx context.Context, e actions.Effect, phase string) error {
			if e.EventID != test.event || phase != test.phase || e.Generation != 2 {
				return nil
			}
			close(reached)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
				return nil
			}
		}
		f.load()
		restart := f.startWithStatusOutage()
		f.create(test.event, first, second)
		select {
		case <-reached:
		case <-time.After(20 * time.Second):
			t.Fatal("did not reach revocation boundary")
		}
		f.message(test.event, "Preparing hourly energy readings")
		if test.phase == "mail" {
			f.message(test.event, "Private PDF ready")
		}
		f.rights(test.flag, false)
		close(release)
		run := f.wait(test.event, execution.Failed)
		require.Equal(t, "refused", run.Reason)
		restart(run)
		f.status(run, test.reason)
		require.Equal(t, 0, f.count("SELECT count(*) FROM execution_deliveries WHERE tenant=$1 AND delivery_key=$2", f.Tenant, f.key(test.event)))
		t.Logf("Recovered interrupted Atom status %q after restart, no delivery reservation", test.reason)
		if test.event == "no-data" {
			require.Empty(t, f.rows("ReportFile", test.event))
			require.Equal(t, 0, f.count("SELECT count(*) FROM execution_artifacts WHERE tenant=$1 AND delivery_key=$2", f.Tenant, f.key(test.event)))
		} else {
			require.Len(t, f.rows("ReportFile", test.event), 1)
			recipient, err := f.token("recipient")
			require.NoError(t, err)
			f.sink.mu.Lock()
			ref := f.sink.posts[f.key("on-demand")][0]
			f.sink.mu.Unlock()
			data, err := f.reports["demand"].download(f.ctx, recipient, ref)
			require.ErrorIs(t, err, delivery.ErrDenied)
			require.Empty(t, data)
		}
		f.rights(test.flag, true)
	}
	f.sink.mu.Lock()
	ref := f.sink.posts[f.key("on-demand")][0]
	f.sink.mu.Unlock()
	r := f.reports["demand"]
	recipient, err := f.token("recipient")
	require.NoError(t, err)
	received, err := r.download(f.ctx, recipient, ref)
	require.NoError(t, err)
	require.Len(t, received, int(ref.Size))
	neighbor, err := f.token("neighbor")
	require.NoError(t, err)
	data, err := r.download(f.ctx, neighbor, ref)
	require.ErrorIs(t, err, delivery.ErrDenied)
	require.Empty(t, data)
	data, err = r.pdf.Download(f.ctx, f.Other, f.IDs["neighbor"], ref)
	require.ErrorIs(t, err, delivery.ErrDenied)
	require.Empty(t, data)
	f.rights("downloadAllowed", false)
	token, err := f.token("requester")
	require.NoError(t, err)
	data, err = r.download(f.ctx, token, ref)
	require.ErrorIs(t, err, delivery.ErrDenied)
	require.Empty(t, data)
	f.message("on-demand", "Delivery confirmed")
	fake := record{"tenant_id": f.Tenant, "model": "Progress", "values": record{
		"step": "forged", "requestKey": "on-demand", "definition": f.Definition, "actor": f.IDs["requester"],
		"principal": f.IDs["runner"], "message": "Delivery confirmed", "generation": 2,
	}}
	require.ErrorIs(t, f.post(f.ctx, "requester", "/app/create", fake, nil), delivery.ErrDenied)
	t.Log("PASS denied cross-tenant, revoked recipient and revoked owner downloads, rejected browser status write")
}

func TestWindow(t *testing.T) {
	begin, end, err := window(first, second)
	require.NoError(t, err)
	require.Equal(t, 24*time.Hour, end.Sub(begin))
	for _, bounds := range [][2]string{
		{first, first}, {second, first}, {first, third},
		{"2026-01-01T08:00:00.001Z", second},
		{"2026-01-01T09:00:00+01:00", second},
		{"2026-01-01T08:05:00Z", "2026-01-02T08:05:00Z"},
		{first, "yesterday"},
	} {
		_, _, err := window(bounds[0], bounds[1])
		require.ErrorIs(t, err, delivery.ErrDenied)
	}
}

func TestOutcome(t *testing.T) {
	a := &application{}
	for _, test := range []struct {
		state           execution.RunState
		reason, message string
	}{
		{execution.Retryable, "not_sent", "Attempt interrupted, retry pending"},
		{execution.Failed, "not_sent", "Report failed, no automatic retries remain"},
		{execution.Failed, "worker_timeout", "Report failed, no automatic retries remain"},
		{execution.Succeeded, "", "Report rejected by window validation"},
	} {
		got, err := a.outcome(t.Context(), execution.Run{State: test.state, Reason: test.reason})
		require.NoError(t, err)
		require.Equal(t, test.message, got)
	}
}

// The stub returns runs in the same descending (created_at, run_id) order
// as Store.List. Tied timestamps require both fields of the exclusive cursor.
type projectionHistory struct {
	execution.Store
	runs        []execution.Run
	starts      []int
	unavailable bool
}

func (h *projectionHistory) List(_ context.Context, tenant string, q execution.History) ([]execution.Run, error) {
	if tenant != h.runs[0].Tenant || q.Limit != execution.MaxBatch {
		return nil, execution.ErrInvalid
	}
	start := 0
	if q.Before != nil {
		for start < len(h.runs) && h.runs[start].ID != q.Before.ID {
			start++
		}
		if start == len(h.runs) || !h.runs[start].CreatedAt.Equal(q.Before.CreatedAt) {
			return nil, execution.ErrInvalid
		}
		start++
	}
	h.starts = append(h.starts, start)
	if h.unavailable {
		return nil, execution.ErrNotReady
	}
	return h.runs[start:min(start+q.Limit, len(h.runs))], nil
}

func TestProjectionPagination(t *testing.T) {
	const batch = execution.MaxBatch
	a := &application{Tenant: "warehouse", Digest: "component", Definition: "energy", dir: t.TempDir(),
		IDs: map[string]string{"requester": "user", "runner": "service"}}
	require.NoError(t, os.WriteFile(filepath.Join(a.dir, "writer.token"), []byte("fixture"), 0600))
	h := &projectionHistory{}
	for n := 4*batch + 1; n > 0; n-- {
		h.runs = append(h.runs, execution.Run{
			RunID: execution.RunID{Tenant: a.Tenant, ID: uuid.UUID{byte(n >> 8), byte(n)}},
			Actor: "user", Principal: "service", Revision: 1, Digest: a.Digest, TriggerID: "demand",
			EventID: strconv.Itoa(n), CreatedAt: time.Unix(100, 0), Generation: 2,
			State: execution.Succeeded, Action: &execution.PendingAction{State: execution.ActionConfirmed},
		})
	}
	h.runs[0].State = execution.Uncertain
	h.runs[0].Action.State = execution.ActionUncertain

	// Fail the first write of every outcome and its readback. On recovery
	// enforce Atom's unique step and return the original record on replay.
	var mu sync.Mutex
	rows := map[string]record{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Writes  []struct{ Values record }
			Filters []struct{ Value string }
		}
		if json.NewDecoder(req.Body).Decode(&body) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if req.URL.Path == "/app/write" {
			values := body.Writes[0].Values
			key := values["step"].(string)
			if row, attempted := rows[key]; !attempted {
				rows[key] = nil
				w.WriteHeader(http.StatusServiceUnavailable)
			} else if row != nil {
				w.WriteHeader(http.StatusConflict)
			} else {
				values["tenant"] = a.Tenant
				rows[key] = values
				w.WriteHeader(http.StatusCreated)
			}
			return
		}
		if row := rows[body.Filters[0].Value]; row != nil {
			_ = json.NewEncoder(w).Encode(record{"items": []record{row}})
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	a.URL = server.URL
	scan := projectionScan{acknowledged: make(map[string]bool)}
	poll := func() { scan.poll(t.Context(), a, h) }
	poll()
	h.unavailable = true
	poll()
	h.unavailable = false
	for range 8 {
		poll()
	}
	require.Equal(t, []int{0, batch, 0, batch, 0, 2 * batch, 0, 3 * batch, 0, 4 * batch}, h.starts)
	require.Nil(t, scan.before)
	require.Len(t, scan.acknowledged, batch) // Only the refreshed head recovered.

	// Restart with no cache. Reconcile the newest run while paging through
	// the backlog, without allowing a head refresh to reset the cursor.
	scan = projectionScan{acknowledged: make(map[string]bool)}
	poll()
	h.runs[0].State = execution.Succeeded
	h.runs[0].Action.State = execution.ActionConfirmed
	for range 7 {
		poll()
	}
	require.Nil(t, scan.before)
	poll() // Wrap and verify any evicted head steps against Atom.
	require.Zero(t, h.starts[len(h.starts)-1])
	require.NotNil(t, scan.before)
	require.Len(t, scan.acknowledged, len(scan.recent))
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, rows, len(h.runs)+1)
	for _, run := range h.runs {
		row := rows[step(run.RunID, run.Generation, string(run.State))]
		require.Equal(t, "Delivery confirmed", row["message"], run.EventID)
	}
	require.Equal(t, "Delivery unconfirmed, checking receipt", rows[step(h.runs[0].RunID, 2, "uncertain")]["message"])
}

func TestReportGrantErrors(t *testing.T) {
	a := &application{Tenant: "warehouse", Definition: "energy", dir: t.TempDir(), authority: &authz.Authority{},
		IDs: map[string]string{"requester": "user", "runner": "service", "recipient": "reader"}}
	// The meter grant requires a tenant-bound background session.
	require.ErrorIs(t, a.readPages(t.Context(), first, io.Discard), delivery.ErrDenied)
	for _, role := range []string{"writer", "checker"} {
		require.NoError(t, os.WriteFile(filepath.Join(a.dir, role+".token"), []byte(role), 0600))
	}
	r := report{application: a}
	access := delivery.Access{Tenant: a.Tenant, Actor: "user", Principal: "service", Revision: 1,
		Operation: delivery.Notify, Recipient: mailbox, File: delivery.Reference{MediaType: "application/pdf"}}
	for _, tc := range []struct {
		name   string
		status int
		want   error
	}{
		{"revoked", http.StatusForbidden, delivery.ErrDenied},
		{"unavailable", http.StatusServiceUnavailable, delivery.ErrUnavailable},
		{"incomplete", http.StatusOK, delivery.ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			atom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch req.URL.Path {
				case "/app/write":
					w.WriteHeader(http.StatusConflict)
					return
				case "/graphql":
					var grant struct{ Variables map[string]record }
					if json.NewDecoder(req.Body).Decode(&grant) == nil && grant.Variables["i"]["action"] != "receive" {
						_, _ = io.WriteString(w, `{"data":{"authzCheck":{"allowed":true}}}`)
						return
					}
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{}`)
			}))
			defer atom.Close()
			a.URL = atom.URL
			require.ErrorIs(t, r.authorize(t.Context(), access), tc.want)
			err := a.append(t.Context(), "Progress", "step", record{"step": "first"})
			require.ErrorIs(t, err, tc.want)
		})
	}
}

// Exercise the actual promotion and delivery ledgers, with synthetic bytes,
// a local status writer and the same TLS mailbox as the full scenario.
func TestReportReadback(t *testing.T) {
	dsn := os.Getenv("PROPELLER_EXECUTION_TEST_DSN")
	if dsn == "" {
		t.Skip("set PROPELLER_EXECUTION_TEST_DSN to an isolated PostgreSQL test database")
	}
	ctx := t.Context()
	pg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	schema := "reports_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	pg.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*pg)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		drop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := db.ExecContext(drop, "DROP SCHEMA "+schema+" CASCADE")
		require.NoError(t, err)
	})
	require.NoError(t, execution.Migrate(ctx, db))

	atom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer atom.Close()
	a := &application{Tenant: "warehouse", Definition: "energy", dir: t.TempDir(), URL: atom.URL,
		IDs: map[string]string{"requester": "user", "runner": "service"}}
	require.NoError(t, os.WriteFile(filepath.Join(a.dir, "writer.token"), []byte("fixture"), 0600))
	e := actions.Effect{
		Tenant: a.Tenant, ID: uuid.New(), Generation: 2, AttemptID: uuid.New(), EventID: "readback",
		Source: execution.Source{Type: "atom", Binding: "requests"}, TriggerID: "demand", Revision: 1,
		Actor: "user", Principal: "service", Action: execution.Action{ActionTemplate: "energy-v1", OutputID: "report"},
		Fields: map[string]jsontext.Value{"start": []byte(strconv.Quote(first)), "end": []byte(strconv.Quote(second)), "definition": []byte(`"energy"`)},
	}
	e.Key = actions.BusinessKey(execution.Input{Tenant: e.Tenant, Source: e.Source, EventID: e.EventID}, e.TriggerID, e.OutputID)
	box := &sink{posts: map[string][]delivery.Reference{}, token: uuid.NewString(), lose: e.Key}

	var interrupt string
	var skip int
	inspectErr := delivery.ErrUnavailable
	cfg := delivery.Config{Tenant: e.Tenant, TriggerID: e.TriggerID, Principal: e.Principal, Action: e.Action,
		Fields: []string{"start", "end", "definition"}, Timeout: 5 * time.Second,
		Authorize: func(_ context.Context, access delivery.Access) error {
			// Inspect is reached only after a winner has been found.
			if access.Operation == delivery.Inspect && access.Destination == interrupt {
				if skip > 0 {
					skip--
					return nil
				}
				interrupt = ""
				return inspectErr
			}
			return nil
		}}
	rendered := map[string]int{}
	bucket := filepath.Join(a.dir, "private")
	require.NoError(t, os.Mkdir(bucket, 0700))
	artifact := func(name, media string) *delivery.Artifact {
		cfg.Name = name
		file, err := delivery.NewArtifact(db, cfg, bucket, media, 4096, func(_ context.Context, _ actions.Effect, w io.Writer) error {
			rendered[name]++
			_, err := io.WriteString(w, name)
			return err
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, file.Close()) })
		return file
	}
	r := report{application: a, csv: artifact("csv", "text/csv"), pdf: artifact("pdf", "application/pdf")}
	cfg.Name = "mail"
	r.mail, err = delivery.NewMail(db, cfg, box.endpoint(t), mailbox, r.pdf)
	require.NoError(t, err)

	for _, tc := range []struct {
		name, model, checkpoint, inspect string
		skip                             int
	}{
		{name: "scheduled", model: "ScheduledRequest"},
		{name: "start", model: "Progress", checkpoint: "start"},
		{name: "render", model: "Progress", checkpoint: "render"},
		{name: "publish", model: "ReportFile"},
		{name: "ready", model: "Progress", checkpoint: "ready"},
		{name: "csv-promotion", inspect: "csv"},
		{name: "pdf-promotion", inspect: "pdf"},
		{name: "pdf-reference", inspect: "pdf", skip: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blocked := e
			blocked.ID, blocked.AttemptID, blocked.EventID = uuid.New(), uuid.New(), tc.name
			if tc.model == "ScheduledRequest" {
				blocked.Source = execution.Source{Type: "schedule", Binding: "morning"}
			}
			input := execution.Input{Tenant: blocked.Tenant, Source: blocked.Source, EventID: blocked.EventID}
			blocked.Key = actions.BusinessKey(input, blocked.TriggerID, blocked.OutputID)
			writer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var body struct {
					Writes []struct {
						Model  string
						Values struct{ Step string }
					}
				}
				if json.NewDecoder(req.Body).Decode(&body) != nil || len(body.Writes) != 1 {
					t.Error("unexpected writer request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				op := body.Writes[0]
				if op.Model == tc.model && (tc.checkpoint == "" || op.Values.Step == step(blocked.RunID, blocked.Generation, tc.checkpoint)) {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				w.WriteHeader(http.StatusCreated)
			}))
			defer writer.Close()
			a.URL = writer.URL
			interrupt, skip, inspectErr = tc.inspect, tc.skip, delivery.ErrDenied
			require.Equal(t, execution.Refused, r.Send(ctx, blocked))
			require.Empty(t, interrupt)
			require.Equal(t, execution.Unknown, r.Lookup(ctx, blocked))
			var reservations int
			require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM execution_deliveries").Scan(&reservations))
			require.Zero(t, reservations)
		})
	}
	a.URL = atom.URL
	clear(rendered)
	inspectErr = delivery.ErrUnavailable
	for _, phase := range []string{"csv", "pdf"} {
		interrupt = phase
		require.Equal(t, execution.NotSent, r.Send(ctx, e), phase)
		require.Empty(t, interrupt)
		var reservations int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM execution_deliveries").Scan(&reservations))
		require.Zero(t, reservations)
		e.AttemptID = uuid.New()
		e.Generation++
	}
	require.Equal(t, execution.Unknown, r.Send(ctx, e))
	require.Equal(t, map[string]int{"csv": 1, "pdf": 1}, rendered)
	require.Equal(t, execution.Unknown, r.Lookup(ctx, e))
	box.mu.Lock()
	box.receipt = true
	box.mu.Unlock()
	interrupt, inspectErr = "pdf", delivery.ErrDenied
	require.Equal(t, execution.Unknown, r.Lookup(ctx, e))
	require.Empty(t, interrupt)
	require.Equal(t, execution.Confirmed, r.Lookup(ctx, e))
	box.mu.Lock()
	defer box.mu.Unlock()
	require.Len(t, box.posts, 1)
	require.Len(t, box.posts[e.Key], 1)
}

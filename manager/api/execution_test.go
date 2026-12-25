package api_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/absmach/propeller/manager/api"
	"github.com/absmach/propeller/manager/operator"
	"github.com/absmach/propeller/pkg/api/operations"
	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/absmach/propeller/pkg/execution/dispatch"
	"github.com/absmach/propeller/pkg/sdk"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

const (
	trigger = "rule-42"
	hidden  = "other-rule"
	secret  = "private@example.com"
	traceID = "aabbccddaabbccddaabbccddaabbccdd"
)

type operatorFixture struct {
	db             *sql.DB
	store          *execution.PostgresStore
	registry       execution.Registry
	snapshot       execution.Snapshot
	server         *httptest.Server
	client         *sdk.ExecutionClient
	log            bytes.Buffer
	actor, foreign string
	state          atomic.Pointer[operator.SourceState]
	afterRead      atomic.Pointer[func() error]
	outage         atomic.Bool
	withdraw       atomic.Bool
	revoked        atomic.Bool
	withdrawStatus atomic.Int32
	cancellations  atomic.Int32
}

func (f *operatorFixture) Lookup(_ context.Context, k execution.Key, version string) (execution.Approval, error) {
	s := f.snapshot
	if k.Tenant != s.Trigger.Tenant || (k.TriggerID != trigger && k.TriggerID != hidden) || version != s.Function.ID {
		return execution.Approval{}, execution.ErrUnapproved
	}

	return execution.Approval{
		Key: k, Function: s.Function, TaskID: s.TaskID, RunAs: s.Trigger.RunAs, Source: s.Trigger.Source,
		Fields: map[string]execution.ValueType{"event.unit": execution.String, "event.temperature": execution.F64}, Actions: []execution.Action{*s.Trigger.OnTrue},
	}, nil
}

func (f *operatorFixture) Check(_ context.Context, _, taskID string, fn execution.FunctionVersion) (execution.Confirmation, error) {
	if f.withdraw.Load() {
		f.revoked.Store(true)
	}

	return execution.Confirmation{TaskID: taskID, Ready: true, Digest: fn.Digest, Export: fn.Export, InterfaceVersion: fn.InterfaceVersion, Pool: fn.Pool}, nil
}

func (f *operatorFixture) Cancel(ctx context.Context, id execution.RunID, generation int64) error {
	f.cancellations.Add(1)
	if err := f.store.Cancel(ctx, id, generation); err != nil {
		return err
	}
	if generation != 0 {
		return dispatch.ErrCancelUnknown
	}

	return nil
}

func (f *operatorFixture) source(_ context.Context, k execution.Key) (operator.SourceState, error) {
	if f.outage.Load() {
		return operator.SourceState{}, errors.New(secret)
	}
	if state := f.state.Load(); state != nil && k == f.snapshot.Trigger.Key {
		if refresh := f.afterRead.Swap(nil); refresh != nil {
			if err := (*refresh)(); err != nil {
				return operator.SourceState{}, err
			}
		}

		return *state, nil
	}

	return operator.SourceState{}, execution.ErrNotFound
}

func (f *operatorFixture) observer(_ context.Context, tenant string) (operator.Observations, error) {
	if tenant != f.snapshot.Trigger.Tenant {
		return operator.Observations{}, nil
	}
	ready, duplicates := int64(2), uint64(3)

	return operator.Observations{ReadyWorkers: &ready, Duplicates: &duplicates}, nil
}

func (f *operatorFixture) authority(t *testing.T, logger *slog.Logger) *authz.Authority {
	t.Helper()
	dir := t.TempDir()
	type fields = map[string]any
	accounts := map[string]string{}
	scopes := map[string]string{}
	tenants := make([]fields, 0, 2)
	for i, tenant := range []string{f.snapshot.Trigger.Tenant, f.foreign} {
		checker := "checker" + strconv.Itoa(i)
		for _, name := range []string{checker, "operator" + strconv.Itoa(i), "reader" + strconv.Itoa(i), "editor" + strconv.Itoa(i)} {
			accounts[name] = uuid.NewString()
			scopes[name] = tenant
		}
		path := filepath.Join(dir, checker)
		require.NoError(t, os.WriteFile(path, []byte(checker), 0o600))
		rules := operatorRules(tenant, f.snapshot.Function.ID)
		tenants = append(tenants, fields{"id": tenant, "checkerRole": "checker", "checker": fields{"subject": accounts[checker], "tokenFile": path}, "rules": rules})
	}
	atom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if accounts[token] == "" {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}
		if r.URL.Path == "/auth/introspect" {
			_ = json.NewEncoder(w).Encode(fields{"active": true, "entity_id": accounts[token], "tenant_id": scopes[token]})

			return
		}
		var q struct {
			Query     string
			Variables struct{ I map[string]string }
		}
		if json.NewDecoder(r.Body).Decode(&q) != nil {
			w.WriteHeader(http.StatusBadRequest)

			return
		}
		if strings.Contains(q.Query, "myTenantRoles") {
			_, _ = fmt.Fprint(w, `{"data":{"myTenantRoles":["checker"]}}`)

			return
		}
		i := q.Variables.I
		allowed := i["tenantId"] == scopes[token] && i["subjectId"] == accounts[token]
		if f.revoked.Load() && (i["action"] == "activate-"+trigger || i["action"] == "pause-"+trigger) {
			if code := f.withdrawStatus.Load(); code != 0 {
				w.WriteHeader(int(code))

				return
			}
			allowed = false
		}
		if strings.HasPrefix(token, "reader") {
			allowed = allowed && (strings.HasPrefix(i["action"], "list-") || i["action"] == "history-"+trigger)
		}
		if strings.HasPrefix(token, "editor") {
			allowed = allowed && i["action"] == "edit-"+trigger
		}
		_, _ = fmt.Fprintf(w, `{"data":{"authzCheck":{"allowed":%t}}}`, allowed)
	}))
	t.Cleanup(atom.Close)
	data, err := json.Marshal(fields{"atomURL": atom.URL, "tenants": tenants})
	require.NoError(t, err)
	path := filepath.Join(dir, "policy.json")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	a, err := authz.Load(t.Context(), path, logger)
	require.NoError(t, err)

	return a
}

func TestOperatorActivationDiagnostics(t *testing.T) {
	t.Parallel()
	for code, reason := range map[int]string{401: "unapproved", 503: "unavailable"} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			ctx, f := t.Context(), newOperator(t)
			saved, err := f.client.Register(ctx, f.snapshot, 0)
			require.NoError(t, err)
			f.withdrawStatus.Store(int32(code))
			f.withdraw.Store(true)
			_, err = f.client.Activate(ctx, trigger, saved.Generation, f.snapshot.Trigger.Revision)
			require.ErrorIs(t, err, sdk.ExecutionError{Status: code})
			f.state.Store(&operator.SourceState{DesiredRevision: 8, Failure: "oversized"})
			status, err := f.client.TriggerStatus(ctx, trigger)
			require.NoError(t, err)
			require.Equal(t, reason, status.Registry.Failure)
			require.Equal(t, "oversized", status.Upstream.Failure)
		})
	}
}

func TestOperatorGrantChangesDuringReadiness(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"activate", "resume"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			ctx, f := t.Context(), newOperator(t)
			if op == "activate" {
				saved, err := f.client.Register(ctx, f.snapshot, 0)
				require.NoError(t, err)
				f.withdraw.Store(true)
				_, err = f.client.Activate(ctx, trigger, saved.Generation, f.snapshot.Trigger.Revision)
				require.ErrorIs(t, err, sdk.ExecutionError{Status: http.StatusNotFound})
			} else {
				paused, err := f.client.Pause(ctx, trigger, f.publish(t, trigger))
				require.NoError(t, err)
				f.withdraw.Store(true)
				_, err = f.client.Resume(ctx, trigger, paused.Generation)
				require.ErrorIs(t, err, sdk.ExecutionError{Status: http.StatusNotFound})
			}
			require.True(t, f.revoked.Load())
			_, err := f.registry.Active(ctx, f.snapshot.Trigger.Key)
			require.ErrorIs(t, err, execution.ErrInactive)
		})
	}
}

func newOperator(t *testing.T) *operatorFixture {
	t.Helper()
	dsn := os.Getenv("PROPELLER_EXECUTION_TEST_DSN")
	if dsn == "" {
		t.Skip("set PROPELLER_EXECUTION_TEST_DSN for private execution integration tests")
	}
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	schema := "operator_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	cfg.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := db.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE")
		require.NoError(t, err)
	})
	require.NoError(t, execution.Migrate(t.Context(), db))
	data, err := os.ReadFile("../../pkg/execution/example.json")
	require.NoError(t, err)
	snapshot, err := execution.DecodeSnapshot(data)
	require.NoError(t, err)
	snapshot.Trigger.Tenant = uuid.NewString()
	snapshot.Trigger.RunAs = uuid.NewString()
	f := &operatorFixture{db: db, snapshot: snapshot, actor: uuid.NewString(), foreign: uuid.NewString()}
	f.registry, err = execution.NewPostgresRegistry(db, f, f)
	require.NoError(t, err)
	f.store, err = execution.NewPostgresStore(db)
	require.NoError(t, err)
	f.serve(t, f.store, f)

	return f
}

func (f *operatorFixture) serve(t *testing.T, store execution.RunStore, catalog execution.Catalog) {
	t.Helper()
	logger := slog.New(slog.NewJSONHandler(&f.log, nil))
	a := f.authority(t, logger)
	legacy := api.MakePrivateHandler(nil, logger, "manager", f.snapshot.Trigger.Tenant, a)
	config := operator.Config{
		Authority: a, DB: f.db, Store: store, Registry: f.registry, Dispatcher: f, Catalog: catalog,
		Tenants: []string{f.snapshot.Trigger.Tenant, f.foreign}, Logger: logger, Source: f.source, Observe: f.observer,
	}
	handler, err := api.WithExecution(legacy, config)
	require.NoError(t, err)
	f.server = httptest.NewServer(handler)
	t.Cleanup(f.server.Close)
	f.client = f.as(t, "operator0")
}

func (f *operatorFixture) as(t *testing.T, token string) *sdk.ExecutionClient {
	t.Helper()
	c, err := sdk.NewExecutionClient(f.server.URL, token)
	require.NoError(t, err)

	return c
}

func (f *operatorFixture) publish(t *testing.T, id string) int64 {
	t.Helper()
	s := f.snapshot
	s.Trigger.TriggerID = id
	saved, err := f.client.Register(t.Context(), s, 0)
	require.NoError(t, err)
	active, err := f.client.Activate(t.Context(), id, saved.Generation, s.Trigger.Revision)
	require.NoError(t, err)

	return active.Generation
}

func (f *operatorFixture) accept(t *testing.T, id string) execution.RunID {
	t.Helper()
	receipt, err := f.store.Accept(t.Context(), execution.Input{
		Tenant: f.snapshot.Trigger.Tenant, Source: f.snapshot.Trigger.Source, Actor: f.actor, EventID: uuid.NewString() + "-" + secret,
		EventTime: time.Now().Add(-time.Minute), TraceID: traceID, Payload: []byte(`{"temperature":97,"unit":"C","recipient":"private@example.com"}`),
	}, []string{id})
	require.NoError(t, err)
	require.Len(t, receipt.Runs, 1)

	return receipt.Runs[0]
}

func (f *operatorFixture) claim(t *testing.T, id execution.RunID) execution.Claim {
	t.Helper()
	batch, err := f.store.Claim(t.Context(), id.Tenant, 1, time.Minute)
	require.NoError(t, err)
	require.Len(t, batch, 1)
	require.Equal(t, id, batch[0].RunID)

	return batch[0]
}

func (f *operatorFixture) assign(t *testing.T, c execution.Claim) execution.Assignment {
	t.Helper()
	worker := execution.Assignment{WorkerID: "worker", TaskID: f.snapshot.TaskID, Digest: f.snapshot.Function.Digest}
	require.NoError(t, f.store.Assign(t.Context(), c.Token, worker))

	return worker
}

func (f *operatorFixture) action(t *testing.T, id execution.RunID) (execution.Claim, uuid.UUID) {
	t.Helper()
	c := f.claim(t, id)
	worker := f.assign(t, c)
	require.NoError(t, f.store.Complete(t.Context(), c.Token, worker, []byte("true")))
	c = f.claim(t, id)
	r, err := f.store.Get(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, r.Action)

	return c, r.Action.Key
}

func TestOperatorIncident(t *testing.T) { //nolint:paralleltest // Installs a process-wide trace sink.
	// Only this non-parallel test installs an in-memory trace sink.
	prev := otel.GetTracerProvider()
	spans := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(prev); require.NoError(t, provider.Shutdown(context.Background())) })
	ctx, f := t.Context(), newOperator(t)
	f.publish(t, trigger)
	id := f.accept(t, trigger)
	c, key := f.action(t, id)
	require.NoError(t, f.store.Fail(ctx, c.Token, execution.Assignment{}, execution.Denied))
	history, err := f.client.GetRun(ctx, id.ID, 0, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), history.NextAfter)
	require.Equal(t, "denied", history.Run.Error)
	require.Equal(t, traceID, history.Run.TraceID)
	require.Equal(t, key, history.Run.Action.ID)
	require.Equal(t, execution.ActionFailed, history.Run.Action.Status)
	require.Equal(t, execution.Failed, history.Run.Status)
	require.NotNil(t, history.Attempts[0].DispatchedAt)
	require.NotNil(t, history.Attempts[0].FinishedAt)
	_, err = f.client.Retry(ctx, id.ID, c.Generation-1)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 409})
	for _, name := range []string{"operator1", "reader0"} {
		_, err = f.as(t, name).Retry(ctx, id.ID, c.Generation)
		require.ErrorIs(t, err, sdk.ExecutionError{Status: 404})
	}
	var wg sync.WaitGroup
	results := make([]error, 2)
	for i := range results {
		wg.Go(func() { _, results[i] = f.client.Retry(ctx, id.ID, c.Generation) })
	}
	wg.Wait()
	require.ElementsMatch(t, []error{nil, sdk.ExecutionError{Status: 409}}, results)
	retry := f.claim(t, id)
	require.Equal(t, execution.Apply, retry.Stage)
	require.NoError(t, f.store.BeginAction(ctx, retry.Token, key))
	require.NoError(t, f.store.FinishAction(ctx, retry.Token, key, execution.Confirmed))
	connected, err := f.client.GetRun(ctx, id.ID, history.NextAfter, 10)
	require.NoError(t, err)
	require.Equal(t, execution.Succeeded, connected.Run.Status)
	require.Equal(t, history.Run.Revision, connected.Run.Revision)
	require.Equal(t, history.Run.Digest, connected.Run.Digest)
	require.Equal(t, key, connected.Run.Action.ID)
	require.Equal(t, execution.ActionConfirmed, connected.Run.Action.Status)
	require.Len(t, connected.Attempts, 2)
	require.Equal(t, "denied", connected.Attempts[0].Outcome)
	require.Equal(t, retry.AttemptID, connected.Attempts[1].ID)
	_, err = f.client.Retry(ctx, id.ID, retry.Generation)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 409})
	var events strings.Builder
	for _, span := range spans.Ended() {
		_, _ = fmt.Fprint(&events, span.Name(), span.Attributes(), span.Events())
	}
	for _, want := range []string{id.ID.String(), retry.AttemptID.String(), history.Run.EventID, key.String(), traceID} {
		require.Contains(t, events.String(), want)
	}
	raw, err := json.Marshal(connected)
	require.NoError(t, err)
	for _, forbidden := range []string{f.actor, f.snapshot.Trigger.RunAs, secret, "operator0", "alarm-1", "temperature", "open-incident-v1"} {
		require.NotContains(t, string(raw)+f.log.String()+events.String(), forbidden)
	}
	require.Contains(t, f.log.String(), `"operation":"retry"`)
	require.Contains(t, f.log.String(), `"outcome":"conflict"`)
}

func TestOperatorPages(t *testing.T) {
	t.Parallel()
	ctx, f := t.Context(), newOperator(t)
	first, err := f.client.ListRuns(ctx, operations.Filter{})
	require.NoError(t, err)
	require.Empty(t, first.Runs)
	require.Empty(t, first.Next)
	f.publish(t, trigger)
	f.publish(t, hidden)
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	for range 3 {
		f.accept(t, trigger)
	}
	hiddenRun := f.accept(t, hidden)
	_, err = f.db.ExecContext(ctx, "UPDATE execution_runs SET created_at=$1", base)
	require.NoError(t, err)
	reader := f.as(t, "reader0")
	all, err := reader.ListRuns(ctx, operations.Filter{})
	require.NoError(t, err)
	require.Len(t, all.Runs, 3)
	for i, r := range all.Runs {
		require.Equal(t, trigger, r.Trigger)
		if i > 0 {
			require.Greater(t, all.Runs[i-1].ID.String(), r.ID.String())
		}
	}
	_, err = reader.GetRun(ctx, hiddenRun.ID, 0, 1)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 404})
	_, err = reader.ListRuns(ctx, operations.Filter{Trigger: hidden})
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 404})
	filter := operations.Filter{From: base, Until: base.Add(time.Hour * 2), Trigger: trigger, Status: execution.Queued, Limit: 1}
	page, err := reader.ListRuns(ctx, filter)
	require.NoError(t, err)
	require.Len(t, page.Runs, 1)
	require.Equal(t, all.Runs[0].ID, page.Runs[0].ID)
	require.NotEmpty(t, page.Next)
	filter.Cursor = page.Next
	_, err = f.client.ListRuns(ctx, filter)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 400})
	changed := filter
	changed.Status = execution.Failed
	_, err = reader.ListRuns(ctx, changed)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 400})
	// A newer insertion between pages cannot shift the boundary. Two readers
	// can independently resume at exactly the same keyset.
	f.accept(t, trigger)
	var wg sync.WaitGroup
	results := make([]operations.Page, 2)
	errs := make([]error, 2)
	for i := range results {
		wg.Go(func() { results[i], errs[i] = reader.ListRuns(ctx, filter) })
	}
	wg.Wait()
	for i := range results {
		require.NoError(t, errs[i])
		require.Len(t, results[i].Runs, 1)
		require.Equal(t, all.Runs[1].ID, results[i].Runs[0].ID)
	}
	filter.Cursor = results[0].Next
	last, err := reader.ListRuns(ctx, filter)
	require.NoError(t, err)
	require.Len(t, last.Runs, 1)
	require.Equal(t, all.Runs[2].ID, last.Runs[0].ID)
	require.Empty(t, last.Next)
	for _, filter := range []operations.Filter{{Until: base}, {Status: execution.Failed}} {
		page, err := reader.ListRuns(ctx, filter)
		require.NoError(t, err)
		require.Empty(t, page.Runs)
	}
	for _, filter := range []operations.Filter{{From: base, Until: base}, {Status: "bad"}, {Cursor: "bad"}, {Limit: 64}, {Limit: -1}} {
		_, err = reader.ListRuns(ctx, filter)
		require.ErrorIs(t, err, sdk.ExecutionError{Status: 400})
	}
	other := f.as(t, "operator1")
	foreign, err := other.ListRuns(ctx, operations.Filter{})
	require.NoError(t, err)
	require.Empty(t, foreign.Runs)
	_, err = other.GetRun(ctx, hiddenRun.ID, 0, 10)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 404})
}

func TestTriggerStatusAcrossSourcePublication(t *testing.T) {
	t.Parallel()
	ctx, f := t.Context(), newOperator(t)
	generation := f.publish(t, trigger)
	s := f.snapshot
	f.state.Store(&operator.SourceState{DesiredRevision: s.Trigger.Revision, ActiveRevision: s.Trigger.Revision})
	refresh := func() error {
		s.Trigger.Revision++
		saved, err := f.registry.Save(ctx, s.Trigger.Key, generation, s)
		if err != nil {
			return err
		}
		if _, err := f.registry.Activate(ctx, s.Trigger.Key, saved.Generation, s.Trigger.Revision); err != nil {
			return err
		}
		f.state.Store(&operator.SourceState{DesiredRevision: s.Trigger.Revision, ActiveRevision: s.Trigger.Revision})

		return nil
	}
	f.afterRead.Store(&refresh)
	st, err := f.client.TriggerStatus(ctx, trigger)
	require.NoError(t, err)
	require.Equal(t, f.snapshot.Trigger.Revision+1, st.Registry.ActiveRevision)
	require.Equal(t, st.Registry.ActiveRevision, st.Upstream.ActiveRevision)
}

func TestOperatorLifecycle(t *testing.T) {
	t.Parallel()
	ctx, f := t.Context(), newOperator(t)
	s := f.snapshot
	version := s.Function.ID
	editor := f.as(t, "editor0")
	_, err := editor.Register(ctx, s, 0)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 404})
	_, err = f.as(t, "reader0").Version(ctx, trigger, version)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 404})
	_, err = f.as(t, "operator1").Register(ctx, s, 0)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 400})
	v, err := f.client.Version(ctx, trigger, version)
	require.NoError(t, err)
	require.False(t, v.Registered)
	f.state.Store(&operator.SourceState{DesiredRevision: 7, Failure: secret})
	status, err := f.client.TriggerStatus(ctx, trigger)
	require.NoError(t, err)
	require.Nil(t, status.Registry)
	require.Equal(t, "unknown", status.Upstream.Failure)
	_, err = f.client.Register(ctx, s, 0)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 409})
	f.state.Store(nil)
	generation := f.publish(t, trigger)
	v, err = f.client.Version(ctx, trigger, version)
	require.NoError(t, err)
	require.True(t, v.Registered)
	require.True(t, v.Verified)
	require.Equal(t, s.Trigger.Revision, v.ActiveRevision)
	require.Equal(t, s.Function.Digest, v.Digest)
	_, err = f.as(t, "reader0").Pause(ctx, trigger, generation)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 404})
	f.outage.Store(true)
	_, err = f.client.TriggerStatus(ctx, trigger)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 503})
	paused, err := f.client.Pause(ctx, trigger, generation)
	require.NoError(t, err)
	_, err = f.client.Pause(ctx, trigger, generation)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 409})
	_, err = f.client.Resume(ctx, trigger, paused.Generation)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 503})
	f.outage.Store(false)
	// Simulate the trusted source publishing a revision independently.
	s.Trigger.Revision++
	saved, err := f.registry.Save(ctx, s.Trigger.Key, paused.Generation, s)
	require.NoError(t, err)
	synced, err := f.registry.Activate(ctx, s.Trigger.Key, saved.Generation, s.Trigger.Revision)
	require.NoError(t, err)
	f.state.Store(&operator.SourceState{DesiredRevision: 9, Failure: "disabled"})
	status, err = f.client.TriggerStatus(ctx, trigger)
	require.NoError(t, err)
	require.Equal(t, execution.Paused, status.Registry.Lifecycle)
	require.Equal(t, int64(9), status.Upstream.DesiredRevision)
	require.Zero(t, status.Upstream.ActiveRevision)
	_, err = f.client.Resume(ctx, trigger, synced.Generation)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 409})
	_, err = f.client.Activate(ctx, trigger, synced.Generation, 7)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 409})
	f.state.Store(&operator.SourceState{DesiredRevision: 8, ActiveRevision: 8})
	_, err = f.client.Resume(ctx, trigger, paused.Generation)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 409})
	_, err = f.client.Resume(ctx, trigger, synced.Generation)
	require.NoError(t, err)
	status, err = f.client.TriggerStatus(ctx, trigger)
	require.NoError(t, err)
	require.Equal(t, execution.Active, status.Registry.Lifecycle)
	require.NotContains(t, f.log.String(), secret)
}

func TestOperatorHeldAttemptHistory(t *testing.T) {
	t.Parallel()
	ctx, f := t.Context(), newOperator(t)
	generation := f.publish(t, trigger)
	id := f.accept(t, trigger)
	first, key := f.action(t, id)
	require.NoError(t, f.store.BeginAction(ctx, first.Token, key))
	paused, err := f.client.Pause(ctx, trigger, generation)
	require.NoError(t, err)
	_, err = f.registry.Active(ctx, f.snapshot.Trigger.Key)
	require.ErrorIs(t, err, execution.ErrHeld)
	require.NoError(t, f.store.Release(ctx, first.Token, execution.Assignment{}, key))

	history, err := f.client.GetRun(ctx, id.ID, 1, 1)
	require.NoError(t, err)
	require.Len(t, history.Attempts, 1)
	require.NotNil(t, history.Attempts[0].DispatchedAt)
	require.Equal(t, "held", history.Attempts[0].Outcome)
	require.NotNil(t, history.Run.Action)
	require.Equal(t, execution.ActionPending, history.Run.Action.Status)

	_, err = f.client.Resume(ctx, trigger, paused.Generation)
	require.NoError(t, err)
	next := f.claim(t, id)
	require.Greater(t, next.Generation, first.Generation)
	require.ErrorIs(t, f.store.FinishAction(ctx, first.Token, key, execution.Confirmed), execution.ErrConflict)
	require.NoError(t, f.store.BeginAction(ctx, next.Token, key))
	require.NoError(t, f.store.FinishAction(ctx, next.Token, key, execution.Confirmed))
}

func TestOperatorRetryBusyStream(t *testing.T) {
	t.Parallel()
	ctx, f := t.Context(), newOperator(t)
	f.publish(t, trigger)
	first := f.accept(t, trigger)
	claim := f.claim(t, first)
	require.NoError(t, f.store.Fail(ctx, claim.Token, execution.Assignment{}, execution.Denied))
	second := f.accept(t, trigger)
	for offset, id := range []execution.RunID{first, second} {
		r, err := f.store.Get(ctx, id)
		require.NoError(t, err)
		_, err = f.db.ExecContext(ctx, `INSERT INTO execution_stream_origins
			(tenant,receipt_id,stream_id,queue_name,stream_offset,subtopic,protocol,trace_parent,max_pending,state_key)
			VALUES ($1,$2,'events','queue',$3,'sensors/test','mqtt','',10,'ordering')`, id.Tenant, r.ReceiptID, offset)
		require.NoError(t, err)
	}
	_, err := f.client.Retry(ctx, first.ID, claim.Generation)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: http.StatusConflict})
	r, err := f.store.Get(ctx, first)
	require.NoError(t, err)
	require.Equal(t, execution.Failed, r.State)
}

func TestOperatorCancellation(t *testing.T) {
	t.Parallel()
	ctx, f := t.Context(), newOperator(t)
	f.publish(t, trigger)
	id := f.accept(t, trigger)
	c := f.claim(t, id)
	worker := f.assign(t, c)
	for _, name := range []string{"operator1", "reader0"} {
		_, err := f.as(t, name).Cancel(ctx, id.ID, c.Generation)
		require.ErrorIs(t, err, sdk.ExecutionError{Status: 404})
	}
	_, err := f.client.Cancel(ctx, id.ID, 0)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 409})
	require.Zero(t, f.cancellations.Load())
	ack, err := f.client.Cancel(ctx, id.ID, c.Generation)
	require.NoError(t, err)
	require.Equal(t, "canceled_interrupt_unconfirmed", ack.Warning)
	require.Equal(t, int32(1), f.cancellations.Load())
	require.ErrorIs(t, f.store.Complete(ctx, c.Token, worker, []byte("true")), execution.ErrConflict)
	_, err = f.client.Cancel(ctx, id.ID, c.Generation)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 409})
	history, err := f.client.GetRun(ctx, id.ID, 0, 10)
	require.NoError(t, err)
	require.Equal(t, execution.Canceled, history.Run.Status)
	require.Equal(t, "canceled", history.Attempts[0].Outcome)
	queued := f.accept(t, trigger)
	_, err = f.client.Cancel(ctx, queued.ID, 0)
	require.NoError(t, err)
	batch, err := f.store.Claim(ctx, id.Tenant, 10, time.Minute)
	require.NoError(t, err)
	require.Empty(t, batch)
}

func TestOperatorUncertainAndMetrics(t *testing.T) {
	t.Parallel()
	ctx, f := t.Context(), newOperator(t)
	generation := f.publish(t, trigger)
	id := f.accept(t, trigger)
	c, key := f.action(t, id)
	require.NoError(t, f.store.BeginAction(ctx, c.Token, key))
	_, err := f.client.Cancel(ctx, id.ID, c.Generation)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 409})
	require.NoError(t, f.store.FinishAction(ctx, c.Token, key, execution.Unknown))
	_, err = f.client.Retry(ctx, id.ID, c.Generation)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 409})
	_, err = f.client.Cancel(ctx, id.ID, c.Generation)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 409})
	h, err := f.client.GetRun(ctx, id.ID, 0, 10)
	require.NoError(t, err)
	require.Equal(t, execution.ActionUncertain, h.Run.Action.Status)
	require.Equal(t, "delivery_unknown", h.Run.Error)
	deny := f.accept(t, trigger)
	apply, _ := f.action(t, deny)
	require.NoError(t, f.store.Fail(ctx, apply.Token, execution.Assignment{}, execution.Denied))
	expired := f.accept(t, trigger)
	claim := f.claim(t, expired)
	for _, table := range []string{"execution_attempts", "execution_runs"} {
		_, err = f.db.ExecContext(ctx, "UPDATE "+table+" SET lease_until=clock_timestamp()-interval '1 second' WHERE run_id=$1", claim.ID)
		require.NoError(t, err)
	}
	count, err := f.store.ReapExpired(ctx, id.Tenant, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	_, err = f.db.ExecContext(ctx, "UPDATE execution_runs SET due_at=clock_timestamp()+interval '1 hour' WHERE run_id=$1", claim.ID)
	require.NoError(t, err)
	f.accept(t, trigger)
	_, err = f.db.ExecContext(ctx, `INSERT INTO execution_schedules(tenant,schedule_id,trigger_id,revision,actor,principal,zone,recurrence,policy,catch_up_limit,window_seconds,evaluated_at,next_due)
 VALUES ($1,'daily',$2,7,'actor','principal','UTC','0 8 * * *','skip',0,0,now()-interval '1 day',now()-interval '1 hour')`, id.Tenant, trigger)
	require.NoError(t, err)
	text, err := f.client.Metrics(ctx)
	require.NoError(t, err)
	for _, sample := range []string{"activation_lag_revisions 0", "backlog 1", "oldest_unprocessed_event_seconds ", "retention_headroom_seconds ", "run_latency_seconds ", "denied_actions 1", "uncertain_deliveries 1", "timeouts 1", "responding_workers 1", "ready_workers 2", "duplicates_suppressed_total 3", "stream_retention_headroom_known 0", "overdue_schedules 1"} {
		require.Contains(t, text, "\npropeller_execution_"+sample)
	}
	for _, bad := range []string{"{", id.Tenant, id.ID.String(), secret, trigger, key.String(), traceID} {
		require.NotContains(t, text, bad)
	}
	_, err = f.as(t, "reader0").Metrics(ctx)
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 404})
	other, err := f.as(t, "operator1").Metrics(ctx)
	require.NoError(t, err)
	require.Contains(t, other, "\npropeller_execution_backlog 0")
	require.Contains(t, other, "\npropeller_execution_ready_workers_known 0")
	require.NotContains(t, other, "\npropeller_execution_ready_workers ")
	require.NotContains(t, other, "\npropeller_execution_duplicates_suppressed_total ")
	// A source outage defers dispatch without advancing the schedule.
	_, err = f.db.ExecContext(ctx, `INSERT INTO execution_atom_bindings (tenant,trigger_id,binding,model,key_field,failure)
 VALUES ($1,$2,'source','Rule','id','unavailable')`, id.Tenant, trigger)
	require.NoError(t, err)
	_, err = f.db.ExecContext(ctx, "UPDATE execution_schedules SET retry_at=now()+interval '1 hour' WHERE tenant=$1", id.Tenant)
	require.NoError(t, err)
	_, err = f.db.ExecContext(ctx, "UPDATE execution_triggers SET atom_until='-infinity' WHERE tenant=$1 AND trigger_id=$2", id.Tenant, trigger)
	require.NoError(t, err)
	held, err := f.client.Metrics(ctx)
	require.NoError(t, err)
	require.Contains(t, held, "\npropeller_execution_backlog 0\n")
	require.Contains(t, held, "\npropeller_execution_overdue_schedules 1\n")
	require.Contains(t, held, "\npropeller_execution_source_held_overdue_schedules 1\n")
	require.Contains(t, held, "\npropeller_execution_blocked_schedules 0\n")
	require.Contains(t, text, "\npropeller_execution_source_held_overdue_schedules 0\n")
	other, err = f.as(t, "operator1").Metrics(ctx)
	require.NoError(t, err)
	require.Contains(t, other, "\npropeller_execution_overdue_schedules 0\n")
	require.Contains(t, other, "\npropeller_execution_source_held_overdue_schedules 0\n")
	_, err = f.client.Pause(ctx, trigger, generation)
	require.NoError(t, err)
	paused, err := f.client.Metrics(ctx)
	require.NoError(t, err)
	require.Contains(t, paused, "\npropeller_execution_backlog 0")
	require.Contains(t, paused, "\npropeller_execution_overdue_schedules 0")
	require.Contains(t, paused, "\npropeller_execution_source_held_overdue_schedules 0\n")
}

func TestOperatorOverdueSourceState(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, failure string
		superseded    bool
		want          string
	}{
		{"expired lease", "", false, "1"},
		{"temporarily unavailable", "unavailable", false, "1"},
		{"disabled", "disabled", false, "0"},
		{"superseded during outage", "unavailable", true, "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, f := t.Context(), newOperator(t)
			generation := f.publish(t, trigger)
			s := f.snapshot
			_, err := f.db.ExecContext(ctx, `INSERT INTO execution_schedules(tenant,schedule_id,trigger_id,revision,actor,principal,zone,recurrence,policy,catch_up_limit,window_seconds,evaluated_at,next_due)
 VALUES ($1,'daily',$2,$3,'actor','principal','UTC','0 8 * * *','once',0,0,now()-interval '1 day',now()-interval '1 hour')`,
				s.Trigger.Tenant, trigger, s.Trigger.Revision)
			require.NoError(t, err)
			if tc.superseded {
				s.Trigger.Revision++
				draft, err := f.registry.Save(ctx, s.Trigger.Key, generation, s)
				require.NoError(t, err)
				_, err = f.registry.Activate(ctx, s.Trigger.Key, draft.Generation, s.Trigger.Revision)
				require.NoError(t, err)
			}
			_, err = f.db.ExecContext(ctx, `WITH binding AS (
 INSERT INTO execution_atom_bindings (tenant,trigger_id,binding,model,key_field,failure)
 VALUES ($1,$2,'source','Rule','id',$3) RETURNING tenant,trigger_id
) UPDATE execution_triggers t SET atom_until='-infinity' FROM binding b
 WHERE (t.tenant,t.trigger_id)=(b.tenant,b.trigger_id)`, s.Trigger.Tenant, trigger, tc.failure)
			require.NoError(t, err)
			metrics, err := f.client.Metrics(ctx)
			require.NoError(t, err)
			require.Contains(t, metrics, "\npropeller_execution_source_held_overdue_schedules "+tc.want+"\n")
			require.Contains(t, metrics, "\npropeller_execution_overdue_schedules "+tc.want+"\n")
		})
	}
}

func TestOperatorFailClosed(t *testing.T) {
	t.Parallel()
	_, err := api.WithExecution(http.NotFoundHandler(), operator.Config{})
	require.ErrorIs(t, err, execution.ErrInvalid)
}

func TestOperatorTransport(t *testing.T) {
	t.Parallel()
	f := newOperator(t)
	for _, tc := range []struct {
		path, token, body string
		code              int
	}{
		{"/health", "", "", 200},
		{"/runs", "", "", 401},
		{"/runs?tenant=override", "operator0", "", 401},
		{"/runs?limit=1&limit=2", "operator0", "", 400},
		{"/runs?limit=0", "operator0", "", 400},
		{"/runs?unknown=value", "operator0", "", 400},
		{"/runs?from=bad", "operator0", "", 400},
		{"/runs/" + uuid.NewString() + "/cancel", "operator0", "{}", 400},
		{"/triggers/rule-42/pause", "operator0", `{"generation":1,"generation":2}`, 400},
		{"/triggers/rule-42/register", "operator0", `{"generation":0,"snapshot":{},"token":"private@example.com"}`, 400},
	} {
		method := http.MethodGet
		if tc.body != "" {
			method = http.MethodPost
		}
		req := httptest.NewRequestWithContext(t.Context(), method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		w := httptest.NewRecorder()
		f.server.Config.Handler.ServeHTTP(w, req)
		require.Equal(t, tc.code, w.Code, tc.path)
		require.NotContains(t, w.Body.String(), secret)
	}
}

func operatorRules(tenant, version string) []map[string]any {
	type fields = map[string]any
	rules := make([]fields, 0, 16)
	for _, op := range []string{"admin", "list", "publish", "history", "edit", "activate", "pause", "retry", "cancel"} {
		ids := []string{trigger, hidden}
		if op == "list" || op == "admin" {
			ids = []string{tenant}
		}
		if op == "publish" {
			ids = []string{version}
		}
		for _, id := range ids {
			rules = append(rules, fields{"id": id, "op": op, "actor": fields{"model": "Rule", "record": uuid.NewString(), "action": op + "-" + id}})
		}
	}

	return rules
}

func TestOperatorSparsePage(t *testing.T) {
	t.Parallel()
	ctx, f := t.Context(), newOperator(t)
	f.publish(t, trigger)
	f.publish(t, hidden)
	visible := f.accept(t, trigger)
	for range execution.MaxBatch - 1 {
		f.accept(t, hidden)
	}
	reader := f.as(t, "reader0")
	page, err := reader.ListRuns(ctx, operations.Filter{Limit: operations.MaxPage})
	require.NoError(t, err)
	require.Empty(t, page.Runs)
	require.NotEmpty(t, page.Next)
	tail, err := reader.ListRuns(ctx, operations.Filter{Cursor: page.Next})
	require.NoError(t, err)
	require.Empty(t, tail.Next)
	require.Len(t, tail.Runs, 1)
	require.Equal(t, visible.ID, tail.Runs[0].ID)
}

// Complete after the authorized Get but before the attempt page is read.
type completingStore struct {
	execution.RunStore

	once     sync.Once
	complete func() error
}

func (s *completingStore) Attempts(ctx context.Context, id execution.RunID, after int64, limit int) ([]execution.Attempt, error) {
	var err error
	s.once.Do(func() { err = s.complete() })
	if err != nil {
		return nil, err
	}

	return s.RunStore.Attempts(ctx, id, after, limit)
}

func TestOperatorConcurrentCompletion(t *testing.T) {
	t.Parallel()
	ctx, f := t.Context(), newOperator(t)
	f.publish(t, trigger)
	id := f.accept(t, trigger)
	c := f.claim(t, id)
	worker := f.assign(t, c)
	f.serve(t, &completingStore{RunStore: f.store, complete: func() error {
		return f.store.Complete(ctx, c.Token, worker, []byte("true"))
	}}, f)
	h, err := f.client.GetRun(ctx, id.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, h.Attempts, 1)
	require.Equal(t, c.Generation, h.Run.Generation)
	require.Equal(t, execution.Applying, h.Run.Status)
	require.NotNil(t, h.Run.Action)
	require.Equal(t, execution.ActionPending, h.Run.Action.Status)
	require.NotNil(t, h.Attempts[0].FinishedAt)
	require.Equal(t, "applying", h.Attempts[0].Outcome)
}

func TestOperatorManifestMismatch(t *testing.T) {
	t.Parallel()
	ctx, f := t.Context(), newOperator(t)
	f.publish(t, trigger)
	approval := f.snapshot
	approval.Function.Limits.MemoryBytes /= 2
	f.serve(t, f.store, &operatorFixture{snapshot: approval})
	v, err := f.client.Version(ctx, trigger, approval.Function.ID)
	require.NoError(t, err)
	require.Equal(t, approval.Function.Digest, v.Digest)
	require.True(t, v.ManifestMismatch)
	require.False(t, v.Registered)
	require.False(t, v.Verified)
	require.Zero(t, v.ActiveRevision)
}

func TestOperatorNanosecondBoundaries(t *testing.T) {
	t.Parallel()
	ctx, f := t.Context(), newOperator(t)
	f.publish(t, trigger)
	id := f.accept(t, trigger)
	h, err := f.client.GetRun(ctx, id.ID, 0, 10)
	require.NoError(t, err)
	for _, delta := range []time.Duration{-1, 0, 1, 999, time.Microsecond} {
		boundary := h.Run.CreatedAt.Add(delta)
		from, err := f.client.ListRuns(ctx, operations.Filter{From: boundary})
		require.NoError(t, err)
		until, err := f.client.ListRuns(ctx, operations.Filter{Until: boundary})
		require.NoError(t, err)
		require.Equal(t, delta <= 0, len(from.Runs) == 1, "from at %s", delta)
		require.Equal(t, delta > 0, len(until.Runs) == 1, "until at %s", delta)
	}
}

func TestOperatorWorkerTimeout(t *testing.T) {
	t.Parallel()
	ctx, f := t.Context(), newOperator(t)
	f.publish(t, trigger)
	id := f.accept(t, trigger)
	c := f.claim(t, id)
	require.ErrorIs(t, f.store.Fail(ctx, c.Token, execution.Assignment{}, execution.WorkerTimeout), execution.ErrInvalid)
	worker := f.assign(t, c)
	require.NoError(t, f.store.Fail(ctx, c.Token, worker, execution.WorkerTimeout))
	h, err := f.client.GetRun(ctx, id.ID, 0, 10)
	require.NoError(t, err)
	require.Equal(t, execution.Retryable, h.Run.Status)
	require.Equal(t, "worker_timeout", h.Run.Error)
	require.Len(t, h.Attempts, 1)
	require.Equal(t, h.Run.Error, h.Attempts[0].Outcome)
	metrics, err := f.client.Metrics(ctx)
	require.NoError(t, err)
	require.Contains(t, metrics, "\npropeller_execution_timeouts 1\n")
	foreign, err := f.as(t, "operator1").Metrics(ctx)
	require.NoError(t, err)
	require.Contains(t, foreign, "\npropeller_execution_timeouts 0\n")
}

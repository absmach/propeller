//nolint:testpackage // Exercise refresh and bounded scans without a broker.
package atomsource

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
)

type object = map[string]any

// Use the production authority against a synthetic Atom origin. Revocation
// affects only the editor's named grant, never the scoped reader.
func testSource(t *testing.T, snap execution.Snapshot, denied *atomic.Value, app http.HandlerFunc, probe ready) *Service {
	t.Helper()
	dir := t.TempDir()
	k := snap.Trigger.Key
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enc := json.NewEncoder(w)
		switch r.URL.Path {
		case "/auth/introspect":
			id := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			_ = enc.Encode(object{"tenant_id": k.Tenant, "entity_id": id, "active": true})
		case "/graphql":
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "myTenantRoles") {
				_, _ = io.WriteString(w, `{"data":{"myTenantRoles":["checker"]}}`)

				return
			}
			blocked, _ := denied.Load().(string)
			allowed := blocked == "" || !strings.Contains(string(body), `"action":"`+blocked+`"`)
			_ = enc.Encode(object{"data": object{"authzCheck": object{"allowed": allowed}}})
		default:
			app(w, r)
		}
	}))
	t.Cleanup(server.Close)
	account := func(id string) object {
		path := filepath.Join(dir, id)
		require.NoError(t, os.WriteFile(path, []byte(id), 0o600))

		return object{"subject": id, "tokenFile": path}
	}
	grant := func(action string) object {
		return object{"action": action, "record": uuid.NewString(), "model": "Gate"}
	}
	reader, runner := uuid.NewString(), snap.Trigger.RunAs
	rules := []object{
		{"op": "readConfig", "id": "settings", "service": reader, "permission": grant("read")},
		{"op": "edit", "id": k.TriggerID, "actor": grant("edit")},
		{"op": "activate", "id": k.TriggerID, "actor": grant("activate")},
		{
			"op": "invoke", "id": k.TriggerID, "actor": grant("invoke"), "principal": grant("run"), "runAs": runner,
			"task": snap.TaskID, "workers": []string{"worker"}, "source": execution.Source{Type: "atom", Binding: "settings"},
		},
	}
	tenant := object{
		"id": k.Tenant, "checkerRole": "checker", "checker": account(uuid.NewString()),
		"services": []object{account(reader), account(runner)}, "rules": rules,
	}
	policy, err := json.Marshal(object{"atomURL": server.URL, "tenants": []object{tenant}})
	require.NoError(t, err)
	path := filepath.Join(dir, "policy.json")
	require.NoError(t, os.WriteFile(path, policy, 0o600))
	logger := slog.New(slog.DiscardHandler)
	authority, err := authz.Load(t.Context(), path, logger)
	require.NoError(t, err)
	db := database(t)
	reg, err := execution.NewPostgresRegistry(db, catalog{k: allow(snap)}, probe)
	require.NoError(t, err)

	return &Service{db: db, registry: reg, auth: authority, log: logger, http: server.Client(), cfg: config{Interval: 30}}
}

func TestInitialRulesWaitForDefinitiveRead(t *testing.T) {
	t.Parallel()
	ctx, snap := t.Context(), example(t)
	snap.Trigger.RunAs = uuid.NewString()
	m := mapping{
		Key: snap.Trigger.Key, Model: "Setting", Binding: "settings", Actor: "owner",
		Rule: &rule{ID: uuid.NewString(), Revision: "version", Enabled: "enabled", snapshot: snap},
	}
	var offline atomic.Bool
	var denied atomic.Value
	row := object{"id": m.Rule.ID, "version": 7, "owner": uuid.NewString(), "enabled": true}
	svc := testSource(t, snap, &denied, func(w http.ResponseWriter, _ *http.Request) {
		if offline.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)

			return
		}
		_ = json.NewEncoder(w).Encode(row)
	}, ready{})
	svc.cfg.Mappings = []mapping{m}
	require.NoError(t, svc.Reserve(ctx))
	require.NoError(t, svc.refresh(ctx, m, ""))
	_, err := svc.db.ExecContext(ctx, "UPDATE execution_triggers SET atom_until=clock_timestamp()-interval '1 minute'")
	require.NoError(t, err)
	svc.initial = startupRules(svc.cfg)
	require.Nil(t, svc.InitialRules("unrelated"))
	require.True(t, svc.RulesReady("unrelated"))
	done := svc.InitialRules(m.Tenant)
	require.NotNil(t, done)
	offline.Store(true)
	svc.reconcile(ctx)
	require.False(t, svc.RulesReady(m.Tenant))
	cmd := mapping{Key: m.Key, Command: &command{}}
	require.ErrorIs(t, svc.submit(ctx, cmd, uuid.NewString(), ""), execution.ErrInactive)
	select {
	case <-done:
		t.Fatal("unavailable source released claims")
	default:
	}
	offline.Store(false)
	svc.reconcile(ctx)
	require.True(t, svc.RulesReady(m.Tenant))
	select {
	case <-done:
	default:
		t.Fatal("renewed rule did not release claims")
	}
	got, err := svc.registry.Active(ctx, m.Key)
	require.NoError(t, err)
	require.EqualValues(t, 7, got.Trigger.Revision)
	svc.reconcile(ctx)
}

func TestEditorRevokedDuringReadiness(t *testing.T) {
	t.Parallel()
	for _, grant := range []string{"edit", "activate"} {
		t.Run(grant, func(t *testing.T) {
			t.Parallel()
			ctx, snap := t.Context(), example(t)
			snap.Trigger.RunAs = uuid.NewString()
			m := mapping{
				Key: snap.Trigger.Key, Model: "Setting", Binding: "settings", Actor: "owner",
				Rule: &rule{ID: uuid.NewString(), Revision: "version", Enabled: "enabled", snapshot: snap},
			}
			row := object{"id": m.Rule.ID, "version": 7, "owner": uuid.NewString(), "enabled": true}
			var denied atomic.Value
			svc := testSource(t, snap, &denied, func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(row)
			}, ready{func(context.Context) { denied.Store(grant) }})
			require.NoError(t, svc.register(ctx, m))
			require.NoError(t, svc.refresh(ctx, m, m.Rule.ID))
			require.Equal(t, grant, denied.Load())
			state, err := Status(ctx, svc.db, m.Key)
			require.NoError(t, err)
			require.Equal(t, State{DesiredRevision: 7, Failure: "denied"}, state)
			_, err = svc.registry.Active(ctx, m.Key)
			require.ErrorIs(t, err, execution.ErrInactive)
		})
	}
}

func TestEditorRevokedDuringPublication(t *testing.T) {
	t.Parallel()
	ctx, snap := t.Context(), example(t)
	snap.Trigger.RunAs = uuid.NewString()
	m := mapping{
		Key: snap.Trigger.Key, Model: "Setting", Binding: "settings", Actor: "owner",
		Rule: &rule{ID: uuid.NewString(), Revision: "version", Enabled: "enabled", snapshot: snap},
	}
	row := object{"id": m.Rule.ID, "version": 7, "owner": uuid.NewString(), "enabled": true}
	var denied atomic.Value
	svc := testSource(t, snap, &denied, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(row)
	}, ready{})
	require.NoError(t, svc.register(ctx, m))
	require.NoError(t, svc.refresh(ctx, m, m.Rule.ID))
	_, err := svc.registry.Active(ctx, m.Key)
	require.NoError(t, err)

	// Hold the trigger after the allow decision until its live lease lapses.
	// The retry must observe the revocation before reopening the gate.
	expireDuringWait(t, svc.db, func() { denied.Store("edit") }, func() { err = svc.refresh(ctx, m, m.Rule.ID) })
	require.NoError(t, err)
	state, err := Status(ctx, svc.db, m.Key)
	require.NoError(t, err)
	require.Equal(t, State{DesiredRevision: 7, Failure: "denied"}, state)
	_, err = svc.registry.Active(ctx, m.Key)
	require.ErrorIs(t, err, execution.ErrInactive)
}

func commandSource(t *testing.T, denied *atomic.Value, app http.HandlerFunc) (*Service, mapping) {
	t.Helper()
	ctx, snap := t.Context(), example(t)
	snap.Trigger.RunAs = uuid.NewString()
	snap.Trigger.Source = execution.Source{Type: "atom", Binding: "settings"}
	snap.Trigger.Filter = nil
	m := mapping{
		Key: snap.Trigger.Key, Model: "Job", Binding: "settings", Actor: "creator", Fields: map[string]string{"temperature": "amount"},
		Command: &command{State: "state", Pending: "pending", Key: "request"},
	}
	svc := testSource(t, snap, denied, app, ready{})
	reg, ok := svc.registry.(*execution.PostgresRegistry)
	require.True(t, ok)
	snap.Trigger.OnTrue = nil
	st, err := reg.Save(ctx, m.Key, 0, snap)
	require.NoError(t, err)
	_, err = reg.Activate(ctx, m.Key, st.Generation, 7)
	require.NoError(t, err)

	return svc, m
}

func TestOversizedCommandDoesNotBlockOtherNotifications(t *testing.T) {
	t.Parallel()
	ctx, large, actor := t.Context(), uuid.NewString(), uuid.NewString()
	svc, m := commandSource(t, new(atomic.Value), func(w http.ResponseWriter, r *http.Request) {
		var q struct{ ID string }
		_ = json.NewDecoder(r.Body).Decode(&q)
		row := object{"id": q.ID, "creator": actor, "request": q.ID, "state": "pending", "amount": 12}
		if q.ID == large {
			row["memo"] = strings.Repeat("x", 2<<20)
		}
		_ = json.NewEncoder(w).Encode(row)
	})
	svc.cfg.Mappings = []mapping{m}
	for _, id := range []string{large, uuid.NewString()} {
		ev := event{
			ID: uuid.NewString(), Schema: 1, Source: "atom", Kind: "app_record", Target: id,
			Tenant: m.Tenant, Actor: actor, Outcome: "allow", Name: created, At: time.Now(),
		}
		ev.Details.Model = m.Model
		raw, err := json.Marshal(ev)
		require.NoError(t, err)
		d := amqp.Delivery{
			Exchange: svc.cfg.Exchange, RoutingKey: svc.cfg.RoutingKey,
			ContentType: "application/json", DeliveryMode: amqp.Persistent, Body: raw,
		}
		require.NoError(t, svc.handle(ctx, d))
		require.NoError(t, svc.handle(ctx, d))
	}
	var events, commands int
	require.NoError(t, svc.db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM execution_atom_events),
		(SELECT count(*) FROM execution_atom_commands)`).Scan(&events, &commands))
	require.Equal(t, 2, events)
	require.Equal(t, 1, commands)
}

func TestCommandRevokedDuringFinalRead(t *testing.T) {
	t.Parallel()
	ctx, id, actor := t.Context(), uuid.NewString(), uuid.NewString()
	var denied atomic.Value
	var reads atomic.Int32
	svc, m := commandSource(t, &denied, func(w http.ResponseWriter, _ *http.Request) {
		if reads.Add(1) == 2 {
			denied.Store("invoke")
		}
		_ = json.NewEncoder(w).Encode(object{"id": id, "state": "pending", "creator": actor, "request": id, "amount": 33})
	})
	check := func(want int) {
		t.Helper()
		var commands, runs int
		require.NoError(t, svc.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM execution_atom_commands),
			(SELECT count(*) FROM execution_runs)`).Scan(&commands, &runs))
		require.Equal(t, want, commands)
		require.Equal(t, want, runs)
	}
	require.ErrorIs(t, svc.submit(ctx, m, id, actor), execution.ErrUnapproved)
	check(0)
	denied.Store("")

	// A fresh allow must not survive an unbounded wait for the trigger.
	guard, err := svc.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = guard.Rollback() }()
	_, err = guard.ExecContext(ctx, "SELECT 1 FROM execution_triggers FOR UPDATE")
	require.NoError(t, err)
	attempt, cancel := context.WithTimeout(ctx, admissionTimeout+5*time.Second)
	defer cancel()
	require.ErrorIs(t, svc.submit(attempt, m, id, actor), context.DeadlineExceeded)
	require.NoError(t, attempt.Err())
	require.NoError(t, guard.Rollback())
	check(0)

	require.NoError(t, svc.submit(ctx, m, id, ""))
	require.NoError(t, svc.submit(ctx, m, id, actor))
	check(1)
}

func TestCommandPageShrinksWithoutSkipping(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	ids := make([]string, 5)
	for i := range ids {
		ids[i] = uuid.NewString()
	}
	slices.Sort(ids)
	actor := uuid.NewString()
	var lists atomic.Int32
	var oversized atomic.Bool
	row := func(id string) object {
		return object{"id": id, "state": "pending", "creator": actor, "request": id, "amount": 33}
	}
	svc, m := commandSource(t, new(atomic.Value), func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			ID    string
			Limit int
			After struct{ ID string }
		}
		if json.NewDecoder(r.Body).Decode(&q) != nil {
			w.WriteHeader(http.StatusBadRequest)

			return
		}
		enc := json.NewEncoder(w)
		if r.URL.Path == "/app/get" {
			_ = enc.Encode(row(q.ID))

			return
		}
		lists.Add(1)
		start := slices.Index(ids, q.After.ID) + 1
		items := []object{}
		for _, id := range ids[start:min(start+q.Limit, len(ids))] {
			item := row(id)
			// Four records exceed the response cap. Two fit.
			size := 600 << 10
			if oversized.Load() {
				size = 2 << 20
			}
			item["memo"] = strings.Repeat("x", size)
			items = append(items, item)
		}
		_ = enc.Encode(object{"items": items})
	})
	svc.cfg.PageSize, svc.cfg.Pages = 8, 2
	check := func(cursor string, runs int) {
		var last string
		var count int
		require.NoError(t, svc.db.QueryRowContext(ctx, "SELECT last_id FROM execution_atom_cursors").Scan(&last))
		require.NoError(t, svc.db.QueryRowContext(ctx, "SELECT count(*) FROM execution_runs").Scan(&count))
		require.Equal(t, cursor, last)
		require.Equal(t, runs, count)
	}
	require.NoError(t, svc.commands(ctx, m))
	require.EqualValues(t, 4, lists.Load()) // 8, 4, 2 and another page of 2
	check(ids[3], 4)
	oversized.Store(true)
	require.ErrorIs(t, svc.commands(ctx, m), errOversized)
	require.EqualValues(t, 8, lists.Load()) // Stops at one without advancing.
	check(ids[3], 4)
	oversized.Store(false)
	require.NoError(t, svc.commands(ctx, m))
	check("", 5)
}

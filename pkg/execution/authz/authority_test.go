package authz_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/absmach/propeller/manager/api"
	"github.com/absmach/propeller/manager/middleware"
	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/absmach/propeller/pkg/plugin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fields = map[string]any

type fixture struct {
	*authz.Authority

	log          bytes.Buffer
	deny, fail   atomic.Bool
	roles        atomic.Pointer[string]
	runnerStatus atomic.Int32
	dir, path    string
	cfg          fields
	ids          map[string]string
	tenants      []string
}

func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{dir: t.TempDir(), ids: make(map[string]string), tenants: []string{uuid.NewString(), uuid.NewString()}}
	f.path = filepath.Join(f.dir, "policy.json")
	for _, name := range []string{"user", "limited", "runner", "writer", "reader", "checker", "scheduler", "sensor", "guest", "expired", "foreign", "checker2"} {
		f.ids[name] = uuid.NewString()
	}
	f.ids["narrow"] = f.ids["user"]
	server := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(server.Close)
	tenants := make([]fields, 0, len(f.tenants))
	for i, id := range f.tenants {
		record := uuid.NewString()
		target := func(action string) fields {
			return fields{"model": "AppRule", "action": action, "record": record}
		}
		account := func(name string) fields {
			path := filepath.Join(f.dir, name)
			require.NoError(t, os.WriteFile(path, []byte(name+"-token\n"), 0o600))

			return fields{"subject": f.ids[name], "tokenFile": path}
		}
		tid := fields{"id": id, "checkerRole": "checker", "checker": account([]string{"checker", "checker2"}[i])}
		var rules []fields
		for _, op := range []string{"admin", "list", "edit", "publish", "activate", "history", "retry", "cancel", "pause", "inspectSchedule", "configureSchedule"} {
			resource := "trigger"
			if op == "admin" || op == "list" {
				resource = id
			}
			if strings.HasSuffix(op, "Schedule") {
				resource = "daily"
			}
			rules = append(rules, fields{"op": op, "id": resource, "actor": target(op)})
		}
		if i == 0 {
			tid["services"] = []fields{account("reader"), account("writer"), account("runner"), account("scheduler"), account("sensor")}
			rules = append(rules,
				fields{"op": "invoke", "id": "trigger", "actor": target("originate"), "runAs": f.ids["runner"], "principal": target("run"), "workers": []string{"worker"}, "task": "compute", "schedule": "daily"},
				fields{"op": "apply", "id": "trigger", "actor": target("originate"), "runAs": f.ids["runner"], "principal": target("run"), "template": "output-v1", "output": "event", "service": f.ids["writer"], "permission": target("write")},
				fields{"op": "readConfig", "id": "trigger", "service": f.ids["reader"], "permission": target("read")},
				fields{
					"op": "invoke", "id": "command", "actor": target("originate"), "principal": target("run"),
					"runAs": f.ids["runner"], "task": "compute", "workers": []string{"worker"},
					"source": execution.Source{Type: "atom", Binding: "trigger"},
				},
				fields{
					"op": "invoke", "id": "reading", "actor": target("publish"), "principal": target("run"),
					"runAs": f.ids["runner"], "task": "compute", "workers": []string{"worker"},
					"source": execution.Source{Type: "stream", Binding: "source", Channel: record},
				},
				fields{"op": "consume", "id": "source", "service": f.ids["sensor"], "permission": target("consume")},
				fields{"op": "poll", "id": id, "service": f.ids["scheduler"], "permission": target("poll")})
		}
		tid["rules"] = rules
		tenants = append(tenants, tid)
	}
	f.cfg = fields{"atomURL": server.URL, "tenants": tenants}
	f.write(t)
	a, err := authz.Load(t.Context(), f.path, slog.New(slog.NewJSONHandler(&f.log, nil)))
	require.NoError(t, err)
	f.Authority = a

	return f
}

func (f *fixture) write(t *testing.T) {
	t.Helper()
	data, err := json.Marshal(f.cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(f.path, data, 0o600))
}

func (f *fixture) serve(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSuffix(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), "-token")
	tid := f.tenants[0]
	if name == "foreign" || name == "checker2" {
		tid = f.tenants[1]
	}
	if f.fail.Load() {
		http.Error(w, "private-detail", http.StatusInternalServerError)

		return
	}
	if f.ids[name] == "" || (name == "writer" && f.deny.Load()) {
		w.WriteHeader(http.StatusUnauthorized)

		return
	}
	if status := f.runnerStatus.Load(); name == "runner" && status != 0 {
		w.WriteHeader(int(status))

		return
	}
	if r.URL.Path == "/auth/introspect" {
		v := fields{"active": true, "entity_id": f.ids[name], "tenant_id": tid}
		if name == "expired" {
			v["expires_at"] = "2022-02-02T00:00:00Z"
		}
		if name == "guest" {
			delete(v, "tenant_id")
		}
		if err := json.NewEncoder(w).Encode(v); err != nil {
			panic(err)
		}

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
		if roles := f.roles.Load(); roles != nil {
			_, _ = fmt.Fprint(w, *roles)

			return
		}
		_, _ = fmt.Fprint(w, `{"data":{"myTenantRoles":["checker"]}}`)

		return
	}
	i := q.Variables.I
	allowed := i["subjectId"] == f.ids[name]
	switch name {
	case "checker", "checker2":
		allowed = (allowed && i["action"] == "check_access") || i["subjectId"] == f.ids["user"]
	case "narrow":
		allowed = allowed && i["action"] != "originate" && i["action"] != "publish"
	case "limited":
		allowed = allowed && i["action"] == "history"
	case "sensor", "scheduler", "reader", "writer", "runner":
		allowed = allowed && i["action"] == map[string]string{"sensor": "consume", "scheduler": "poll", "reader": "read", "writer": "write", "runner": "run"}[name]
	}
	_, _ = fmt.Fprintf(w, `{"data":{"authzCheck":{"allowed":%t}}}`, allowed && tid == i["tenantId"])
}

func TestAPIAndTenantBoundaries(t *testing.T) {
	t.Parallel()
	f := setup(t)
	tenant, other := f.tenants[0], f.tenants[1]
	admin := api.MakePrivateHandler(nil, slog.Default(), "manager", tenant, f.Authority)
	send := func(path string, headers http.Header, code int) {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		req.Header = headers
		w := httptest.NewRecorder()
		admin.ServeHTTP(w, req)
		require.Equal(t, code, w.Code)
	}
	send("/health", nil, 200)
	send("/tasks", nil, 401)
	for _, token := range []string{"", "Bearer", "Basic user-token", "Bearer user-token,other", "Bearer expired-token", "Bearer guest-token", "Bearer runner-token", "Bearer checker-token"} {
		send("/metrics", http.Header{"Authorization": {token}}, 401)
	}
	for _, header := range []string{"X-User-ID", "X-Forwarded-User", "X_Tenant_Id", "X-Actor", "X-Scope"} {
		send("/metrics", http.Header{header: {"spoofed"}, "Authorization": {"Bearer user-token"}}, 401)
	}
	send("/metrics?tenant="+other, http.Header{"Authorization": {"Bearer user-token"}}, 401)
	send("/metrics", http.Header{"Authorization": {"Bearer user-token", "Bearer limited-token"}}, 401)
	send("/metrics", http.Header{"Authorization": {"Bearer foreign-token"}}, 403)
	send("/metrics", http.Header{"Authorization": {"Bearer limited-token"}}, 403)
	send("/metrics", http.Header{"Authorization": {"Bearer user-token"}}, 200)
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/private", nil)
	req.Header.Set("Authorization", "Bearer user-token")
	middleware.ExecutionIdentity(f.Authority, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := plugin.AuthFromContext(r.Context())
		assert.Equal(t, f.ids["user"], p.UserID)
		assert.Empty(t, p.Token)
		assert.Empty(t, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(w, req)
	require.Equal(t, 204, w.Code)
	ctx, err := f.Authenticate(t.Context(), "foreign-token")
	require.NoError(t, err)
	require.NoError(t, f.Authorize(ctx, authz.List, other, other))
	require.Error(t, f.Authorize(ctx, authz.List, tenant, tenant))
	for _, op := range []authz.Operation{authz.Publish, authz.Edit, authz.Activate, authz.Pause, authz.History, authz.Cancel} {
		require.NoError(t, f.Authorize(ctx, op, other, "trigger"))
		require.Error(t, f.Authorize(ctx, op, tenant, "trigger"))
		require.Error(t, f.Authorize(ctx, op, other, "foreign-trigger"))
	}
	run := f.run()
	for _, op := range []authz.Operation{authz.History, authz.Cancel, authz.Retry} {
		require.Error(t, f.AuthorizeRun(ctx, op, run))
		local := run
		local.Tenant = other
		require.NoError(t, f.AuthorizeRun(ctx, op, local))
	}
	_, err = f.Background(ctx, tenant)
	require.Error(t, err)
	ctx, err = f.Authenticate(t.Context(), "limited-token")
	require.NoError(t, err)
	require.NoError(t, f.Authorize(ctx, authz.History, tenant, "trigger"))
	require.Error(t, f.Authorize(ctx, authz.Retry, tenant, "trigger"))
	require.Error(t, f.Authorize(ctx, "secret-operation", tenant, "trigger"))
	f.fail.Store(true)
	send("/metrics", http.Header{"Authorization": {"Bearer user-token"}}, 503)
	for _, secret := range []string{"user-token", "private-detail", "secret-operation", "trigger", tenant, f.ids["user"]} {
		require.NotContains(t, f.log.String(), secret)
	}
	require.Contains(t, f.log.String(), `"decision":"denied"`)
	require.Contains(t, f.log.String(), `"decision":"allowed"`)
}

func (f *fixture) run() execution.Run {
	return execution.Run{
		Tenant: f.tenants[0], ID: uuid.New(), TriggerID: "trigger", TaskID: "compute", Revision: 1,
		Actor: f.ids["user"], Principal: f.ids["runner"], Action: &execution.PendingAction{ActionTemplate: "output-v1", OutputID: "event"},
	}
}

func TestBackgroundAndRevocation(t *testing.T) {
	t.Parallel()
	f := setup(t)
	run := f.run()
	ctx, err := f.Background(t.Context(), run.Tenant)
	require.NoError(t, err)
	caller, err := f.Authenticate(t.Context(), "user-token")
	require.NoError(t, err)
	require.Error(t, f.AuthorizeDispatch(plugin.ContextWithSystem(t.Context()), run, "worker"))
	require.Error(t, f.Authorize(ctx, authz.Admin, run.Tenant, run.Tenant))
	require.Error(t, f.AuthorizeOrigin(ctx, authz.Retry, run.Tenant, "trigger", run.Actor))
	require.NoError(t, f.AuthorizeOrigin(ctx, authz.Edit, run.Tenant, "trigger", run.Actor))
	for _, c := range []context.Context{ctx, caller} {
		require.NoError(t, f.AuthorizeDispatch(c, run, "worker"))
		require.Error(t, f.AuthorizeDispatch(c, run, "other-worker"))
		for _, mutate := range []func(*execution.Run){
			func(r *execution.Run) { r.Tenant = f.tenants[1] },
			func(r *execution.Run) { r.Principal = f.ids["reader"] },
			func(r *execution.Run) { r.Principal = "" },
			func(r *execution.Run) { r.Actor = f.ids["limited"] },
			func(r *execution.Run) { r.Actor = r.Principal },
			func(r *execution.Run) { r.TaskID = "wrong" },
		} {
			bad := f.run()
			mutate(&bad)
			require.Error(t, f.AuthorizeDispatch(c, bad, "worker"))
			_, err = f.AuthorizeAction(c, bad)
			require.Error(t, err)
		}
		writer, e := f.AuthorizeAction(c, run)
		require.NoError(t, e)
		r, e := writer.Request(c, "/app/write", nil)
		require.NoError(t, e)
		require.Equal(t, "Bearer writer-token", r.Header.Get("Authorization"))
	}
	bad := f.run()
	bad.Action.OutputID = "private"
	_, err = f.AuthorizeAction(ctx, bad)
	require.Error(t, err)
	for _, op := range []authz.Operation{authz.Apply, authz.Admin, authz.History, authz.Invoke} {
		_, err = f.AuthorizeService(ctx, op, run.Tenant, "trigger")
		require.Error(t, err)
	}
	reader, err := f.AuthorizeService(ctx, authz.ReadConfig, run.Tenant, "trigger")
	require.NoError(t, err)
	req, err := reader.Request(ctx, "/app/list", nil)
	require.NoError(t, err)
	require.Equal(t, "Bearer reader-token", req.Header.Get("Authorization"))
	_, err = reader.Request(ctx, "/app/write", nil)
	require.Error(t, err)
	_, err = reader.Request(ctx, "https://other.test", nil)
	require.Error(t, err)
	_, err = f.AuthorizeService(ctx, authz.Consume, run.Tenant, "source")
	require.NoError(t, err)
	f.deny.Store(true)
	_, err = f.AuthorizeAction(ctx, run)
	require.Error(t, err)
	require.NotContains(t, f.log.String(), "writer-token")
}

func TestSchedule(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx, err := f.Background(t.Context(), f.tenants[0])
	require.NoError(t, err)
	user, err := f.Authenticate(t.Context(), "user-token")
	require.NoError(t, err)
	request := execution.ScheduleAccess{Operation: execution.ConfigureSchedule, Schedule: execution.Schedule{
		Tenant: f.tenants[0], TriggerID: "trigger", ID: "daily", Revision: 7, Actor: f.ids["user"], Principal: f.ids["runner"],
	}}
	require.NoError(t, f.AuthorizeSchedule(user, request))
	require.Error(t, f.AuthorizeSchedule(ctx, request))
	request.Operation = execution.InvokeSchedule
	require.Error(t, f.AuthorizeSchedule(ctx, request))
	request.IntendedAt = time.Now()
	require.NoError(t, f.AuthorizeSchedule(ctx, request))
	require.Error(t, f.AuthorizeSchedule(user, request))
	request.Schedule.Principal = ""
	require.Error(t, f.AuthorizeSchedule(ctx, request))
	request.Schedule.Principal = f.ids["runner"]
	request.Schedule.ID = "other"
	require.Error(t, f.AuthorizeSchedule(ctx, request))
	f.fail.Store(true)
	require.ErrorIs(t, f.AuthorizeSchedule(ctx, request), authz.ErrUnavailable)
}

func TestRejectInvalidPolicies(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := t.Context()
	log := slog.Default()
	for _, data := range []string{"", "{}", "`bad`", `{"tenants":[],"tenants":[]}`} {
		require.NoError(t, os.WriteFile(f.path, []byte(data), 0o600))
		_, err := authz.Load(ctx, f.path, log)
		require.Error(t, err)
	}
	tenants, ok := f.cfg["tenants"].([]fields)
	require.True(t, ok)
	tc := tenants[0]
	for _, role := range []string{"", "admin", "other"} {
		tc["checkerRole"] = role
		f.write(t)
		_, err := authz.Load(ctx, f.path, log)
		require.Error(t, err)
	}
	tc["checkerRole"] = "checker"
	rules, ok := tc["rules"].([]fields)
	require.True(t, ok)
	for _, r := range rules {
		if r["op"] == "apply" {
			r["service"] = f.ids["reader"]
		}
	}
	f.write(t)
	_, err := authz.Load(ctx, f.path, log)
	require.Error(t, err)
}

func (f *fixture) rules(t *testing.T) []fields {
	t.Helper()
	tenants, ok := f.cfg["tenants"].([]fields)
	require.True(t, ok)
	rules, ok := tenants[0]["rules"].([]fields)
	require.True(t, ok)

	return rules
}

func TestNoScopeExpansion(t *testing.T) {
	t.Parallel()
	f := setup(t)
	run := f.run()
	k := execution.Key{Tenant: run.Tenant, TriggerID: run.TriggerID}
	narrow, err := f.Authenticate(t.Context(), "narrow-token")
	require.NoError(t, err)
	full, err := f.Authenticate(t.Context(), "user-token")
	require.NoError(t, err)
	bg, err := f.Background(t.Context(), run.Tenant)
	require.NoError(t, err)
	cfg := execution.ScheduleAccess{Operation: execution.ConfigureSchedule, Schedule: execution.Schedule{
		Key: k, ID: "daily", Revision: 1, Actor: run.Actor, Principal: run.Principal,
	}}
	require.NoError(t, f.Authorize(narrow, authz.ConfigureSchedule, k.Tenant, "daily"))
	require.NoError(t, f.Authorize(narrow, authz.Edit, k.Tenant, k.TriggerID))
	require.ErrorIs(t, f.AuthorizeInvocation(narrow, k, run.Actor, run.Principal), execution.ErrUnapproved)
	require.ErrorIs(t, f.AuthorizeInvocation(bg, k, run.Actor, run.Principal), execution.ErrUnapproved)
	require.ErrorIs(t, f.AuthorizeSchedule(narrow, cfg), execution.ErrUnapproved)
	require.ErrorIs(t, f.AuthorizeRun(narrow, authz.Retry, run), execution.ErrUnapproved)
	require.ErrorIs(t, f.Authorize(narrow, authz.Retry, k.Tenant, k.TriggerID), execution.ErrUnapproved)
	require.NoError(t, f.AuthorizeInvocation(full, k, run.Actor, run.Principal))
	require.NoError(t, f.AuthorizeSchedule(full, cfg))
	require.NoError(t, f.AuthorizeRun(full, authz.Retry, run))
	run.Actor = ""
	require.ErrorIs(t, f.AuthorizeRun(full, authz.Retry, run), execution.ErrUnapproved)
	for _, r := range f.rules(t) {
		if r["op"] != "apply" {
			continue
		}
		actor, ok := r["actor"].(fields)
		require.True(t, ok)
		for _, field := range []string{"action", "record", "model"} {
			original := actor[field]
			actor[field] = uuid.NewString()
			f.write(t)
			_, err = authz.Load(t.Context(), f.path, slog.Default())
			require.Error(t, err)
			actor[field] = original
		}
	}
}

func TestAuthenticatedInput(t *testing.T) {
	t.Parallel()
	f := setup(t)
	run := f.run()
	bg, err := f.Background(t.Context(), run.Tenant)
	require.NoError(t, err)
	caller, err := f.Authenticate(t.Context(), "narrow-token")
	require.NoError(t, err)
	for _, r := range f.rules(t) {
		src, ok := r["source"].(execution.Source)
		if !ok {
			continue
		}
		id, ok := r["id"].(string)
		require.True(t, ok)
		trigger := execution.Trigger{Tenant: run.Tenant, TriggerID: id, Source: src, RunAs: run.Principal, Revision: 1}
		in := execution.Input{Tenant: run.Tenant, Source: src, Actor: run.Actor, EventID: "origin"}
		require.NoError(t, f.AuthorizeInput(bg, trigger, in))
		require.ErrorIs(t, f.AuthorizeInput(caller, trigger, in), execution.ErrUnapproved)
		require.ErrorIs(t, f.AuthorizeInput(t.Context(), trigger, in), execution.ErrUnapproved)
		for _, mutate := range []func(*execution.Input){
			func(i *execution.Input) { i.Tenant = f.tenants[1] },
			func(i *execution.Input) { i.Source.Binding = "wrong" },
			func(i *execution.Input) { i.Source.Channel = "wrong" },
			func(i *execution.Input) { i.Actor = f.ids["reader"] },
			func(i *execution.Input) { i.Actor = f.ids["limited"] },
			func(i *execution.Input) { i.Actor = "" },
			func(i *execution.Input) { i.EventID = "" },
		} {
			bad := in
			mutate(&bad)
			require.ErrorIs(t, f.AuthorizeInput(bg, trigger, bad), execution.ErrUnapproved)
		}
		trigger.OnTrue = &run.Action.Action
		require.ErrorIs(t, f.AuthorizeInput(bg, trigger, in), execution.ErrUnapproved)
		trigger.OnTrue = nil
		trigger.Source.Binding = "substituted"
		in.Source = trigger.Source
		require.ErrorIs(t, f.AuthorizeInput(bg, trigger, in), execution.ErrUnapproved)
	}
}

func TestDispatchDecisions(t *testing.T) {
	t.Parallel()
	f := setup(t)
	run := f.run()
	bg, err := f.Background(t.Context(), run.Tenant)
	require.NoError(t, err)
	caller, err := f.Authenticate(t.Context(), "user-token")
	require.NoError(t, err)
	require.ErrorIs(t, f.AuthorizeBackgroundDispatch(caller, run, "worker"), execution.ErrUnapproved)
	require.ErrorIs(t, f.AuthorizeBackgroundDispatch(t.Context(), run, "wrong"), execution.ErrUnapproved)

	outage := `{"errors":[{"message":"temporary failure"}],"data":null}`
	f.roles.Store(&outage)
	err = f.AuthorizeBackgroundDispatch(t.Context(), run, "worker")
	require.ErrorIs(t, err, authz.ErrUnavailable)
	require.ErrorIs(t, err, execution.ErrNotReady)
	require.ErrorIs(t, f.AuthorizeDispatch(bg, run, "worker"), execution.ErrNotReady)
	f.roles.Store(nil)
	f.runnerStatus.Store(503)
	require.ErrorIs(t, f.AuthorizeBackgroundDispatch(t.Context(), run, "worker"), execution.ErrNotReady)
	f.runnerStatus.Store(401)
	err = f.AuthorizeBackgroundDispatch(t.Context(), run, "worker")
	require.ErrorIs(t, err, authz.ErrUnauthorized)
	require.NotErrorIs(t, err, execution.ErrNotReady)
	f.runnerStatus.Store(0)
	require.NoError(t, f.AuthorizeBackgroundDispatch(t.Context(), run, "worker"))
}

func TestScheduleDecisions(t *testing.T) {
	t.Parallel()
	f := setup(t)
	run := f.run()
	ctx, err := f.Background(t.Context(), run.Tenant)
	require.NoError(t, err)
	req := execution.ScheduleAccess{Operation: execution.InvokeSchedule, IntendedAt: time.Now(), Schedule: execution.Schedule{
		Tenant: run.Tenant, TriggerID: run.TriggerID, Actor: run.Actor, Principal: run.Principal, ID: "daily", Revision: 1,
	}}
	require.NoError(t, f.AuthorizeSchedule(ctx, req))
	for _, response := range []string{
		`{"errors":[{"message":"temporary"}],"data":null}`,
		`{"errors":[{}],"data":{"myTenantRoles":["checker"]}}`,
		`{"data":{"myTenantRoles":null}}`,
		`{"data":{}}`, `{}`,
	} {
		f.roles.Store(&response)
		require.ErrorIs(t, f.AuthorizeSchedule(ctx, req), authz.ErrUnavailable)
	}
	for _, response := range []string{
		`{"data":{"myTenantRoles":[]}}`,
		`{"data":{"myTenantRoles":["reader"]}}`,
		`{"data":{"myTenantRoles":["checker","admin"]}}`,
	} {
		f.roles.Store(&response)
		require.ErrorIs(t, f.AuthorizeSchedule(ctx, req), execution.ErrUnapproved)
	}
	f.roles.Store(nil)
	for _, status := range []int32{401, 403} {
		f.runnerStatus.Store(status)
		require.ErrorIs(t, f.AuthorizeSchedule(ctx, req), execution.ErrUnapproved)
		_, err = f.Authenticate(t.Context(), "runner-token")
		require.ErrorIs(t, err, authz.ErrUnauthorized)
	}
	f.runnerStatus.Store(503)
	require.ErrorIs(t, f.AuthorizeSchedule(ctx, req), authz.ErrUnavailable)
	f.runnerStatus.Store(0)
	require.NoError(t, f.AuthorizeSchedule(ctx, req))
}

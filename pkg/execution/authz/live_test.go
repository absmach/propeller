package authz_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestLiveAuthority is invoked twice by tools/ci/test-execution-authority.py,
// once before and once after disabling the originating actor.
func TestLiveAuthority(t *testing.T) {
	t.Parallel()
	dir := os.Getenv("PROPELLER_AUTH_TEST_DIR")
	if dir == "" {
		t.Skip("requires disposable Atom V2 fixture")
	}
	read := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)

		return b
	}
	var cfg struct {
		Tenants []struct {
			ID    string
			Rules []struct{ RunAs string }
		}
	}
	require.NoError(t, json.Unmarshal(read("policy.json"), &cfg))
	a, err := authz.Load(t.Context(), filepath.Join(dir, "policy.json"), slog.Default())
	require.NoError(t, err)
	tid := cfg.Tenants[0].ID
	ctx, err := a.Background(t.Context(), tid)
	require.NoError(t, err)
	run := execution.Run{
		Tenant: tid, ID: uuid.New(), TriggerID: "trigger", TaskID: "compute", Revision: 1,
		Actor: string(read("actor-id")), Action: &execution.PendingAction{ActionTemplate: "output-v1", OutputID: "event"},
	}
	for _, r := range cfg.Tenants[0].Rules {
		if r.RunAs != "" {
			run.Principal = r.RunAs
		}
	}
	checkLiveCommand(t, a, ctx, run)
	source := execution.Source{Type: "stream", Binding: "readings", Channel: string(read("channel-id"))}
	trigger := execution.Trigger{Tenant: tid, TriggerID: "reading", Revision: 1, RunAs: run.Principal, Source: source}
	input := execution.Input{Tenant: tid, Actor: string(read("publisher-id")), Source: source, EventID: "reading-1"}
	err = a.AuthorizeInput(ctx, trigger, input)
	if os.Getenv("PROPELLER_AUTH_TEST_REVOKED") == "1" {
		require.ErrorIs(t, err, execution.ErrUnapproved)
		_, err = a.AuthorizeAction(ctx, run)
		require.ErrorIs(t, err, execution.ErrUnapproved)

		return
	}
	require.NoError(t, err)
	foreign, err := a.Authenticate(t.Context(), string(read("operator1")))
	require.NoError(t, err)
	require.Error(t, a.Authorize(foreign, authz.List, tid, tid))
	require.NoError(t, a.Authorize(foreign, authz.List, cfg.Tenants[1].ID, cfg.Tenants[1].ID))
	for _, op := range []authz.Operation{authz.History, authz.Retry, authz.Cancel} {
		require.Error(t, a.AuthorizeRun(foreign, op, run))
	}
	for _, op := range []authz.Operation{authz.Edit, authz.History, authz.Pause, authz.Cancel, authz.Activate} {
		require.Error(t, a.Authorize(foreign, op, tid, run.TriggerID))
		require.NoError(t, a.Authorize(foreign, op, cfg.Tenants[1].ID, run.TriggerID))
	}
	caller, err := a.Authenticate(t.Context(), string(read("operator0")))
	require.NoError(t, err)
	limited, err := a.Authenticate(t.Context(), string(read("limited")))
	require.NoError(t, err)
	checkLiveScope(t, a, run, caller, limited)
	_, err = authz.Load(t.Context(), filepath.Join(dir, "unsafe.json"), slog.Default())
	require.Error(t, err)
	require.NoError(t, a.AuthorizeDispatch(caller, run, "worker"))
	require.NoError(t, a.AuthorizeDispatch(ctx, run, "worker"))
	post := func(access authz.Access, path string, body fields, status int) {
		t.Helper()
		body["tenant_id"] = tid
		b, err := json.Marshal(body)
		require.NoError(t, err)
		req, err := access.Request(ctx, path, bytes.NewReader(b))
		require.NoError(t, err)
		client := http.Client{Timeout: 10 * time.Second}
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, status, resp.StatusCode)
	}
	reader, err := a.AuthorizeService(ctx, authz.ReadConfig, tid, "requests")
	require.NoError(t, err)
	post(reader, "/app/list", fields{"model": "AppRule"}, http.StatusOK)
	group := fields{"writes": []fields{{"op": "create", "model": "Alarm", "values": fields{"name": "synthetic"}}}}
	_, err = reader.Request(ctx, "/app/write", nil)
	require.ErrorIs(t, err, execution.ErrUnapproved)
	writer, err := a.AuthorizeAction(ctx, run)
	require.NoError(t, err)
	post(writer, "/app/write", group, http.StatusOK)
	post(writer, "/app/write", fields{"writes": []fields{{"op": "create", "model": "AppRule", "values": fields{"name": "denied"}}}}, http.StatusForbidden)
}

func checkLiveScope(t *testing.T, a *authz.Authority, run execution.Run, caller, limited context.Context) {
	t.Helper()
	id, ok := authz.Caller(limited)
	require.True(t, ok)
	full, ok := authz.Caller(caller)
	require.True(t, ok)
	require.Equal(t, full, id)
	k := execution.Key{Tenant: run.Tenant, TriggerID: run.TriggerID}
	request := execution.ScheduleAccess{Operation: execution.ConfigureSchedule, Schedule: execution.Schedule{
		Key: k, ID: "daily", Revision: run.Revision, Actor: run.Actor, Principal: run.Principal,
	}}
	require.NoError(t, a.Authorize(limited, authz.Edit, run.Tenant, run.TriggerID))
	require.NoError(t, a.Authorize(limited, authz.ConfigureSchedule, run.Tenant, "daily"))
	require.ErrorIs(t, a.AuthorizeInvocation(limited, k, run.Actor, run.Principal), execution.ErrUnapproved)
	require.ErrorIs(t, a.AuthorizeRun(limited, authz.Retry, run), execution.ErrUnapproved)
	require.ErrorIs(t, a.AuthorizeSchedule(limited, request), execution.ErrUnapproved)
	_, err := a.AuthorizeAction(limited, run)
	require.ErrorIs(t, err, execution.ErrUnapproved)
	require.NoError(t, a.AuthorizeInvocation(caller, k, run.Actor, run.Principal))
	require.NoError(t, a.AuthorizeRun(caller, authz.Retry, run))
	require.NoError(t, a.AuthorizeSchedule(caller, request))
}

func checkLiveCommand(t *testing.T, a *authz.Authority, ctx context.Context, run execution.Run) {
	t.Helper()
	reader, err := a.AuthorizeService(ctx, authz.ReadConfig, run.Tenant, "requests")
	require.NoError(t, err)
	body, err := json.Marshal(fields{"model": "WorkRequest", "tenant_id": run.Tenant})
	require.NoError(t, err)
	req, err := reader.Request(ctx, "/app/list", bytes.NewReader(body))
	require.NoError(t, err)
	client := http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var page struct {
		Items []struct{ ID, Creator string }
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&page))
	require.Len(t, page.Items, 1)
	command := page.Items[0]
	require.Equal(t, run.Actor, command.Creator)
	src := execution.Source{Type: "atom", Binding: "requests"}
	trigger := execution.Trigger{Tenant: run.Tenant, TriggerID: "command", Revision: 1, Source: src, RunAs: run.Principal, OnTrue: &run.Action.Action}
	in := execution.Input{Tenant: run.Tenant, Source: src, Actor: command.Creator, EventID: command.ID}
	run.TriggerID = trigger.TriggerID
	run.Actor = in.Actor
	err = a.AuthorizeInput(ctx, trigger, in)
	if os.Getenv("PROPELLER_AUTH_TEST_REVOKED") == "1" {
		require.ErrorIs(t, err, execution.ErrUnapproved)
		require.ErrorIs(t, a.AuthorizeDispatch(ctx, run, "worker"), execution.ErrUnapproved)
		_, err = a.AuthorizeAction(ctx, run)
		require.ErrorIs(t, err, execution.ErrUnapproved)

		return
	}
	require.NoError(t, err)
	require.NoError(t, a.AuthorizeDispatch(ctx, run, "worker"))
	_, err = a.AuthorizeAction(ctx, run)
	require.NoError(t, err)
}

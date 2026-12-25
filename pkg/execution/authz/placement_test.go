package authz_test

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"testing"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/stretchr/testify/require"
)

func (f *fixture) invokeRule(t *testing.T) fields {
	t.Helper()
	for _, rule := range f.rules(t) {
		if rule["op"] == "invoke" && rule["id"] == "trigger" {
			return rule
		}
	}
	t.Fatal("missing invoke rule")

	return nil
}

func TestTaskPlacements(t *testing.T) {
	t.Parallel()
	f := setup(t)
	rule := f.invokeRule(t)
	delete(rule, "task")
	delete(rule, "workers")
	placements := map[string][]string{"compute": {"worker"}, "next": {"other"}}
	rule["placements"] = placements
	load := func() *authz.Authority {
		t.Helper()
		f.write(t)
		a, err := authz.Load(t.Context(), f.path, slog.New(slog.DiscardHandler))
		require.NoError(t, err)

		return a
	}
	a := load()
	old := f.run()
	next := f.run()
	next.TaskID, next.Revision = "next", 2
	bg, err := a.Background(t.Context(), old.Tenant)
	require.NoError(t, err)
	user, err := a.Authenticate(t.Context(), "user-token")
	require.NoError(t, err)
	for _, ctx := range []context.Context{bg, user} {
		require.NoError(t, a.AuthorizeDispatch(ctx, old, "worker"))
		require.NoError(t, a.AuthorizeDispatch(ctx, next, "other"))
		require.ErrorIs(t, a.AuthorizeDispatch(ctx, old, "other"), execution.ErrUnapproved)
		require.ErrorIs(t, a.AuthorizeDispatch(ctx, next, "worker"), execution.ErrUnapproved)
		for _, run := range []execution.Run{old, next} {
			_, err = a.AuthorizeAction(ctx, run)
			require.NoError(t, err)
			run.Principal = f.ids["reader"]
			_, err = a.AuthorizeAction(ctx, run)
			require.ErrorIs(t, err, execution.ErrUnapproved)
		}
	}
	bad := next
	bad.TriggerID = "command"
	require.ErrorIs(t, a.AuthorizeDispatch(bg, bad, "other"), execution.ErrUnapproved)
	bad = next
	bad.Action = &execution.PendingAction{ActionTemplate: "output-v1", OutputID: "private"}
	_, err = a.AuthorizeAction(bg, bad)
	require.ErrorIs(t, err, execution.ErrUnapproved)

	// Removing one grant closes both compute and effects, without revoking
	// another task that shares the trigger, principal and output.
	delete(placements, old.TaskID)
	a = load()
	bg, err = a.Background(t.Context(), old.Tenant)
	require.NoError(t, err)
	user, err = a.Authenticate(t.Context(), "user-token")
	require.NoError(t, err)
	require.ErrorIs(t, a.AuthorizeRun(user, authz.Retry, old), execution.ErrUnapproved)
	require.NoError(t, a.AuthorizeRun(user, authz.Retry, next))
	require.ErrorIs(t, a.AuthorizeBackgroundDispatch(t.Context(), old, "worker"), execution.ErrUnapproved)
	_, err = a.AuthorizeAction(bg, old)
	require.ErrorIs(t, err, execution.ErrUnapproved)
	require.NoError(t, a.AuthorizeBackgroundDispatch(t.Context(), next, "other"))
	_, err = a.AuthorizeAction(bg, next)
	require.NoError(t, err)
	f.deny.Store(true)
	_, err = a.AuthorizeAction(bg, next)
	require.ErrorIs(t, err, authz.ErrUnauthorized)
}

func TestDeploymentPolicy(t *testing.T) {
	t.Parallel()
	f := setup(t)
	run := f.run()
	grant := execution.Approval{
		Tenant: run.Tenant, TriggerID: run.TriggerID, TaskID: run.TaskID, RunAs: run.Principal,
		Source: execution.Source{Type: "schedule", Binding: "daily"}, Actions: []execution.Action{run.Action.Action},
	}
	ids, err := f.ApprovedWorkers(grant)
	require.NoError(t, err)
	require.Equal(t, []string{"worker"}, ids)
	ids[0] = "other"
	ids, err = f.ApprovedWorkers(grant)
	require.NoError(t, err)
	require.Equal(t, []string{"worker"}, ids)
	for _, change := range []func(*execution.Approval){
		func(a *execution.Approval) { a.Tenant = f.tenants[1] },
		func(a *execution.Approval) { a.TriggerID = "other" },
		func(a *execution.Approval) { a.TaskID = "other" },
		func(a *execution.Approval) { a.RunAs = f.ids["reader"] },
		func(a *execution.Approval) { a.Source.Binding = "other" },
		func(a *execution.Approval) {
			a.Actions = []execution.Action{{ActionTemplate: "output-v1", OutputID: "other"}}
		},
	} {
		bad := grant
		change(&bad)
		_, err = f.ApprovedWorkers(bad)
		require.ErrorIs(t, err, execution.ErrUnapproved)
	}
	grant.TriggerID = "command"
	grant.Actions = nil
	grant.Source = execution.Source{Type: "atom", Binding: "trigger"}
	_, err = f.ApprovedWorkers(grant)
	require.NoError(t, err)
	grant.Source.Binding = "other"
	_, err = f.ApprovedWorkers(grant)
	require.ErrorIs(t, err, execution.ErrUnapproved)
}

func TestRejectAmbiguousPlacements(t *testing.T) {
	t.Parallel()
	f := setup(t)
	rule := f.invokeRule(t)
	reject := func() {
		t.Helper()
		f.write(t)
		_, err := authz.Load(t.Context(), f.path, slog.New(slog.DiscardHandler))
		require.Error(t, err)
	}
	valid := map[string][]string{"compute": {"worker"}}
	rule["placements"] = valid
	reject()
	delete(rule, "task")
	reject()
	delete(rule, "workers")
	for _, bad := range []map[string][]string{
		{},
		{"": {"worker"}},
		{"*": {"worker"}},
		{"compute": {}},
		{"compute": {"*"}},
		{"compute": {"worker"}, "other": {""}},
	} {
		rule["placements"] = bad
		reject()
	}
	rule["placements"] = valid
	f.write(t)
	raw, err := os.ReadFile(f.path)
	require.NoError(t, err)
	raw = bytes.Replace(raw, []byte(`"compute":["worker"]`), []byte(`"compute":["other"],"compute":["worker"]`), 1)
	require.NoError(t, os.WriteFile(f.path, raw, 0o600))
	_, err = authz.Load(t.Context(), f.path, slog.New(slog.DiscardHandler))
	require.Error(t, err)
	f.rules(t)[0]["placements"] = valid
	reject()
}

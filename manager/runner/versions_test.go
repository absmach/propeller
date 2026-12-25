//go:build cgo

package runner_test

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/absmach/propeller/manager/engine"
	"github.com/absmach/propeller/manager/runner"
	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type fields = map[string]any

func writeJSON(t *testing.T, dir, name string, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, raw, 0o600))

	return path
}

// The Atom stub allows all identity and permission checks. Only the local
// deployment and policy decide whether a given task and worker are eligible.
func schedulePolicy(t *testing.T, dir, tenantID, principal string) (policy, invocation fields) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/introspect" {
			id := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			_, _ = fmt.Fprintf(w, `{"active":true,"entity_id":%q,"tenant_id":%q}`, id, tenantID)

			return
		}
		_, _ = fmt.Fprint(w, `{"data":{"myTenantRoles":["checker"],"authzCheck":{"allowed":true}}}`)
	}))
	t.Cleanup(server.Close)
	account := func(id string) fields {
		path := filepath.Join(dir, id)
		require.NoError(t, os.WriteFile(path, []byte(id), 0o600))

		return fields{"subject": id, "tokenFile": path}
	}
	permission := fields{"model": "Rule", "record": uuid.NewString(), "action": "execute"}
	invoke := fields{"op": "invoke", "id": "rule", "schedule": "daily", "runAs": principal, "actor": permission, "principal": permission}
	poller := uuid.NewString()
	tenant := fields{
		"id": tenantID, "checkerRole": "checker", "checker": account(uuid.NewString()),
		"services": []fields{account(principal), account(poller)},
		"rules": []fields{
			invoke,
			{"op": "configureSchedule", "id": "daily", "actor": permission},
			{"op": "edit", "id": "rule", "actor": permission},
			{"op": "poll", "id": tenantID, "service": poller, "permission": permission},
		},
	}

	return fields{"atomURL": server.URL, "tenants": []fields{tenant}}, invoke
}

func TestScheduledVersionPlacements(t *testing.T) {
	t.Parallel()
	ctx, dir := t.Context(), t.TempDir()
	tenantID, principal, actor := uuid.NewString(), uuid.NewString(), uuid.NewString()
	db, old, next := runner.VersionDeployment(t, dir, tenantID, principal)
	templates := writeJSON(t, dir, "actions.json", fields{"version": 1, "templates": []fields{}})
	settings := fields{
		"version": 1, "deploymentFile": "with-action.json", "actionsFile": templates, "scheduleTenants": []string{tenantID},
	}
	policy, invoke := schedulePolicy(t, dir, tenantID, principal)
	logger := slog.New(slog.DiscardHandler)
	var store execution.Store
	load := func(placements map[string][]string) (*engine.Engine, error) {
		t.Helper()
		invoke["placements"] = placements
		a, err := authz.Load(ctx, writeJSON(t, dir, "policy.json", policy), logger)
		require.NoError(t, err)
		store, err = execution.NewPostgresStore(db)
		require.NoError(t, err)
		config := writeJSON(t, dir, "manager.json", settings)

		return engine.Load(ctx, config, db, store, a, logger)
	}
	full := map[string][]string{"task-v1": {"worker-1"}, "task-v2": {"worker-1"}}
	// Empty templates must reject any selectable output, including an
	// older grant in an otherwise compute-only deployment.
	_, err := load(full)
	require.ErrorIs(t, err, engine.ErrConfig)
	settings["deploymentFile"] = "deployment.json"
	e, err := load(full)
	require.NoError(t, err)
	key := old.Trigger.Key
	var generation int64
	activate := func(s execution.Snapshot, save bool, want error) {
		t.Helper()
		registry := e.Operations().Registry
		if save {
			draft, err := registry.Save(ctx, key, generation, s)
			require.NoError(t, err)
			generation = draft.Generation
		}
		st, err := registry.Activate(ctx, key, generation, s.Trigger.Revision)
		require.ErrorIs(t, err, want)
		generation = st.Generation
		if want == nil {
			require.Equal(t, execution.ActivationReady, st.Activation)
			require.Equal(t, s.Trigger.Revision, st.ActiveRevision)
		} else {
			require.Equal(t, execution.ActivationFailed, st.Activation)
			require.Equal(t, next.Trigger.Revision, st.ActiveRevision)
		}
	}
	// Keep intended occurrences beyond PostgreSQL's real resume cutoff.
	at := time.Date(time.Now().UTC().Year()+1, 1, 1, 8, 0, 0, 0, time.UTC)
	var scheduleGeneration int64
	tick := func(s execution.Snapshot) execution.RunID {
		t.Helper()
		a := e.Operations().Authority
		user, err := a.Authenticate(ctx, actor)
		require.NoError(t, err)
		bg, err := a.Background(ctx, tenantID)
		require.NoError(t, err)
		scheduler, err := execution.NewScheduler(db, a)
		require.NoError(t, err)
		cfg := execution.Schedule{
			Key: key, ID: "daily", Revision: s.Trigger.Revision, Actor: actor,
			Principal: principal, Zone: "UTC", Cron: "0 8 * * *", Policy: execution.CatchUpOnce,
		}
		st, err := scheduler.Save(user, cfg, scheduleGeneration, at.Add(-time.Minute))
		require.NoError(t, err)
		scheduleGeneration = st.Generation
		batch, err := scheduler.Tick(bg, tenantID, 1, at.Add(5*time.Minute))
		require.NoError(t, err)
		require.Len(t, batch.Accepted, 1)
		at = at.Add(24 * time.Hour)

		return batch.Accepted[0]
	}

	dispatch := func(expected map[execution.RunID]execution.Snapshot) {
		t.Helper()
		claims, err := store.Claim(ctx, tenantID, len(expected), time.Minute)
		require.NoError(t, err)
		require.Len(t, claims, len(expected))
		for _, c := range claims {
			require.NoError(t, e.Runner().Dispatcher().Dispatch(ctx, c))
			run, err := store.Get(ctx, c.RunID)
			require.NoError(t, err)
			require.Equal(t, execution.Succeeded, run.State)
			want := expected[c.RunID]
			require.Equal(t, want.Trigger.Revision, run.Revision)
			require.Equal(t, want.TaskID, run.TaskID)
			require.Equal(t, want.Function.Digest, run.Digest)
			delete(expected, c.RunID)
		}
		require.Empty(t, expected)
	}

	activate(old, true, nil)
	first := tick(old)
	activate(next, true, nil)
	// Leaving the old deployment in place without its policy grant or
	// without any matching route must fail before exposing the registry.
	for _, bad := range []map[string][]string{
		{"task-v2": {"worker-1"}},
		{"task-v1": {"missing"}, "task-v2": {"worker-1"}},
		{"task-v1": {"other-worker"}, "task-v2": {"worker-1"}},
	} {
		_, err = load(bad)
		require.ErrorIs(t, err, engine.ErrConfig)
	}
	// A reachable, warm but forbidden worker cannot prove readiness.
	e, err = load(map[string][]string{"task-v1": {"offline"}, "task-v2": {"worker-1"}})
	require.NoError(t, err)
	activate(old, false, execution.ErrNotReady)
	_, err = e.Runner().Registry().PrepareAtom(ctx, old)
	require.ErrorIs(t, err, execution.ErrNotReady)

	paused, err := e.Runner().Registry().SetLifecycle(ctx, key, generation, execution.Paused)
	require.NoError(t, err)
	e, err = load(map[string][]string{"task-v1": {"worker-1"}, "task-v2": {"offline"}})
	require.NoError(t, err)
	_, err = e.Runner().Registry().SetLifecycle(ctx, key, paused.Generation, execution.Active)
	require.ErrorIs(t, err, execution.ErrNotReady)
	e, err = load(full)
	require.NoError(t, err)
	active, err := e.Runner().Registry().SetLifecycle(ctx, key, paused.Generation, execution.Active)
	require.NoError(t, err)
	generation = active.Generation
	dispatch(map[execution.RunID]execution.Snapshot{first: old})
	second := tick(next)
	activate(old, false, nil)
	third := tick(old)
	dispatch(map[execution.RunID]execution.Snapshot{second: next, third: old})

	// Withdraw v1 from both files. A queued v1 occurrence loses its grant,
	// and a previously verified v1 can no longer be published.
	revoked := tick(old)
	activate(next, false, nil)
	require.NoError(t, os.Rename(filepath.Join(dir, "only-v2.json"), filepath.Join(dir, "deployment.json")))
	e, err = load(map[string][]string{"task-v2": {"worker-1"}})
	require.NoError(t, err)
	activate(old, false, execution.ErrUnapproved)
	claims, err := store.Claim(ctx, tenantID, 1, time.Minute)
	require.NoError(t, err)
	require.Len(t, claims, 1)
	require.ErrorIs(t, e.Runner().Dispatcher().Dispatch(ctx, claims[0]), execution.ErrUnapproved)
	run, err := store.Get(ctx, revoked)
	require.NoError(t, err)
	require.Equal(t, execution.Failed, run.State)
	require.Equal(t, "denied", run.Reason)
}

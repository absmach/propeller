package authz_test

import (
	"context"
	"encoding/json/jsontext"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
)

// Only the registry approval and worker readiness are synthetic. Use the
// real scheduler and PostgreSQL transaction to distinguish gaps from retries.
type scheduleBinding struct {
	execution.Approval
}

func (b scheduleBinding) Lookup(_ context.Context, k execution.Key, version string) (execution.Approval, error) {
	if b.Key != k || b.Function.ID != version {
		return execution.Approval{}, execution.ErrUnapproved
	}

	return b.Approval, nil
}

func (b scheduleBinding) Check(_ context.Context, tenant, task string, fn execution.FunctionVersion) (execution.Confirmation, error) {
	return execution.Confirmation{
		Ready: tenant == b.Tenant && task == b.TaskID, TaskID: task,
		Digest: fn.Digest, Export: fn.Export, InterfaceVersion: fn.InterfaceVersion, Pool: fn.Pool,
	}, nil
}

func scheduleFixture(t *testing.T, f *fixture) (*execution.Scheduler, execution.Schedule) {
	t.Helper()
	dsn := os.Getenv("PROPELLER_EXECUTION_TEST_DSN")
	if dsn == "" {
		t.Skip("set PROPELLER_EXECUTION_TEST_DSN for scheduler integration tests")
	}
	ctx := t.Context()
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	schema := "authz_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	cfg.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := db.ExecContext(cleanup, "DROP SCHEMA "+schema+" CASCADE")
		require.NoError(t, err)
	})
	require.NoError(t, execution.Migrate(ctx, db))

	raw, err := os.ReadFile("../example.json")
	require.NoError(t, err)
	s, err := execution.DecodeSnapshot(raw)
	require.NoError(t, err)
	run := f.run()
	s.TaskID = run.TaskID
	s.Trigger.Key = execution.Key{Tenant: run.Tenant, TriggerID: run.TriggerID}
	s.Trigger.Source = execution.Source{Type: "schedule", Binding: "daily"}
	s.Trigger.RunAs = run.Principal
	s.Trigger.OnTrue = &run.Action.Action
	s.Trigger.Filter = nil
	s.Trigger.Inputs["reading"] = execution.Mapping{Value: jsontext.Value("97")}
	b := scheduleBinding{
		Key: s.Trigger.Key, Source: s.Trigger.Source, TaskID: run.TaskID, RunAs: run.Principal,
		Function: s.Function, Actions: []execution.Action{run.Action.Action},
	}
	reg, err := execution.NewPostgresRegistry(db, b, b)
	require.NoError(t, err)
	saved, err := reg.Save(ctx, s.Trigger.Key, 0, s)
	require.NoError(t, err)
	_, err = reg.Activate(ctx, s.Trigger.Key, saved.Generation, s.Trigger.Revision)
	require.NoError(t, err)
	scheduler, err := execution.NewScheduler(db, f.Authority)
	require.NoError(t, err)

	return scheduler, execution.Schedule{
		Key: s.Trigger.Key, ID: "daily", Revision: s.Trigger.Revision, Actor: run.Actor,
		Principal: run.Principal, Zone: "UTC", Cron: "0 8 * * *", Policy: execution.CatchUpOnce,
	}
}

func TestScheduleAuthorizationRecovery(t *testing.T) {
	t.Parallel()
	f := setup(t)
	s, cfg := scheduleFixture(t, f)
	user, err := f.Authenticate(t.Context(), "user-token")
	require.NoError(t, err)
	bg, err := f.Background(t.Context(), cfg.Tenant)
	require.NoError(t, err)
	at := time.Date(2027, 1, 2, 8, 0, 0, 0, time.UTC)
	_, err = s.Save(user, cfg, 0, at.Add(-time.Minute))
	require.NoError(t, err)

	response := `{"errors":[{"message":"temporary failure"}],"data":null}`
	f.roles.Store(&response)
	batch, err := s.Tick(bg, cfg.Tenant, 1, at)
	require.ErrorIs(t, err, execution.ErrNotReady)
	require.Equal(t, 1, batch.Deferred)
	require.Zero(t, batch.Gaps)
	require.Empty(t, batch.Accepted)
	f.roles.Store(nil)
	batch, err = s.Tick(bg, cfg.Tenant, 1, at.Add(10*time.Second))
	require.NoError(t, err)
	require.Len(t, batch.Accepted, 1)
	require.Zero(t, batch.Gaps)

	at = at.Add(24 * time.Hour)
	f.runnerStatus.Store(http.StatusUnauthorized)
	batch, err = s.Tick(bg, cfg.Tenant, 1, at)
	require.NoError(t, err)
	require.Equal(t, 1, batch.Denied)
	require.Equal(t, 1, batch.Gaps)
	require.Zero(t, batch.Deferred)
	require.Empty(t, batch.Accepted)
	f.runnerStatus.Store(0)
	batch, err = s.Tick(bg, cfg.Tenant, 1, at.Add(10*time.Second))
	require.NoError(t, err)
	require.Zero(t, batch.Selected)
	require.Empty(t, batch.Accepted)
}

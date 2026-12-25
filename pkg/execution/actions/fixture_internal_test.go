package actions

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
)

type fixture struct {
	Tenant  string `json:"tenant"`
	Rule    string `json:"rule"`
	Foreign string `json:"foreign"`
	State   string `json:"state"`
	Actor   string `json:"actor"`
	Runner  string `json:"runner"`
	URL     string `json:"url"`

	dir       string
	authority *authz.Authority
}

type setup struct {
	execution.Approval

	store     execution.Store
	registry  execution.Registry
	config    config
	authority *authz.Authority
	actor     string
}

func (s *setup) Lookup(_ context.Context, k execution.Key, version string) (execution.Approval, error) {
	if k != s.Key || version != s.Function.ID {
		return execution.Approval{}, execution.ErrUnapproved
	}

	return s.Approval, nil
}

func (s *setup) Check(_ context.Context, tenant, task string, fn execution.FunctionVersion) (execution.Confirmation, error) {
	return execution.Confirmation{
		Ready: tenant == s.Tenant && task == s.TaskID, TaskID: task,
		Digest: fn.Digest, Export: fn.Export, InterfaceVersion: fn.InterfaceVersion, Pool: fn.Pool,
	}, nil
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)

	return raw
}

func example(t *testing.T) config {
	t.Helper()
	var cfg config
	require.NoError(t, json.Unmarshal(readFile(t, "testdata/templates.json"), &cfg, json.RejectUnknownMembers(true)))

	return cfg
}

// Each writer gets its own execution ledger, including during a handoff.
func (f *fixture) setup(t *testing.T) *setup {
	t.Helper()
	dsn := os.Getenv("PROPELLER_EXECUTION_TEST_DSN")
	if dsn == "" {
		t.Skip("requires isolated execution database")
	}
	ctx := t.Context()
	pg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	schema := "actions_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	pg.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*pg)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_, err := db.ExecContext(cleanup, "DROP SCHEMA "+schema+" CASCADE")
		require.NoError(t, err)
	})
	require.NoError(t, execution.Migrate(ctx, db))
	snap, err := execution.DecodeSnapshot(readFile(t, "../example.json"))
	require.NoError(t, err)
	snap.Trigger.Tenant = f.Tenant
	snap.Trigger.RunAs = f.Runner
	snap.Trigger.Revision = 1
	snap.TaskID = "compute"
	s := &setup{
		Key: snap.Trigger.Key, RunAs: f.Runner, Source: snap.Trigger.Source, Function: snap.Function, TaskID: snap.TaskID,
		Actions: []execution.Action{*snap.Trigger.OnTrue},
		Fields:  map[string]execution.ValueType{"event.temperature": execution.F64, "event.unit": execution.String},
		config:  example(t), authority: f.authority, actor: f.Actor,
	}
	s.config.Templates[0].Tenant = f.Tenant
	s.config.Templates[0].RunAs = f.Runner
	s.config.Policies[0].Tenant = f.Tenant
	s.config.Policies[0].Rule = f.Rule
	s.store, err = execution.NewPostgresStore(db)
	require.NoError(t, err)
	s.registry, err = execution.NewPostgresRegistry(db, s, s)
	require.NoError(t, err)
	st, err := s.registry.Save(ctx, s.Key, 0, snap)
	require.NoError(t, err)
	_, err = s.registry.Activate(ctx, s.Key, st.Generation, 1)
	require.NoError(t, err)

	return s
}

func (s *setup) load(t *testing.T, extra ...Registration) *Executor {
	t.Helper()
	path := filepath.Join(t.TempDir(), "templates.json")
	require.NoError(t, os.WriteFile(path, literal(s.config), 0o600))
	e, err := Load(path, s.store, s.registry, s, s.authority, extra...)
	require.NoError(t, err)

	return e
}

func (s *setup) input(event string) execution.Input {
	return execution.Input{
		Tenant: s.Tenant, Actor: s.actor, EventID: event, Source: s.Source, EventTime: time.Unix(1700000000, 0),
		Payload: jsontext.Value(`{"unit":"C","temperature":97,"url":"https://untrusted.invalid","model":"Rejected"}`),
	}
}

func (s *setup) claim(t *testing.T, stage execution.Stage) execution.Claim {
	t.Helper()
	var batch []execution.Claim
	require.Eventually(t, func() bool {
		var err error
		batch, err = s.store.Claim(t.Context(), s.Tenant, 1, time.Minute)

		return err == nil && len(batch) == 1
	}, 4*time.Second, 10*time.Millisecond)
	require.Equal(t, stage, batch[0].Stage)

	return batch[0]
}

func (s *setup) pending(t *testing.T, event string) execution.Claim {
	t.Helper()
	ctx := t.Context()
	r, err := s.store.Accept(ctx, s.input(event), []string{s.TriggerID})
	require.NoError(t, err)
	require.False(t, r.Duplicate)
	require.Len(t, r.Runs, 1)
	c := s.claim(t, execution.Compute)
	worker := execution.Assignment{TaskID: s.TaskID, WorkerID: "worker", Digest: s.Function.Digest}
	require.NoError(t, s.store.Assign(ctx, c.Token, worker))
	if event == "malformed" {
		for _, bad := range []string{`{"url":"https://untrusted.invalid","secret":"ignored"}`, `"true"`, `1`, `[true]`, `true false`} {
			require.ErrorIs(t, s.store.Complete(ctx, c.Token, worker, jsontext.Value(bad)), execution.ErrInvalid)
		}
		run, err := s.store.Get(ctx, c.RunID)
		require.NoError(t, err)
		require.Nil(t, run.Action)
	}
	require.NoError(t, s.store.Complete(ctx, c.Token, worker, jsontext.Value("true")))
	c = s.claim(t, execution.Apply)
	s.check(t, c, execution.Applying, execution.ActionPending)

	return c
}

func (s *setup) check(t *testing.T, c execution.Claim, state execution.RunState, effect execution.ActionState) execution.Run {
	t.Helper()
	run, err := s.store.Get(t.Context(), c.RunID)
	require.NoError(t, err)
	require.Equal(t, state, run.State)
	require.Equal(t, c.Generation, run.Generation)
	require.NotNil(t, run.Action)
	require.NotEqual(t, uuid.Nil, run.Action.Key)
	require.Equal(t, effect, run.Action.State)

	return run
}

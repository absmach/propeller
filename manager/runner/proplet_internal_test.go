//go:build cgo

package runner

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/dispatch"
	"github.com/bytecodealliance/wasmtime-go/v48"
	"github.com/stretchr/testify/require"
)

// VersionDeployment shares the isolated database and Proplet fixtures with
// the external test, which imports the production Manager engine.
func VersionDeployment(t *testing.T, dir, tenantID, principal string) (db *sql.DB, v1, v2 execution.Snapshot) {
	t.Helper()
	bin := os.Getenv("PROPELLER_EXECUTION_TEST_PROPLET")
	if bin == "" {
		t.Skip("set PROPELLER_EXECUTION_TEST_PROPLET to a local Proplet binary")
	}
	bin, err := filepath.Abs(bin)
	require.NoError(t, err)
	db = database(t)
	wat, err := os.ReadFile("../../tools/ci/evaluate/evaluate.wat")
	require.NoError(t, err)
	first, err := wasmtime.Wat2Wasm(string(wat))
	require.NoError(t, err)
	second, err := wasmtime.Wat2Wasm(strings.Replace(string(wat), "f64.gt", "f64.lt", 1))
	require.NoError(t, err)
	cfg, client := fixture(t, dir, first)
	dep := &cfg.Tenants[0]
	dep.ID = tenantID
	runProplet(t, bin, dir, client, cfg)
	offline := dep.Workers[0]
	offline.ID, offline.Address, offline.PeerSHA256 = "offline", "127.0.0.1:1", strings.Repeat("ab", 32)
	other := offline
	other.ID, other.Pool, other.PeerSHA256 = "other-worker", "other-pool", strings.Repeat("cd", 32)
	dep.Workers = append(dep.Workers, offline, other)
	old := dep.Approvals[0]
	old.Source = execution.Source{Type: "schedule", Binding: "daily"}
	old.TaskID, old.Function.ID, old.RunAs, old.Actions = "task-v1", "version-1", principal, []execution.Action{}
	next := old
	next.TaskID, next.Function.ID = "task-v2", "version-2"
	next.ArtifactFile = write(t, dir, "next.wasm", second)
	next.Function.Digest = fmt.Sprintf("sha256:%x", sha256.Sum256(second))
	dep.Approvals = []grant{next}
	require.NoError(t, os.Rename(save(t, dir, cfg), filepath.Join(dir, "only-v2.json")))
	withAction := old
	withAction.Actions = []execution.Action{{ActionTemplate: "notify-v1", OutputID: "notice"}}
	dep.Approvals = []grant{withAction, next}
	require.NoError(t, os.Rename(save(t, dir, cfg), filepath.Join(dir, "with-action.json")))
	dep.Approvals = []grant{old, next}
	save(t, dir, cfg)
	snapshot := func(g grant, revision int64) execution.Snapshot {
		return execution.Snapshot{TaskID: g.TaskID, Function: g.Function, Trigger: execution.Trigger{
			Tenant: tenantID, TriggerID: g.TriggerID, FunctionVersion: g.Function.ID, Revision: revision,
			Source: g.Source, RunAs: principal, Inputs: map[string]execution.Mapping{
				"reading": {Value: []byte("2")}, "limit": {Value: []byte("1")},
			},
		}}
	}

	return db, snapshot(old, 1), snapshot(next, 2)
}

func TestProplet(t *testing.T) {
	t.Parallel()
	bin := os.Getenv("PROPELLER_EXECUTION_TEST_PROPLET")
	if bin == "" {
		t.Skip("set PROPELLER_EXECUTION_TEST_PROPLET to a local Proplet binary")
	}
	bin, err := filepath.Abs(bin)
	require.NoError(t, err)
	db, dir := database(t), t.TempDir()
	store, err := execution.NewPostgresStore(db)
	require.NoError(t, err)
	wat, err := os.ReadFile("../../tools/ci/evaluate/evaluate.wat")
	require.NoError(t, err)
	data, err := wasmtime.Wat2Wasm(string(wat))
	require.NoError(t, err)
	cfg, client := fixture(t, dir, data)
	runProplet(t, bin, dir, client, cfg)
	w := &cfg.Tenants[0].Workers[0]

	var checks, actions atomic.Int32
	authorize := func(_ context.Context, run execution.Run, worker string) error {
		if run.Actor != "origin" || run.Principal != "principal" || run.Tenant != "tenant-a" || worker != w.ID {
			return execution.ErrUnapproved
		}
		checks.Add(1)

		return nil
	}
	apply := func(ctx context.Context, c execution.Claim) error {
		actions.Add(1)
		work, err := store.Work(ctx, c.Token)
		if err != nil {
			return err
		}
		if c.Stage != execution.Apply || string(work.Result) != "true" || work.Action == nil {
			return execution.ErrInvalid
		}
		if err := store.BeginAction(ctx, c.Token, work.Action.Key); err != nil {
			return err
		}

		return store.FinishAction(ctx, c.Token, work.Action.Key, execution.Confirmed)
	}
	r, err := New(db, store, save(t, dir, cfg), authorize, apply)
	require.NoError(t, err)
	write(t, dir, "code.wasm", []byte("replaced after construction"))
	_, known := r.Dispatcher().ReadyWorkers("tenant-a")
	require.False(t, known)
	s := publish(t, r.Registry(), cfg)
	ready, known := r.Dispatcher().ReadyWorkers("tenant-a")
	require.True(t, known)
	require.EqualValues(t, 1, ready)
	_, known = r.Dispatcher().ReadyWorkers("foreign")
	require.False(t, known)
	id := accept(t, store, s, "event")
	stop := start(t, r)
	completed := waitFor(t, store, id, execution.Succeeded)
	require.Equal(t, id, accept(t, store, s, "event"))
	stop()
	require.Equal(t, execution.ActionConfirmed, completed.Action.State)
	// Before placement, after readiness and after opening the invocation connection.
	require.Equal(t, int32(3), checks.Load())
	require.Equal(t, int32(1), actions.Load())
	attempts, err := store.Attempts(t.Context(), id, 0, execution.MaxBatch)
	require.NoError(t, err)
	require.Len(t, attempts, 2)
	require.Equal(t, w.ID, attempts[0].WorkerID)
	require.Equal(t, execution.Apply, attempts[1].Stage)
	_, err = store.Claim(t.Context(), s.Trigger.Tenant, 1, time.Minute)
	require.ErrorIs(t, err, execution.ErrStopped)
}

// Only one disposable Wasmtime process per package, including cold compilation.
var propletProcess sync.Mutex

func runProplet(t *testing.T, bin, dir, client string, cfg config) {
	t.Helper()
	propletProcess.Lock()
	t.Cleanup(propletProcess.Unlock)
	for range 3 {
		if startProplet(t, bin, dir, client, cfg) {
			return
		}
	}
	t.Fatal("Proplet could not bind a free loopback port")
}

// The child binds its own socket. Retry only an explicit bind collision
// between closing the reservation and startup, never a failed activation.
func startProplet(t *testing.T, bin, dir, client string, cfg config) bool {
	t.Helper()
	tenantID := cfg.Tenants[0].ID
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	w := &cfg.Tenants[0].Workers[0]
	w.Address = ln.Addr().String()

	var stderr strings.Builder
	cmd := exec.CommandContext(t.Context(), bin)
	cmd.Dir = dir
	cmd.Stderr = &stderr
	cmd.Env = []string{
		"TOKIO_WORKER_THREADS=2", "RAYON_NUM_THREADS=2",
		"PROPLET_TENANT_ID=ordinary", "PROPLET_ENTITY_ID=" + w.ID, "PROPLET_CHANNEL_ID=ordinary",
		"PROPLET_API_KEY=unused", "PROPLET_MQTT_ADDRESS=tcp://127.0.0.1:1", "PROPLET_TEE_ENABLED=false",
		"PROPLET_METRICS_ENABLED=false", "PROPLET_ENABLE_MONITORING=false",
		"PROPLET_EXECUTION_LISTEN=" + w.Address, "PROPLET_EXECUTION_POOL=" + w.Pool,
		"PROPLET_EXECUTION_TENANT=" + tenantID, "PROPLET_EXECUTION_CA=ca.pem",
		"PROPLET_EXECUTION_CERT=worker.pem", "PROPLET_EXECUTION_KEY=worker.key",
		"PROPLET_EXECUTION_MANAGER_SHA256=" + client,
	}
	require.NoError(t, ln.Close())
	require.NoError(t, cmd.Start())
	done := make(chan struct{})
	var exitErr error
	go func() {
		exitErr = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })

	// A bare TCP accept can come from a different process. Confirm a v1
	// response over pinned mTLS without warming either deployment under test.
	worker, err := w.worker(dir, tenantID)
	require.NoError(t, err)
	fleet, err := dispatch.NewFleet([]dispatch.Worker{worker}, artifacts{}.open)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-done:
			if strings.Contains(stderr.String(), fmt.Sprintf("(os error %d)", syscall.EADDRINUSE)) {
				return false
			}
			t.Fatalf("Proplet exited during startup: %v", exitErr)
		case <-ctx.Done():
			t.Fatalf("Proplet did not answer the authenticated startup probe: %v", err)
		case <-tick.C:
			err = fleet.Release(ctx, tenantID, w.ID, "startup-probe", cfg.Tenants[0].Approvals[0].Function)
			if err == nil {
				return true
			}
		}
	}
}

func TestInterruptAfterGrantWithdrawal(t *testing.T) {
	t.Parallel()
	bin := os.Getenv("PROPELLER_EXECUTION_TEST_PROPLET")
	if bin == "" {
		t.Skip("set PROPELLER_EXECUTION_TEST_PROPLET to a local Proplet binary")
	}
	bin, err := filepath.Abs(bin)
	require.NoError(t, err)
	ctx, db, dir := t.Context(), database(t), t.TempDir()
	store, err := execution.NewPostgresStore(db)
	require.NoError(t, err)
	wat, err := os.ReadFile("../../tools/ci/evaluate/evaluate.wat")
	require.NoError(t, err)
	loop := strings.Replace(string(wat), "(f64.gt (local.get $reading) (local.get $limit))", "(loop $l (br $l)) i32.const 1", 1)
	data, err := wasmtime.Wat2Wasm(loop)
	require.NoError(t, err)
	cfg, client := fixture(t, dir, data)
	runProplet(t, bin, dir, client, cfg)
	allow := func(context.Context, execution.Run, string) error { return nil }
	r, err := New(db, store, save(t, dir, cfg), allow, refuse)
	require.NoError(t, err)
	s := publish(t, r.Registry(), cfg)
	id := accept(t, store, s, "running")
	batch, err := store.Claim(ctx, id.Tenant, 1, time.Minute)
	require.NoError(t, err)
	require.Len(t, batch, 1)
	done := make(chan error, 1)
	go func() { done <- r.Dispatcher().Dispatch(ctx, batch[0]) }()
	require.Eventually(t, func() bool {
		attempts, err := store.Attempts(ctx, id, 0, 1)

		return err == nil && len(attempts) == 1 && attempts[0].DispatchedAt != nil
	}, 5*time.Second, 10*time.Millisecond)
	// Allow the authenticated invocation to reach the worker after the
	// dispatch intent commits, as in the protocol cancellation test.
	time.Sleep(150 * time.Millisecond)
	cfg.Tenants[0].Approvals[0].Actions = nil
	restart, err := New(db, store, save(t, dir, cfg), deny, refuse)
	require.NoError(t, err)
	require.NoError(t, restart.Dispatcher().Cancel(ctx, id, batch[0].Generation))
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Fatal("withdrawal did not interrupt computation before its two-second deadline")
	}
	run, err := store.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, execution.Canceled, run.State)
	require.Nil(t, run.Action)
}

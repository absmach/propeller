//go:build cgo

package runner

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/bytecodealliance/wasmtime-go/v48"
	"github.com/stretchr/testify/require"
)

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
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	w := &cfg.Tenants[0].Workers[0]
	w.Address = ln.Addr().String()
	require.NoError(t, ln.Close())

	cmd := exec.CommandContext(t.Context(), bin)
	cmd.Dir = dir
	cmd.Env = []string{
		"PROPLET_TENANT_ID=ordinary", "PROPLET_ENTITY_ID=" + w.ID, "PROPLET_CHANNEL_ID=ordinary",
		"PROPLET_API_KEY=unused", "PROPLET_MQTT_ADDRESS=tcp://127.0.0.1:1", "PROPLET_TEE_ENABLED=false",
		"PROPLET_METRICS_ENABLED=false", "PROPLET_ENABLE_MONITORING=false",
		"PROPLET_EXECUTION_LISTEN=" + w.Address, "PROPLET_EXECUTION_POOL=" + w.Pool,
		"PROPLET_EXECUTION_TENANT=" + cfg.Tenants[0].ID, "PROPLET_EXECUTION_CA=ca.pem",
		"PROPLET_EXECUTION_CERT=worker.pem", "PROPLET_EXECUTION_KEY=worker.key",
		"PROPLET_EXECUTION_MANAGER_SHA256=" + client,
	}
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	require.Eventually(t, func() bool {
		conn, err := net.DialTimeout("tcp", w.Address, 100*time.Millisecond)
		if err != nil {
			return false
		}
		_ = conn.Close()

		return true
	}, 10*time.Second, 25*time.Millisecond)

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
	s := publish(t, r.Registry(), cfg)
	id := accept(t, store, s, "event")
	stop := start(t, r)
	completed := waitFor(t, store, id, execution.Succeeded)
	require.Equal(t, id, accept(t, store, s, "event"))
	stop()
	require.Equal(t, execution.ActionConfirmed, completed.Action.State)
	require.Equal(t, int32(2), checks.Load())
	require.Equal(t, int32(1), actions.Load())
	attempts, err := store.Attempts(t.Context(), id, 0, execution.MaxBatch)
	require.NoError(t, err)
	require.Len(t, attempts, 2)
	require.Equal(t, w.ID, attempts[0].WorkerID)
	require.Equal(t, execution.Apply, attempts[1].Stage)
	_, err = store.Claim(t.Context(), s.Trigger.Tenant, 1, time.Minute)
	require.ErrorIs(t, err, execution.ErrStopped)
}

//go:build cgo

package dispatch

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/bytecodealliance/wasmtime-go/v48"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// This opt-in test starts the actual Proplet twice, in an isolated directory.
// No broker, deployment, shared trust material or application writes.
func TestProplet(t *testing.T) {
	t.Parallel()
	bin := os.Getenv("PROPELLER_EXECUTION_TEST_PROPLET")
	if bin == "" {
		t.Skip("set PROPELLER_EXECUTION_TEST_PROPLET to a locally built Proplet")
	}
	bin, err := filepath.Abs(bin)
	require.NoError(t, err)
	i := authority(t)
	w, server := i.pair(t, "worker-a")
	dir := t.TempDir()
	write := func(name, typ string, der []byte) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600))

		return path
	}
	key, err := x509.MarshalPKCS8PrivateKey(server.PrivateKey)
	require.NoError(t, err)
	caFile := write("ca.pem", "CERTIFICATE", i.ca.Raw)
	certFile := write("worker.pem", "CERTIFICATE", server.Certificate[0])
	keyFile := write("worker.key", "PRIVATE KEY", key)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	w.Address = ln.Addr().String()
	require.NoError(t, ln.Close())
	start := func() func() {
		cmd := exec.CommandContext(t.Context(), bin)
		cmd.Dir = dir
		cmd.Env = []string{
			"PROPLET_TENANT_ID=ordinary", "PROPLET_ENTITY_ID=" + w.ID, "PROPLET_CHANNEL_ID=ordinary",
			"PROPLET_API_KEY=unused", "PROPLET_MQTT_ADDRESS=tcp://127.0.0.1:1", "PROPLET_TEE_ENABLED=false",
			"PROPLET_METRICS_ENABLED=false", "PROPLET_ENABLE_MONITORING=false",
			"PROPLET_EXECUTION_LISTEN=" + w.Address, "PROPLET_EXECUTION_POOL=" + w.Pool,
			"PROPLET_EXECUTION_TENANT=" + w.Tenant, "PROPLET_EXECUTION_CA=" + caFile,
			"PROPLET_EXECUTION_CERT=" + certFile, "PROPLET_EXECUTION_KEY=" + keyFile,
			fmt.Sprintf("PROPLET_EXECUTION_MANAGER_SHA256=%x", sha256.Sum256(w.Certificate.Certificate[0])),
		}
		require.NoError(t, cmd.Start())
		stop := sync.OnceFunc(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		t.Cleanup(stop)
		require.Eventually(t, func() bool {
			conn, err := net.DialTimeout("tcp", w.Address, 100*time.Millisecond)
			if err != nil {
				return false
			}
			_ = conn.Close()

			return true
		}, 10*time.Second, 25*time.Millisecond)

		return stop
	}
	raw, err := os.ReadFile("../../../tools/ci/evaluate/evaluate.wat")
	require.NoError(t, err)
	wasm, err := wasmtime.Wat2Wasm(string(raw))
	require.NoError(t, err)
	dep := fixture(t).Request.Deployment
	dep.Function.Digest = fmt.Sprintf("sha256:%x", sha256.Sum256(wasm))
	f, err := NewFleet([]Worker{w}, artifact(wasm))
	require.NoError(t, err)
	ctx, done := context.WithTimeout(t.Context(), 30*time.Second)
	defer done()
	wrong := w
	wrong.Certificate = i.leaf(t, x509.ExtKeyUsageClientAuth)
	for range 2 {
		stop := start()
		_, _, err := wrong.exchange(ctx, wrong.request(check, dep, nil), nil)
		require.ErrorIs(t, err, execution.ErrNotReady)
		unknown := w.request(check, dep, nil)
		unknown.Version++
		_, _, err = w.exchange(ctx, unknown, nil)
		require.ErrorIs(t, err, ErrIncompatible)
		resp, _, err := w.exchange(ctx, w.request(check, dep, nil), nil)
		require.NoError(t, err)
		require.Equal(t, missingCode, resp.Status)
		resp, _, err = w.exchange(ctx, w.request(load, dep, nil), []byte("corrupt"))
		require.NoError(t, err)
		require.Equal(t, "digest_mismatch", resp.Status)
		observed, err := f.Check(ctx, dep.Tenant, dep.TaskID, dep.Function)
		require.NoError(t, err)
		require.True(t, observed.Ready)
		require.Equal(t, dep.Function.Digest, observed.Digest)
		other := dep
		other.Function.ID = "different-version"
		_, err = f.Check(ctx, other.Tenant, other.TaskID, other.Function)
		require.ErrorIs(t, err, execution.ErrMismatch)
		exerciseRelease(t, ctx, f, w, wrong, dep)
		a := attempt{RunID: uuid.NewString(), AttemptID: uuid.NewString(), Generation: 1, BudgetMS: 2000, ExpiresAtMS: time.Now().Add(2 * time.Second).UnixMilli(), TraceID: "test"}
		resp, result, err := w.exchange(ctx, w.request(invoke, dep, &a), []byte(`[{"name":"reading","type":"f64","value":97},{"name":"limit","type":"f64","value":90}]`))
		require.NoError(t, err)
		require.Equal(t, "completed", resp.Status)
		require.Equal(t, "true", string(result))
		cancelProplet(t, ctx, w, dep, string(raw))
		stop()
	}
}

// Attempt cancellation must use a different connection from the running call.
func cancelProplet(t *testing.T, ctx context.Context, w Worker, dep deployment, wat string) {
	t.Helper()
	looping := strings.Replace(wat, "(f64.gt (local.get $reading) (local.get $limit))", "(loop $l (br $l)) i32.const 1", 1)
	wasm, err := wasmtime.Wat2Wasm(looping)
	require.NoError(t, err)
	dep.TaskID = "loop-task"
	dep.Function.ID = "loop-v1"
	dep.Function.Digest = fmt.Sprintf("sha256:%x", sha256.Sum256(wasm))
	resp, _, err := w.exchange(ctx, w.request(load, dep, nil), wasm)
	require.NoError(t, err)
	require.Equal(t, "ready", resp.Status)
	a := attempt{RunID: uuid.NewString(), AttemptID: uuid.NewString(), Generation: 2, BudgetMS: 2000, ExpiresAtMS: time.Now().Add(2 * time.Second).UnixMilli(), TraceID: "cancel"}
	result := make(chan string, 1)
	go func() {
		r, _, _ := w.exchange(ctx, w.request(invoke, dep, &a), []byte(`[{"name":"reading","type":"f64","value":97},{"name":"limit","type":"f64","value":90}]`))
		result <- r.Status
	}()
	require.Eventually(t, func() bool {
		r, _, err := w.exchange(ctx, w.request(cancel, dep, &a), nil)

		return err == nil && r.Status == "cancelled"
	}, time.Second, 20*time.Millisecond)
	require.Equal(t, "cancelled", <-result)
}

// The tenant has one reviewed binding already. Fill its remaining slots, then
// make room for a newer task without restarting the worker or changing its limits.
func exerciseRelease(t *testing.T, ctx context.Context, f *Fleet, w, wrong Worker, dep deployment) {
	t.Helper()
	for i := 2; i <= 16; i++ {
		_, err := f.Check(ctx, w.Tenant, fmt.Sprintf("task-%d", i), dep.Function)
		require.NoError(t, err)
	}
	_, err := f.Check(ctx, w.Tenant, "task-17", dep.Function)
	require.ErrorIs(t, err, execution.ErrNotReady)

	_, _, err = wrong.exchange(ctx, wrong.request(release, dep, nil), nil)
	require.ErrorIs(t, err, execution.ErrNotReady)
	other := dep.Function
	other.ID = "foreign-version"
	require.ErrorIs(t, f.Release(ctx, w.Tenant, w.ID, dep.TaskID, other), execution.ErrMismatch)
	resp, _, err := w.exchange(ctx, w.request(check, dep, nil), nil)
	require.NoError(t, err)
	require.Equal(t, "ready", resp.Status)

	for range 2 {
		require.NoError(t, f.Release(ctx, w.Tenant, w.ID, dep.TaskID, dep.Function))
	}
	resp, _, err = w.exchange(ctx, w.request(check, dep, nil), nil)
	require.NoError(t, err)
	require.Equal(t, missingCode, resp.Status)
	_, err = f.Check(ctx, w.Tenant, "task-17", dep.Function)
	require.NoError(t, err)

	// Reject a changed artifact during recovery, then reload the original
	// manifest for the invocation that follows. Leave a slot for cancellation.
	require.NoError(t, f.Release(ctx, w.Tenant, w.ID, "task-17", dep.Function))
	corrupt, err := NewFleet([]Worker{w}, artifact([]byte("corrupt")))
	require.NoError(t, err)
	_, err = corrupt.Check(ctx, w.Tenant, dep.TaskID, dep.Function)
	require.ErrorIs(t, err, execution.ErrMismatch)
	observed, err := f.Check(ctx, w.Tenant, dep.TaskID, dep.Function)
	require.NoError(t, err)
	require.Equal(t, dep.Function.Digest, observed.Digest)
	require.NoError(t, f.Release(ctx, w.Tenant, w.ID, "task-2", dep.Function))
}

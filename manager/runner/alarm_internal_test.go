//go:build cgo

package runner

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/absmach/propeller/manager/streamsource"
	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/bytecodealliance/wasmtime-go/v48"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
)

// Reuse the runner's short-lived certificates, exact approval format with a
// fixture-owned component. The fixture restarts workers independently of Manager.
func TestAlarmDeployment(t *testing.T) {
	t.Parallel()
	dir := os.Getenv("ALARM_DEPLOYMENT_DIR")
	if dir == "" {
		t.Skip("run tools/ci/test-alarms.sh")
	}
	wat, err := os.ReadFile("../../examples/event-execution/alarms/threshold.wat")
	require.NoError(t, err)
	data, err := wasmtime.Wat2Wasm(string(wat))
	require.NoError(t, err)
	cfg, client := fixture(t, dir, data)
	cfg.Tenants[0].ID = os.Getenv("ALARM_TENANT")
	w := &cfg.Tenants[0].Workers[0]
	w.ID, w.Address = os.Getenv("ALARM_WORKER"), os.Getenv("ALARM_ADDRESS")
	g := &cfg.Tenants[0].Approvals[0]
	g.TriggerID, g.TaskID, g.RunAs = "reading", "compute", os.Getenv("ALARM_RUNNER")
	g.Source = execution.Source{Type: "stream", Binding: "readings", Channel: os.Getenv("ALARM_CHANNEL")}
	g.Fields["event.unit"] = execution.String
	g.Actions = []execution.Action{{ActionTemplate: "open-v1", OutputID: "alarm"}}
	// Allow the test to hold one completed RPC across a real rule edit.
	g.Function.ID = "temperature-v1"
	g.Function.Limits.DeadlineMS = 15000
	write(t, dir, "client.pin", []byte(client))
	save(t, dir, cfg)
}

// No writer, dispatcher or live source is constructed here. The SQL role
// can only read the projected registry for the comparison tenant.
func TestAlarmShadow(t *testing.T) {
	t.Parallel()
	dir := os.Getenv("ALARM_SHADOW_DIR")
	if dir == "" {
		t.Skip("run tools/ci/test-alarms.sh")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	count, err := strconv.Atoi(os.Getenv("ALARM_COUNT"))
	require.NoError(t, err)
	require.Positive(t, count)
	cfg, err := streamsource.Load(filepath.Join(dir, "shadow.json"))
	require.NoError(t, err)
	require.Equal(t, streamsource.Shadow, cfg.Mode)
	a, err := authz.Load(ctx, filepath.Join(dir, "comparison.json"), slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	db, err := sql.Open("pgx", os.Getenv("ALARM_READONLY_DSN"))
	require.NoError(t, err)
	defer db.Close()
	var readOnly bool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT current_setting('transaction_read_only')::boolean").Scan(&readOnly))
	require.True(t, readOnly)
	source, err := streamsource.New(cfg, db, a)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- source.Start(ctx) }()
	var decisions []streamsource.Decision
	for decision := range source.Decisions() {
		decisions = append(decisions, decision)
		if len(decisions) == count {
			cancel()
		}
	}
	require.NoError(t, <-done)
	require.Len(t, decisions, count)
	require.Zero(t, source.Status().Dropped)
	require.Equal(t, cfg.StartOffset+int64(count), source.Status().NextOffset)
	raw, err := json.Marshal(decisions)
	require.NoError(t, err)
	t.Logf("decisions=%s", raw)
}

//nolint:testpackage // Inject conflicting delivery evidence at the private admission boundary.
package atomsource

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type live struct {
	mapping

	t       *testing.T
	dir     string
	db      *sql.DB
	ch      *amqp.Channel
	fixture map[string]string
}

func (l live) file(name string) []byte {
	b, err := os.ReadFile(filepath.Join(l.dir, name))
	require.NoError(l.t, err)

	return b
}

func (l live) write(role, op, model, id string, revision int, values map[string]any, status int) {
	w := map[string]any{"op": op, "model": model}
	if revision != 0 {
		w["expected_revision"] = revision
		w["id"] = id
	}
	if values != nil {
		w["values"] = values
	}
	data, err := json.Marshal(map[string]any{"tenant_id": l.Tenant, "writes": []any{w}})
	require.NoError(l.t, err)
	req, err := http.NewRequestWithContext(l.t.Context(), http.MethodPost, l.fixture["url"]+"/app/write", bytes.NewReader(data))
	require.NoError(l.t, err)
	req.Header.Set("Authorization", "Bearer "+string(l.file(role)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(l.t, err)
	defer resp.Body.Close()
	require.Equal(l.t, status, resp.StatusCode)
}

func (l live) signal(model, kind string) amqp.Delivery {
	var d amqp.Delivery
	require.Eventually(l.t, func() bool {
		for {
			msg, ok, err := l.ch.Get("independent", true)
			if err != nil || !ok {
				return false
			}
			var e event
			if json.Unmarshal(msg.Body, &e) == nil && e.Details.Model == model && e.Name == "app.record."+kind && e.Outcome == "allow" {
				d = msg

				return true
			}
		}
	}, 20*time.Second, 100*time.Millisecond)

	return d
}

func (l live) marker(d amqp.Delivery) {
	var e event
	require.NoError(l.t, json.Unmarshal(d.Body, &e))
	require.Eventually(l.t, func() bool {
		var n int

		return l.db.QueryRowContext(l.t.Context(), "SELECT count(*) FROM execution_atom_events WHERE tenant=$1 AND event_id=$2", l.Tenant, e.ID).Scan(&n) == nil && n == 1
	}, 15*time.Second, 100*time.Millisecond, "missing AMQP event marker")
}

func (l live) expect(revision int64, reason string) {
	want := State{DesiredRevision: revision, Failure: reason}
	if reason == "" {
		want.ActiveRevision = revision
	}
	require.EventuallyWithT(l.t, func(c *assert.CollectT) {
		st, err := Status(l.t.Context(), l.db, l.Key)
		require.NoError(c, err)
		require.Equal(c, want, st)
	}, 15*time.Second, 100*time.Millisecond)
}

func (l live) start(reg *execution.PostgresRegistry) *Service {
	t := l.t
	ctx, cancel := context.WithCancel(t.Context())
	log := slog.New(slog.DiscardHandler)
	authority, err := authz.Load(ctx, filepath.Join(l.dir, "policy"), log)
	require.NoError(t, err)
	svc, err := Load(filepath.Join(l.dir, "config"), l.db, reg, authority, slog.Default())
	require.NoError(t, err)
	require.NoError(t, svc.Reserve(ctx))
	done := make(chan error, 1)
	go func() { done <- svc.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(10 * time.Second):
			t.Error("source failed to stop")
		}
	})

	return svc
}

func TestLiveAtomSource(t *testing.T) {
	t.Parallel()
	dir := os.Getenv("PROPELLER_ATOM_SOURCE_TEST")
	if dir == "" {
		t.Skip("run tools/ci/test-atom-source.py")
	}
	l := live{t: t, dir: dir, db: database(t)}
	require.NoError(t, json.Unmarshal(l.file("fixture"), &l.fixture))
	snap, err := execution.DecodeSnapshot(l.file("snapshot"))
	require.NoError(t, err)
	var c config
	require.NoError(t, json.Unmarshal(l.file("config"), &c))
	l.mapping = c.Mappings[0]
	conn, err := amqp.Dial(string(l.file("broker-admin")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	l.ch, err = conn.Channel()
	require.NoError(t, err)
	ctx := t.Context()
	job := snap
	job.Trigger.TriggerID = "job"
	job.Trigger.Source = execution.Source{Type: "atom", Binding: "jobs"}
	job.Trigger.Filter = nil
	job.Trigger.OnTrue = nil
	a := allow(snap)
	a.Key, a.Source, a.Actions = job.Trigger.Key, job.Trigger.Source, nil
	additional, err := execution.DecodeSnapshot(l.file("second"))
	require.NoError(t, err)
	approvals := catalog{snap.Trigger.Key: allow(snap), a.Key: a, additional.Trigger.Key: allow(additional)}
	second, err := execution.NewPostgresRegistry(l.db, approvals, ready{})
	require.NoError(t, err)
	st, err := second.Save(ctx, a.Key, 0, job)
	require.NoError(t, err)
	_, err = second.Activate(ctx, a.Key, st.Generation, 1)
	require.NoError(t, err)
	old := l.signal("Setting", "create")
	_, err = l.ch.QueuePurge("manager", false)
	require.NoError(t, err)
	blocked, release := make(chan struct{}), make(chan struct{})
	var once atomic.Bool
	first, err := execution.NewPostgresRegistry(l.db, approvals, ready{func(ctx context.Context) {
		if once.CompareAndSwap(false, true) {
			close(blocked)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}})
	require.NoError(t, err)
	svc := l.start(first)
	select {
	case <-blocked:
	case <-time.After(15 * time.Second):
		state, _ := Status(ctx, l.db, l.Key)
		t.Fatalf("snapshot did not reach readiness, status %+v", state)
	}
	l.write("observer", "update", "Setting", l.fixture["first"], 1, map[string]any{"amount": 500}, 403)
	l.write("editor", "update", "Setting", l.fixture["first"], 1, map[string]any{"amount": 100}, 200)
	l.start(second)
	l.marker(l.signal("Setting", "update"))
	l.expect(2, "")
	close(release)
	l.replay(old)
	l.marker(old)
	l.expect(2, "")
	for _, reg := range []*execution.PostgresRegistry{first, second} {
		active, err := reg.Active(ctx, l.Key)
		require.NoError(t, err)
		require.Equal(t, "100", string(active.Trigger.Inputs["limit"].Value))
	}
	t.Log("two Managers converged on revision 2 despite a blocked snapshot, denied edit and late create")
	l.write("editor", "create", "Setting", "", 0, map[string]any{"ruleKey": "second", "owner": l.fixture["editor"], "enabled": true, "amount": 50}, 200)
	l.marker(l.signal("Setting", "create"))
	other := l
	other.mapping = c.Mappings[2]
	other.expect(1, "")
	l.expect(2, "")
	t.Log("newly created unique application key activated its own reviewed trigger")
	l.write("editor", "update", "Setting", l.fixture["first"], 2, map[string]any{"enabled": false}, 200)
	l.expect(3, "disabled")
	_, err = second.Active(ctx, l.Key)
	require.ErrorIs(t, err, execution.ErrInactive)
	l.reconnect(svc)
	l.revocation(svc)
	l.write("editor", "delete", "Setting", l.fixture["first"], 4, nil, 200)
	l.marker(l.signal("Setting", "delete"))
	l.expect(4, "missing_or_hidden")
	t.Log("scoped 404 on deletion stopped the binding")
}

func (l live) replay(d amqp.Delivery) {
	require.NoError(l.t, l.ch.PublishWithContext(l.t.Context(), d.Exchange, d.RoutingKey, false, false, amqp.Publishing{
		ContentType: d.ContentType, DeliveryMode: d.DeliveryMode, Body: d.Body,
	}))
}

func (l live) reconnect(svc *Service) {
	t := l.t
	_, err := l.ch.QueueDelete("manager", false, false, false)
	require.NoError(t, err)
	l.write("editor", "update", "Setting", l.fixture["first"], 3, map[string]any{"enabled": true}, 200)
	job := map[string]any{"creator": l.fixture["observer"], "requestKey": "spoof", "state": "pending", "amount": 42}
	l.write("editor", "create", "Job", "", 0, job, 403)
	job["creator"] = l.fixture["editor"]
	for i := range 5 {
		job["requestKey"] = fmt.Sprintf("request-%d", i)
		l.write("editor", "create", "Job", "", 0, job, 200)
	}
	l.write("editor", "create", "Job", "", 0, job, 409)
	var msg amqp.Delivery
	for range 5 {
		msg = l.signal("Job", "create")
	}
	var e event
	require.NoError(t, json.Unmarshal(msg.Body, &e))
	l.write("editor", "update", "Job", e.Target, 1, map[string]any{"creator": l.fixture["observer"]}, 403)
	require.ErrorIs(t, svc.submit(t.Context(), svc.cfg.Mappings[1], e.Target, l.fixture["observer"]), execution.ErrUnapproved)
	_, err = l.ch.QueueDeclare("manager", true, false, false, false, nil)
	require.NoError(t, err)
	require.NoError(t, l.ch.QueueBind("manager", "atom.change", "fixture", false, nil))
	l.expect(4, "")
	require.Eventually(t, func() bool {
		var count int

		return l.db.QueryRowContext(t.Context(), `SELECT count(*) FROM execution_runs r JOIN execution_receipts i USING(tenant,receipt_id)
 WHERE r.tenant=$1 AND i.actor=$2 AND r.principal=$3`, l.Tenant, l.fixture["editor"], l.fixture["runner"]).Scan(&count) == nil && count == 5
	}, 30*time.Second, 200*time.Millisecond)
	l.replay(msg)
	l.replay(msg)
	l.marker(msg)
	var count int
	require.NoError(t, l.db.QueryRowContext(t.Context(), "SELECT count(*) FROM execution_runs").Scan(&count))
	require.Equal(t, 5, count)
	t.Log("disconnected queue, missed edit and five commands recovered through paginated reads, duplicate replay produced no extra work")
}

func (l live) revocation(svc *Service) {
	t := l.t
	original := l.file("reader")
	reader := filepath.Join(l.dir, "reader")
	temp := filepath.Join(l.dir, "replacement")
	require.NoError(t, os.Rename(reader, temp))
	l.expect(4, "unavailable")
	require.NoError(t, os.Rename(filepath.Join(l.dir, "revoked"), reader))
	l.expect(4, "denied")
	_, err := svc.registry.Active(t.Context(), l.Key)
	require.ErrorIs(t, err, execution.ErrInactive)
	require.NoError(t, os.Rename(temp, reader))
	require.True(t, bytes.Equal(original, l.file("reader")))
	l.expect(4, "")
	t.Log("periodic read detected unavailable and revoked credentials separately and recovered the unchanged revision after rotation")
}

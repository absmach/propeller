package actions

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func (f *fixture) post(t *testing.T, role, path string, body any) []byte {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.URL+path, bytes.NewReader(literal(body)))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+string(readFile(t, filepath.Join(f.dir, role))))
	client := http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	require.NoError(t, err)

	return raw
}

func (f *fixture) counts(t *testing.T, want int) {
	t.Helper()
	for _, model := range []string{"Alarm", "AlarmHistory", "PendingDelivery"} {
		var result struct {
			Items []row `json:"items"`
		}
		raw := f.post(t, "writer", "/app/list", map[string]string{"model": model, "tenant_id": f.Tenant})
		require.NoError(t, json.Unmarshal(raw, &result))
		require.Len(t, result.Items, want, model)
	}
}

func (f *fixture) change(t *testing.T, model, id string, revision int64, values map[string]any) {
	t.Helper()
	op := map[string]any{"op": "update", "model": model, "id": id, "expected_revision": revision, "values": values}
	f.post(t, "admin", "/app/write", map[string]any{"tenant_id": f.Tenant, "writes": []any{op}})
}

func (f *fixture) revoke(t *testing.T, query, id string) {
	t.Helper()
	var result struct {
		Errors []jsontext.Value          `json:"errors"`
		Data   map[string]jsontext.Value `json:"data"`
	}
	raw := f.post(t, "admin", "/graphql", map[string]any{"query": "mutation($id:ID!){" + query + "}", "variables": map[string]string{"id": id}})
	require.NoError(t, json.Unmarshal(raw, &result))
	require.Empty(t, result.Errors)
	require.Len(t, result.Data, 1)
}

// TestLiveActions runs with tools/ci/test-execution-actions.py. Only worker
// readiness and the component's boolean reply are synthetic.
func TestLiveActions(t *testing.T) {
	t.Parallel()
	dir := os.Getenv("PROPELLER_ACTION_TEST_DIR")
	if dir == "" {
		t.Skip("requires disposable Atom V2 fixture")
	}
	f := &fixture{dir: dir}
	require.NoError(t, json.Unmarshal(readFile(t, filepath.Join(dir, "fixture.json")), f))
	a, err := authz.Load(t.Context(), filepath.Join(dir, "policy.json"), slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	f.authority = a
	s := f.setup(t)
	f.refusals(t, s)
	f.recovery(t, s)
	f.updates(t, s)
	f.registered(t)
	f.reservationChecks(t)
	f.ambiguous(t)
	f.revocation(t, s)
}

func (f *fixture) refusals(t *testing.T, s *setup) {
	t.Helper()
	ctx := t.Context()
	e := s.load(t)
	c := s.pending(t, "malformed")
	wrong := c
	wrong.AttemptID = uuid.New()
	require.ErrorIs(t, e.Apply(ctx, wrong), execution.ErrConflict)
	wrong = c
	wrong.Tenant = uuid.NewString()
	require.ErrorIs(t, e.Apply(ctx, wrong), execution.ErrConflict)
	// Win cancellation after Work and the authority check have succeeded,
	// immediately before the store tries to reserve the send.
	e.store = cancelAtReservation{Store: s.store}
	require.ErrorIs(t, e.Apply(ctx, c), execution.ErrConflict)
	s.check(t, c, execution.Canceled, execution.ActionCanceled)
	e.store = s.store
	c = s.pending(t, "paused")
	st, err := s.registry.Status(ctx, s.Key)
	require.NoError(t, err)
	st, err = s.registry.SetLifecycle(ctx, s.Key, st.Generation, execution.Paused)
	require.NoError(t, err)
	require.ErrorIs(t, e.Apply(ctx, c), execution.ErrHeld)
	held := s.check(t, c, execution.Applying, execution.ActionPending)
	require.NotNil(t, held.DueAt)
	require.Nil(t, held.LeaseUntil)
	_, err = s.registry.SetLifecycle(ctx, s.Key, st.Generation, execution.Active)
	require.NoError(t, err)
	resumed := s.claim(t, execution.Apply)
	require.Equal(t, c.RunID, resumed.RunID)
	require.Equal(t, held.Action, s.check(t, resumed, execution.Applying, execution.ActionPending).Action)
	require.NoError(t, s.store.Cancel(ctx, resumed.RunID, resumed.Generation))
	c = s.pending(t, "unapproved")
	s.Actions = nil
	require.ErrorIs(t, e.Apply(ctx, c), execution.ErrUnapproved)
	s.Actions = []execution.Action{s.config.Templates[0].Action}
	c = s.pending(t, "denied-final")
	last := s.config.Templates[0].Writes[2].Values
	last["approved"] = mapping{Value: literal(false)}
	require.ErrorIs(t, s.load(t).Apply(ctx, c), execution.ErrUnapproved)
	last["approved"] = mapping{From: "result"}
	s.check(t, c, execution.Failed, execution.ActionFailed)
	f.counts(t, 0)
	c = s.pending(t, "foreign")
	s.config.Policies[0].Rule = f.Foreign
	err = s.load(t).Apply(ctx, c)
	require.ErrorIs(t, err, ErrRejected)
	s.config.Policies[0].Rule = f.Rule
	s.check(t, c, execution.Failed, execution.ActionFailed)
	f.counts(t, 0)
	t.Log("PASS malformed result, stale/foreign attempt, cancellation, pause, removed grant, denied third operation rollback, foreign reference")
}

func (f *fixture) recovery(t *testing.T, s *setup) {
	t.Helper()
	ctx := t.Context()
	c := s.pending(t, "lost")
	e := s.load(t)
	sends := 0
	e.client.Transport = transport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/app/write" {
			sends++
			resp, err := http.DefaultTransport.RoundTrip(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.NoError(t, resp.Body.Close())
		} else {
			require.NoError(t, req.Body.Close())
		}

		return nil, io.ErrUnexpectedEOF
	})
	require.ErrorIs(t, e.Apply(ctx, c), authz.ErrUnavailable)
	before := s.check(t, c, execution.Uncertain, execution.ActionUncertain)
	require.ErrorIs(t, s.store.Retry(ctx, c.RunID, c.Generation), execution.ErrConflict)
	replay, err := s.store.Accept(ctx, s.input("lost"), []string{s.TriggerID})
	require.NoError(t, err)
	require.True(t, replay.Duplicate)
	require.Equal(t, []execution.RunID{c.RunID}, replay.Runs)
	// A fresh executor only reads. A missing or mismatched child cannot
	// be treated as a successful duplicate.
	history := s.config.Templates[0].Writes[1].Values
	history["kind"] = mapping{Value: literal("different")}
	require.ErrorIs(t, s.load(t).Reconcile(ctx, before), ErrConflict)
	s.check(t, c, execution.Uncertain, execution.ActionUncertain)
	history["kind"] = mapping{Value: literal("opened")}
	e = s.load(t)
	e.client.Transport = transport(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, "/app/list", req.URL.Path)

		return http.DefaultTransport.RoundTrip(req)
	})
	next, err := e.Scan(ctx, f.Tenant, nil, 1)
	require.NoError(t, err)
	require.NotNil(t, next)
	next, err = e.Scan(ctx, f.Tenant, next, 1)
	require.NoError(t, err)
	require.Nil(t, next)
	after := s.check(t, c, execution.Succeeded, execution.ActionConfirmed)
	require.Equal(t, before.Action.Key, after.Action.Key)
	require.Equal(t, 1, sends)
	f.counts(t, 1)
	other := f.setup(t)
	dup := other.pending(t, "lost")
	require.NotEqual(t, c.ID, dup.ID)
	require.NoError(t, other.load(t).Apply(ctx, dup))
	other.check(t, dup, execution.Succeeded, execution.ActionConfirmed)
	conflict := f.setup(t)
	conflict.config.Templates[0].Writes[0].Values["reading"] = mapping{Value: literal(98)}
	different := conflict.pending(t, "lost")
	require.ErrorIs(t, conflict.load(t).Apply(ctx, different), ErrConflict)
	conflict.check(t, different, execution.Failed, execution.ActionFailed)
	f.counts(t, 1)
	t.Log("PASS dropped committed response, restart scan, exact children, receipt replay, independent writer duplicate and different-content conflict")
}

func beforeWrite(t *testing.T, e *Executor, fn func()) {
	t.Helper()
	e.client.Transport = transport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/app/write" {
			fn()
		}

		return http.DefaultTransport.RoundTrip(req)
	})
}

func (f *fixture) updates(t *testing.T, s *setup) {
	t.Helper()
	ctx := t.Context()
	template := &s.config.Templates[0]
	template.Writes = append(template.Writes, operation{
		Op: update, Model: "AppState", ID: f.State, RevisionField: "version",
		When: map[string]jsontext.Value{"enabled": literal(true)}, Values: fields{"marker": {From: "businessKey"}},
	})
	// The first create collides with a different unique field while the
	// fourth operation's expected_revision also goes stale.
	c := s.pending(t, "mixed")
	template.Writes[0].Values["eventId"] = mapping{Value: literal("lost")}
	e := s.load(t)
	beforeWrite(t, e, func() { f.change(t, "AppState", f.State, 1, map[string]any{"marker": "unrelated"}) })
	require.ErrorIs(t, e.Apply(ctx, c), ErrConflict)
	s.check(t, c, execution.Failed, execution.ActionFailed)
	f.counts(t, 1)
	template.Writes[0].Values["eventId"] = mapping{From: "eventId"}

	c = s.pending(t, "revision")
	e = s.load(t)
	beforeWrite(t, e, func() { f.change(t, "AppState", f.State, 2, map[string]any{"marker": "concurrent"}) })
	require.ErrorIs(t, e.Apply(ctx, c), ErrChanged)
	run := s.check(t, c, execution.Retryable, execution.ActionPending)
	f.counts(t, 1)
	retry := s.claim(t, execution.Apply)
	require.Equal(t, c.RunID, retry.RunID)
	// PendingDelivery has no @revision. Its ID-only receipt must suffice
	// even when the read path fails immediately after the commit.
	e = s.load(t)
	sent := false
	e.client.Transport = transport(func(req *http.Request) (*http.Response, error) {
		if sent {
			require.NoError(t, req.Body.Close())

			return nil, io.ErrUnexpectedEOF
		}
		sent = req.URL.Path == "/app/write"

		return http.DefaultTransport.RoundTrip(req)
	})
	require.NoError(t, e.Apply(ctx, retry))
	require.True(t, sent)
	done := s.check(t, retry, execution.Succeeded, execution.ActionConfirmed)
	require.Equal(t, run.Action.Key, done.Action.Key)
	f.counts(t, 2)
	c = s.pending(t, "guard-failed")
	e = s.load(t)
	beforeWrite(t, e, func() { f.change(t, "AppState", f.State, 4, map[string]any{"enabled": false}) })
	require.ErrorIs(t, e.Apply(ctx, c), ErrRejected)
	s.check(t, c, execution.Failed, execution.ActionFailed)
	f.counts(t, 2)
	template.Writes = template.Writes[:3]
	t.Log("PASS unrelated unique conflict with concurrent change, expected_revision rollback, ID-only create, guarded retry and refusal")
}

func (f *fixture) revocation(t *testing.T, s *setup) {
	t.Helper()
	ctx := t.Context()
	e := s.load(t)
	c := s.pending(t, "revoked-writer")
	beforeWrite(t, e, func() {
		f.revoke(t, "revokeAccessToken(credentialId:$id)", string(readFile(t, filepath.Join(f.dir, "writer-credential"))))
	})
	require.ErrorIs(t, e.Apply(ctx, c), execution.ErrUnapproved)
	s.check(t, c, execution.Failed, execution.ActionFailed)
	require.NoError(t, os.Rename(filepath.Join(f.dir, "rotated-writer"), filepath.Join(f.dir, "writer")))
	f.counts(t, 2)
	c = s.pending(t, "revoked-principal")
	e = s.load(t)
	e.store = changeAtReservation{Store: s.store, change: func() {
		f.revoke(t, "revokeAccessToken(credentialId:$id)", string(readFile(t, filepath.Join(f.dir, "runner-credential"))))
	}}
	require.ErrorIs(t, e.Apply(ctx, c), authz.ErrUnauthorized)
	require.Equal(t, "refused", s.check(t, c, execution.Failed, execution.ActionFailed).Reason)
	require.NoError(t, os.Rename(filepath.Join(f.dir, "rotated-runner"), filepath.Join(f.dir, "runner")))
	f.counts(t, 2)
	t.Log("PASS writer revoked at transport boundary, principal revoked at reservation, scoped rotation")
	c = s.pending(t, "disabled")
	e = s.load(t)
	beforeWrite(t, e, func() { f.change(t, "AppRule", f.Rule, 1, map[string]any{"enabled": false}) })
	require.ErrorIs(t, e.Apply(ctx, c), execution.ErrUnapproved)
	s.check(t, c, execution.Failed, execution.ActionFailed)
	// Match the disabled version exactly to isolate the enabled guard.
	snap, err := s.registry.Pinned(ctx, s.Key, 1)
	require.NoError(t, err)
	st, err := s.registry.Status(ctx, s.Key)
	require.NoError(t, err)
	snap.Trigger.Revision = 2
	st, err = s.registry.Save(ctx, s.Key, st.Generation, snap)
	require.NoError(t, err)
	_, err = s.registry.Activate(ctx, s.Key, st.Generation, 2)
	require.NoError(t, err)
	c = s.pending(t, "current-disabled")
	require.ErrorIs(t, s.load(t).Apply(ctx, c), execution.ErrUnapproved)
	s.check(t, c, execution.Failed, execution.ActionFailed)
	f.change(t, "AppRule", f.Rule, 2, map[string]any{"enabled": true})
	c = s.pending(t, "stale-rule")
	require.ErrorIs(t, s.load(t).Apply(ctx, c), execution.ErrUnapproved)
	f.counts(t, 2)
	c = s.pending(t, "revoked-actor")
	e = s.load(t)
	e.store = changeAtReservation{Store: s.store, change: func() {
		f.revoke(t, "disableEntity(id:$id){status}", s.actor)
	}}
	e.client.Transport = transport(func(*http.Request) (*http.Response, error) {
		t.Fatal("unauthorized application request")

		return nil, context.Canceled
	})
	require.ErrorIs(t, e.Apply(ctx, c), execution.ErrUnapproved)
	require.Equal(t, "refused", s.check(t, c, execution.Failed, execution.ActionFailed).Reason)
	f.counts(t, 2)
	t.Log("PASS Cedar disable between recheck and write, stale rule after re-enable, actor revoked at reservation")
}

type delivery struct {
	sent    []Effect
	reads   []Effect
	outcome execution.Delivery
}

func (d *delivery) Send(_ context.Context, e Effect) execution.Delivery {
	d.sent = append(d.sent, e)

	return execution.Unknown
}

func (d *delivery) Lookup(_ context.Context, e Effect) execution.Delivery {
	d.reads = append(d.reads, e)

	return d.outcome
}

func (s *setup) registration(d *delivery) Registration {
	s.config.Policies = nil
	target := &s.config.Templates[0]
	target.VersionPolicy = pinned
	target.Writes = nil
	target.Destination = "example"
	target.Payload = fields{"value": {From: "argument.reading"}}

	return Registration{Name: "example", Adapter: d}
}

func (f *fixture) registered(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	s := f.setup(t)
	d := &delivery{outcome: execution.Unknown}
	r := s.registration(d)
	c := s.pending(t, "delivery")
	e := s.load(t, r)
	// A pause can be visible directly or masked by a read timeout on
	// either side of the reservation. Only a new lease may send.
	for _, failure := range []string{"", "pinned", "active"} {
		e.registry = pauseBeforeSend{s.registry, failure}
		want := execution.ErrHeld
		if failure != "" {
			want = authz.ErrUnavailable
		}
		require.ErrorIs(t, e.Apply(ctx, c), want)
		require.Empty(t, d.sent)
		require.Empty(t, d.reads)
		held := s.check(t, c, execution.Applying, execution.ActionPending)
		require.NotNil(t, held.DueAt)
		require.Nil(t, held.LeaseUntil)
		st, err := s.registry.Status(ctx, s.Key)
		require.NoError(t, err)
		_, err = s.registry.SetLifecycle(ctx, s.Key, st.Generation, execution.Active)
		require.NoError(t, err)
		require.ErrorIs(t, e.Apply(ctx, c), execution.ErrConflict)
		c = s.claim(t, execution.Apply)
		require.Equal(t, held.RunID, c.RunID)
		require.Equal(t, held.Action, s.check(t, c, execution.Applying, execution.ActionPending).Action)
	}
	e = s.load(t, r)
	require.ErrorIs(t, e.Apply(ctx, c), ErrUnknown)
	s.check(t, c, execution.Uncertain, execution.ActionUncertain)
	require.Len(t, d.sent, 1)
	require.Equal(t, map[string]jsontext.Value{"value": literal(97)}, d.sent[0].Fields)
	require.Equal(t, c.Token, d.sent[0].Token)
	require.Equal(t, BusinessKey(s.input("delivery"), s.TriggerID, s.Actions[0].OutputID), d.sent[0].Key)
	d.outcome = execution.Confirmed
	_, err := s.load(t, r).Scan(ctx, s.Tenant, nil, 2)
	require.NoError(t, err)
	require.Len(t, d.sent, 1)
	require.Equal(t, []Effect{d.sent[0], d.sent[0]}, d.reads)
	s.check(t, c, execution.Succeeded, execution.ActionConfirmed)
	t.Log("PASS registered destination, approved scalar payload, same attempt and key for read-only recovery")
}

type pauseBeforeSend struct {
	execution.Registry

	failure string
}

func (r pauseBeforeSend) Pinned(ctx context.Context, key execution.Key, revision int64) (execution.Snapshot, error) {
	if r.failure == "pinned" {
		return r.Active(ctx, key)
	}

	return r.Registry.Pinned(ctx, key, revision)
}

func (r pauseBeforeSend) Active(ctx context.Context, key execution.Key) (execution.Snapshot, error) {
	st, err := r.Status(ctx, key)
	if err != nil {
		return execution.Snapshot{}, err
	}
	if _, err := r.SetLifecycle(ctx, key, st.Generation, execution.Paused); err != nil {
		return execution.Snapshot{}, err
	}
	if r.failure != "" {
		return execution.Snapshot{}, context.DeadlineExceeded
	}

	return r.Registry.Active(ctx, key)
}

type cancelAtReservation struct {
	execution.Store
}

func (s cancelAtReservation) BeginAction(ctx context.Context, tok execution.Token, key uuid.UUID) error {
	if err := s.Cancel(ctx, tok.RunID, tok.Generation); err != nil {
		return err
	}

	return s.Store.BeginAction(ctx, tok, key)
}

func (f *fixture) ambiguous(t *testing.T) {
	t.Helper()
	s := f.setup(t)
	ctx := t.Context()
	e := s.load(t)
	cases := []struct {
		status int
		body   string
	}{
		{http.StatusOK, `{"items":[{"revision":1}],"error":"private"}`},
		{http.StatusOK, strings.Repeat("x", maxBody+1)},
		{http.StatusTemporaryRedirect, "private"},
		{http.StatusBadGateway, "private"},
	}
	for i, tc := range cases {
		c := s.pending(t, uuid.NewString())
		sends := 0
		e.client.Transport = transport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/app/list" {
				return http.DefaultTransport.RoundTrip(req)
			}
			require.Equal(t, "/app/write", req.URL.Path)
			sends++
			require.NoError(t, req.Body.Close())

			return &http.Response{
				StatusCode: tc.status, Header: http.Header{"Location": {"https://untrusted.invalid"}},
				Body: io.NopCloser(strings.NewReader(tc.body)), Request: req,
			}, nil
		})
		err := e.Apply(ctx, c)
		require.ErrorIs(t, err, ErrUnknown, "case %d", i)
		require.NotContains(t, err.Error(), "private")
		s.check(t, c, execution.Uncertain, execution.ActionUncertain)
		require.ErrorIs(t, s.store.Retry(ctx, c.RunID, c.Generation), execution.ErrConflict)
		require.Equal(t, 1, sends)
	}
	// No visible row in Atom cannot prove that another transaction will
	// never commit. Move past unresolved entries without issuing any writes.
	next, err := s.load(t).Scan(ctx, f.Tenant, nil, 2)
	require.ErrorIs(t, err, ErrUnknown)
	require.NotNil(t, next)
	next, err = s.load(t).Scan(ctx, f.Tenant, next, 3)
	require.ErrorIs(t, err, ErrUnknown)
	require.Nil(t, next)
	f.counts(t, 2)
	t.Log("PASS malformed, oversized, redirect and gateway replies remain uncertain, absent rows never authorize replay")
}

type changeAtReservation struct {
	execution.Store

	change func()
}

func (s changeAtReservation) BeginAction(ctx context.Context, tok execution.Token, key uuid.UUID) error {
	s.change()

	return s.Store.BeginAction(ctx, tok, key)
}

// A source hold leaves operator status active but blocks new effects.
type heldSource struct {
	execution.Registry
}

func (heldSource) Active(context.Context, execution.Key) (execution.Snapshot, error) {
	return execution.Snapshot{}, execution.ErrInactive
}

// Change a grant or credential only after the first authorization succeeded.
// Both delivery paths must refuse stale permission and preserve an unsent
// retry only when current authority is temporarily unavailable.
func (f *fixture) reservationChecks(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	for _, path := range []string{"atom", "registered"} {
		s := f.setup(t)
		d := &delivery{}
		var extra []Registration
		if path == "registered" {
			extra = append(extra, s.registration(d))
		}
		e := s.load(t, extra...)
		e.client.Transport = transport(func(*http.Request) (*http.Response, error) {
			t.Fatal("unauthorized Atom request")

			return nil, context.Canceled
		})
		c := s.pending(t, path+"-catalog")
		grants := s.Actions
		e.store = changeAtReservation{Store: s.store, change: func() { s.Actions = nil }}
		require.ErrorIs(t, e.Apply(ctx, c), execution.ErrUnapproved)
		require.Equal(t, "refused", s.check(t, c, execution.Failed, execution.ActionFailed).Reason)
		s.Actions = grants

		c = s.pending(t, path+"-source")
		e.store = changeAtReservation{Store: s.store, change: func() { e.registry = heldSource{s.registry} }}
		require.ErrorIs(t, e.Apply(ctx, c), execution.ErrInactive)
		require.Equal(t, "refused", s.check(t, c, execution.Failed, execution.ActionFailed).Reason)
		e.registry = s.registry

		writer := filepath.Join(f.dir, "writer")
		token := readFile(t, writer)
		c = s.pending(t, path+"-identity")
		e.store = changeAtReservation{Store: s.store, change: func() {
			require.NoError(t, os.WriteFile(writer, readFile(t, filepath.Join(f.dir, "runner")), 0o600))
		}}
		require.ErrorIs(t, e.Apply(ctx, c), execution.ErrUnapproved)
		require.Equal(t, "refused", s.check(t, c, execution.Failed, execution.ActionFailed).Reason)
		require.NoError(t, os.WriteFile(writer, token, 0o600))

		c = s.pending(t, path+"-outage")
		e.store = changeAtReservation{Store: s.store, change: func() {
			require.NoError(t, os.Remove(writer))
		}}
		require.ErrorIs(t, e.Apply(ctx, c), authz.ErrUnavailable)
		require.Equal(t, "not_sent", s.check(t, c, execution.Retryable, execution.ActionPending).Reason)
		require.NoError(t, os.WriteFile(writer, token, 0o600))
		require.Empty(t, d.sent)
		require.Empty(t, d.reads)
	}
	t.Log("PASS post-reservation catalog, writer identity and temporary outage checks for Atom and registered deliveries")
}

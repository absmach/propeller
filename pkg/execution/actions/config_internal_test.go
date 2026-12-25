package actions

import (
	"bytes"
	"encoding/json/jsontext"
	"fmt"
	"strings"
	"testing"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestComputeOnlyDeployment(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{`{"version":1}`, `{"version":1,"templates":null}`, `{"version":1,"templates":{}}`} {
		_, err := decode([]byte(raw), nil)
		require.ErrorIs(t, err, ErrConfig)
	}
	index, err := decode([]byte(`{"version":1,"templates":[]}`), nil)
	require.NoError(t, err)
	require.Empty(t, index)
	e := &Executor{templates: index}
	require.NoError(t, e.CheckApproval(execution.Approval{}))
	a := execution.Approval{Actions: []execution.Action{{ActionTemplate: "notify-v1", OutputID: "notice"}}}
	require.ErrorIs(t, e.CheckApproval(a), ErrConfig)
}

func TestDeploymentBindings(t *testing.T) {
	t.Parallel()
	index, err := decode(readFile(t, "testdata/templates.json"), nil)
	require.NoError(t, err)
	e := &Executor{templates: index}
	for k, tpl := range index {
		a := execution.Approval{
			Key: k.Key, Actions: []execution.Action{k.Action}, RunAs: tpl.RunAs,
			Function: execution.FunctionVersion{Result: execution.Bool, Inputs: []execution.Parameter{{Name: "reading"}}},
		}
		require.NoError(t, e.CheckApproval(a))
		a.Function.Inputs[0].Secret = true
		require.ErrorIs(t, e.CheckApproval(a), ErrConfig)
		a.Function.Inputs = nil
		require.ErrorIs(t, e.CheckApproval(a), ErrConfig)
		a.Function.Inputs = []execution.Parameter{{Name: "reading"}}
		a.RunAs = uuid.NewString()
		require.ErrorIs(t, e.CheckApproval(a), ErrConfig)
		a.RunAs = tpl.RunAs
		a.Actions[0].ActionTemplate = "unconfigured-v2"
		require.ErrorIs(t, e.CheckApproval(a), ErrConfig)
	}
}

func TestDeployment(t *testing.T) {
	t.Parallel()
	raw := readFile(t, "testdata/templates.json")
	index, err := decode(raw, nil)
	require.NoError(t, err)
	require.Len(t, index, 1)
	for _, pair := range [][2]string{
		{`"version": 1`, `"version": 2`},
		{`"version": 1`, `"version": 1, "version": 1`},
		{`"version": 1`, `"version": 1, "url": "https://untrusted.invalid"`},
		{`"version": 1`, `"version": 1, "token": "private"`},
		{`"triggerId": "rule-42"`, `"triggerId": "another"`},
		{`"observedField": "observed"`, `"observedField": "reading"`},
		{`"actionTemplate": "open-incident-v1"`, `"actionTemplate": "unversioned"`},
		{`"versionPolicy": "active"`, `"versionPolicy": "unknown"`},
		{`"result": "bool"`, `"result": "string"`},
		{`"model": "AlarmHistory"`, `"model": "Alarm"`},
		{`"model": "AlarmHistory"`, `"model": "/app/write"`},
		{`"uniqueKey": "businessKey"`, `"uniqueKey": "actor"`},
		{`"uniqueKey": "businessKey"`, `"uniqueKey": ""`},
		{`"created": 0`, `"created": -1`},
		{`"created": 0`, `"created": 1`},
		{`"created": 0`, `"created": 0, "from":"actor"`},
		{`"from": "actor"`, `"from": "event.url"`},
		{`"from": "actor"`, `"from": "secretRef"`},
		{`"from": "actor"`, `"from": "result.model"`},
		{`"from": "actor"`, `"value": {"created": 0}`},
		{`"from": "actor"`, `"value": null`},
		{`"from": "actor"`, `"value": [true]`},
		{`"op": "create"`, `"op": "delete"`},
		{`"op": "create"`, `"op": "update"`},
		{`"op": "create"`, `"op": "create", "sql":"untrusted"`},
	} {
		input := bytes.Replace(raw, []byte(pair[0]), []byte(pair[1]), 1)
		require.NotEqual(t, raw, input)
		_, err := decode(input, nil)
		require.ErrorIs(t, err, ErrConfig, pair[1])
		require.NotContains(t, err.Error(), "private")
	}
	c := example(t)
	c.Policies = nil
	_, err = decode(literal(c), nil)
	require.ErrorIs(t, err, ErrConfig)
	c.Templates[0].VersionPolicy = pinned
	c.Templates = append(c.Templates, c.Templates[0])
	_, err = decode(literal(c), nil)
	require.ErrorIs(t, err, ErrConfig)
}

func TestBoundsAndDestinations(t *testing.T) {
	t.Parallel()
	cfg := example(t)
	tpl := &cfg.Templates[0]
	for i := len(tpl.Writes); i < maxGroup; i++ {
		op := tpl.Writes[1]
		op.Model = fmt.Sprintf("Related%d", i)
		tpl.Writes = append(tpl.Writes, op)
	}
	_, err := decode(literal(cfg), nil)
	require.NoError(t, err)
	tpl.Writes = append(tpl.Writes, operation{Op: create, Model: "Excess", UniqueKey: "key", Values: fields{"n": {Value: literal(1)}}})
	_, err = decode(literal(cfg), nil)
	require.ErrorIs(t, err, ErrConfig)
	tpl.Writes = nil
	tpl.Payload = fields{"reading": {From: "argument.reading"}}
	tpl.Destination = "local"
	r := Registration{Name: "local", Adapter: &delivery{}}
	_, err = decode(literal(cfg), []Registration{r})
	require.ErrorIs(t, err, ErrConfig, "strict prerequisite cannot be delegated")
	tpl.VersionPolicy = pinned
	_, err = decode(literal(cfg), nil)
	require.ErrorIs(t, err, ErrConfig, "not registered")
	_, err = decode(literal(cfg), []Registration{r, r})
	require.ErrorIs(t, err, ErrConfig)
	index, err := decode(literal(cfg), []Registration{r})
	require.NoError(t, err)
	tpl.Destination = "https://untrusted.invalid"
	_, err = decode(literal(cfg), []Registration{{Name: tpl.Destination, Adapter: r.Adapter}})
	require.ErrorIs(t, err, ErrConfig)
	p := plan{template: index[tpl.binding]}
	arg := execution.Argument{Name: "reading", SecretRef: "sensitive", Value: literal("ignored")}
	require.ErrorIs(t, p.render([]execution.Argument{arg}), execution.ErrUnapproved)
	arg.SecretRef = ""
	arg.Value = literal(strings.Repeat("x", maxScalar))
	require.ErrorIs(t, p.render([]execution.Argument{arg}), execution.ErrUnapproved)
}

func TestIdentityAndComparison(t *testing.T) {
	t.Parallel()
	in := execution.Input{Tenant: "tenant", EventID: "e-1", Source: execution.Source{Type: "stream", Binding: "b", Channel: "c"}}
	key := BusinessKey(in, "trigger", "output")
	in.Actor = "other"
	in.TraceID = "trace"
	require.Equal(t, key, BusinessKey(in, "trigger", "output"))
	require.NotEqual(t, key, BusinessKey(in, "trigger", "next"))
	require.NotEqual(t, key, BusinessKey(in, "other", "output"))
	in.Tenant = "other"
	require.NotEqual(t, key, BusinessKey(in, "trigger", "output"))
	in.Tenant = "tenant"
	in.Source.Channel = "another"
	require.NotEqual(t, key, BusinessKey(in, "trigger", "output"))
	r := row{"n": literal(int64(9007199254740993)), "text": literal("a"), "flag": literal(false)}
	require.True(t, r.matches(row{"text": jsontext.Value(`"\u0061"`), "flag": literal(false)}))
	require.False(t, r.matches(row{"n": literal(int64(9007199254740992))}))
	require.False(t, r.matches(row{"flag": literal("false")}))
	require.False(t, r.matches(row{"missing": literal(false)}))
	_, err := r.id("foreign")
	require.ErrorIs(t, err, ErrConflict)
}

func TestPinnedAction(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := fixture{Tenant: uuid.NewString(), Actor: uuid.NewString(), Runner: uuid.NewString(), Rule: uuid.NewString(), authority: &authz.Authority{}}
	s := f.setup(t)
	c := s.pending(t, "malformed")
	w, err := s.store.Work(ctx, c.Token)
	require.NoError(t, err)
	e := s.load(t)
	p, err := e.prepare(ctx, w)
	require.NoError(t, err)
	require.Len(t, p.writes, 3)
	require.JSONEq(t, `{"created":0}`, string(p.writes[2].Values["alarm"]))
	require.Equal(t, literal(int64(1)), p.writes[0].Values["observed"])
	require.Equal(t, literal(f.Rule), p.writes[0].Values["rule"])
	require.Equal(t, literal(f.Actor), p.writes[0].Values["actor"])
	require.Equal(t, literal(f.Runner), p.writes[0].Values["principal"])
	require.Equal(t, literal(97), p.writes[0].Values["reading"])
	for _, op := range p.writes {
		require.Equal(t, literal(p.key), op.Values["businessKey"])
		require.NotContains(t, op.Values, "url")
	}
	for _, bad := range []string{`false`, `"true"`, `null`, `true null`, `{"model":"untrusted"}`} {
		w.Result = jsontext.Value(bad)
		_, err := e.prepare(ctx, w)
		require.ErrorIs(t, err, execution.ErrInvalid)
	}
	w.Result = literal(true)
	w.Arguments[0].Value = literal(80)
	_, err = e.prepare(ctx, w)
	require.ErrorIs(t, err, execution.ErrMismatch)
	w.Action.OutputID = "other"
	_, err = e.prepare(ctx, w)
	require.ErrorIs(t, err, execution.ErrUnapproved)
	c.LeaseUntil = c.LeaseUntil.Add(1)
	require.ErrorIs(t, e.Apply(ctx, c), execution.ErrConflict)
	c.Stage = execution.Compute
	require.ErrorIs(t, e.Apply(ctx, c), execution.ErrInvalid)
	_, err = e.Scan(ctx, s.Tenant, nil, execution.MaxBatch+1)
	require.ErrorIs(t, err, execution.ErrInvalid)
}

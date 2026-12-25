package execution_test

import (
	"bytes"
	"encoding/json/jsontext"
	"os"
	"strings"
	"testing"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/stretchr/testify/require"
)

func example(t *testing.T) execution.Snapshot {
	t.Helper()
	data, err := os.ReadFile("example.json")
	require.NoError(t, err)
	s, err := execution.DecodeSnapshot(data)
	require.NoError(t, err)

	return s
}

func approval(s execution.Snapshot) execution.Approval {
	return execution.Approval{
		Key: s.Trigger.Key, Function: s.Function, TaskID: s.TaskID,
		RunAs: s.Trigger.RunAs, Source: s.Trigger.Source,
		Fields:  map[string]execution.ValueType{"event.temperature": execution.F64, "event.unit": execution.String},
		Actions: []execution.Action{{ActionTemplate: "open-incident-v1", OutputID: "alarm-1"}},
	}
}

func reading() map[string]jsontext.Value {
	return map[string]jsontext.Value{"temperature": jsontext.Value("97"), "unit": jsontext.Value(`"C"`)}
}

func TestExample(t *testing.T) {
	t.Parallel()
	s := example(t)
	require.NoError(t, s.Validate(approval(example(t))))
	event := reading()
	// An event cannot override the saved threshold or select a destination.
	event["limit"] = jsontext.Value("999")
	event["outputId"] = jsontext.Value(`"other"`)
	args, matched, err := s.Resolve(s.Trigger.Tenant, s.Trigger.Source, event)
	require.NoError(t, err)
	require.True(t, matched)
	event["temperature"][0] = '1'
	s.Trigger.Inputs["limit"].Value[0] = '1'
	require.Equal(t, []execution.Argument{
		{Name: "reading", Type: execution.F64, Value: jsontext.Value("97")},
		{Name: "limit", Type: execution.F64, Value: jsontext.Value("90")},
	}, args)
	action, emit, err := s.ResultAction(jsontext.Value("true"))
	require.NoError(t, err)
	require.True(t, emit)
	require.Equal(t, execution.Action{ActionTemplate: "open-incident-v1", OutputID: "alarm-1"}, action)
	_, emit, err = s.ResultAction(jsontext.Value("false"))
	require.NoError(t, err)
	require.False(t, emit)
	for _, raw := range []string{"null", "1", `"true"`, `{"outputId":"other"}`, strings.Repeat(" ", 64) + "true"} {
		_, _, err = s.ResultAction(jsontext.Value(raw))
		require.ErrorIs(t, err, execution.ErrInvalid)
	}
}

func TestResolveRejectsUntrustedInputs(t *testing.T) {
	t.Parallel()
	s := example(t)
	event := reading()
	_, matched, err := s.Resolve("another-tenant", s.Trigger.Source, event)
	require.NoError(t, err)
	require.False(t, matched)
	_, matched, err = s.Resolve(s.Trigger.Tenant, execution.Source{Type: "atom", Binding: "other"}, event)
	require.NoError(t, err)
	require.False(t, matched)
	for _, unit := range []string{`"F"`, "false", "null", "{}"} {
		event["unit"] = jsontext.Value(unit)
		_, matched, err = s.Resolve(s.Trigger.Tenant, s.Trigger.Source, event)
		require.NoError(t, err)
		require.False(t, matched)
	}
	event = reading()
	for _, bad := range []string{"", `"97"`, "null", "false", "1e999", "[]", "NaN", strings.Repeat(" ", 4096) + "97"} {
		event["temperature"] = jsontext.Value(bad)
		_, matched, err = s.Resolve(s.Trigger.Tenant, s.Trigger.Source, event)
		require.ErrorIs(t, err, execution.ErrInvalid)
		require.False(t, matched)
	}
}

func TestRejectUnapprovedBindings(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*execution.Snapshot){
		"unknown export": func(s *execution.Snapshot) { s.Function.Export = "admin" },
		"digest":         func(s *execution.Snapshot) { s.Function.Digest = "sha256:" + strings.Repeat("f", 64) },
		"import":         func(s *execution.Snapshot) { s.Function.AllowedImports = []string{"wasi:http/outgoing-handler"} },
		"pool":           func(s *execution.Snapshot) { s.Function.Pool = "other" },
		"task":           func(s *execution.Snapshot) { s.TaskID = "other" },
		"interface":      func(s *execution.Snapshot) { s.Function.InterfaceVersion = "other" },
		"signature":      func(s *execution.Snapshot) { s.Function.Inputs[0].Type = execution.String },
		"tenant":         func(s *execution.Snapshot) { s.Trigger.Tenant = "other" },
		"trigger":        func(s *execution.Snapshot) { s.Trigger.TriggerID = "other" },
		"source":         func(s *execution.Snapshot) { s.Trigger.Source.Channel = "other" },
		"principal":      func(s *execution.Snapshot) { s.Trigger.RunAs = "other" },
		"template":       func(s *execution.Snapshot) { s.Trigger.OnTrue.ActionTemplate = "other" },
		"foreign output": func(s *execution.Snapshot) { s.Trigger.OnTrue.OutputID = "other" },
		"url":            func(s *execution.Snapshot) { s.Trigger.OnTrue.OutputID = "https://other" },
		"foreign secret": func(s *execution.Snapshot) { s.Trigger.Inputs["limit"] = execution.Mapping{SecretRef: "other"} },
		"filter field":   func(s *execution.Snapshot) { s.Trigger.Filter["event.private"] = jsontext.Value("1") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := example(t)
			edit(&s)
			require.ErrorIs(t, s.Validate(approval(example(t))), execution.ErrUnapproved)
		})
	}
}

func TestRejectMalformedEvenIfApproved(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*execution.Snapshot){
		"revision":           func(s *execution.Snapshot) { s.Trigger.Revision = 0 },
		"source":             func(s *execution.Snapshot) { s.Trigger.Source.Channel = "#" },
		"digest":             func(s *execution.Snapshot) { s.Function.Digest = "latest" },
		"limits":             func(s *execution.Snapshot) { s.Function.Limits = execution.Limits{} },
		"host timeout":       func(s *execution.Snapshot) { s.Function.Limits.HostCallMS = 3000 },
		"memory":             func(s *execution.Snapshot) { s.Function.Limits.MemoryBytes = 1 << 40 },
		"table elements":     func(s *execution.Snapshot) { s.Function.Limits.TableElements = 0 },
		"instances":          func(s *execution.Snapshot) { s.Function.Limits.Instances = 0 },
		"input bytes":        func(s *execution.Snapshot) { s.Function.Limits.InputBytes = 2 },
		"result bytes":       func(s *execution.Snapshot) { s.Function.Limits.ResultBytes = 4 },
		"unknown result":     func(s *execution.Snapshot) { s.Function.Result = "object" },
		"implicit imports":   func(s *execution.Snapshot) { s.Function.AllowedImports = nil },
		"duplicate name":     func(s *execution.Snapshot) { s.Function.Inputs[0].Name = "limit" },
		"filter type":        func(s *execution.Snapshot) { s.Trigger.Filter["event.unit"] = jsontext.Value("1") },
		"missing":            func(s *execution.Snapshot) { delete(s.Trigger.Inputs, "limit") },
		"extra":              func(s *execution.Snapshot) { s.Trigger.Inputs["other"] = execution.Mapping{From: "event.temperature"} },
		"unknown field":      func(s *execution.Snapshot) { s.Trigger.Inputs["reading"] = execution.Mapping{From: "event.private"} },
		"incompatible field": func(s *execution.Snapshot) { s.Trigger.Inputs["reading"] = execution.Mapping{From: "event.unit"} },
		"incompatible constant": func(s *execution.Snapshot) {
			s.Trigger.Inputs["limit"] = execution.Mapping{Value: jsontext.Value(`"90"`)}
		},
		"null": func(s *execution.Snapshot) {
			s.Trigger.Inputs["limit"] = execution.Mapping{Value: jsontext.Value("null")}
		},
		"ambiguous": func(s *execution.Snapshot) {
			s.Trigger.Inputs["limit"] = execution.Mapping{From: "event.temperature", Value: jsontext.Value("90")}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := example(t)
			edit(&s)
			require.ErrorIs(t, s.Validate(approval(s)), execution.ErrInvalid)
		})
	}
}

func TestSecretParameterRequiresScopedReference(t *testing.T) {
	t.Parallel()
	s := example(t)
	s.Function.Inputs[1].Secret = true
	a := approval(s)
	a.Secrets = map[string]string{"limit": "grant-1"}
	require.ErrorIs(t, s.Validate(a), execution.ErrUnapproved)
	s.Trigger.Inputs["limit"] = execution.Mapping{SecretRef: "grant-2"}
	require.ErrorIs(t, s.Validate(a), execution.ErrUnapproved)
	s.Trigger.Inputs["limit"] = execution.Mapping{SecretRef: "grant-1"}
	require.NoError(t, s.Validate(a))
	args, matched, err := s.Resolve(s.Trigger.Tenant, s.Trigger.Source, reading())
	require.NoError(t, err)
	require.True(t, matched)
	require.Equal(t, "grant-1", args[1].SecretRef)
	require.Nil(t, args[1].Value)
}

func TestStrictSnapshotDecoder(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("example.json")
	require.NoError(t, err)
	for _, raw := range [][]byte{
		bytes.Replace(data, []byte(`"outputId"`), []byte(`"url":"https://other", "outputId"`), 1),
		bytes.Replace(data, []byte(`"runAs"`), []byte(`"runAs":"other", "runAs"`), 1),
		bytes.Replace(data, []byte(`"runAs"`), []byte(`"RunAs"`), 1),
		bytes.Repeat([]byte(" "), execution.MaxSnapshotBytes+1),
		append(data, []byte("{}")...),
	} {
		_, err = execution.DecodeSnapshot(raw)
		require.ErrorIs(t, err, execution.ErrInvalid)
	}
}

func TestResolveInvalidFilterPrecedesNonMatch(t *testing.T) {
	t.Parallel()
	s := example(t)
	s.Trigger.Filter["event.temperature"] = jsontext.Value("97")
	require.NoError(t, s.Validate(approval(s)))
	event := map[string]jsontext.Value{"unit": jsontext.Value(`"private\u0000"`)}
	for range 100 {
		_, matched, err := s.Resolve(s.Trigger.Tenant, s.Trigger.Source, event)
		require.ErrorIs(t, err, execution.ErrInvalid)
		require.False(t, matched)
		require.NotContains(t, err.Error(), "private")
	}
}

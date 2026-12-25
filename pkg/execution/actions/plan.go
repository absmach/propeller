package actions

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/google/uuid"
)

// BusinessKey is independent of receipt retention, run, worker, writer and
// trigger revision. A handoff must preserve the source and output identities.
func BusinessKey(in execution.Input, triggerID, outputID string) string {
	raw, _ := json.Marshal([]string{
		"propeller-action-v1", in.Tenant, in.Source.Type, in.Source.Binding,
		in.Source.Channel, in.EventID, triggerID, outputID,
	})
	sum := sha256.Sum256(raw)

	return hex.EncodeToString(sum[:])
}

// Registration binds a deployment name to trusted code, never a component URL.
type Registration struct {
	Name    string
	Adapter Adapter
}

// Adapter owns its own scoped credentials, destination, authorization and
// response limits. NotSent requires positive proof of non-acceptance.
// Lookup must be read-only. Any inconclusive result must return Unknown.
type Adapter interface {
	Send(ctx context.Context, effect Effect) execution.Delivery
	Lookup(ctx context.Context, effect Effect) execution.Delivery
}

// Effect excludes the raw input, unselected arguments, tokens and result.
type Effect struct {
	execution.Token
	execution.Action

	Key              string
	Source           execution.Source
	EventID, TraceID string
	Actor, Principal string
	TriggerID        string
	Revision         int64
	Fields           map[string]jsontext.Value `json:"-"`
}

type plan struct {
	template

	snapshot execution.Snapshot
	work     execution.Work
	key      string
	writes   []write
	payload  map[string]jsontext.Value
}

type write struct {
	Op               string                    `json:"op"`
	Model            string                    `json:"model"`
	ID               string                    `json:"id,omitempty"`
	ExpectedRevision int64                     `json:"expected_revision,omitzero"`
	Values           map[string]jsontext.Value `json:"values"`
}

func (e *Executor) prepare(ctx context.Context, w execution.Work) (*plan, error) {
	if w.Action == nil || w.Action.Key == uuid.Nil || w.Input.Tenant != w.Tenant || w.Input.EventID != w.EventID ||
		w.Input.Actor != w.Actor || w.EventID == "" || w.Actor == "" {
		return nil, execution.ErrMismatch
	}
	k := execution.Key{Tenant: w.Tenant, TriggerID: w.TriggerID}
	t, ok := e.templates[binding{Key: k, Action: w.Action.Action}]
	if !ok || t.RunAs != w.Principal {
		return nil, execution.ErrUnapproved
	}
	s, err := e.registry.Pinned(ctx, k, w.Revision)
	if err != nil {
		return nil, registryFailure(err)
	}
	if s.Trigger.Key != k || s.Trigger.Revision != w.Revision || s.Trigger.RunAs != w.Principal ||
		s.TaskID != w.TaskID || s.Function.Digest != w.Digest || s.Function.ID != w.FunctionVersion ||
		s.Function.Result != t.Result || s.Trigger.Source != w.Input.Source {
		return nil, execution.ErrMismatch
	}
	if err := e.review(ctx, s); err != nil {
		return nil, err
	}
	action, selected, err := s.ResultAction(w.Result)
	if err != nil || !selected || action != w.Action.Action {
		return nil, execution.ErrInvalid
	}

	// Resolve again from the verified manifest. Never trust a stored argument
	// name or an unreviewed field from the raw event as a mapping.
	var event map[string]jsontext.Value
	if len(w.Input.Payload) > execution.MaxEventBytes || json.Unmarshal(w.Input.Payload, &event) != nil || event == nil {
		return nil, execution.ErrInvalid
	}
	args, match, err := s.Resolve(w.Tenant, w.Input.Source, event)
	if err != nil || !match || !bytes.Equal(literal(args), literal(w.Arguments)) {
		return nil, execution.ErrMismatch
	}
	p := &plan{template: t, snapshot: s, work: w, key: BusinessKey(w.Input, w.TriggerID, t.OutputID)}
	if err := p.render(args); err != nil {
		return nil, err
	}

	return p, nil
}

// A failed registry read provides no authorization. Keep explicit decisions
// distinct from temporary errors such as a database lock timeout.
func registryFailure(err error) error {
	switch {
	case errors.Is(err, execution.ErrInactive), errors.Is(err, execution.ErrNotFound),
		errors.Is(err, execution.ErrUnapproved), errors.Is(err, authz.ErrUnauthorized),
		errors.Is(err, execution.ErrInvalid), errors.Is(err, execution.ErrMismatch):
		return err
	default:
		return errors.Join(authz.ErrUnavailable, err)
	}
}

func (e *Executor) review(ctx context.Context, s execution.Snapshot) error {
	a, err := e.catalog.Lookup(ctx, s.Trigger.Key, s.Function.ID)
	if errors.Is(err, authz.ErrUnavailable) || errors.Is(err, execution.ErrNotReady) {
		return authz.ErrUnavailable
	}
	if err != nil || s.Validate(a) != nil {
		return execution.ErrUnapproved
	}

	return nil
}

func literal(value any) jsontext.Value {
	raw, _ := json.Marshal(value)

	return raw
}

func (p *plan) render(args []execution.Argument) error {
	w := p.work
	sources := map[string]jsontext.Value{
		"actor": literal(w.Actor), "principal": literal(w.Principal), "triggerId": literal(w.TriggerID),
		"eventId": literal(w.EventID), "revision": literal(w.Revision), "result": literal(true), "businessKey": literal(p.key),
	}
	for _, a := range args {
		if a.SecretRef == "" {
			sources["argument."+a.Name] = a.Value
		}
	}
	if p.adapter != nil {
		values, err := p.Payload.resolve(sources)
		if err != nil {
			return err
		}
		p.payload = values

		return nil
	}
	for i, op := range p.Writes {
		values, err := op.Values.resolve(sources)
		if err != nil {
			return err
		}
		if op.Op == create {
			values[op.UniqueKey] = sources["businessKey"]
		}
		if i == 0 && p.guard != nil {
			values[p.guard.ReferenceField] = literal(p.guard.Rule)
			values[p.guard.ObservedField] = sources["revision"]
		}
		p.writes = append(p.writes, write{Op: op.Op, Model: op.Model, ID: op.ID, Values: values})
	}

	return nil
}

func (f fields) resolve(sources map[string]jsontext.Value) (map[string]jsontext.Value, error) {
	out := make(map[string]jsontext.Value, len(f))
	for k, m := range f {
		if m.Created != nil {
			out[k] = literal(map[string]int{"created": *m.Created})

			continue
		}
		v := m.Value
		if m.From != "" {
			v = sources[m.From]
		}
		if !scalar(v) {
			return nil, execution.ErrUnapproved
		}
		out[k] = v.Clone()
	}

	return out, nil
}

func (p *plan) effect(tok execution.Token) Effect {
	w := p.work

	return Effect{
		Token: tok, Action: p.Action, Key: p.key, Source: w.Input.Source, EventID: w.EventID, TraceID: w.TraceID,
		Actor: w.Actor, Principal: w.Principal, TriggerID: w.TriggerID, Revision: w.Revision, Fields: p.payload,
	}
}

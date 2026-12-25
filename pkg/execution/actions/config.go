// Package actions applies reviewed outputs of durable execution attempts.
package actions

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/google/uuid"
)

const (
	maxConfig = 4 << 20
	maxGroup  = 100
	maxFields = 32
	maxScalar = 4096
	maxBody   = 256 << 10
	create    = "create"
	update    = "update"
	active    = "active"
	pinned    = "pinned"
)

var (
	ErrConfig  = errors.New("invalid action deployment")
	name       = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,127}$`)
	identifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
	versioned  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*-v[1-9]\d*$`)
)

type binding struct {
	execution.Key
	execution.Action
}

type template struct {
	binding

	RunAs         string              `json:"runAs"`
	Result        execution.ValueType `json:"result"`
	VersionPolicy string              `json:"versionPolicy"`
	Writes        []operation         `json:"writes,omitempty"`
	Destination   string              `json:"destination,omitempty"`
	Payload       fields              `json:"payload,omitempty"`

	guard   *policy
	adapter Adapter
}

type operation struct {
	Op            string                    `json:"op"`
	Model         string                    `json:"model"`
	UniqueKey     string                    `json:"uniqueKey,omitempty"`
	ID            string                    `json:"id,omitempty"`
	RevisionField string                    `json:"revisionField,omitempty"`
	When          map[string]jsontext.Value `json:"when,omitempty"`
	Values        fields                    `json:"values"`
}

type fields map[string]mapping

type mapping struct {
	From    string         `json:"from,omitempty"`
	Value   jsontext.Value `json:"value,omitzero"`
	Created *int           `json:"created,omitempty"`
}

// Deployment attestation for the Cedar constraint on the first create.
// The rule is a fixed reference, never an ID supplied by the function.
type policy struct {
	execution.Key

	Model          string `json:"model"`
	Rule           string `json:"rule"`
	ReferenceField string `json:"referenceField"`
	ObservedField  string `json:"observedField"`
}

type config struct {
	Version   int        `json:"version"`
	Policies  []policy   `json:"cedarPolicies,omitempty"`
	Templates []template `json:"templates"`
}

type Executor struct {
	store     execution.Store
	registry  execution.Registry
	catalog   execution.Catalog
	authority *authz.Authority
	client    *http.Client
	templates map[binding]template
}

// Load reads a deployment-owned file. Never accept it from an invocation,
// a component, an application record or a trigger management request.
func Load(path string, store execution.Store, registry execution.Registry, catalog execution.Catalog, authority *authz.Authority, extra ...Registration) (*Executor, error) {
	if store == nil || registry == nil || catalog == nil || authority == nil {
		return nil, ErrConfig
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, ErrConfig
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxConfig+1))
	if err != nil || len(data) > maxConfig {
		return nil, ErrConfig
	}
	templates, err := decode(data, extra)
	if err != nil {
		return nil, err
	}

	return &Executor{
		store: store, registry: registry, catalog: catalog, authority: authority, templates: templates,
		client: &http.Client{
			Timeout:       5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func decode(data []byte, extra []Registration) (map[binding]template, error) {
	var cfg config
	if json.Unmarshal(data, &cfg, json.RejectUnknownMembers(true)) != nil || cfg.Version != 1 || len(cfg.Templates) == 0 {
		return nil, ErrConfig
	}
	adapters := make(map[string]Adapter)
	for _, r := range extra {
		if !identifier.MatchString(r.Name) || r.Adapter == nil || adapters[r.Name] != nil {
			return nil, ErrConfig
		}
		adapters[r.Name] = r.Adapter
	}
	policies := make(map[execution.Key]*policy)
	for i := range cfg.Policies {
		p := &cfg.Policies[i]
		if policies[p.Key] != nil || !validID(p.Tenant) || !identifier.MatchString(p.TriggerID) || !name.MatchString(p.Model) ||
			!validID(p.Rule) || !field(p.ReferenceField) || !field(p.ObservedField) || p.ReferenceField == p.ObservedField {
			return nil, ErrConfig
		}
		policies[p.Key] = p
	}
	templates := make(map[binding]template)
	for i := range cfg.Templates {
		t := cfg.Templates[i]
		if _, ok := templates[t.binding]; ok || !t.valid(policies[t.Key], adapters[t.Destination]) {
			return nil, ErrConfig
		}
		templates[t.binding] = t
	}

	return templates, nil
}

// CheckApproval validates all selectable outputs before the deployment is
// exposed. A mapped argument must exist in this version and be non-secret.
func (e *Executor) CheckApproval(a execution.Approval) error {
	visible := make(map[string]bool, len(a.Function.Inputs))
	for _, p := range a.Function.Inputs {
		visible[p.Name] = !p.Secret
	}
	for _, action := range a.Actions {
		t, ok := e.templates[binding{Key: a.Key, Action: action}]
		if !ok || t.RunAs != a.RunAs || t.Result != a.Function.Result || !t.Payload.available(visible) {
			return ErrConfig
		}
		for _, op := range t.Writes {
			if !op.Values.available(visible) {
				return ErrConfig
			}
		}
	}

	return nil
}

func (f fields) available(visible map[string]bool) bool {
	for _, m := range f {
		if param, ok := strings.CutPrefix(m.From, "argument."); ok && !visible[param] {
			return false
		}
	}

	return true
}

func validID(s string) bool {
	id, err := uuid.Parse(s)

	return err == nil && id != uuid.Nil && id.String() == s
}

func field(s string) bool {
	return s != "id" && s != "tenant" && name.MatchString(s)
}

func (t *template) valid(p *policy, adapter Adapter) bool {
	if !validID(t.Tenant) || !validID(t.RunAs) || !identifier.MatchString(t.TriggerID) || !identifier.MatchString(t.OutputID) ||
		len(t.ActionTemplate) > 128 || !versioned.MatchString(t.ActionTemplate) || t.Result != execution.Bool {
		return false
	}
	if t.Destination != "" {
		t.adapter = adapter

		return adapter != nil && t.VersionPolicy == pinned && len(t.Writes) == 0 && t.Payload.valid(nil)
	}
	if len(t.Payload) > 0 || len(t.Writes) == 0 || len(t.Writes) > maxGroup || t.Writes[0].Op != create {
		return false
	}
	seen := make(map[string]bool)
	for i, op := range t.Writes {
		if seen[op.Model] || !op.valid(t.Writes[:i]) {
			return false
		}
		seen[op.Model] = true
	}
	if t.VersionPolicy == pinned {
		return true
	}
	root := t.Writes[0]
	if t.VersionPolicy != active || p == nil || p.Model != root.Model {
		return false
	}
	for _, k := range []string{p.ReferenceField, p.ObservedField} {
		if _, set := root.Values[k]; set || root.UniqueKey == k {
			return false
		}
	}
	t.guard = p

	return true
}

func (o operation) valid(previous []operation) bool {
	if !name.MatchString(o.Model) || !o.Values.valid(previous) {
		return false
	}
	switch o.Op {
	case create:
		_, set := o.Values[o.UniqueKey]

		return !set && field(o.UniqueKey) && o.ID == "" && o.RevisionField == "" && len(o.When) == 0
	case update:
		_, set := o.Values[o.RevisionField]
		if set || o.UniqueKey != "" || !validID(o.ID) || !field(o.RevisionField) || len(o.When) == 0 || len(o.When) > maxFields {
			return false
		}
		for k, v := range o.When {
			if !field(k) || !scalar(v) {
				return false
			}
		}

		return true
	default:
		return false
	}
}

func (f fields) valid(previous []operation) bool {
	if len(f) == 0 || len(f) > maxFields {
		return false
	}
	for k, m := range f {
		if !field(k) || !m.valid(previous) {
			return false
		}
	}

	return true
}

func (m mapping) valid(previous []operation) bool {
	if m.Created != nil {
		i := *m.Created

		return m.From == "" && m.Value == nil && i >= 0 && i < len(previous) && previous[i].Op == create
	}
	if m.Value != nil {
		return m.From == "" && scalar(m.Value)
	}
	switch m.From {
	case "actor", "principal", "eventId", "triggerId", "revision", "result", "businessKey":
		return true
	default:
		arg, ok := strings.CutPrefix(m.From, "argument.")

		return ok && identifier.MatchString(arg)
	}
}

func scalar(v jsontext.Value) bool {
	if len(v) > maxScalar {
		return false
	}
	kind := v.Kind()
	if kind != jsontext.KindTrue && kind != jsontext.KindFalse && kind != jsontext.KindNumber && kind != jsontext.KindString {
		return false
	}
	var value any
	if json.Unmarshal(v, &value) != nil {
		return false
	}
	s, _ := value.(string)

	return !strings.ContainsRune(s, 0)
}

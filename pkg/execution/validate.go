package execution

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strings"
)

const (
	MaxSnapshotBytes = 64 << 10
	maxPayloadBytes  = 16 << 20
	maxInputs        = 64
)

var (
	identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	digest     = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	witName    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./:@-]{0,255}$`)
	eventField = regexp.MustCompile(`^event\.[A-Za-z_][A-Za-z0-9_-]{0,127}$`)
)

// DecodeSnapshot enforces the wire size and rejects unknown or duplicate keys.
// Use Validate against an independent approval before using the snapshot.
func DecodeSnapshot(raw []byte) (Snapshot, error) {
	var s Snapshot
	if len(raw) > MaxSnapshotBytes || json.Unmarshal(raw, &s, json.RejectUnknownMembers(true)) != nil {
		return Snapshot{}, fmt.Errorf("%w: snapshot JSON", ErrInvalid)
	}

	return s, nil
}

func (l Limits) valid() bool {
	return l.DeadlineMS > 0 && l.DeadlineMS <= 3_600_000 &&
		l.HostCallMS > 0 && l.HostCallMS <= l.DeadlineMS &&
		l.MemoryBytes > 0 && l.MemoryBytes <= 4<<30 &&
		l.TableElements > 0 && l.TableElements <= 1<<20 &&
		l.Instances > 0 && l.Instances <= 1024 &&
		l.InputBytes > 0 && l.InputBytes <= maxPayloadBytes &&
		l.ResultBytes > 0 && l.ResultBytes <= maxPayloadBytes
}

func (f FunctionVersion) validate() error {
	if !identifier.MatchString(f.ID) || !digest.MatchString(f.Digest) || !witName.MatchString(f.Export) ||
		!witName.MatchString(f.InterfaceVersion) || !identifier.MatchString(f.Pool) || !f.Limits.valid() {
		return fmt.Errorf("%w: function metadata or limits", ErrInvalid)
	}
	if f.Inputs == nil || len(f.Inputs) > maxInputs || f.AllowedImports == nil || len(f.AllowedImports) > 64 {
		return fmt.Errorf("%w: signature or imports", ErrInvalid)
	}
	if !f.Result.valid() || (f.Result == Bool && f.Limits.ResultBytes < 5) || (f.Result == String && f.Limits.ResultBytes < 2) {
		return fmt.Errorf("%w: result", ErrInvalid)
	}
	names := make(map[string]bool)
	for _, p := range f.Inputs {
		if !identifier.MatchString(p.Name) || !p.Type.valid() || names[p.Name] {
			return fmt.Errorf("%w: parameter", ErrInvalid)
		}
		names[p.Name] = true
	}
	imports := make(map[string]bool)
	for _, name := range f.AllowedImports {
		if !witName.MatchString(name) || imports[name] {
			return fmt.Errorf("%w: import", ErrInvalid)
		}
		imports[name] = true
	}

	return nil
}

func (s Source) valid() bool {
	if !identifier.MatchString(s.Binding) {
		return false
	}
	switch s.Type {
	case "stream":
		return identifier.MatchString(s.Channel)
	case "atom", "schedule":
		return s.Channel == ""
	default:
		return false
	}
}

// Validate checks the complete reviewed manifest and tenant grants, including
// the expected types of fields that will only arrive at event time.
func (s Snapshot) Validate(a Approval) error {
	t := s.Trigger
	if !identifier.MatchString(t.Tenant) || !identifier.MatchString(t.TriggerID) || t.Revision <= 0 ||
		!identifier.MatchString(t.RunAs) || !t.Source.valid() || !identifier.MatchString(s.TaskID) ||
		t.FunctionVersion != s.Function.ID {
		return fmt.Errorf("%w: trigger identity or source", ErrInvalid)
	}
	if err := s.Function.validate(); err != nil {
		return err
	}
	if t.Key != a.Key || t.RunAs != a.RunAs || t.Source != a.Source || s.TaskID != a.TaskID ||
		!reflect.DeepEqual(s.Function, a.Function) {
		return ErrUnapproved
	}
	if len(t.Filter) > 16 || t.Inputs == nil || len(t.Inputs) != len(s.Function.Inputs) {
		return fmt.Errorf("%w: filter or input count", ErrInvalid)
	}
	for field, expected := range t.Filter {
		if !eventField.MatchString(field) || !a.Fields[field].valid() {
			return ErrUnapproved
		}
		if _, err := scalar(expected, a.Fields[field]); err != nil {
			return err
		}
	}
	if t.OnTrue != nil {
		if s.Function.Result != Bool || !identifier.MatchString(t.OnTrue.ActionTemplate) ||
			!identifier.MatchString(t.OnTrue.OutputID) || !slices.Contains(a.Actions, *t.OnTrue) {
			return ErrUnapproved
		}
	}
	for _, p := range s.Function.Inputs {
		if err := t.Inputs[p.Name].validate(p, a); err != nil {
			return err
		}
	}
	if data, err := json.Marshal(s); err != nil || len(data) > MaxSnapshotBytes {
		return fmt.Errorf("%w: snapshot size", ErrInvalid)
	}

	// Even before an event arrives, reject inputs whose smallest possible
	// representation already exceeds the reviewed byte budget.
	_, err := s.arguments(nil, true)

	return err
}

func (m Mapping) validate(p Parameter, a Approval) error {
	switch {
	case p.Secret:
		if m.From != "" || m.Value != nil || !identifier.MatchString(m.SecretRef) || a.Secrets[p.Name] != m.SecretRef {
			return ErrUnapproved
		}
	case m.SecretRef != "":
		return ErrUnapproved
	case m.From != "":
		if m.Value != nil || !eventField.MatchString(m.From) || a.Fields[m.From] != p.Type {
			return fmt.Errorf("%w: input field or type", ErrInvalid)
		}
	default:
		_, err := scalar(m.Value, p.Type)

		return err
	}

	return nil
}

func (t ValueType) valid() bool {
	return t == F64 || t == Bool || t == String
}

var scalarTypes = map[jsontext.Kind]ValueType{
	jsontext.KindTrue:   Bool,
	jsontext.KindFalse:  Bool,
	jsontext.KindNumber: F64,
	jsontext.KindString: String,
}

func scalar(raw jsontext.Value, typ ValueType) (any, error) {
	// Reject arrays and objects before allocating an arbitrary nested value.
	var value any
	if len(raw) > maxPayloadBytes || !typ.valid() || scalarTypes[raw.Kind()] != typ || json.Unmarshal(raw, &value) != nil {
		return nil, fmt.Errorf("%w: expected bounded scalar", ErrInvalid)
	}
	// PostgreSQL cannot decode NUL in JSON strings and can echo the
	// offending argument in its error context. Reject it before storage.
	if str, ok := value.(string); ok && strings.IndexByte(str, 0) >= 0 {
		return nil, fmt.Errorf("%w: unsupported string character", ErrInvalid)
	}
	if n, ok := value.(float64); ok && math.IsInf(n, 0) {
		return nil, fmt.Errorf("%w: non-finite number", ErrInvalid)
	}

	return value, nil
}

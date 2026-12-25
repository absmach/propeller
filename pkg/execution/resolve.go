package execution

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Argument pins either a typed scalar or a secret grant. Never store resolved
// secret material in the receipt, run or snapshot.
type Argument struct {
	Name      string         `json:"name"`
	Type      ValueType      `json:"type"`
	Value     jsontext.Value `json:"value,omitzero"`
	SecretRef string         `json:"secretRef,omitempty"`
}

// Resolve uses trusted routing metadata separately from the bounded event
// object. Only call this on a verified snapshot. The returned arguments are
// independent of caller buffers and ordered as in the reviewed export.
func (s Snapshot) Resolve(tenant string, source Source, event map[string]jsontext.Value) ([]Argument, bool, error) {
	if tenant != s.Trigger.Tenant || source != s.Trigger.Source {
		return nil, false, nil
	}
	// Invalid present scalars take precedence over a non-match elsewhere.
	// Visit paths in order so even the first validation error is stable.
	matched := true
	for _, path := range slices.Sorted(maps.Keys(s.Trigger.Filter)) {
		expected := s.Trigger.Filter[path]
		raw, ok := event[strings.TrimPrefix(path, "event.")]
		if !ok {
			matched = false

			continue
		}
		// Validation established the approved scalar type of the constant.
		typ := scalarTypes[expected.Kind()]
		if scalarTypes[raw.Kind()] != typ {
			matched = false

			continue
		}
		want, err := scalar(expected, typ)
		if err != nil {
			return nil, false, err
		}
		got, err := scalar(raw, typ)
		if err != nil {
			return nil, false, err
		}
		if got != want {
			matched = false
		}
	}
	if !matched {
		return nil, false, nil
	}
	args, err := s.arguments(event, false)

	return args, err == nil, err
}

func (s Snapshot) arguments(event map[string]jsontext.Value, minimum bool) ([]Argument, error) {
	args := make([]Argument, 0, len(s.Function.Inputs))
	remaining := s.Function.Limits.InputBytes
	for _, p := range s.Function.Inputs {
		m := s.Trigger.Inputs[p.Name]
		raw := m.Value
		if m.From != "" {
			raw = event[strings.TrimPrefix(m.From, "event.")]
			if minimum {
				switch p.Type {
				case Bool:
					raw = jsontext.Value("true")
				case F64:
					raw = jsontext.Value("0")
				case String:
					raw = jsontext.Value(`""`)
				}
			}
		}
		remaining -= int64(len(raw))
		if remaining < 0 {
			return nil, fmt.Errorf("%w: input size", ErrInvalid)
		}
		if !p.Secret {
			if _, err := scalar(raw, p.Type); err != nil {
				return nil, err
			}
		}
		args = append(args, Argument{Name: p.Name, Type: p.Type, Value: raw.Clone(), SecretRef: m.SecretRef})
	}
	if data, err := json.Marshal(args); err != nil || int64(len(data)) > s.Function.Limits.InputBytes {
		return nil, fmt.Errorf("%w: input size", ErrInvalid)
	}

	return args, nil
}

// ResultAction validates a decoded result and returns only the configured
// action for true. The caller still checks current authority before effects.
func (s Snapshot) ResultAction(result jsontext.Value) (Action, bool, error) {
	if int64(len(result)) > s.Function.Limits.ResultBytes {
		return Action{}, false, fmt.Errorf("%w: result size", ErrInvalid)
	}
	value, err := scalar(result, s.Function.Result)
	if err != nil {
		return Action{}, false, err
	}
	if value == true && s.Trigger.OnTrue != nil {
		return *s.Trigger.OnTrue, true, nil
	}

	return Action{}, false, nil
}

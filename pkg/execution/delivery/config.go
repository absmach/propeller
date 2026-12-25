// Package delivery implements trusted, opt-in destinations for the action executor.
package delivery

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/actions"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/google/uuid"
)

var (
	ErrConfig      = errors.New("invalid delivery configuration")
	ErrDenied      = errors.New("delivery access denied")
	ErrUnavailable = errors.New("delivery unavailable")
	identifier     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	fieldName      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
)

// Config is a deployment binding. Authorize must check current grants and
// destination enablement on every call. Only ErrUnavailable is transient.
type Config struct {
	Name, Tenant, TriggerID, Principal string
	Action                             execution.Action
	Fields                             []string
	Timeout                            time.Duration
	Authorize                          func(context.Context, Access) error
}

type Operation string

const (
	Render   Operation = "render"
	Publish  Operation = "publish"
	Notify   Operation = "notify"
	Inspect  Operation = "inspect"
	Download Operation = "download"
)

// Access identifies exactly what the host must authorize. For Download,
// Actor is the authenticated reader, never the original requestor by default.
type Access struct {
	Source                                                execution.Source
	EventID                                               string
	Revision                                              int64
	Operation                                             Operation
	Tenant, Actor, Principal, Destination, TriggerID, Key string
	Action                                                execution.Action
	Recipient                                             string
	File                                                  Reference
}

type binding struct {
	db  *sql.DB
	cfg Config
}

func bind(db *sql.DB, cfg Config) (binding, error) {
	if db == nil || cfg.Authorize == nil || !identifier.MatchString(cfg.Name) ||
		!identifier.MatchString(cfg.Tenant) || !identifier.MatchString(cfg.TriggerID) ||
		!identifier.MatchString(cfg.Principal) || !identifier.MatchString(cfg.Action.OutputID) ||
		!identifier.MatchString(cfg.Action.ActionTemplate) || cfg.Timeout <= 0 || cfg.Timeout > 5*time.Minute ||
		len(cfg.Fields) == 0 || len(cfg.Fields) > 32 {
		return binding{}, ErrConfig
	}
	cfg.Fields = slices.Clone(cfg.Fields)
	for i, f := range cfg.Fields {
		if !fieldName.MatchString(f) || slices.Contains(cfg.Fields[:i], f) {
			return binding{}, ErrConfig
		}
		switch strings.ToLower(f) {
		case "url", "endpoint", "destination", "recipient", "to", "cc", "bcc", "headers", "authorization",
			"token", "file", "path", "bucket", "topic", "channel", "hops", "origin", "traceid", "deliveryid":
			return binding{}, ErrConfig
		}
	}

	return binding{db: db, cfg: cfg}, nil
}

func (b binding) valid(e actions.Effect) bool {
	in := execution.Input{Tenant: e.Tenant, Source: e.Source, EventID: e.EventID}
	if e.Tenant != b.cfg.Tenant || e.Principal != b.cfg.Principal || e.TriggerID != b.cfg.TriggerID ||
		e.Action != b.cfg.Action || e.Revision < 1 || e.Actor == "" || e.EventID == "" ||
		e.ID == uuid.Nil || e.AttemptID == uuid.Nil || e.Generation < 1 ||
		e.Key != actions.BusinessKey(in, e.TriggerID, e.OutputID) || len(e.Fields) != len(b.cfg.Fields) {
		return false
	}
	for _, f := range b.cfg.Fields {
		v := e.Fields[f]
		if len(v) == 0 || len(v) > 4096 || !v.IsValid() {
			return false
		}
		k := v.Kind()
		if k != jsontext.KindTrue && k != jsontext.KindFalse && k != jsontext.KindNumber && k != jsontext.KindString {
			return false
		}
	}

	return true
}

func (b binding) access(op Operation, e actions.Effect) Access {
	return Access{
		Operation: op, Tenant: b.cfg.Tenant, Actor: e.Actor, Principal: b.cfg.Principal,
		Destination: b.cfg.Name, TriggerID: b.cfg.TriggerID, Key: e.Key, Action: b.cfg.Action,
		Source: e.Source, EventID: e.EventID, Revision: e.Revision,
	}
}

func (b binding) check(ctx context.Context, access Access) error {
	err := b.cfg.Authorize(ctx, access)
	switch {
	case ctx.Err() != nil, errors.Is(err, ErrUnavailable), errors.Is(err, authz.ErrUnavailable),
		errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return ErrUnavailable
	case err != nil:
		return ErrDenied
	default:
		return nil
	}
}

// Only use before any externally visible submission.
func before(err error) execution.Delivery {
	if errors.Is(err, ErrDenied) {
		return execution.Refused
	}

	return execution.NotSent
}

// Bind the request to immutable routing, identity and selected values.
// Rotating a provider token or changing attempts cannot change this digest.
func (b binding) digest(e actions.Effect, route ...any) ([]byte, error) {
	data, err := json.Marshal([]any{
		b.cfg.Name, e.Key, e.Actor, e.Principal, e.Action,
		e.Revision, e.TraceID, e.Fields, route,
	}, json.Deterministic(true))
	if err != nil || len(data) > 256<<10 {
		return nil, ErrDenied
	}
	hash := sha256.Sum256(data)

	return hash[:], nil
}

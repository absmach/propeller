package operator

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"reflect"
	"time"

	"github.com/absmach/propeller/pkg/api/operations"
	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/absmach/propeller/pkg/execution/dispatch"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func safeCode(code string) string {
	switch code {
	case "", "artifact_mismatch", "not_ready", "unapproved", "invalid", "expired", "retired", "conflict", "changed", "immutable", "disabled", "oversized", "missing_or_hidden", "stale",
		"lease_expired", "reply_unknown", "delivery_unknown", "worker_timeout", "unavailable", "denied", "invalid_result", "rejected", "not_sent", "refused", "applying", "succeeded", "canceled", "held":
		return code
	default:
		return "unknown"
	}
}

// Source identifiers can contain an email address or an arbitrary reference.
// Retain canonical UUIDs and W3C trace IDs, fingerprint opaque values.
func correlation(id string) string {
	if id == "" {
		return ""
	}
	if u, err := uuid.Parse(id); err == nil && u.String() == id {
		return id
	}
	if _, err := trace.TraceIDFromHex(id); err == nil {
		return id
	}
	digest := sha256.Sum256([]byte(id))

	return "sha256:" + hex.EncodeToString(digest[:16])
}

func project(ctx context.Context, r execution.Run) operations.Run {
	v := operations.Run{
		ID: r.ID, ReceiptID: r.ReceiptID, EventID: correlation(r.EventID), TraceID: correlation(r.TraceID),
		Trigger: r.TriggerID, Revision: r.Revision, FunctionVersion: r.FunctionVersion, Digest: r.Digest,
		Generation: r.Generation, Status: r.State, Error: safeCode(r.Reason), CreatedAt: r.CreatedAt, DueAt: r.DueAt, FinishedAt: r.FinishedAt,
	}
	attrs := []attribute.KeyValue{attribute.String("execution.run", r.ID.String()), attribute.String("execution.event", v.EventID), attribute.String("execution.trace", v.TraceID)}
	if r.Action != nil {
		v.Action = &operations.Action{ID: r.Action.Key, Status: r.Action.State}
		attrs = append(attrs, attribute.String("execution.action", r.Action.Key.String()))
	}
	trace.SpanFromContext(ctx).AddEvent("execution.run", trace.WithAttributes(attrs...))

	return v
}

func validFilter(f operations.Filter) bool {
	if f.Limit < 1 || f.Limit > operations.MaxPage || (f.Trigger != "" && !identifier.MatchString(f.Trigger)) ||
		(!f.From.IsZero() && !f.Until.IsZero() && !f.From.Before(f.Until)) {
		return false
	}
	switch f.Status {
	case "", execution.Queued, execution.Running, execution.Applying, execution.Succeeded, execution.Failed, execution.Retryable, execution.Canceled, execution.Uncertain:
		return true
	default:
		return false
	}
}

func cursorScope(id authz.Identity, f operations.Filter) []byte {
	return []byte(id.Tenant + "|" + id.Subject + "|" + f.Trigger + "|" + string(f.Status) + "|" + f.From.UTC().Format(time.RFC3339Nano) + "|" + f.Until.UTC().Format(time.RFC3339Nano))
}

// A stored instant is an exact microsecond. Both >= from and < until
// therefore require rounding a fractional boundary toward the future.
func databaseBoundary(t time.Time) time.Time {
	return t.Add(time.Microsecond - time.Nanosecond).Truncate(time.Microsecond)
}

func (s *service) Runs(ctx context.Context, f operations.Filter) (operations.Page, error) {
	var empty operations.Page
	id, err := s.caller(ctx)
	if err != nil {
		return empty, err
	}
	if !validFilter(f) {
		return empty, execution.ErrInvalid
	}
	if err := s.cfg.Authority.Authorize(ctx, authz.List, id.Tenant, id.Tenant); err != nil {
		return empty, err
	}
	if f.Trigger != "" {
		if err := s.cfg.Authority.Authorize(ctx, authz.History, id.Tenant, f.Trigger); err != nil {
			return empty, err
		}
	}
	scope := cursorScope(id, f)
	h := execution.History{
		From: databaseBoundary(f.From), Until: databaseBoundary(f.Until),
		TriggerID: f.Trigger, State: f.Status, Limit: execution.MaxBatch,
	}
	if f.Cursor != "" {
		token, err := base64.RawURLEncoding.Strict().DecodeString(f.Cursor)
		if err != nil {
			return empty, execution.ErrInvalid
		}
		data, err := s.cursor.Open(nil, nil, token, scope)
		if err != nil || json.Unmarshal(data, &h.Before) != nil {
			return empty, execution.ErrInvalid
		}
	}
	rows, err := s.cfg.Store.List(ctx, id.Tenant, h)
	if err != nil {
		return empty, err
	}
	page := operations.Page{Runs: []operations.Run{}}
	// Limit the number of remote checks even for sparse grants. Continue
	// past hidden rows without leaking their keys or skipping visible work.
	for i := range rows {
		r := &rows[i]
		if r.Tenant != id.Tenant {
			return empty, execution.ErrUnapproved
		}
		// Check one additional visible row so a hidden tail doesn't produce
		// a continuation. At the scan cap continue even for an empty page.
		err := s.cfg.Authority.AuthorizeRun(ctx, authz.History, *r)
		if err != nil && !errors.Is(err, execution.ErrUnapproved) {
			return empty, err
		}
		if i == execution.MaxBatch-1 || (err == nil && len(page.Runs) == f.Limit) {
			r = &rows[i-1]
			data, err := json.Marshal(execution.Cursor{CreatedAt: r.CreatedAt, ID: r.ID})
			if err != nil {
				return empty, err
			}
			page.Next = base64.RawURLEncoding.EncodeToString(s.cursor.Seal(nil, nil, data, scope))

			break
		}
		if err == nil {
			page.Runs = append(page.Runs, project(ctx, *r))
		}
	}

	return page, nil
}

func (s *service) authorizedRun(ctx context.Context, id uuid.UUID, op authz.Operation) (execution.Run, error) {
	caller, err := s.caller(ctx)
	if err != nil {
		return execution.Run{}, err
	}
	key := execution.RunID{Tenant: caller.Tenant, ID: id}
	r, err := s.cfg.Store.Get(ctx, key)
	if err != nil {
		return execution.Run{}, err
	}
	if r.RunID != key {
		return execution.Run{}, execution.ErrNotFound
	}
	if err := s.cfg.Authority.AuthorizeRun(ctx, op, r); err != nil {
		return execution.Run{}, err
	}

	return r, nil
}

// An attempt can complete and create an action without advancing generation.
// Bracket the attempt page with matching full run reads. No transaction or
// lock spans an Atom authorization check. Bound retries on a busy run.
func (s *service) readHistory(ctx context.Context, id uuid.UUID, after int64, limit int) (execution.Run, []execution.Attempt, error) {
	for range 3 {
		r, err := s.authorizedRun(ctx, id, authz.History)
		if err != nil {
			return execution.Run{}, nil, err
		}
		attempts, err := s.cfg.Store.Attempts(ctx, r.RunID, after, limit)
		if err != nil {
			return execution.Run{}, nil, err
		}
		current, err := s.cfg.Store.Get(ctx, r.RunID)
		if err != nil {
			return execution.Run{}, nil, err
		}
		if reflect.DeepEqual(r, current) {
			return r, attempts, nil
		}
	}

	return execution.Run{}, nil, execution.ErrConflict
}

func (s *service) Run(ctx context.Context, id uuid.UUID, after int64, limit int) (operations.History, error) {
	var empty operations.History
	if after < 0 || limit < 1 || limit > operations.MaxPage {
		return empty, execution.ErrInvalid
	}
	r, attempts, err := s.readHistory(ctx, id, after, limit+1)
	if err != nil {
		return empty, err
	}
	history := operations.History{Run: project(ctx, r), Attempts: []operations.Attempt{}}
	for i := range attempts {
		a := &attempts[i]
		if a.RunID != r.RunID {
			return empty, execution.ErrUnapproved
		}
		if a.Generation > r.Generation {
			break
		}
		if len(history.Attempts) == limit {
			history.NextAfter = history.Attempts[limit-1].Generation

			break
		}
		history.Attempts = append(history.Attempts, operations.Attempt{
			ID: a.AttemptID, Stage: a.Stage, Generation: a.Generation, StartedAt: a.StartedAt, DispatchedAt: a.DispatchedAt,
			LeaseUntil: a.LeaseUntil, FinishedAt: a.FinishedAt, Outcome: safeCode(a.Outcome),
		})
		trace.SpanFromContext(ctx).AddEvent("execution.attempt", trace.WithAttributes(attribute.String("execution.run", id.String()), attribute.String("execution.attempt", a.AttemptID.String())))
	}

	return history, nil
}

func (s *service) Control(ctx context.Context, id uuid.UUID, op authz.Operation, generation int64) (operations.Acknowledgement, error) {
	var ack operations.Acknowledgement
	if generation < 0 || (op != authz.Retry && op != authz.Cancel) {
		return ack, execution.ErrInvalid
	}
	r, err := s.authorizedRun(ctx, id, op)
	if err != nil {
		return ack, err
	}
	_ = project(ctx, r)
	if generation != r.Generation {
		return ack, execution.ErrConflict
	}
	ack.Generation = generation
	if op == authz.Retry {
		if r.State != execution.Failed || (r.Action != nil && r.Action.State != execution.ActionFailed) {
			return ack, execution.ErrConflict
		}

		return ack, s.cfg.Store.Retry(ctx, r.RunID, generation)
	}
	if r.State != execution.Queued && r.State != execution.Running && r.State != execution.Applying && r.State != execution.Retryable {
		return ack, execution.ErrConflict
	}
	if r.Action != nil && r.Action.State != execution.ActionPending {
		return ack, execution.ErrConflict
	}
	err = s.cfg.Dispatcher.Cancel(ctx, r.RunID, generation)
	if errors.Is(err, dispatch.ErrCancelUnknown) {
		ack.Warning = "canceled_interrupt_unconfirmed"

		return ack, nil
	}

	return ack, err
}

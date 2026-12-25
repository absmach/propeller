package middleware

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"

	"github.com/absmach/propeller/pkg/api/operations"
	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

// OperatorRequest carries only the routing and concurrency information needed
// for auditing. Never pass the HTTP request or log returned errors.
type OperatorRequest struct {
	Operation            string
	Resource             string
	Generation, Revision int64
}

func fingerprint(id string) string {
	sum := sha256.Sum256([]byte(id))

	return hex.EncodeToString(sum[:12])
}

func (r OperatorRequest) Observe(ctx context.Context, logger *slog.Logger, call func(context.Context) (any, error)) (any, error) {
	switch r.Operation {
	case "register", "activate", "pause", "resume", "retry", "cancel", "list", "history", "version", "status", "metrics":
	default:
		return nil, execution.ErrInvalid
	}
	id, ok := authz.Caller(ctx)
	if !ok {
		return nil, authz.ErrUnauthorized
	}
	ctx, span := otel.Tracer("propeller/manager").Start(ctx, "execution."+r.Operation)
	defer span.End()
	result, err := call(ctx)
	outcome := "accepted"
	switch {
	case err == nil:
		if ack, ok := result.(operations.Acknowledgement); ok && ack.Warning != "" {
			outcome = "interrupt_unconfirmed"
		}
	case errors.Is(err, execution.ErrConflict), errors.Is(err, execution.ErrInactive):
		outcome = "conflict"
	case errors.Is(err, execution.ErrUnapproved), errors.Is(err, authz.ErrUnauthorized), errors.Is(err, execution.ErrNotFound):
		outcome = "denied_or_missing"
	case errors.Is(err, execution.ErrInvalid):
		outcome = "invalid"
	default:
		outcome = "failed"
	}
	if err != nil {
		span.SetStatus(codes.Error, outcome)
	}
	span.SetAttributes(attribute.String("execution.outcome", outcome))
	logger.InfoContext(ctx, "execution operation", "operation", r.Operation, "tenant", fingerprint(id.Tenant),
		"actor", fingerprint(id.Subject), "resource", fingerprint(r.Resource), "generation", r.Generation,
		"revision", r.Revision, "outcome", outcome, "trace", span.SpanContext().TraceID().String())

	return result, err
}

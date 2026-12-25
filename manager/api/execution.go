package api

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/absmach/propeller/manager/middleware"
	"github.com/absmach/propeller/manager/operator"
	"github.com/absmach/propeller/pkg/api/operations"
	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// WithExecution is opt-in. Wrap only the private Manager handler. The
// execution routes use direct Atom identity and individual resource grants,
// independently of the deployment-wide legacy admin gate.
func WithExecution(legacy http.Handler, c operator.Config) (http.Handler, error) {
	if legacy == nil {
		return nil, execution.ErrInvalid
	}
	svc, err := operator.New(c)
	if err != nil {
		return nil, err
	}
	mux := chi.NewRouter()
	mux.Use(func(next http.Handler) http.Handler { return middleware.ExecutionIdentity(c.Authority, next) })
	route := func(op string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			req := middleware.OperatorRequest{Operation: op, Resource: chi.URLParam(r, "id")}
			call, err := decodeOperator(r, svc, &req)
			if err != nil {
				operatorError(w, err)

				return
			}
			result, err := req.Observe(r.Context(), c.Logger, call)
			if err != nil {
				operatorError(w, err)

				return
			}
			if metrics, ok := result.(prometheus.Gatherer); ok {
				promhttp.HandlerFor(metrics, promhttp.HandlerOpts{}).ServeHTTP(w, r)

				return
			}
			b, err := json.Marshal(result)
			if err != nil {
				operatorError(w, err)

				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(b)
		}
	}
	mux.Get("/runs", route(listOp))
	mux.Get("/runs/{id}", route(historyOp))
	mux.Post("/runs/{id}/retry", route("retry"))
	mux.Post("/runs/{id}/cancel", route("cancel"))
	mux.Get("/triggers/{id}", route("status"))
	mux.Get("/triggers/{id}/versions/{version}", route("version"))
	for _, action := range []string{"register", operator.Activate, operator.Pause, operator.Resume} {
		mux.Post("/triggers/{id}/"+action, route(action))
	}
	mux.Get("/execution/metrics", route("metrics"))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		root, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		switch root {
		case "runs", "triggers", "execution":
			w.Header().Set("Cache-Control", "no-store")
			if r.URL.RawPath != "" || len(r.URL.RawQuery) > 2048 {
				operatorError(w, execution.ErrInvalid)

				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
			defer cancel()
			mux.ServeHTTP(w, r.WithContext(ctx))
		default:
			legacy.ServeHTTP(w, r)
		}
	}), nil
}

func operatorError(w http.ResponseWriter, err error) {
	status := http.StatusServiceUnavailable
	switch {
	case errors.Is(err, execution.ErrInvalid):
		status = http.StatusBadRequest
	case errors.Is(err, authz.ErrUnauthorized):
		status = http.StatusUnauthorized
	case errors.Is(err, execution.ErrNotFound), errors.Is(err, execution.ErrUnapproved):
		status = http.StatusNotFound
	case errors.Is(err, execution.ErrConflict), errors.Is(err, execution.ErrInactive), errors.Is(err, execution.ErrMismatch), errors.Is(err, execution.ErrNotReady):
		status = http.StatusConflict
	}
	http.Error(w, http.StatusText(status), status)
}

func validQuery(q url.Values, allowed ...string) bool {
	for name, values := range q {
		if !slices.Contains(allowed, name) || len(values) != 1 || values[0] == "" {
			return false
		}
	}

	return true
}

func historyQuery(q url.Values) (operations.Filter, int64, error) {
	f := operations.Filter{Limit: 25, Trigger: q.Get("trigger"), Status: execution.RunState(q.Get("status")), Cursor: q.Get("cursor")}
	var after int64
	var err error
	if value := q.Get("limit"); value != "" {
		f.Limit, err = strconv.Atoi(value)
		if err != nil || f.Limit < 1 || f.Limit > operations.MaxPage {
			return f, 0, execution.ErrInvalid
		}
	}
	if value := q.Get("after"); value != "" {
		after, err = strconv.ParseInt(value, 10, 64)
		if err != nil || after < 0 {
			return f, 0, execution.ErrInvalid
		}
	}
	for key, dst := range map[string]*time.Time{"from": &f.From, "until": &f.Until} {
		if value := q.Get(key); value != "" {
			*dst, err = time.Parse(time.RFC3339Nano, value)
			if err != nil || dst.IsZero() {
				return f, 0, execution.ErrInvalid
			}
		}
	}

	return f, after, nil
}

const (
	historyOp = "history"
	listOp    = "list"
)

type operatorCall func(context.Context) (any, error)

func decodeOperator(r *http.Request, svc operator.Service, req *middleware.OperatorRequest) (operatorCall, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, execution.ErrInvalid
	}
	op, id := req.Operation, req.Resource
	if op != listOp && op != historyOp && len(q) != 0 {
		return nil, execution.ErrInvalid
	}
	var run uuid.UUID
	if op == historyOp || op == "retry" || op == "cancel" {
		run, err = uuid.Parse(id)
		if err != nil || run == uuid.Nil || run.String() != id {
			return nil, execution.ErrInvalid
		}
	}
	switch op {
	case listOp, historyOp:
		f, after, err := historyQuery(q)
		if err != nil {
			return nil, err
		}
		if op == listOp && validQuery(q, "from", "until", "trigger", "status", "cursor", "limit") {
			req.Resource = f.Trigger

			return func(ctx context.Context) (any, error) { return svc.Runs(ctx, f) }, nil
		}
		if op == historyOp && validQuery(q, "after", "limit") {
			return func(ctx context.Context) (any, error) { return svc.Run(ctx, run, after, f.Limit) }, nil
		}

		return nil, execution.ErrInvalid
	case "status":
		return func(ctx context.Context) (any, error) { return svc.Status(ctx, id) }, nil
	case "version":
		return func(ctx context.Context) (any, error) { return svc.Version(ctx, id, chi.URLParam(r, "version")) }, nil
	case "metrics":
		return func(ctx context.Context) (any, error) { return svc.Metrics(ctx) }, nil
	}

	return decodeCommand(r, svc, req, run)
}

func decodeCommand(r *http.Request, svc operator.Service, req *middleware.OperatorRequest, run uuid.UUID) (operatorCall, error) {
	op, id := req.Operation, req.Resource
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return nil, execution.ErrInvalid
	}
	const maxBody = execution.MaxSnapshotBytes + 256
	b, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || len(b) > maxBody {
		return nil, execution.ErrInvalid
	}
	if op == "register" {
		var registration operations.Registration
		if json.Unmarshal(b, &registration, json.RejectUnknownMembers(true)) != nil || registration.Generation == nil {
			return nil, execution.ErrInvalid
		}
		req.Generation, req.Revision = *registration.Generation, registration.Snapshot.Trigger.Revision

		return func(ctx context.Context) (any, error) { return svc.Register(ctx, id, registration) }, nil
	}
	var command operations.Command
	if json.Unmarshal(b, &command, json.RejectUnknownMembers(true)) != nil || command.Generation == nil {
		return nil, execution.ErrInvalid
	}
	req.Generation, req.Revision = *command.Generation, command.Revision
	if op == "retry" || op == "cancel" {
		if command.Revision != 0 {
			return nil, execution.ErrInvalid
		}

		return func(ctx context.Context) (any, error) {
			return svc.Control(ctx, run, authz.Operation(op), req.Generation)
		}, nil
	}

	return func(ctx context.Context) (any, error) { return svc.Change(ctx, id, op, command) }, nil
}

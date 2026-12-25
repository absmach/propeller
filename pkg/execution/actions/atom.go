package actions

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"math"
	"net/http"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
)

var (
	ErrConflict = errors.New("action key or related record conflict")
	ErrRejected = errors.New("application rejected action")
	ErrChanged  = errors.New("application revision changed")
	ErrUnknown  = errors.New("action outcome unknown")
	errMissing  = errors.New("action key not visible")
)

type row map[string]jsontext.Value

func (r row) id(tenant string) (string, error) {
	var id, got string
	if json.Unmarshal(r["id"], &id) != nil || !validID(id) || json.Unmarshal(r["tenant"], &got) != nil || got != tenant {
		return "", ErrConflict
	}

	return id, nil
}

// Compare only mapped fields (and all of them). Extra application-managed
// fields, e.g. a later acknowledgement, do not belong to this write.
func (r row) matches(values map[string]jsontext.Value) bool {
	for k, v := range values {
		got := r[k]
		if got.Kind() != v.Kind() {
			return false
		}
		if v.Kind() == jsontext.KindString {
			var a, b string
			if json.Unmarshal(v, &a) != nil || json.Unmarshal(got, &b) != nil || a != b {
				return false
			}
		} else if !bytes.Equal(bytes.TrimSpace(got), bytes.TrimSpace(v)) {
			// In particular, never round two different Longs to the same f64.
			return false
		}
	}

	return true
}

func (e *Executor) call(ctx context.Context, access authz.Access, path string, data []byte, result any) int {
	req, err := access.Request(ctx, path, bytes.NewReader(data))
	if err != nil {
		return http.StatusForbidden
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(b) > maxBody || json.Unmarshal(b, result) != nil {
		return 0
	}

	return http.StatusOK
}

func (e *Executor) read(ctx context.Context, w execution.Work, path string, query map[string]any, result any) error {
	access, err := e.authority.AuthorizeAction(ctx, w.Run)
	if err != nil {
		return err
	}
	query["tenant_id"] = w.Tenant
	switch e.call(ctx, access, path, literal(query), result) {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		// V2 may conceal an inaccessible reference behind a 404.
		return execution.ErrUnapproved
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return ErrRejected
	default:
		return authz.ErrUnavailable
	}
}

func (e *Executor) record(ctx context.Context, p *plan, op operation) (row, error) {
	var r row
	if op.Op == update {
		query := map[string]any{"model": op.Model, "id": op.ID}
		if err := e.read(ctx, p.work, "/app/get", query, &r); err != nil {
			return nil, err
		}
		if id, err := r.id(p.Tenant); err != nil || id != op.ID {
			return nil, ErrConflict
		}

		return r, nil
	}
	query := map[string]any{
		"model": op.Model, "limit": 2,
		"filters": []map[string]string{{"field": op.UniqueKey, "op": "eq", "value": p.key}},
	}
	var resp struct {
		Items []row `json:"items"`
	}
	if err := e.read(ctx, p.work, "/app/list", query, &resp); err != nil {
		return nil, err
	}
	switch {
	case resp.Items == nil:
		return nil, authz.ErrUnavailable
	case len(resp.Items) == 0:
		return nil, errMissing
	case len(resp.Items) != 1:
		return nil, ErrConflict
	}

	return resp.Items[0], nil
}

// Absence is never evidence that a timed-out send did not commit.
func (e *Executor) verify(ctx context.Context, p *plan) error {
	ids := make([]string, len(p.Writes))
	for i, op := range p.Writes {
		r, err := e.record(ctx, p, op)
		if i != 0 && errors.Is(err, errMissing) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		ids[i], err = r.id(p.Tenant)
		if err != nil {
			return err
		}
		for k, v := range p.writes[i].Values {
			if c := op.Values[k].Created; c != nil {
				v = literal(ids[*c])
			}
			if !r.matches(map[string]jsontext.Value{k: v}) {
				return ErrConflict
			}
		}
	}

	return nil
}

// Observe every guarded update and recompute its eligibility, even after
// a known rollback. The revision never comes from a worker or event.
func (e *Executor) observe(ctx context.Context, p *plan) (bool, error) {
	changed := false
	for i, op := range p.Writes {
		if op.Op != update {
			continue
		}
		r, err := e.record(ctx, p, op)
		if err != nil {
			return false, err
		}
		var revision int64
		if !r.matches(op.When) || json.Unmarshal(r[op.RevisionField], &revision) != nil || revision < 1 || revision == math.MaxInt64 {
			return false, ErrRejected
		}
		prior := p.writes[i].ExpectedRevision
		changed = changed || (prior != 0 && prior != revision)
		p.writes[i].ExpectedRevision = revision
	}

	return changed, nil
}

func (e *Executor) conflict(ctx context.Context, p *plan) (execution.Delivery, error) {
	err := e.verify(ctx, p)
	switch {
	case err == nil:
		return execution.Confirmed, nil
	case errors.Is(err, errMissing):
		changed, err := e.observe(ctx, p)
		if err != nil {
			return execution.Refused, err
		}
		if changed {
			// The 409 rolled the entire transaction back. Only a fresh
			// claim may re-evaluate and submit against a new revision.
			return execution.NotSent, ErrChanged
		}

		return execution.Refused, ErrConflict
	case errors.Is(err, authz.ErrUnavailable):
		return execution.Unknown, ErrUnknown
	default:
		return execution.Refused, err
	}
}

func (e *Executor) send(ctx context.Context, p *plan, access authz.Access, body []byte) (execution.Delivery, error) {
	var reply struct {
		Items []struct {
			ID       string `json:"id"`
			Revision int64  `json:"revision"`
		} `json:"items"`
	}
	switch e.call(ctx, access, "/app/write", body, &reply) {
	case http.StatusOK:
		if len(reply.Items) != len(p.writes) {
			return execution.Unknown, ErrUnknown
		}
		for i, item := range reply.Items {
			op := p.writes[i]
			if !validID(item.ID) || (op.ID != "" && op.ID != item.ID) || item.Revision != op.ExpectedRevision+1 {
				return execution.Unknown, ErrUnknown
			}
		}

		return execution.Confirmed, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return execution.Refused, execution.ErrUnapproved
	case http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusNotFound:
		return execution.Refused, ErrRejected
	case http.StatusConflict:
		return e.conflict(ctx, p)
	default:
		return execution.Unknown, ErrUnknown
	}
}

package atomsource

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
)

const invalid = "invalid"

var (
	errHidden    = errors.New("missing or hidden")
	errOversized = errors.New("atom response too large")
)

type record map[string]jsontext.Value

func (r record) text(k string) string {
	var x string
	if json.Unmarshal(r[k], &x) != nil {
		return ""
	}

	return x
}

func (s *Service) call(ctx context.Context, m mapping, path string, body map[string]any, out any) error {
	body["tenant_id"] = m.Tenant
	body["model"] = m.Model
	b, err := json.Marshal(body)
	if err != nil {
		return execution.ErrInvalid
	}
	grant, err := s.auth.AuthorizeService(ctx, authz.ReadConfig, m.Tenant, m.Binding)
	if err != nil {
		return err
	}
	req, err := grant.Request(ctx, path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return authz.ErrUnavailable
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return execution.ErrUnapproved
	case http.StatusNotFound:
		return errHidden
	default:
		return authz.ErrUnavailable
	}
	const maxResponse = 2 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if len(data) > maxResponse {
		return errOversized
	}
	if err != nil || json.Unmarshal(data, out) != nil {
		return authz.ErrUnavailable
	}

	return nil
}

func (s *Service) get(ctx context.Context, m mapping, id string) (record, error) {
	var row record
	if err := s.call(ctx, m, "/app/get", map[string]any{"id": id}, &row); err != nil {
		return nil, err
	}
	if row.text("id") != id || (row["tenant"] != nil && row.text("tenant") != m.Tenant) {
		return nil, execution.ErrInvalid
	}

	return row, nil
}

func reason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, errOversized):
		return "oversized"
	case errors.Is(err, errHidden):
		return "missing_or_hidden"
	case errors.Is(err, authz.ErrUnauthorized), errors.Is(err, execution.ErrUnapproved):
		return "denied"
	case errors.Is(err, execution.ErrInvalid):
		return invalid
	case errors.Is(err, execution.ErrNotReady):
		return "not_ready"
	case errors.Is(err, execution.ErrMismatch):
		return "artifact_mismatch"
	default:
		return "unavailable"
	}
}

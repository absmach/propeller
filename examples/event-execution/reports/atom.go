// Package reports is a synthetic, single-definition application for the
// event-execution fixture. The deployment, never the request, owns the routes.
package reports

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/absmach/propeller/pkg/execution/delivery"
)

type record map[string]any

type application struct {
	Tenant, Other, URL, Rights, Definition, Digest string
	IDs                                            map[string]string
	dir                                            string
	authority                                      *authz.Authority
}

var client = &http.Client{
	Transport:     &http.Transport{},
	Timeout:       5 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (a *application) token(role string) (string, error) {
	b, err := os.ReadFile(filepath.Join(a.dir, role+".token"))
	return string(b), err
}

func request(req *http.Request, out any) error {
	resp, err := client.Do(req)
	if err != nil {
		return delivery.ErrUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusBadRequest:
		return execution.ErrInvalid
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return delivery.ErrDenied
	case http.StatusConflict:
		return execution.ErrConflict
	case http.StatusOK, http.StatusCreated:
	default:
		return delivery.ErrUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, (256<<10)+1))
	if err != nil || len(raw) > 256<<10 || (out != nil && json.Unmarshal(raw, out) != nil) {
		return delivery.ErrUnavailable
	}
	return nil
}

func (a *application) post(ctx context.Context, role, path string, body record, out any) error {
	token, err := a.token(role)
	if err != nil {
		return delivery.ErrUnavailable
	}
	return a.postToken(ctx, token, path, body, out)
}

func (a *application) postToken(ctx context.Context, token, path string, body record, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.URL+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	return request(req, out)
}

// The dedicated checker can ask about a named subject, but cannot read a
// reading, write progress, retrieve an object or administer the application.
func (a *application) check(ctx context.Context, subject, action string) error {
	checker, err := a.token("checker")
	if err != nil {
		return delivery.ErrUnavailable
	}
	return a.checkWith(ctx, checker, subject, action)
}

func (a *application) checkWith(ctx context.Context, token, subject, action string) error {
	input := record{"tenantId": a.Tenant, "subjectId": subject, "action": action, "model": "ReportDefinition", "id": a.Definition}
	var answer struct {
		Data   struct{ AuthzCheck struct{ Allowed *bool } }
		Errors []json.RawMessage
	}
	err := a.postToken(ctx, token, "/graphql", record{
		"query":     "mutation($i:AuthzCheckInput!){authzCheck(input:$i){allowed}}",
		"variables": record{"i": input},
	}, &answer)
	if errors.Is(err, delivery.ErrDenied) {
		return err
	}
	if err != nil || len(answer.Errors) != 0 || answer.Data.AuthzCheck.Allowed == nil {
		return delivery.ErrUnavailable
	}
	if !*answer.Data.AuthzCheck.Allowed {
		return delivery.ErrDenied
	}
	return nil
}

func (a *application) list(ctx context.Context, role, model, key, value string) ([]record, error) {
	var page struct{ Items []record }
	body := record{"tenant_id": a.Tenant, "model": model, "limit": 64,
		"filters": []record{{"field": key, "op": "eq", "value": value}}}
	err := a.post(ctx, role, "/app/list", body, &page)
	if err != nil {
		return nil, err
	}
	if page.Items == nil || len(page.Items) >= 64 {
		return nil, delivery.ErrUnavailable
	}
	return page.Items, nil
}

// A lost write response or a duplicate key is resolved only by matching
// every immutable field under the service's current scoped read grant.
func (a *application) append(ctx context.Context, model, key string, values record) error {
	body := record{"tenant_id": a.Tenant, "writes": []record{{"op": "create", "model": model, "values": values}}}
	err := a.post(ctx, "writer", "/app/write", body, nil)
	if err == nil || errors.Is(err, delivery.ErrDenied) {
		return err
	}
	rows, readErr := a.list(ctx, "writer", model, key, values[key].(string))
	if errors.Is(readErr, delivery.ErrDenied) {
		return readErr
	}
	if readErr != nil || len(rows) != 1 {
		return delivery.ErrUnavailable
	}
	tenant, ok := rows[0]["tenant"].(string)
	if !ok || tenant == "" {
		return delivery.ErrUnavailable
	}
	if tenant != a.Tenant {
		return delivery.ErrDenied
	}
	for k, v := range values {
		if !reflect.DeepEqual(rows[0][k], v) {
			return delivery.ErrDenied
		}
	}
	return nil
}

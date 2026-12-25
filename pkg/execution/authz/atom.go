// Package authz binds execution operations to application-defined Atom V2
// permissions. Only trusted Manager code should hold an Authority.
package authz

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/google/uuid"
)

var (
	ErrUnauthorized = errors.New("invalid execution identity")
	ErrUnavailable  = errors.New("execution authority unavailable")
	errConfig       = errors.New("invalid execution authority configuration")
)

const maxToken = 8192

type Identity struct {
	Tenant  string `json:"tenant_id"`
	Subject string `json:"entity_id"`
}

type account struct {
	Subject   string `json:"subject"`
	TokenFile string `json:"tokenFile"`
}

type permission struct {
	Model  string `json:"model"`
	Record string `json:"record"`
	Action string `json:"action"`
}

func validID(id string) bool {
	u, err := uuid.Parse(id)

	return err == nil && u != uuid.Nil && u.String() == id
}

func (p permission) valid() bool {
	return validID(p.Record) && p.Model != "" && p.Action != "" && p.Action != "check_access"
}

func validToken(token string) bool {
	return token != "" && len(token) <= maxToken && strings.IndexFunc(token, func(r rune) bool {
		return r < '!' || r > '~' || r == ','
	}) == -1
}

// Access is for one immediate call by a trusted adapter. It is intentionally
// opaque, must never be persisted, and cannot address a different Atom origin.
type Access struct {
	base, bearer string
	write        bool
}

func (Access) String() string   { return "[redacted]" }
func (Access) GoString() string { return "[redacted]" }

func (s Access) Request(ctx context.Context, path string, body io.Reader) (*http.Request, error) {
	allowed := path == "/app/get" || path == "/app/list" || (s.write && path == "/app/write")
	if s.bearer == "" || !allowed {
		return nil, execution.ErrUnapproved
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base+path, body)
	if err != nil {
		return nil, execution.ErrUnapproved
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.bearer)

	return req, nil
}

func readFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errConfig
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil, errConfig
	}

	return b, nil
}

func (a *Authority) call(ctx context.Context, bearer, path string, in, out any) error {
	var body []byte
	method := http.MethodGet
	if in != nil {
		method = http.MethodPost
		var err error
		body, err = json.Marshal(in)
		if err != nil {
			return ErrUnavailable
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, bytes.NewReader(body))
	if err != nil {
		return ErrUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return ErrUnavailable
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return ErrUnauthorized
	case http.StatusOK:
	default:
		return ErrUnavailable
	}
	const maxResponse = 64 << 10
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(b) > maxResponse || json.Unmarshal(b, out) != nil {
		return ErrUnavailable
	}

	return nil
}

func (a *Authority) inspect(ctx context.Context, bearer string) (Identity, error) {
	if !validToken(bearer) {
		return Identity{}, ErrUnauthorized
	}
	var state struct {
		Identity

		Active    *bool      `json:"active"`
		ExpiresAt *time.Time `json:"expires_at"`
	}
	if err := a.call(ctx, bearer, "/auth/introspect", nil, &state); err != nil {
		return Identity{}, err
	}
	// V2 normally omits expiry and rejects expired or revoked tokens with
	// HTTP 401. Never infer a tenant from a platform session.
	if state.Active == nil {
		return Identity{}, ErrUnavailable
	}
	if !*state.Active || !validID(state.Subject) || !validID(state.Tenant) ||
		(state.ExpiresAt != nil && !time.Now().Before(*state.ExpiresAt)) {
		return Identity{}, ErrUnauthorized
	}

	return state.Identity, nil
}

func (a *Authority) credential(ctx context.Context, tenant string, c account) (Access, error) {
	raw, err := readFile(c.TokenFile, maxToken+2)
	if err != nil {
		return Access{}, ErrUnavailable
	}
	token := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	id, err := a.inspect(ctx, token)
	if err != nil {
		return Access{}, err
	}
	if id != (Identity{Tenant: tenant, Subject: c.Subject}) {
		return Access{}, execution.ErrUnapproved
	}

	return Access{base: a.base, bearer: token}, nil
}

type graphql struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
}

func (a *Authority) check(ctx context.Context, bearer string, id Identity, p permission) error {
	in := graphql{
		Query: "mutation($i:AuthzCheckInput!){authzCheck(input:$i){allowed}}",
		Variables: map[string]any{"i": map[string]string{
			"tenantId": id.Tenant, "subjectId": id.Subject, "model": p.Model, "id": p.Record, "action": p.Action,
		}},
	}
	var out struct {
		Data struct {
			Check struct {
				Allowed *bool `json:"allowed"`
			} `json:"authzCheck"`
		} `json:"data"`
		Errors []jsontext.Value `json:"errors"`
	}
	if err := a.call(ctx, bearer, "/graphql", in, &out); err != nil {
		return err
	}
	if len(out.Errors) != 0 || out.Data.Check.Allowed == nil {
		return ErrUnavailable
	}
	if !*out.Data.Check.Allowed {
		return execution.ErrUnapproved
	}

	return nil
}

// V2 cannot issue a scoped check_access credential. Require an isolated
// tenant member with exactly the application's dedicated role, then verify
// that this particular token can actually check another subject.
func (a *Authority) checker(ctx context.Context, t *tenant) (Access, error) {
	c, err := a.credential(ctx, t.ID, t.Checker)
	if err != nil {
		return Access{}, err
	}
	var out struct {
		Data struct {
			Roles []string `json:"myTenantRoles"`
		} `json:"data"`
		Errors []jsontext.Value `json:"errors"`
	}
	in := graphql{Query: "query($id:ID!){myTenantRoles(tenantId:$id)}", Variables: map[string]any{"id": t.ID}}
	if err := a.call(ctx, c.bearer, "/graphql", in, &out); err != nil {
		return Access{}, err
	}
	// A missing or partial GraphQL result is not evidence that a role
	// was removed. Only a successful role list can definitively deny.
	if len(out.Errors) != 0 || out.Data.Roles == nil {
		return Access{}, ErrUnavailable
	}
	if len(out.Data.Roles) != 1 || out.Data.Roles[0] != t.CheckerRole {
		return Access{}, execution.ErrUnapproved
	}
	id := Identity{Tenant: t.ID, Subject: t.Checker.Subject}
	if err := a.check(ctx, c.bearer, id, permission{Model: "Tenant", Record: t.ID, Action: "check_access"}); err != nil {
		return Access{}, err
	}

	return c, nil
}

func atomURL(s string) (string, error) {
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", errConfig
	}
	localHTTP := u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")
	if u.Scheme != "https" && !localHTTP {
		return "", errConfig
	}

	return u.Scheme + "://" + u.Host, nil
}

package middleware

import (
	"errors"
	"net/http"
	"strings"

	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/absmach/propeller/pkg/plugin"
)

// ExecutionIdentity authenticates directly at Atom. Forwarded identities
// are never credentials, including on requests from a local reverse proxy.
// Downstream handlers must check the operation on the resolved resource.
func ExecutionIdentity(a *authz.Authority, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, err := a.Authenticate(r.Context(), bearer(r))
		if err != nil {
			if errors.Is(err, authz.ErrUnavailable) {
				w.WriteHeader(http.StatusServiceUnavailable)

				return
			}
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.WriteHeader(http.StatusUnauthorized)

			return
		}
		id, _ := authz.Caller(ctx)
		ctx = plugin.ContextWithAuth(ctx, plugin.AuthContext{UserID: id.Subject})
		r = r.WithContext(ctx)
		r.Header.Del("Authorization")
		next.ServeHTTP(w, r)
	})
}

// LegacyAdmin protects the single-deployment task, job, FL, workflow,
// proplet and metrics endpoints. Durable operator routes have finer gates.
func LegacyAdmin(a *authz.Authority, tenant string, next http.Handler) http.Handler {
	return ExecutionIdentity(a, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := a.Authorize(r.Context(), authz.Admin, tenant, tenant); err != nil {
			if errors.Is(err, authz.ErrUnavailable) {
				w.WriteHeader(http.StatusServiceUnavailable)

				return
			}
			w.WriteHeader(http.StatusForbidden)

			return
		}
		next.ServeHTTP(w, r)
	}))
}

func bearer(r *http.Request) string {
	for name := range r.Header {
		switch strings.ToLower(strings.ReplaceAll(name, "_", "-")) {
		case "x-user-id", "x-tenant-id", "x-tenant", "x-actor", "x-principal", "x-run-as",
			"x-forwarded-user", "x-forwarded-user-id", "x-forwarded-tenant", "x-forwarded-tenant-id",
			"x-forwarded-authorization", "x-auth-request-user", "x-authenticated-user", "x-entity-id", "x-scope":
			return ""
		}
	}
	for name := range r.URL.Query() {
		switch strings.ToLower(name) {
		case "tenant", "tenant_id", "tenantid", "actor", "user_id", "userid", "runas", "run_as", "principal", "scope", "access_token":
			return ""
		}
	}
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return ""
	}
	scheme, token, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}

	return token
}

package atomsdk_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/absmach/propeller/pkg/atomsdk"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestRedactedFailures(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusOK, http.StatusUnauthorized} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			const secret = "operator-secret"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				if r.URL.Path == "/auth/login" && status == http.StatusOK {
					fmt.Fprint(w, `{"token":"bearer"}`)

					return
				}
				fmt.Fprint(w, `{"errors":[{"message":"operator-secret","extensions":{"code":"operator-secret"}}]}`)
			}))
			defer server.Close()
			s, err := atomsdk.New(atomsdk.Config{AtomURL: server.URL}).Login(t.Context(), "admin", secret)
			if status == http.StatusOK {
				require.NoError(t, err)
				_, err = s.SharedKey(t.Context(), "account", "")
			}
			require.Error(t, err)
			require.NotContains(t, err.Error(), secret)
		})
	}
}

func TestAtomContracts(t *testing.T) {
	t.Parallel()
	tenant, entity, channel, credential := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			t.Error("unexpected request")
		}
		if r.URL.Path == "/auth/login" {
			var login map[string]string
			if json.NewDecoder(r.Body).Decode(&login) != nil || login["identifier"] != "operator" || login["secret"] != "password" || login["kind"] != "password" {
				t.Error("invalid login")
			}
			fmt.Fprint(w, `{"token":"operator-token"}`)

			return
		}
		if r.URL.Path != "/graphql" || r.Header.Get("Authorization") != "Bearer operator-token" {
			t.Error("missing operator authentication")
		}
		var q struct {
			Query     string
			Variables map[string]any
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
		}
		switch {
		case strings.Contains(q.Query, "tenants("):
			fmt.Fprint(w, `{"data":{"tenants":{"items":[]}}}`)
		case strings.Contains(q.Query, "createTenant("):
			fmt.Fprintf(w, `{"data":{"createTenant":{"id":%q,"name":"plant","status":"active"}}}`, tenant)
		case strings.Contains(q.Query, "entities("):
			fmt.Fprint(w, `{"data":{"entities":{"items":[]}}}`)
		case strings.Contains(q.Query, "createEntity("):
			if !strings.Contains(q.Query, "kind:service") || q.Variables["tid"] != tenant || q.Variables["id"] != entity {
				t.Error("service contract")
			}
			fmt.Fprintf(w, `{"data":{"createEntity":{"id":%q,"kind":"service","tenantId":%q,"name":"worker","externalId":"ref","status":"active"}}}`, entity, tenant)
		case strings.Contains(q.Query, "appList("):
			fmt.Fprint(w, `{"data":{"appList":{"items":[]}}}`)
		case strings.Contains(q.Query, "appCreate("):
			input, ok := q.Variables["i"].(map[string]any)
			if !ok || input["model"] != "PropellerChannel" || input["tenant_id"] != tenant {
				t.Error("invalid app record")
			}
			fmt.Fprintf(w, `{"data":{"appCreate":{"id":%q}}}`, channel)
		case strings.Contains(q.Query, "addTenantMember("):
			fmt.Fprint(w, `{"data":{"addTenantMember":true}}`)
		case strings.Contains(q.Query, "createSharedKey("):
			fmt.Fprintf(w, `{"data":{"createSharedKey":{"credentialId":%q,"key":"mqtt"}}}`, credential)
		case strings.Contains(q.Query, "revokeCredential("):
			if q.Variables["cid"] != credential || q.Variables["id"] != entity {
				t.Error("unscoped revocation")
			}
			fmt.Fprint(w, `{"data":{"revokeCredential":true}}`)
		case strings.Contains(q.Query, "appDelete("):
			fmt.Fprint(w, `{"data":{"appDelete":true}}`)
		case strings.Contains(q.Query, "deleteEntity("):
			fmt.Fprint(w, `{"data":{"deleteEntity":true}}`)
		default:
			t.Errorf("unexpected operation %s", q.Query)
		}
	}))
	defer server.Close()
	ctx := t.Context()
	s, err := atomsdk.New(atomsdk.Config{AtomURL: server.URL}).Login(ctx, "operator", "password")
	require.NoError(t, err)
	require.NoError(t, s.EnsureTenant(ctx, tenant, "plant", true))
	require.NoError(t, s.EnsureService(ctx, tenant, entity, "worker", "ref", true))
	require.NoError(t, s.AddTenantMember(ctx, tenant, entity))
	id, err := s.EnsureChannel(ctx, tenant, "deployment", "control", "")
	require.NoError(t, err)
	require.Equal(t, channel, id)
	key, err := s.SharedKey(ctx, entity, "")
	require.NoError(t, err)
	require.Equal(t, credential, key.CredentialID)
	require.NoError(t, s.Revoke(ctx, entity, key.CredentialID))
	require.NoError(t, s.DeleteChannel(ctx, tenant, channel))
	require.NoError(t, s.DeleteEntity(ctx, entity))
}

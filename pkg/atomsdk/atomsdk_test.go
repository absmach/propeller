package atomsdk_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/absmach/propeller/pkg/atomsdk"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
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
				_, err = s.CreateSharedKey(t.Context(), "account", secret)
			}
			require.Error(t, err)
			require.NotContains(t, err.Error(), secret)
		})
	}
}

func TestServiceRetirement(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"active", "inactive", "suspended", "deleted", "unknown", ""} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/auth/login" {
					fmt.Fprint(w, `{"token":"operator"}`)

					return
				}
				var q struct{ Query string }
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&q))
				assert.Contains(t, q.Query, "entities(")
				fmt.Fprintf(w, `{"data":{"entities":{"items":[{"id":"e","kind":"service","tenantId":"t","name":"worker","externalId":"ref","status":%q}]}}}`, status)
			}))
			defer server.Close()
			ctx := t.Context()
			s, err := atomsdk.New(atomsdk.Config{AtomURL: server.URL}).Login(ctx, "operator", "test")
			require.NoError(t, err)
			for _, create := range []bool{false, true} {
				err = s.EnsureService(ctx, "t", "e", "worker", "ref", create)
				require.Equal(t, status == "active", err == nil)
			}
			err = s.VerifyRetiringService(ctx, "t", "e", "worker", "ref")
			require.Equal(t, status == "active" || status == "inactive" || status == "suspended", err == nil)
			require.Error(t, s.VerifyRetiringService(ctx, "other", "e", "worker", "ref"))
			require.Error(t, s.VerifyRetiringService(ctx, "t", "e", "worker", "other"))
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
			assert.Equal(t, "mqtt", q.Variables["key"])
			assert.Contains(t, q.Query, "key:$key")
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
	key, err := s.CreateSharedKey(ctx, entity, "mqtt")
	require.NoError(t, err)
	require.Equal(t, credential, key.CredentialID)
	require.NoError(t, s.Revoke(ctx, entity, key.CredentialID))
	require.NoError(t, s.DeleteChannel(ctx, tenant, channel))
	require.NoError(t, s.DeleteEntity(ctx, entity))
}

type participantCase struct {
	name                     string
	assign, present, wrongID bool
}

func TestParticipantReconciliation(t *testing.T) {
	t.Parallel()
	for _, tc := range []participantCase{
		{name: "add", assign: true},
		{name: "replay", assign: true, present: true},
		{name: "remove after tenant permission lost", present: true},
		{name: "wrong record", assign: true, wrongID: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			channel, tenant, member := uuid.NewString(), uuid.NewString(), uuid.NewString()
			var writes atomic.Int32
			server := tc.participants(t, tenant, channel, member, &writes)
			defer server.Close()
			s, err := atomsdk.New(atomsdk.Config{AtomURL: server.URL}).Login(t.Context(), "operator", "test")
			require.NoError(t, err)
			err = s.SetParticipant(t.Context(), tenant, channel, member, tc.assign)
			if tc.wrongID {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			if tc.assign == tc.present {
				require.Zero(t, writes.Load())
			} else {
				require.Equal(t, int32(1), writes.Load())
			}
		})
	}
}

func (tc participantCase) participants(t *testing.T, tenant, channel, member string, writes *atomic.Int32) *httptest.Server {
	t.Helper()
	cursor := uuid.NewString()

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/login" {
			fmt.Fprint(w, `{"token":"operator"}`)

			return
		}
		var q struct {
			Query     string
			Variables struct{ I map[string]any }
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)

			return
		}
		in := q.Variables.I
		switch {
		case strings.Contains(q.Query, "appListMembers("):
			if in["tenant_id"] != tenant || in["id"] != channel || in["field"] != "participants" {
				t.Error("wrong participant query")
			}
			switch {
			case in["after"] == nil:
				fmt.Fprintf(w, `{"data":{"appListMembers":{"items":[{"id":%q}],"next":%q}}}`, cursor, cursor)
			case in["after"] != cursor:
				t.Error("wrong cursor")
			case tc.present && writes.Load() == 0:
				fmt.Fprintf(w, `{"data":{"appListMembers":{"items":[{"id":%q}],"next":null}}}`, member)
			default:
				fmt.Fprint(w, `{"data":{"appListMembers":{"items":[],"next":null}}}`)
			}
		case strings.Contains(q.Query, "appMembers("):
			writes.Add(1)
			if in["member"] != member || in["remove"] != !tc.assign || in["id"] != channel || in["tenant_id"] != tenant {
				t.Error("wrong membership change")
			}
			id := channel
			if tc.wrongID {
				id = uuid.NewString()
			}
			fmt.Fprintf(w, `{"data":{"appMembers":{"id":%q}}}`, id)
		case strings.Contains(q.Query, "authzCheck("):
			fmt.Fprintf(w, `{"data":{"authzCheck":{"allowed":%t}}}`, tc.assign)
		default:
			t.Error("unexpected request")
		}
	}))
}

func TestRateLimitOnlyRetriesReads(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/login" {
			fmt.Fprint(w, `{"token":"operator"}`)

			return
		}
		if calls.Add(1) == 2 {
			fmt.Fprint(w, `{"data":{"credentials":{"items":[]}}}`)

			return
		}
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	s, err := atomsdk.New(atomsdk.Config{AtomURL: server.URL}).Login(t.Context(), "admin", "secret")
	require.NoError(t, err)
	entity := uuid.NewString()
	_, err = s.ActiveKeys(t.Context(), entity)
	require.NoError(t, err)
	require.Equal(t, int32(2), calls.Load())
	_, err = s.CreateSharedKey(t.Context(), entity, "test-key")
	require.ErrorContains(t, err, "429")
	require.Equal(t, int32(3), calls.Load())
	_, err = s.ActiveKeys(t.Context(), entity)
	require.ErrorContains(t, err, "429")
	require.Equal(t, int32(6), calls.Load())
}

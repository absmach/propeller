package cli //nolint:testpackage

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/absmach/propeller/pkg/atomsdk"
	"github.com/google/uuid"
	"github.com/pelletier/go-toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCredentialRecovery(t *testing.T) {
	t.Parallel()
	c := component{Phase: pending, IssueHash: fingerprint("replacement")}
	key, err := c.candidate([]string{"issued"})
	require.NoError(t, err)
	require.Equal(t, "issued", key)
	c.CredentialID = "old"
	c.Phase = rotate
	for _, keys := range [][]string{{"old", "new"}, {"new", "old"}, {"new"}} {
		key, err = c.candidate(keys)
		require.NoError(t, err)
		require.Equal(t, "new", key)
	}
	_, err = c.candidate([]string{"old", "new", "other"})
	require.Error(t, err)
	c.Phase = ready
	_, err = c.candidate(nil)
	require.Error(t, err, "a normal retry must never reissue a revoked key")
	_, err = c.candidate([]string{"old", "unrelated"})
	require.Error(t, err, "a fresh rotation must not adopt an unrelated key")
}

func TestProvisionInventory(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "config.toml")
	lock, err := lockDeployment(file)
	require.NoError(t, err)
	defer lock.Close()
	_, err = lockDeployment(file)
	require.Error(t, err)
	d := inventory{Version: 2, TenantID: uuid.NewString(), Deployment: uuid.NewString(), ChannelID: uuid.NewString()}
	d.add(manager, "")
	for range 2 {
		d.ensureProxy()
		d.ensureProplets(2)
	}
	require.Len(t, d.Components, 4)
	require.NoError(t, d.save(file))
	recovered, err := readInventory(file)
	require.NoError(t, err)
	require.Equal(t, d, *recovered)
	path := filepath.Join(file+".d", "proplet-2.toml")
	require.NoError(t, os.WriteFile(path, []byte("stale"), 0o644))
	require.NoError(t, d.writeBrokerConfig(path, d.find("proplet-2"), "broker-password"))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	tree, err := toml.LoadFile(path)
	require.NoError(t, err)
	require.Equal(t, []string{"proplet"}, tree.Keys())
	require.Equal(t, d.find("proplet-2").EntityID, tree.Get("proplet.entity_id"))
	require.Equal(t, "broker-password", tree.Get("proplet.api_key"))
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	require.NotContains(t, string(data), "broker-password")
}

func TestRejectLegacyAndUntrustedInventory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "config.toml")
	require.NoError(t, os.WriteFile(file, []byte("[manager]\napi_key = \"legacy\""), 0o600))
	_, err := readInventory(file)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "legacy")
	require.NoError(t, os.Symlink(dir, file+".d"))
	_, err = lockDeployment(file)
	require.Error(t, err)
}

func TestAddDoesNotResumePendingCredentialChange(t *testing.T) {
	t.Parallel()
	opts := provisionOptions{total: 2}
	for _, phase := range []string{rotate, revoke} {
		for _, command := range []string{"add-proxy", "add-proplets"} {
			d := inventory{ChannelID: uuid.NewString(), Components: []component{{Label: manager, Phase: phase}}}
			require.ErrorContains(t, opts.plan(&d, command, nil), "credential change pending")
			require.Len(t, d.Components, 1)
			require.Equal(t, phase, d.Components[0].Phase)
		}
	}
}

func TestReconcileKeySetAtIssuance(t *testing.T) {
	t.Parallel()
	for _, drift := range []bool{true, false} {
		t.Run(fmt.Sprintf("drift=%t", drift), func(t *testing.T) {
			t.Parallel()
			oldID, issuedID, thirdID := uuid.NewString(), uuid.NewString(), uuid.NewString()
			file := filepath.Join(t.TempDir(), "config.toml")
			d := inventory{Version: 2, TenantID: uuid.NewString(), Deployment: uuid.NewString(), ChannelID: uuid.NewString()}
			d.add(manager, "")
			c := d.find(manager)
			c.CredentialID, c.Phase = oldID, rotate
			var issued atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/auth/login" {
					fmt.Fprint(w, `{"token":"signed-in"}`)

					return
				}
				var q struct {
					Query     string
					Variables map[string]string
				}
				if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
					t.Error(err)

					return
				}
				if strings.Contains(q.Query, "createSharedKey(") {
					issued.Add(1)
					journal, err := readInventory(file)
					if assert.NoError(t, err) {
						assert.Equal(t, fingerprint(q.Variables["key"]), journal.find(manager).IssueHash)
					}
					fmt.Fprintf(w, `{"data":{"createSharedKey":{"credentialId":%q,"key":%q}}}`, issuedID, q.Variables["key"])

					return
				}
				keys := []string{issuedID, oldID}
				if drift {
					keys = append(keys, thirdID)
				}
				var rows []string
				for _, id := range keys {
					rows = append(rows, fmt.Sprintf(`{"id":%q,"kind":"shared_key","status":"active"}`, id))
				}
				fmt.Fprintf(w, `{"data":{"credentials":{"items":[%s]}}}`, strings.Join(rows, ","))
			}))
			defer server.Close()
			s, err := atomsdk.New(atomsdk.Config{AtomURL: server.URL}).Login(t.Context(), "admin", "secret")
			require.NoError(t, err)
			_, err = d.obtainKey(t.Context(), s, file, c, []string{oldID, thirdID}, false)
			require.Error(t, err, "unexpected replacement before any issuance")
			require.Zero(t, issued.Load())
			key, err := d.obtainKey(t.Context(), s, file, c, []string{oldID}, false)
			if drift {
				require.ErrorContains(t, err, "unexpected active")
				require.Empty(t, key)
			} else {
				require.NoError(t, err)
				require.Equal(t, issuedID, key.CredentialID)
			}
			require.Equal(t, rotate, c.Phase)
			require.Equal(t, oldID, c.CredentialID)
			_, err = d.obtainKey(t.Context(), s, file, c, []string{oldID}, false)
			require.ErrorContains(t, err, "unconfirmed")
			require.Equal(t, int32(1), issued.Load())
		})
	}
}

func TestResumeSkipsReadyPrefix(t *testing.T) {
	t.Parallel()
	d := inventory{}
	d.add(manager, "")
	d.ensureProplets(39)
	for i := range d.Components {
		d.Components[i].Phase = ready
	}
	require.Len(t, d.selected(provision, nil, ""), 40)
	last := d.find("proplet-39")
	last.Phase = pending
	// Revisiting 39 ready slots before this one exhausted the default
	// 120-request window on every attempt.
	require.Equal(t, []*component{last}, d.selected(provision, nil, ""))
	d.find(manager).Phase = rotate
	require.Equal(t, []*component{last}, d.selected(provision, nil, last.Label))
	require.Equal(t, []*component{d.find(manager), last}, d.selected(provision, nil, ""))
}

func TestRetireInterruptedRotation(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "test.toml")
	d := inventory{Version: 2, TenantID: uuid.NewString(), Deployment: uuid.NewString(), ChannelID: uuid.NewString()}
	d.add(manager, "")
	c := d.find(manager)
	c.Phase, c.CredentialID, c.IssueHash = rotate, uuid.NewString(), fingerprint("replacement")
	opts := provisionOptions{}
	require.NoError(t, opts.plan(&d, revoke, []string{manager}))
	require.NoError(t, d.save(file))
	saved, err := readInventory(file)
	require.NoError(t, err)
	got := saved.find(manager)
	require.Equal(t, revoke, got.Phase)
	require.Equal(t, fingerprint("replacement"), got.IssueHash)
	require.NoError(t, opts.plan(saved, revoke, []string{manager}))
	opts.retryIssuance = manager
	require.Error(t, opts.plan(saved, provision, nil))
	require.Error(t, opts.plan(saved, rotate, []string{manager}))
}

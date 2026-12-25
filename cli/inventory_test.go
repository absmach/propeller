package cli //nolint:testpackage

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/pelletier/go-toml"
	"github.com/stretchr/testify/require"
)

func TestCredentialRecovery(t *testing.T) {
	t.Parallel()
	c := component{Phase: pending}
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

package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/stretchr/testify/require"
)

func TestRuntimeConfig(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "runtime.json")
	const fields = `"version":1,"deploymentFile":"deployment.json","actionsFile":"/private/actions.json"`
	const valid = `{` + fields + `,"atomSourceFile":"input/settings.json","streamFiles":["a.json","b.json"],"scheduleTenants":["one","two"]}`
	require.NoError(t, os.WriteFile(file, []byte(valid), 0o600))
	c, err := load(file)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "deployment.json"), c.Deployment)
	require.Equal(t, "/private/actions.json", c.Actions)
	require.Equal(t, filepath.Join(dir, "input", "settings.json"), c.Atom)
	require.Equal(t, []string{filepath.Join(dir, "a.json"), filepath.Join(dir, "b.json")}, c.Streams)
	require.Equal(t, []string{"one", "two"}, c.Schedules)
	for _, bad := range []string{
		"{}", valid + strings.Repeat(" ", 64<<10),
		`{` + fields + `,"webhook":"https://example.invalid"}`,
		`{` + fields + `,"version":1}`, `{` + fields + `,"streamFiles":[""]}`,
		`{` + fields + `,"scheduleTenants":["one","one"]}`,
		`{` + fields + `,"scheduleTenants":[""]}`,
		strings.Replace(valid, `"version":1`, `"version":2`, 1),
	} {
		require.NoError(t, os.WriteFile(file, []byte(bad), 0o600))
		_, err := load(file)
		require.ErrorIs(t, err, ErrConfig)
	}
}

func TestInactiveServices(t *testing.T) {
	t.Parallel()
	e := new(Engine)
	e.started.Store(true)
	require.ErrorIs(t, e.Start(t.Context()), execution.ErrStopped)
	n, known := e.Replays("other")
	require.False(t, known)
	require.Zero(t, n)
	require.ErrorIs(t, e.addStreams([]string{"missing.json"}, nil), ErrConfig)
}

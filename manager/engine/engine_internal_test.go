package engine

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/absmach/propeller/manager/streamsource"
	"github.com/absmach/propeller/pkg/execution"
	"github.com/stretchr/testify/require"
)

func TestConflictingRoutes(t *testing.T) {
	t.Parallel()
	a := streamsource.Config{
		Address: "broker:5671", StreamID: "epoch", Queue: "shared", Group: "north",
		Tenant: "north", Binding: "readings", Channel: "c", Subtopic: "temperature",
	}
	b := a
	b.Tenant = "south"
	require.True(t, conflictingRoutes(a, b), "shared cursor")
	b.Group = "south"
	require.False(t, conflictingRoutes(a, b), "separate readers of a broad queue")
	b.StreamID = "another-epoch"
	require.True(t, conflictingRoutes(a, b), "two epochs for one queue")
	b.Queue = "mirror"
	b.Tenant = a.Tenant
	require.True(t, conflictingRoutes(a, b), "same live route from a mirror")
	b.Subtopic = "pressure"
	require.False(t, conflictingRoutes(a, b))
	b.Group = a.Group
	require.True(t, conflictingRoutes(a, b), "same position key across distinct queues and subtopics")
}

func TestStreamError(t *testing.T) {
	t.Parallel()
	status := streamsource.Status{Group: "group-1", Binding: "readings", Tenant: "private"}
	err := streamError(status, errors.Join(errors.New("private"), &streamsource.GapError{Expected: 42, Received: 51}))
	require.ErrorIs(t, err, streamsource.ErrGap)
	for _, value := range []string{"group-1", "readings", "expected offset 42", "received 51"} {
		require.ErrorContains(t, err, value)
	}
	require.NotContains(t, err.Error(), "private")
	require.NotContains(t, streamError(status, errors.New("private")).Error(), "private")
}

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

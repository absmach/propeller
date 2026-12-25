package cli_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/absmach/propeller/cli"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExecutionCommands(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(file, []byte("private-token\n"), 0o600))
	id := uuid.NewString()
	const rule = "/triggers/rule-42"
	const run = "/runs/"
	for _, tc := range []struct{ args, path, body, reply string }{
		{"register ../pkg/execution/example.json 0", rule + "/register", `"generation":0`, `{"generation":1}`},
		{"activate rule-42 1 7", rule + "/activate", `{"generation":1,"revision":7}`, `{"generation":3}`},
		{"status rule-42", rule, "", `{"registry":{"generation":3}}`},
		{"version rule-42 threshold-v3", rule + "/versions/threshold-v3", "", `{"id":"threshold-v3"}`},
		{"pause rule-42 3", rule + "/pause", `{"generation":3}`, `{"generation":4}`},
		{"resume rule-42 4", rule + "/resume", `{"generation":4}`, `{"generation":5}`},
		{"runs --status failed --limit 2 --trigger rule-42 --cursor next --from 2026-01-01T00:00:00Z --until 2026-01-02T00:00:00Z", "/runs?cursor=next&from=2026-01-01T00%3A00%3A00Z&limit=2&status=failed&trigger=rule-42&until=2026-01-02T00%3A00%3A00Z", "", `{"runs":[]}`},
		{"run " + id + " --after 2 --limit 3", run + id + "?after=2&limit=3", "", `{"attempts":[{"outcome":"denied"}]}`},
		{"retry " + id + " 3", run + id + "/retry", `{"generation":3}`, `{"generation":3}`},
		{"cancel " + id + " 0", run + id + "/cancel", `{"generation":0}`, `{"generation":0}`},
		{"metrics", "/execution/metrics", "", "propeller_execution_backlog 4"},
	} {
		t.Run(strings.Fields(tc.args)[0], func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer private-token", r.Header.Get("Authorization"))
				assert.Equal(t, tc.path, r.URL.RequestURI())
				if tc.body == "" {
					assert.Equal(t, http.MethodGet, r.Method)
				} else {
					assert.Equal(t, http.MethodPost, r.Method)
					b, err := io.ReadAll(r.Body)
					assert.NoError(t, err)
					assert.Contains(t, string(b), tc.body)
				}
				_, _ = io.WriteString(w, tc.reply)
			}))
			defer server.Close()
			var out bytes.Buffer
			root := &cobra.Command{Use: "propeller-cli"}
			root.PersistentFlags().String("manager-url", server.URL, "")
			root.AddCommand(cli.NewExecutionCmd())
			root.SetArgs(append([]string{"execution", "--token-file", file}, strings.Fields(tc.args)...))
			root.SetOut(&out)
			require.NoError(t, root.ExecuteContext(t.Context()))
			require.NotContains(t, out.String(), "private-token")
			require.NotContains(t, out.String(), "event.temperature")
			require.Contains(t, out.String(), strings.Split(strings.Trim(tc.reply, "{}[]"), ":")[0])
		})
	}
}

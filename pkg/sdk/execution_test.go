package sdk_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/absmach/propeller/pkg/api/operations"
	"github.com/absmach/propeller/pkg/sdk"
	"github.com/stretchr/testify/require"
)

func TestExecutionCredentials(t *testing.T) {
	t.Parallel()
	const private = "synthetic-private-value"
	for _, origin := range []string{"http://remote.invalid", "http://127.0.0.1.example.org", "https://user:pass@manager", "https://manager?tenant=override", "https://manager/api"} {
		_, err := sdk.NewExecutionClient(origin, private)
		require.ErrorIs(t, err, sdk.ErrExecutionRequest)
	}
	for _, token := range []string{"", "a,b", "a b", "token\r\ninjected"} {
		_, err := sdk.NewExecutionClient("https://manager", token)
		require.ErrorIs(t, err, sdk.ErrExecutionRequest)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/runs" {
			http.Redirect(w, r, "/redirect", http.StatusTemporaryRedirect)

			return
		}
		http.Error(w, private, http.StatusForbidden)
	}))
	defer server.Close()
	c, err := sdk.NewExecutionClient(server.URL, private)
	require.NoError(t, err)
	require.NotContains(t, fmt.Sprintf("%+v %#v", c, c), private)
	_, err = c.ListRuns(t.Context(), operations.Filter{})
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 307})
	_, err = c.TriggerStatus(t.Context(), "../injection")
	require.ErrorIs(t, err, sdk.ErrExecutionRequest)
	_, err = c.TriggerStatus(t.Context(), "valid")
	require.ErrorIs(t, err, sdk.ExecutionError{Status: 403})
	require.NotContains(t, err.Error(), private)
}

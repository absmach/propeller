package delivery_test

import (
	"context"
	"crypto/x509"
	"database/sql"
	"encoding/json/jsontext"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/actions"
	"github.com/absmach/propeller/pkg/execution/delivery"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
)

const (
	recipient = "reader@example.invalid"
	token     = "test-only-private-token"
)

func database(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("PROPELLER_EXECUTION_TEST_DSN")
	if dsn == "" {
		t.Skip("set PROPELLER_EXECUTION_TEST_DSN to run delivery ledger tests")
	}
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	schema := "delivery_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	cfg.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := db.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE")
		require.NoError(t, err)
	})
	require.NoError(t, execution.Migrate(t.Context(), db))
	require.NoError(t, execution.Migrate(t.Context(), db))

	return db
}

func config() delivery.Config {
	return delivery.Config{
		Name: "report-v1", Tenant: "11111111-1111-4111-8111-111111111111", TriggerID: "request",
		Principal: "22222222-2222-4222-8222-222222222222", Action: execution.Action{ActionTemplate: "render-v1", OutputID: "report"},
		Fields: []string{"window"}, Timeout: 5 * time.Second,
		Authorize: func(context.Context, delivery.Access) error { return nil },
	}
}

func effect(c delivery.Config) actions.Effect {
	e := actions.Effect{
		Tenant: c.Tenant, ID: uuid.New(), Generation: 2, AttemptID: uuid.New(),
		Source: execution.Source{Type: "stream", Binding: "input", Channel: "source"}, Actor: uuid.NewString(),
		Action: c.Action, Principal: c.Principal, TriggerID: c.TriggerID, Revision: 3, TraceID: "trace-12", EventID: uuid.NewString(),
		Fields: map[string]jsontext.Value{"window": []byte(`"private-window"`)},
	}
	e.Key = actions.BusinessKey(execution.Input{Tenant: e.Tenant, Source: e.Source, EventID: e.EventID}, e.TriggerID, e.OutputID)

	return e
}

func retry(e actions.Effect) actions.Effect {
	e.AttemptID = uuid.New()
	e.Generation++

	return e
}

func endpoint(t *testing.T, handler http.HandlerFunc) delivery.Endpoint {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())

	return delivery.Endpoint{URL: server.URL + "/deliver", Token: token, Roots: roots, Lookup: true}
}

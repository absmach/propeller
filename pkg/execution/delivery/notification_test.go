package delivery_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/actions"
	"github.com/absmach/propeller/pkg/execution/delivery"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func confirm(w http.ResponseWriter, r *http.Request) {
	_, _ = fmt.Fprintf(w, `{"deliveryId":%q,"outcome":"confirmed","receipt":"private-provider-id"}`, r.Header.Get("Idempotency-Key"))
}

func TestPoolTimeoutBeforeReservation(t *testing.T) {
	t.Parallel()
	ctx, db, cfg := t.Context(), database(t), config()
	e := effect(cfg)
	var posts atomic.Int32
	ep := endpoint(t, func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		confirm(w, r)
	})
	cfg.Timeout = time.Second
	n, err := delivery.NewWebhook(db, cfg, ep, nil)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	held, err := db.Conn(ctx)
	require.NoError(t, err)
	first := n.Send(ctx, e)
	require.NoError(t, held.Close())
	require.Equal(t, execution.NotSent, first)
	require.Zero(t, posts.Load())
	var count int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM execution_deliveries").Scan(&count))
	require.Zero(t, count)

	require.Equal(t, execution.Confirmed, n.Send(ctx, retry(e)))
	require.Equal(t, execution.Confirmed, n.Send(ctx, retry(e)))
	require.EqualValues(t, 1, posts.Load())
}

func TestTimeoutBeforeAcceptance(t *testing.T) {
	t.Parallel()
	db, cfg := database(t), config()
	e := effect(cfg)
	var posts atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		assert.Equal(t, e.Key, r.Header.Get("Idempotency-Key"))
		confirm(w, r)
	}))
	var stall atomic.Bool
	stall.Store(true)
	unblock := make(chan struct{})
	server.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		if stall.Swap(false) {
			<-unblock
		}

		return nil, nil //nolint:nilnil // TLS selects the server default configuration.
	}}
	server.StartTLS()
	t.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	cfg.Timeout = time.Second
	n, err := delivery.NewWebhook(db, cfg, delivery.Endpoint{URL: server.URL, Token: token, Roots: roots}, nil)
	require.NoError(t, err)
	first := n.Send(t.Context(), e)
	close(unblock)
	require.Equal(t, execution.NotSent, first)
	require.Zero(t, posts.Load())
	require.Equal(t, execution.NotSent, n.Lookup(t.Context(), e))
	require.Equal(t, execution.Unknown, n.Lookup(t.Context(), retry(e)))
	require.Equal(t, execution.Confirmed, n.Send(t.Context(), retry(e)))
	require.Equal(t, int32(1), posts.Load())
}

func TestHandshakeStopsWithCallerDeadline(t *testing.T) {
	t.Parallel()
	db, cfg := database(t), config()
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer listener.Close()
	ep := delivery.Endpoint{URL: "https://" + listener.Addr().String(), Token: token}
	gateway, err := delivery.NewWebhook(db, cfg, ep, nil)
	require.NoError(t, err)
	e := effect(cfg)
	for range 2 {
		// Leave the ClientHello unanswered until the shorter caller budget
		// expires. Each safe retry must close its own socket promptly.
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		outcome := gateway.Send(ctx, e)
		cancel()
		require.Equal(t, execution.NotSent, outcome)
		deadline := time.Now().Add(time.Second)
		require.NoError(t, listener.SetDeadline(deadline))
		conn, err := listener.AcceptTCP()
		require.NoError(t, err)
		require.NoError(t, conn.SetReadDeadline(deadline))
		n, err := io.Copy(io.Discard, conn)
		require.NoError(t, conn.Close())
		require.NoError(t, err, "client left a TLS socket open")
		require.Positive(t, n)
		e = retry(e)
	}
}

func TestTimeoutAfterAcceptance(t *testing.T) {
	t.Parallel()
	ctx, db, cfg := t.Context(), database(t), config()
	for _, lookup := range []bool{true, false} {
		e := effect(cfg)
		var posts, reads atomic.Int32
		ep := endpoint(t, func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
			assert.Equal(t, e.Key, r.Header.Get("Idempotency-Key"))
			if r.Method == http.MethodGet {
				reads.Add(1)
				confirm(w, r)

				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			posts.Add(1)
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		})
		ep.Lookup = lookup
		cfg.Timeout = time.Second
		n, err := delivery.NewMail(db, cfg, ep, recipient, nil)
		require.NoError(t, err)
		require.Equal(t, execution.Unknown, n.Send(ctx, e))
		require.Equal(t, int32(1), posts.Load())
		again, err := delivery.NewMail(db, cfg, ep, recipient, nil)
		require.NoError(t, err)
		require.Equal(t, execution.Unknown, again.Send(ctx, retry(e)))
		if lookup {
			require.Equal(t, execution.Confirmed, again.Lookup(ctx, e))
			require.Equal(t, int32(1), reads.Load())
		} else {
			require.Equal(t, execution.Unknown, again.Lookup(ctx, e))
			require.Zero(t, reads.Load())
		}
		require.Equal(t, int32(1), posts.Load())
	}
}

func TestConcurrentWebhookAndReceiptIsolation(t *testing.T) {
	t.Parallel()
	ctx, db, cfg := t.Context(), database(t), config()
	e := effect(cfg)
	var posts atomic.Int32
	ep := endpoint(t, func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/deliver", r.URL.Path)
		assert.Equal(t, e.Key, r.Header.Get("Idempotency-Key"))
		assert.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.JSONEq(t, fmt.Sprintf(`{"deliveryId":%q,"kind":"webhook","template":"render-v1","fields":{"window":"private-window"}}`, e.Key), string(body))
		confirm(w, r)
	})
	n, err := delivery.NewWebhook(db, cfg, ep, nil)
	require.NoError(t, err)
	var group sync.WaitGroup
	for range 10 {
		group.Go(func() {
			outcome := n.Send(ctx, retry(e))
			assert.Contains(t, []execution.Delivery{execution.Unknown, execution.Confirmed}, outcome)
		})
	}
	group.Wait()
	require.Equal(t, execution.Confirmed, n.Send(ctx, e))
	require.Equal(t, execution.Confirmed, n.Lookup(ctx, e))
	changed := retry(e)
	changed.Fields = map[string]jsontext.Value{"window": []byte("42")}
	require.Equal(t, execution.Refused, n.Send(ctx, changed))
	ep.URL += "/other"
	other, err := delivery.NewWebhook(db, cfg, ep, nil)
	require.NoError(t, err)
	require.Equal(t, execution.Refused, other.Send(ctx, retry(e)))
	require.Equal(t, execution.Unknown, other.Lookup(ctx, e))
	require.Equal(t, int32(1), posts.Load())
	var row string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT row_to_json(d)::text FROM execution_deliveries d
		WHERE tenant=$1 AND delivery_key=$2 AND octet_length(receipt_digest)=32`, e.Tenant, e.Key).Scan(&row))
	for _, secret := range []string{token, "private-provider-id", "private-window", ep.URL, recipient} {
		require.NotContains(t, row, secret)
	}
}

func TestAmbiguousResponsesAndRedirectIsolation(t *testing.T) {
	t.Parallel()
	ctx, db, cfg := t.Context(), database(t), config()
	var escaped atomic.Int32
	trap := endpoint(t, func(http.ResponseWriter, *http.Request) { escaped.Add(1) })
	for _, body := range []string{
		"redirect", "oversize", `{"deliveryId":"wrong","outcome":"confirmed","receipt":"bad"}`,
		`{"deliveryId":"%s","outcome":"not_sent","receipt":"conflict"}`, `{"deliveryId":"%s","outcome":"refused","extra":"untrusted"}`,
	} {
		e := effect(cfg)
		var posts atomic.Int32
		ep := endpoint(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				_, _ = fmt.Fprintf(w, `{"deliveryId":%q,"outcome":"not_sent"}`, e.Key)

				return
			}
			posts.Add(1)
			switch body {
			case "redirect":
				http.Redirect(w, r, trap.URL, http.StatusTemporaryRedirect)
			case "oversize":
				confirm(w, r)
				_, _ = io.WriteString(w, strings.Repeat(" ", 4096))
			default:
				_, _ = io.WriteString(w, strings.ReplaceAll(body, "%s", e.Key))
			}
		})
		n, err := delivery.NewWebhook(db, cfg, ep, nil)
		require.NoError(t, err)
		require.Equal(t, execution.Unknown, n.Send(ctx, e))
		require.Equal(t, execution.Unknown, n.Lookup(ctx, e))
		require.Equal(t, execution.Unknown, n.Send(ctx, retry(e)))
		require.Equal(t, int32(1), posts.Load())
	}
	require.Zero(t, escaped.Load())
}

func TestDestinationAndAuthority(t *testing.T) {
	t.Parallel()
	cfg := config()
	db := new(sql.DB)
	for _, bad := range []string{"http://example.invalid", "https://user:secret@example.invalid", "https://example.invalid/?key=secret", "/relative"} {
		_, err := delivery.NewWebhook(db, cfg, delivery.Endpoint{URL: bad, Token: token}, nil)
		require.ErrorIs(t, err, delivery.ErrConfig)
	}
	ep := delivery.Endpoint{URL: "https://example.invalid", Token: token}
	_, err := delivery.NewMail(db, cfg, ep, recipient+"\r\nBcc: other@example.invalid", nil)
	require.ErrorIs(t, err, delivery.ErrConfig)
	for _, key := range []string{"Url", "recipient", "bucket", "topic", "Authorization", "endpoint", "path"} {
		bad := cfg
		bad.Fields = []string{key}
		_, err := delivery.NewWebhook(db, bad, ep, nil)
		require.ErrorIs(t, err, delivery.ErrConfig)
	}
	cfg.Authorize = nil
	_, err = delivery.NewWebhook(db, cfg, ep, nil)
	require.ErrorIs(t, err, delivery.ErrConfig)
}

func TestCurrentGrantsAndProviderRejection(t *testing.T) {
	t.Parallel()
	ctx, db, cfg := t.Context(), database(t), config()
	e := effect(cfg)
	var posts atomic.Int32
	ep := endpoint(t, func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		_, _ = fmt.Fprintf(w, `{"deliveryId":%q,"outcome":"refused"}`, r.Header.Get("Idempotency-Key"))
	})
	var checks int
	cfg.Authorize = func(ctx context.Context, a delivery.Access) error {
		_, ok := ctx.Deadline()
		require.True(t, ok)
		require.Equal(t, recipient, a.Recipient)
		require.Equal(t, e.Actor, a.Actor)
		require.Equal(t, e.Principal, a.Principal)
		require.Equal(t, e.Key, a.Key)
		checks++
		if checks == 1 || checks == 3 {
			return delivery.ErrDenied
		}

		return nil
	}
	n, err := delivery.NewMail(db, cfg, ep, recipient, nil)
	require.NoError(t, err)
	for _, change := range []func(*actions.Effect){
		func(e *actions.Effect) { e.Tenant = "foreign" },
		func(e *actions.Effect) { e.ActionTemplate = "other-v1" },
		func(e *actions.Effect) { e.Principal = "foreign" },
		func(e *actions.Effect) { e.Key = "wrong" },
		func(e *actions.Effect) {
			e.Fields = map[string]jsontext.Value{"url": []byte(`"https://other.invalid"`)}
		},
		func(e *actions.Effect) {
			e.Fields = map[string]jsontext.Value{"window": []byte(`{"url":"https://other.invalid"}`)}
		},
	} {
		bad := retry(e)
		change(&bad)
		require.Equal(t, execution.Refused, n.Send(ctx, bad))
	}
	require.Zero(t, checks)
	require.Equal(t, execution.Refused, n.Send(ctx, e))        // disabled
	require.Equal(t, execution.Refused, n.Send(ctx, retry(e))) // revoked during reservation
	require.Zero(t, posts.Load())
	require.Equal(t, execution.Refused, n.Send(ctx, retry(e))) // explicit provider rejection
	require.Equal(t, int32(1), posts.Load())
}

// report is trusted application code. Each rendition has its own destination,
// and the final mail includes only the verified PDF reference.
type report struct {
	csv, pdf *delivery.Artifact
	mail     *delivery.Notification
}

func (r report) Send(ctx context.Context, e actions.Effect) execution.Delivery {
	for _, a := range []actions.Adapter{r.csv, r.pdf, r.mail} {
		if status := a.Send(ctx, e); status != execution.Confirmed {
			return status
		}
	}

	return execution.Confirmed
}

func (r report) Lookup(ctx context.Context, e actions.Effect) execution.Delivery {
	return r.mail.Lookup(ctx, e)
}

func TestTrustedReportComposition(t *testing.T) {
	t.Parallel()
	ctx, db, cfg := t.Context(), database(t), config()
	e := effect(cfg)
	cfg.Name = "csv-v1"
	csv, _ := artifact(t, db, cfg, "text/csv", func(_ context.Context, _ actions.Effect, w io.Writer) error {
		_, err := io.WriteString(w, "reading\n97\n")

		return err
	})
	cfg.Name = "pdf-v1"
	pdf, _ := artifact(t, db, cfg, "application/pdf", func(ctx context.Context, e actions.Effect, w io.Writer) error {
		ref, err := csv.Winner(ctx, e)
		if err != nil {
			return err
		}
		rows, err := csv.Download(ctx, e.Tenant, e.Actor, ref)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "%%PDF-1.7\n%s%%%%EOF", rows)

		return err
	})
	var posts atomic.Int32
	var expected delivery.Reference
	ep := endpoint(t, func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		var msg struct {
			File      delivery.Reference `json:"file"`
			Recipient string             `json:"recipient"`
		}
		raw, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.NoError(t, json.Unmarshal(raw, &msg))
		assert.Equal(t, expected, msg.File)
		assert.Equal(t, recipient, msg.Recipient)
		assert.NotContains(t, string(raw), "%PDF")
		confirm(w, r)
	})
	cfg.Name = "mail-v1"
	allowed := false
	cfg.Authorize = func(_ context.Context, a delivery.Access) error {
		if !allowed || a.File != expected || a.Recipient != recipient {
			return delivery.ErrDenied
		}

		return nil
	}
	n, err := delivery.NewMail(db, cfg, ep, recipient, pdf)
	require.NoError(t, err)
	reg := actions.Registration{Name: cfg.Name, Adapter: report{csv: csv, pdf: pdf, mail: n}}
	require.Equal(t, execution.Refused, reg.Adapter.Send(ctx, e))
	expected, err = pdf.Winner(ctx, e)
	require.NoError(t, err)
	source, err := csv.Winner(ctx, e)
	require.NoError(t, err)
	require.NotEqual(t, expected.ID, source.ID)
	_, err = csv.Download(ctx, e.Tenant, e.Actor, expected)
	require.ErrorIs(t, err, delivery.ErrDenied)
	allowed = true
	// A file alone cannot confirm the send or prove nonacceptance.
	require.Equal(t, execution.Unknown, reg.Adapter.Lookup(ctx, e))
	require.Zero(t, posts.Load())
	require.Equal(t, execution.Confirmed, reg.Adapter.Send(ctx, retry(e)))
	require.Equal(t, execution.Confirmed, reg.Adapter.Lookup(ctx, e))
	require.Equal(t, int32(1), posts.Load())
}

func TestWebhookRefusalEvidence(t *testing.T) {
	t.Parallel()
	ctx, db, cfg := t.Context(), database(t), config()
	e := effect(cfg)
	var calls atomic.Int32
	ep := endpoint(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, e.Key, r.Header.Get("Idempotency-Key"))
		if calls.Add(1) == 1 {
			_, _ = fmt.Fprintf(w, `{"deliveryId":%q,"outcome":"refused"}`, e.Key)

			return
		}
		confirm(w, r)
	})
	n, err := delivery.NewWebhook(db, cfg, ep, nil)
	require.NoError(t, err)
	require.Equal(t, execution.Refused, n.Send(ctx, e))

	// A restart cannot turn a rejection into an automatic retry.
	again, err := delivery.NewWebhook(db, cfg, ep, nil)
	require.NoError(t, err)
	require.Equal(t, execution.Unknown, again.Lookup(ctx, retry(e)))
	mismatch := e
	mismatch.Fields = map[string]jsontext.Value{"window": []byte("42")}
	require.Equal(t, execution.Unknown, again.Lookup(ctx, mismatch))
	require.Equal(t, execution.NotSent, again.Lookup(ctx, e))
	require.Equal(t, execution.Refused, again.Send(ctx, e))
	require.Equal(t, int32(1), calls.Load())
	require.Equal(t, execution.Confirmed, again.Send(ctx, retry(e)))
	require.Equal(t, int32(2), calls.Load())
}

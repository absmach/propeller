package delivery

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/mail"
	"net/url"
	"strings"
	"sync/atomic"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/actions"
)

const (
	maxResponse = 4096
	mailKind    = "mail"
	webhookKind = "webhook"
)

// Endpoint describes a trusted HTTPS gateway. Lookup enables GET on the
// same route with the same Idempotency-Key. No URL is read from a response.
type Endpoint struct {
	URL    string
	Token  string `json:"-"`
	Lookup bool
	Roots  *x509.CertPool
}

type Notification struct {
	binding

	kind, recipient, url, token string
	lookup                      bool
	dialer                      *tls.Dialer
	file                        *Artifact
}

func NewMail(db *sql.DB, cfg Config, endpoint Endpoint, recipient string, file *Artifact) (*Notification, error) {
	addr, err := mail.ParseAddress(recipient)
	if err != nil || addr.Address != recipient || len(recipient) > 254 {
		return nil, ErrConfig
	}

	return notification(db, cfg, endpoint, mailKind, recipient, file)
}

func NewWebhook(db *sql.DB, cfg Config, endpoint Endpoint, file *Artifact) (*Notification, error) {
	return notification(db, cfg, endpoint, webhookKind, "", file)
}

func notification(db *sql.DB, cfg Config, ep Endpoint, kind, recipient string, file *Artifact) (*Notification, error) {
	b, err := bind(db, cfg)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(ep.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" ||
		u.RawQuery != "" || u.ForceQuery || len(ep.URL) > 2048 || ep.Token == "" || len(ep.Token) > 4096 ||
		strings.IndexFunc(ep.Token, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
		return nil, ErrConfig
	}
	if file != nil && (file.db != db || cfg.Tenant != file.cfg.Tenant || cfg.TriggerID != file.cfg.TriggerID ||
		cfg.Principal != file.cfg.Principal || cfg.Action != file.cfg.Action) {
		return nil, ErrConfig
	}
	var roots *x509.CertPool
	if ep.Roots != nil {
		roots = ep.Roots.Clone()
	}
	// tls.Dialer applies the timeout across both TCP dial and TLS handshake.
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: cfg.Timeout},
		Config:    &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
	}

	return &Notification{
		binding: b, kind: kind, recipient: recipient, url: ep.URL,
		token: ep.Token, lookup: ep.Lookup, dialer: dialer, file: file,
	}, nil
}

type message struct {
	ID        string                    `json:"deliveryId"`
	Kind      string                    `json:"kind"`
	Template  string                    `json:"template"`
	Recipient string                    `json:"recipient,omitempty"`
	File      Reference                 `json:"file,omitzero"`
	Fields    map[string]jsontext.Value `json:"fields"`
}

func (n *Notification) Send(ctx context.Context, e actions.Effect) execution.Delivery {
	ctx, cancel := context.WithTimeout(ctx, n.cfg.Timeout)
	defer cancel()
	access, digest, err := n.prepare(ctx, e, Notify)
	if err != nil {
		return before(err)
	}
	body, err := json.Marshal(message{
		ID: e.Key, Kind: n.kind, Template: e.ActionTemplate,
		Recipient: n.recipient, File: access.File, Fields: e.Fields,
	}, json.Deterministic(true))
	if err != nil || len(body) > 256<<10 {
		return execution.Refused
	}

	return n.dispatch(ctx, e, digest, access, func(ctx context.Context) result {
		// The reservation can wait behind another replica. Recheck file
		// authority too, even when the gateway and bucket have separate policies.
		if n.file != nil {
			inspect := n.file.access(Inspect, e)
			inspect.File = access.File
			if err := n.file.check(ctx, inspect); err != nil {
				return result{outcome: before(err)}
			}
		}

		return n.request(ctx, http.MethodPost, e.Key, body)
	})
}

// Lookup is read-only. An absent record, denial or negative provider search
// cannot exclude a delayed submission. A recorded refusal proves only that
// the exact attempt was not accepted. A new send requires manual retry.
func (n *Notification) Lookup(ctx context.Context, e actions.Effect) execution.Delivery {
	ctx, cancel := context.WithTimeout(ctx, n.cfg.Timeout)
	defer cancel()
	access, digest, err := n.prepare(ctx, e, Inspect)
	if err != nil || n.check(ctx, access) != nil {
		return execution.Unknown
	}
	status, ok := n.recorded(ctx, e, digest)
	if !ok {
		return execution.Unknown
	}
	switch status {
	case execution.Confirmed:
		return execution.Confirmed
	case execution.NotSent, execution.Refused:
		return execution.NotSent
	case execution.Unknown:
		if n.lookup && n.request(ctx, http.MethodGet, e.Key, nil).outcome == execution.Confirmed {
			return execution.Confirmed
		}
	}

	return execution.Unknown
}

func (n *Notification) prepare(ctx context.Context, e actions.Effect, op Operation) (Access, []byte, error) {
	if !n.valid(e) {
		return Access{}, nil, ErrDenied
	}
	access := n.access(op, e)
	access.Recipient = n.recipient
	if n.file != nil {
		ref, err := n.file.Winner(ctx, e)
		if err != nil {
			return Access{}, nil, err
		}
		access.File = ref
	}
	digest, err := n.digest(e, n.kind, n.url, n.recipient, access.File)

	return access, digest, err
}

func (n *Notification) request(ctx context.Context, method, key string, body []byte) result {
	var connected atomic.Bool
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), method, n.url, bytes.NewReader(body))
	if err != nil {
		return result{outcome: execution.Refused}
	}
	req.Header.Set("Authorization", "Bearer "+n.token)
	req.Header.Set("Idempotency-Key", key)
	req.Header.Set("Content-Type", "application/json")
	// net/http detaches dials from request cancellation for connection reuse.
	// Give this one request its own transport and keep the original, possibly
	// shorter deadline through DNS, TCP and TLS. No proxy or redirect fallback.
	client := &http.Client{
		Timeout:       n.cfg.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			DialTLSContext: func(_ context.Context, network, addr string) (net.Conn, error) {
				return n.dialer.DialContext(ctx, network, addr)
			},
			DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 16 << 10,
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		// Dial, TLS and queue timeouts before obtaining a connection cannot
		// have submitted an HTTP request on this dedicated transport.
		if !connected.Load() {
			return result{outcome: execution.NotSent}
		}

		return result{outcome: execution.Unknown}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return result{outcome: execution.Unknown}
	}
	var ack struct {
		ID      string             `json:"deliveryId"`
		Outcome execution.Delivery `json:"outcome"`
		Receipt string             `json:"receipt"`
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(data) > maxResponse || json.Unmarshal(data, &ack, json.RejectUnknownMembers(true)) != nil || ack.ID != key {
		return result{outcome: execution.Unknown}
	}
	switch ack.Outcome {
	case execution.Confirmed:
		if ack.Receipt != "" {
			return result{outcome: ack.Outcome, receipt: ack.Receipt}
		}
	case execution.NotSent, execution.Refused:
		if method == http.MethodPost && ack.Receipt == "" {
			return result{outcome: ack.Outcome}
		}
	case execution.Unknown:
		return result{outcome: execution.Unknown}
	}

	return result{outcome: execution.Unknown}
}

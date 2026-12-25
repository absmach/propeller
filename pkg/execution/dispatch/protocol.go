// Package dispatch connects the Manager's reviewed registry and durable
// computation queue to mutually authenticated Wasmtime Proplets.
package dispatch

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"reflect"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/google/uuid"
)

const (
	missingCode        = "missing_code"
	workerBusy         = "busy"
	deploymentMismatch = "deployment_mismatch"
	Version            = 1
	maxHeader          = 128 << 10
	maxBody            = 16 << 20
	checkTimeout       = 3 * time.Second
	loadTimeout        = 35 * time.Second
)

var (
	ErrIncompatible  = errors.New("incompatible execution protocol or worker")
	ErrStale         = errors.New("stale or mismatched execution reply")
	ErrReplyUnknown  = errors.New("execution reply unknown")
	ErrCancelUnknown = errors.New("run fenced, worker cancellation unconfirmed")
)

// Worker is a trusted route, provisioned independently of discovery messages.
// Certificate is the Manager client identity. PeerSHA256 pins the worker leaf
// certificate (SHA-256 over DER), in addition to CA and DNS verification.
type Worker struct {
	Tenant, ID, Pool    string
	Address, ServerName string
	Certificate         tls.Certificate `json:"-"`
	Roots               *x509.CertPool  `json:"-"`
	PeerSHA256          [sha256.Size]byte

	// Only set on the per-invocation copy, never on a fleet member.
	beforeInvoke func() error
}

type deployment struct {
	Tenant   string                    `json:"tenant"`
	TaskID   string                    `json:"taskId"`
	Function execution.FunctionVersion `json:"function"`
}

type attempt struct {
	RunID       string `json:"runId"`
	AttemptID   string `json:"attemptId"`
	Generation  int64  `json:"generation"`
	BudgetMS    int64  `json:"budgetMs"`
	ExpiresAtMS int64  `json:"expiresAtMs"`
	TraceID     string `json:"traceId"`
}

type method string

const (
	check   method = "check"
	load    method = "load"
	release method = "release"
	invoke  method = "invoke"
	cancel  method = "cancel"
)

type request struct {
	Version    int        `json:"version"`
	RequestID  string     `json:"requestId"`
	Method     method     `json:"method"`
	WorkerID   string     `json:"workerId"`
	Deployment deployment `json:"deployment"`
	Attempt    *attempt   `json:"attempt,omitzero"`
}

type reply struct {
	Request request `json:"request"`
	Status  string  `json:"status"`
}

func (w Worker) request(m method, d deployment, a *attempt) request {
	return request{Version: Version, RequestID: uuid.NewString(), Method: m, WorkerID: w.ID, Deployment: d, Attempt: a}
}

// Each RPC uses a fresh TLS session. Never use a claim from the response to
// pick a worker, connection, tenant, or attempt. Verification precedes any I/O
// of application data, including the artifact and the invocation arguments.
func (w Worker) exchange(ctx context.Context, req request, body []byte) (reply, []byte, error) {
	dialer := tls.Dialer{
		NetDialer: &net.Dialer{Timeout: checkTimeout},
		Config: &tls.Config{
			MinVersion:   tls.VersionTLS13,
			RootCAs:      w.Roots,
			ServerName:   w.ServerName,
			Certificates: []tls.Certificate{w.Certificate},
			VerifyConnection: func(state tls.ConnectionState) error {
				if len(state.PeerCertificates) == 0 || sha256.Sum256(state.PeerCertificates[0].Raw) != w.PeerSHA256 {
					return execution.ErrUnapproved
				}

				return nil
			},
		},
	}
	conn, err := dialer.DialContext(ctx, "tcp", w.Address)
	if err != nil {
		return reply{}, nil, execution.ErrNotReady
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	header, err := json.Marshal(req)
	if err != nil || len(header) > maxHeader || len(body) > maxBody {
		return reply{}, nil, execution.ErrInvalid
	}
	if req.Method == invoke && w.beforeInvoke != nil {
		if err := w.beforeInvoke(); err != nil {
			return reply{}, nil, err
		}
	}
	if err := writeFrame(conn, header, body); err != nil {
		return reply{}, nil, execution.ErrNotReady
	}
	var limit int64
	if req.Method == invoke {
		limit = req.Deployment.Function.Limits.ResultBytes
	}
	header, result, err := readFrame(conn, limit)
	if err != nil {
		return reply{}, nil, err
	}
	var resp reply
	if json.Unmarshal(header, &resp, json.RejectUnknownMembers(true)) != nil || resp.Status == "" ||
		(resp.Status == "completed") != (len(result) > 0) {
		return reply{}, nil, ErrStale
	}
	if resp.Request.Version != Version {
		return reply{}, nil, ErrIncompatible
	}
	if !reflect.DeepEqual(req, resp.Request) {
		return reply{}, nil, ErrStale
	}

	return resp, result, nil
}

func writeFrame(w io.Writer, header, body []byte) error {
	var lengths [8]byte
	binary.BigEndian.PutUint32(lengths[:4], uint32(len(header)))
	binary.BigEndian.PutUint32(lengths[4:], uint32(len(body)))
	for _, b := range [][]byte{lengths[:], header, body} {
		if len(b) > 0 {
			if _, err := w.Write(b); err != nil {
				return err
			}
		}
	}

	return nil
}

func readFrame(r io.Reader, limit int64) (header, body []byte, err error) {
	var lengths [8]byte
	if _, err := io.ReadFull(r, lengths[:]); err != nil {
		return nil, nil, execution.ErrNotReady
	}
	h, b := binary.BigEndian.Uint32(lengths[:4]), binary.BigEndian.Uint32(lengths[4:])
	if h == 0 || h > maxHeader || b > maxBody || int64(b) > limit {
		return nil, nil, ErrStale
	}
	header, body = make([]byte, h), make([]byte, b)
	if _, err := io.ReadFull(r, header); err != nil {
		return nil, nil, execution.ErrNotReady
	}
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, nil, execution.ErrNotReady
	}

	return header, body, nil
}

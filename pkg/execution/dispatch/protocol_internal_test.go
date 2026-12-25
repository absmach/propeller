package dispatch

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"io"
	"math/big"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Issue ephemeral credentials for each test. Never store keys in fixtures.
type identities struct {
	ca    *x509.Certificate
	key   *ecdsa.PrivateKey
	roots *x509.CertPool
}

func authority(t *testing.T) identities {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	ca, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(ca)

	return identities{ca: ca, key: key, roots: roots}
}

func (i identities) leaf(t *testing.T, usage x509.ExtKeyUsage) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		DNSNames: []string{"worker.test"}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{usage}, NotBefore: i.ca.NotBefore, NotAfter: i.ca.NotAfter,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, i.ca, &key.PublicKey, i.key)
	require.NoError(t, err)

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func (i identities) pair(t *testing.T, id string) (Worker, tls.Certificate) {
	t.Helper()
	server := i.leaf(t, x509.ExtKeyUsageServerAuth)
	w := Worker{
		Tenant: "warehouse-a", ID: id, Pool: "reviewed", ServerName: "worker.test", Roots: i.roots,
		PeerSHA256: sha256.Sum256(server.Certificate[0]), Certificate: i.leaf(t, x509.ExtKeyUsageClientAuth),
	}

	return w, server
}

type responder func(request, []byte) (reply, []byte)

func worker(t *testing.T, id string, respond responder) Worker {
	t.Helper()
	w, _ := stoppableWorker(t, id, respond)

	return w
}

func stoppableWorker(t *testing.T, id string, respond responder) (route Worker, stop func()) {
	t.Helper()
	w, server := authority(t).pair(t, id)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{server}, ClientCAs: w.Roots, ClientAuth: tls.RequireAndVerifyClientCert,
	})
	require.NoError(t, err)
	w.Address = ln.Addr().String()
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { serve(conn, respond) })
		}
	})
	stop = sync.OnceFunc(func() { _ = ln.Close(); wg.Wait() })
	t.Cleanup(stop)

	return w, stop
}

func serve(conn net.Conn, respond responder) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	header, body, err := readFrame(conn, maxBody)
	var req request
	if err != nil || json.Unmarshal(header, &req, json.RejectUnknownMembers(true)) != nil {
		return
	}
	resp, result := respond(req, body)
	if resp.Status == "" {
		return
	}
	data, err := json.Marshal(resp)
	if err == nil {
		_ = writeFrame(conn, data, result)
	}
}

func fixture(t *testing.T) reply {
	t.Helper()
	raw, err := os.ReadFile("testdata/reply.json")
	require.NoError(t, err)
	var msg reply
	require.NoError(t, json.Unmarshal(raw, &msg, json.RejectUnknownMembers(true)))

	return msg
}

func TestWire(t *testing.T) {
	t.Parallel()
	msg := fixture(t)
	raw, err := os.ReadFile("../example.json")
	require.NoError(t, err)
	s, err := execution.DecodeSnapshot(raw)
	require.NoError(t, err)
	require.Equal(t, deployment{Tenant: s.Trigger.Tenant, TaskID: s.TaskID, Function: s.Function}, msg.Request.Deployment)
	require.Equal(t, Version, msg.Request.Version)
	require.Equal(t, "completed", msg.Status)
	var buf bytes.Buffer
	data, err := json.Marshal(msg)
	require.NoError(t, err)
	require.NoError(t, writeFrame(&buf, data, []byte("true")))
	h, b, err := readFrame(&buf, 4)
	require.NoError(t, err)
	require.Equal(t, data, h)
	require.Equal(t, []byte("true"), b)
	require.NoError(t, writeFrame(&buf, data, []byte("true")))
	_, _, err = readFrame(&buf, 3)
	require.ErrorIs(t, err, ErrStale)
}

func TestCorrelationAndPins(t *testing.T) {
	t.Parallel()
	original := fixture(t).Request
	changes := []func(*request){
		func(r *request) { r.WorkerID = "worker-b" },
		func(r *request) { r.Deployment.Tenant = "foreign" },
		func(r *request) { r.Deployment.TaskID = "different" },
		func(r *request) { r.Deployment.Function.Digest = "different" },
		func(r *request) { r.Deployment.Function.ID = "different" },
		func(r *request) { r.Deployment.Function.Limits.InputBytes++ },
		func(r *request) { r.RequestID = uuid.NewString() },
		func(r *request) { r.Attempt.RunID = uuid.NewString() },
		func(r *request) { r.Attempt.AttemptID = uuid.NewString() },
		func(r *request) { r.Attempt.Generation-- },
		func(r *request) { r.Attempt.BudgetMS++ },
		func(r *request) { r.Attempt.ExpiresAtMS++ },
		func(r *request) { r.Attempt.TraceID = "changed" },
		func(r *request) { r.Method = cancel },
	}
	moves := make(chan func(*request), len(changes)+1)
	w := worker(t, "worker-a", func(req request, _ []byte) (reply, []byte) {
		change := <-moves
		change(&req)

		return reply{Request: req, Status: "completed"}, []byte("true")
	})
	f, err := NewFleet([]Worker{w}, artifact(nil))
	require.NoError(t, err)
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	for _, change := range changes {
		moves <- change
		_, _, err := f.exchange(ctx, w, original, []byte("[]"))
		require.ErrorIs(t, err, ErrStale)
	}
	moves <- func(r *request) { r.Version++ }
	_, _, err = f.exchange(ctx, w, original, []byte("[]"))
	require.ErrorIs(t, err, ErrIncompatible)
	require.Equal(t, uint64(len(changes)+1), f.RejectedReplies())
	w.PeerSHA256[0] ^= 1
	_, _, err = f.exchange(ctx, w, original, []byte("[]"))
	require.ErrorIs(t, err, execution.ErrNotReady)
	_, err = NewFleet([]Worker{w, w}, artifact(nil))
	require.ErrorIs(t, err, execution.ErrInvalid)
}

func artifact(data []byte) Artifacts {
	return func(context.Context, string, string, string) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data)), nil
	}
}

func TestMixedCapabilities(t *testing.T) {
	t.Parallel()
	dep := fixture(t).Request.Deployment
	old := worker(t, "old", func(req request, _ []byte) (reply, []byte) {
		req.Version++

		return reply{Request: req, Status: "ready"}, nil
	})
	miss := worker(t, "worker-a", func(req request, _ []byte) (reply, []byte) {
		return reply{Request: req, Status: missingCode}, nil
	})
	ready := worker(t, "worker-b", func(req request, _ []byte) (reply, []byte) {
		return reply{Request: req, Status: "ready"}, nil
	})
	for _, tc := range []struct {
		workers []Worker
		want    error
	}{
		{[]Worker{old}, ErrIncompatible},
		{[]Worker{miss}, execution.ErrMismatch},
		{[]Worker{old, ready}, nil},
	} {
		f, err := NewFleet(tc.workers, artifact([]byte("corrupt")))
		require.NoError(t, err)
		observed, err := f.Check(t.Context(), dep.Tenant, dep.TaskID, dep.Function)
		require.ErrorIs(t, err, tc.want)
		require.Equal(t, tc.want == nil, observed.Ready)
		_, err = f.Check(t.Context(), "foreign", dep.TaskID, dep.Function)
		require.ErrorIs(t, err, ErrIncompatible)
	}
}

func TestReleaseRequiresExactRouteAndReply(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("testdata/released.json")
	require.NoError(t, err)
	var wire reply
	require.NoError(t, json.Unmarshal(raw, &wire, json.RejectUnknownMembers(true)))
	require.Equal(t, release, wire.Request.Method)
	require.Nil(t, wire.Request.Attempt)
	require.Equal(t, "released", wire.Status)
	dep := fixture(t).Request.Deployment
	require.Equal(t, dep, wire.Request.Deployment)
	w := worker(t, wire.Request.WorkerID, func(r request, _ []byte) (reply, []byte) {
		r.Deployment.TaskID = "other"

		return reply{Request: r, Status: wire.Status}, nil
	})
	f, err := NewFleet([]Worker{w}, artifact(nil))
	require.NoError(t, err)
	require.ErrorIs(t, f.Release(t.Context(), "other", w.ID, dep.TaskID, dep.Function), ErrIncompatible)
	require.ErrorIs(t, f.Release(t.Context(), w.Tenant, "other", dep.TaskID, dep.Function), ErrIncompatible)
	require.ErrorIs(t, f.Release(t.Context(), w.Tenant, w.ID, dep.TaskID, dep.Function), ErrStale)
	require.Equal(t, uint64(1), f.RejectedReplies())
}

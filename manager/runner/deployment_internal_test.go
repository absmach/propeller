package runner

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/stretchr/testify/require"
)

func write(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, data, 0o600))

	return path
}

func save(t *testing.T, dir string, cfg config) string {
	t.Helper()
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)

	return write(t, dir, "deployment.json", raw)
}

// Generate separate, short-lived identities. Return leaf pins over DER.
func identities(t *testing.T, dir string) (worker, client string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
	}
	root, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	require.NoError(t, err)
	write(t, dir, "ca.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root}))
	leaf := func(name string, usage x509.ExtKeyUsage) string {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		template := &x509.Certificate{
			DNSNames: []string{name + ".test"}, KeyUsage: x509.KeyUsageDigitalSignature,
			ExtKeyUsage: []x509.ExtKeyUsage{usage}, NotBefore: ca.NotBefore, NotAfter: ca.NotAfter,
		}
		der, err := x509.CreateCertificate(rand.Reader, template, ca, &k.PublicKey, key)
		require.NoError(t, err)
		pk, err := x509.MarshalPKCS8PrivateKey(k)
		require.NoError(t, err)
		write(t, dir, name+".pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
		write(t, dir, name+".key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk}))

		return fmt.Sprintf("%x", sha256.Sum256(der))
	}

	return leaf("worker", x509.ExtKeyUsageServerAuth), leaf("manager", x509.ExtKeyUsageClientAuth)
}

func fixture(t *testing.T, dir string, data []byte) (deploymentConfig config, clientPin string) {
	t.Helper()
	worker, client := identities(t, dir)
	write(t, dir, "code.wasm", data)
	raw, err := os.ReadFile("../../pkg/execution/example.json")
	require.NoError(t, err)
	example, err := execution.DecodeSnapshot(raw)
	require.NoError(t, err)
	fn := example.Function
	fn.Digest = fmt.Sprintf("sha256:%x", sha256.Sum256(data))
	cfg := config{PollMS: 10, LeaseSeconds: 60, Concurrency: 2, Tenants: []tenant{{
		ID: "tenant-a", Workers: []route{{
			ID: "worker-1", Pool: fn.Pool, Address: "127.0.0.1:1", ServerName: "worker.test",
			PeerSHA256: worker, CAFile: "ca.pem", CertFile: "manager.pem", KeyFile: "manager.key",
		}},
		Approvals: []grant{{
			TriggerID: "rule", TaskID: "task", ArtifactFile: "code.wasm", RunAs: "principal", Function: fn,
			Source:  execution.Source{Type: "stream", Binding: "input", Channel: "channel"},
			Fields:  map[string]execution.ValueType{"event.value": execution.F64},
			Actions: []execution.Action{{ActionTemplate: "template", OutputID: "output"}},
		}},
	}}}

	return cfg, client
}

func deny(context.Context, execution.Run, string) error { return execution.ErrUnapproved }
func refuse(context.Context, execution.Claim) error     { return execution.ErrUnapproved }

func TestDeployment(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg, _ := fixture(t, dir, []byte("component"))
	path := save(t, dir, cfg)
	db := new(sql.DB)
	store, err := execution.NewPostgresStore(db)
	require.NoError(t, err)
	_, err = New(db, store, path, nil, refuse)
	require.ErrorIs(t, err, execution.ErrInvalid)
	_, err = New(db, store, path, deny, nil)
	require.ErrorIs(t, err, execution.ErrInvalid)
	r, err := New(db, store, path, deny, refuse)
	require.NoError(t, err)
	r.Tenants()[0] = "foreign"
	require.Equal(t, []string{"tenant-a"}, r.Tenants())

	// Every entry point must deny before reaching the unconnected database.
	ctx := t.Context()
	k := execution.Key{Tenant: "foreign", TriggerID: "rule"}
	_, err = r.Registry().PrepareAtom(ctx, execution.Snapshot{Trigger: execution.Trigger{Key: k}})
	require.ErrorIs(t, err, execution.ErrUnapproved)
	_, err = r.Registry().Status(ctx, k)
	require.ErrorIs(t, err, execution.ErrUnapproved)
	_, err = r.Registry().SetLifecycle(ctx, k, 1, execution.Paused)
	require.ErrorIs(t, err, execution.ErrUnapproved)
	_, err = r.Registry().Activate(ctx, k, 1, 1)
	require.ErrorIs(t, err, execution.ErrUnapproved)
	_, err = r.Registry().Active(ctx, k)
	require.ErrorIs(t, err, execution.ErrUnapproved)
	_, err = r.Registry().Pinned(ctx, k, 1)
	require.ErrorIs(t, err, execution.ErrUnapproved)
	c := execution.Claim{Tenant: k.Tenant, Stage: execution.Compute}
	require.ErrorIs(t, r.Dispatcher().Dispatch(ctx, c), execution.ErrUnapproved)
	require.ErrorIs(t, r.Dispatcher().Cancel(ctx, c.RunID, 0), execution.ErrUnapproved)

	a := artifacts{{"tenant-a", "task", "digest"}: []byte("data")}
	for _, key := range [][3]string{{"foreign", "task", "digest"}, {"tenant-a", "wrong", "digest"}, {"tenant-a", "task", "other"}} {
		_, err := a.open(ctx, key[0], key[1], key[2])
		require.ErrorIs(t, err, execution.ErrUnapproved)
	}
}

func TestAdapterCatalogIsImmutable(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg, _ := fixture(t, dir, []byte("component"))
	db := new(sql.DB)
	store, err := execution.NewPostgresStore(db)
	require.NoError(t, err)
	r, err := New(db, store, save(t, dir, cfg), deny, refuse)
	require.NoError(t, err)
	g := cfg.Tenants[0].Approvals[0]
	expected := g.approval(cfg.Tenants[0].ID)
	copyOfGrant, err := r.Catalog().Lookup(t.Context(), expected.Key, g.Function.ID)
	require.NoError(t, err)
	copyOfGrant.Actions[0].OutputID = "other"
	copyOfGrant.Fields["event.other"] = execution.String
	copyOfGrant.Function.Inputs[0].Name = "other"
	actual, err := r.Catalog().Lookup(t.Context(), expected.Key, g.Function.ID)
	require.NoError(t, err)
	require.Equal(t, expected, actual)
	_, err = r.Catalog().Lookup(t.Context(), execution.Key{Tenant: "other", TriggerID: g.TriggerID}, g.Function.ID)
	require.ErrorIs(t, err, execution.ErrUnapproved)
}

func TestDeploymentRejectsInvalidInput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg, _ := fixture(t, dir, []byte("component"))
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	for _, bad := range []string{
		`{"extra":"sensitive",` + string(raw[1:]),
		`{"pollMs":100,` + string(raw[1:]),
		string(raw) + "{}",
		string(raw) + strings.Repeat(" ", maxFile),
	} {
		_, err = load(write(t, dir, "bad", []byte(bad)))
		require.ErrorIs(t, err, execution.ErrInvalid)
		require.NotContains(t, err.Error(), "sensitive")
	}
	for _, change := range []func(*config){
		func(c *config) { c.PollMS = 0 },
		func(c *config) { c.LeaseSeconds = 7201 },
		func(c *config) { c.Concurrency = execution.MaxBatch + 1 },
		func(c *config) { c.Tenants = nil },
		func(c *config) { c.Tenants = append(c.Tenants, c.Tenants[0]) },
		func(c *config) { c.Tenants[0].Workers[0].PeerSHA256 = "sensitive" },
		func(c *config) { c.Tenants[0].Workers[0].KeyFile = "sensitive" },
		func(c *config) { c.Tenants[0].Workers[0].Pool = "unknown" },
		func(c *config) { c.Tenants[0].Workers[0].Address = "https://invalid" },
		func(c *config) { c.Tenants[0].Workers = append(c.Tenants[0].Workers, c.Tenants[0].Workers[0]) },
		func(c *config) { c.Tenants[0].Approvals = append(c.Tenants[0].Approvals, c.Tenants[0].Approvals[0]) },
		func(c *config) { c.Tenants[0].Approvals[0].Function.Limits.MemoryBytes = 0 },
		func(c *config) { c.Tenants[0].Approvals[0].Function.Inputs[0].Secret = true },
		func(c *config) { c.Tenants[0].Approvals[0].Fields["bad"] = execution.String },
		func(c *config) { c.Tenants[0].Approvals[0].Actions[0].OutputID = "bad/output" },
		func(c *config) { c.Tenants[0].Approvals[0].ArtifactFile = "manager.pem" },
	} {
		var bad config
		require.NoError(t, json.Unmarshal(raw, &bad))
		change(&bad)
		_, err = load(save(t, dir, bad))
		require.ErrorIs(t, err, execution.ErrInvalid)
		require.NotContains(t, err.Error(), "sensitive")
	}
}

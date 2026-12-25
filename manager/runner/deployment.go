package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/absmach/propeller/pkg/execution/dispatch"
)

const (
	maxFile       = 1 << 20
	maxPEM        = 64 << 10
	maxComponent  = 16 << 20
	maxComponents = 64 << 20
)

// The only input to this loader is a trusted operator file. In particular,
// neither the artifact path nor the route is a property of a saved trigger.
type config struct {
	PollMS       int      `json:"pollMs"`
	LeaseSeconds int      `json:"leaseSeconds"`
	Concurrency  int      `json:"concurrency"`
	Tenants      []tenant `json:"tenants"`
}

type tenant struct {
	ID        string  `json:"id"`
	Workers   []route `json:"workers"`
	Approvals []grant `json:"approvals"`
}

type grant struct {
	TriggerID    string                         `json:"triggerId"`
	Function     execution.FunctionVersion      `json:"function"`
	TaskID       string                         `json:"taskId"`
	ArtifactFile string                         `json:"artifactFile"`
	RunAs        string                         `json:"runAs"`
	Source       execution.Source               `json:"source"`
	Fields       map[string]execution.ValueType `json:"fields"`
	Actions      []execution.Action             `json:"actions"`
}

type route struct {
	ID         string `json:"id"`
	Pool       string `json:"pool"`
	Address    string `json:"address"`
	ServerName string `json:"serverName"`
	PeerSHA256 string `json:"peerSHA256"`
	CAFile     string `json:"caFile"`
	CertFile   string `json:"certFile"`
	KeyFile    string `json:"keyFile"`
}

type binding struct {
	execution.Key

	version string
}

type catalog map[binding]execution.Approval

func (c catalog) Lookup(_ context.Context, key execution.Key, version string) (execution.Approval, error) {
	a, ok := c[binding{key, version}]
	if !ok {
		return execution.Approval{}, execution.ErrUnapproved
	}

	// Adapters can validate actions against this grant but must not be
	// able to change what subsequent dispatches are allowed to do.
	a.Function.Inputs = slices.Clone(a.Function.Inputs)
	a.Function.AllowedImports = slices.Clone(a.Function.AllowedImports)
	a.Actions = slices.Clone(a.Actions)
	a.Fields = maps.Clone(a.Fields)
	a.Secrets = maps.Clone(a.Secrets)

	return a, nil
}

type artifacts map[[3]string][]byte

func (a artifacts) open(ctx context.Context, tenantID, taskID, digest string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, ok := a[[3]string{tenantID, taskID, digest}]
	if !ok {
		return nil, execution.ErrUnapproved
	}

	return io.NopCloser(bytes.NewReader(data)), nil
}

type deployment struct {
	tenants     []string
	catalog     catalog
	fleet       *dispatch.Fleet
	poll, lease time.Duration
	concurrency int
}

func (d *deployment) readiness(authority *authz.Authority) (execution.Readiness, error) {
	grants := make(map[dispatch.Placement][]string, len(d.catalog))
	for k := range d.catalog {
		a := d.catalog[k]
		workers, err := authority.ApprovedWorkers(a)
		if err != nil {
			return nil, err
		}
		grants[dispatch.Placement{Key: a.Key, TaskID: a.TaskID, Pool: a.Function.Pool}] = workers
	}

	return d.fleet.ForPlacements(grants)
}

func load(path string) (*deployment, error) {
	var cfg config
	raw := readFile("", path, maxFile)
	if json.Unmarshal(raw, &cfg, json.RejectUnknownMembers(true)) != nil ||
		cfg.PollMS < 10 || cfg.PollMS > 60_000 || cfg.LeaseSeconds < 1 || cfg.LeaseSeconds > int(execution.MaxLease/time.Second) ||
		cfg.Concurrency < 1 || cfg.Concurrency > execution.MaxBatch || len(cfg.Tenants) == 0 || len(cfg.Tenants) > execution.MaxBatch {
		return nil, execution.ErrInvalid
	}

	d := &deployment{
		catalog: make(catalog), poll: time.Duration(cfg.PollMS) * time.Millisecond,
		lease: time.Duration(cfg.LeaseSeconds) * time.Second, concurrency: cfg.Concurrency,
	}
	dir := filepath.Dir(path)
	var workers []dispatch.Worker
	code := make(artifacts)
	remaining := maxComponents
	for _, t := range cfg.Tenants {
		if slices.Contains(d.tenants, t.ID) || len(t.Workers) == 0 || len(t.Approvals) == 0 ||
			len(workers)+len(t.Workers) > execution.MaxBatch || len(d.catalog)+len(t.Approvals) > execution.MaxCandidates {
			return nil, execution.ErrInvalid
		}
		d.tenants = append(d.tenants, t.ID)
		pools := map[string]bool{}
		for i := range t.Workers {
			w, err := t.Workers[i].worker(dir, t.ID)
			if err != nil {
				return nil, err
			}
			workers = append(workers, w)
			pools[w.Pool] = true
		}
		versions := map[string]execution.FunctionVersion{}
		tasks := map[string]string{}
		for i := range t.Approvals {
			g := &t.Approvals[i]
			a := g.approval(t.ID)
			key := binding{a.Key, a.Function.ID}
			_, duplicate := d.catalog[key]
			previous, found := versions[key.version]
			if duplicate || !pools[a.Function.Pool] || !valid(a) ||
				(found && !reflect.DeepEqual(previous, a.Function)) ||
				(tasks[a.TaskID] != "" && tasks[a.TaskID] != key.version) {
				return nil, execution.ErrInvalid
			}
			versions[key.version], tasks[a.TaskID] = a.Function, key.version
			d.catalog[key] = a
			data := readFile(dir, g.ArtifactFile, min(maxComponent, remaining))
			sum := sha256.Sum256(data)
			if len(data) == 0 || "sha256:"+hex.EncodeToString(sum[:]) != a.Function.Digest {
				return nil, execution.ErrInvalid
			}
			remaining -= len(data)
			code[[3]string{t.ID, a.TaskID, a.Function.Digest}] = data
		}
	}
	fleet, err := dispatch.NewFleet(workers, code.open)
	if err != nil {
		return nil, err
	}
	d.fleet = fleet

	return d, nil
}

func (g grant) approval(tenantID string) execution.Approval {
	return execution.Approval{
		Tenant: tenantID, TriggerID: g.TriggerID, Function: g.Function,
		TaskID: g.TaskID, RunAs: g.RunAs, Source: g.Source, Fields: g.Fields, Actions: g.Actions,
	}
}

var (
	id    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	field = regexp.MustCompile(`^event\.[A-Za-z_][A-Za-z0-9_-]{0,127}$`)
)

// Exercise the registry's manifest, identity, source and input budget checks
// with minimal scalar values. No draft is published or read during startup.
func valid(a execution.Approval) bool {
	values := map[execution.ValueType]jsontext.Value{
		execution.Bool: []byte("true"), execution.String: []byte(`""`), execution.F64: []byte("0"),
	}
	if a.Fields == nil || a.Actions == nil {
		return false
	}
	for name, typ := range a.Fields {
		if !field.MatchString(name) || values[typ] == nil {
			return false
		}
	}
	for _, action := range a.Actions {
		if a.Function.Result != execution.Bool || !id.MatchString(action.ActionTemplate) || !id.MatchString(action.OutputID) {
			return false
		}
	}
	inputs := map[string]execution.Mapping{}
	for _, p := range a.Function.Inputs {
		if p.Secret {
			return false
		}
		inputs[p.Name] = execution.Mapping{Value: values[p.Type]}
	}
	s := execution.Snapshot{Function: a.Function, TaskID: a.TaskID, Trigger: execution.Trigger{
		Key: a.Key, Revision: 1, RunAs: a.RunAs, FunctionVersion: a.Function.ID, Source: a.Source, Inputs: inputs,
	}}

	return s.Validate(a) == nil
}

func (r route) worker(dir, tenantID string) (dispatch.Worker, error) {
	host, port, err := net.SplitHostPort(r.Address)
	number, parseErr := strconv.ParseUint(port, 10, 16)
	pin, pinErr := hex.DecodeString(r.PeerSHA256)
	if err != nil || host == "" || parseErr != nil || number == 0 || pinErr != nil || len(pin) != sha256.Size {
		return dispatch.Worker{}, execution.ErrInvalid
	}
	pool := x509.NewCertPool()
	cert, err := tls.X509KeyPair(readFile(dir, r.CertFile, maxPEM), readFile(dir, r.KeyFile, maxPEM))
	if err != nil || !pool.AppendCertsFromPEM(readFile(dir, r.CAFile, maxPEM)) {
		return dispatch.Worker{}, execution.ErrInvalid
	}

	return dispatch.Worker{
		Tenant: tenantID, ID: r.ID, Pool: r.Pool, Address: r.Address, ServerName: r.ServerName,
		Roots: pool, Certificate: cert, PeerSHA256: [sha256.Size]byte(pin),
	}, nil
}

// No path, credential, decoder or filesystem error escapes the loader.
func readFile(dir, name string, limit int) []byte {
	if !filepath.IsAbs(name) {
		name = filepath.Join(dir, name)
	}
	info, err := os.Stat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > int64(limit) {
		return nil
	}
	f, err := os.Open(name)
	if err != nil {
		return nil
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil || len(data) > limit {
		return nil
	}

	return data
}

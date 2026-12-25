// Package streamsource admits broker-authenticated MQTT readings from a
// dedicated FluxMQ application stream into the execution registry.
package streamsource

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"errors"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	Live   = "live"
	Shadow = "shadow"
)

var (
	ErrConfig = errors.New("invalid application stream configuration or credentials")
	name      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,95}$`)
	hostname  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$`)
)

// Config is trusted deployment policy for one route. A new queue incarnation
// requires a new StreamID and group. StartOffset is inclusive.
type Config struct {
	Mode        string   `json:"mode"`
	Address     string   `json:"address"`
	Service     string   `json:"service"`
	CAFile      string   `json:"caFile"`
	CertFile    string   `json:"certFile"`
	KeyFile     string   `json:"keyFile"`
	SecretFile  string   `json:"secretFile"`
	StreamID    string   `json:"streamId"`
	Queue       string   `json:"queue"`
	Group       string   `json:"group"`
	StartOffset int64    `json:"startOffset"`
	Tenant      string   `json:"tenant"`
	Binding     string   `json:"binding"`
	Channel     string   `json:"channel"`
	Subtopic    string   `json:"subtopic"`
	Publishers  []string `json:"publishers"`
	StateKey    string   `json:"stateKey,omitempty"`
	BatchSize   int      `json:"batchSize"`
	MaxBytes    int      `json:"maxBytes"`
	MaxFanOut   int      `json:"maxFanOut"`
	MaxPending  int      `json:"maxPending"`
	Retries     int      `json:"retries"`
}

func readFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, ErrConfig
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(b) == 0 || int64(len(b)) > limit {
		return nil, ErrConfig
	}

	return b, nil
}

// Load resolves relative credential paths beside the deployment JSON.
func Load(path string) (Config, error) {
	var cfg Config
	path, err := filepath.Abs(path)
	if err != nil {
		return Config{}, ErrConfig
	}
	b, err := readFile(path, 64<<10)
	if err != nil || json.Unmarshal(b, &cfg, json.RejectUnknownMembers(true)) != nil || !cfg.valid() {
		return Config{}, ErrConfig
	}
	for _, p := range []*string{&cfg.CAFile, &cfg.CertFile, &cfg.KeyFile, &cfg.SecretFile} {
		if !filepath.IsAbs(*p) {
			*p = filepath.Join(filepath.Dir(path), *p)
		}
	}

	return cfg, nil
}

func validID(s string) bool {
	id, err := uuid.Parse(s)

	return err == nil && id != uuid.Nil && id.String() == s
}

func (c Config) valid() bool {
	host, port, err := net.SplitHostPort(c.Address)
	n, e := strconv.ParseUint(port, 10, 16)
	if err != nil || e != nil || n == 0 || (!hostname.MatchString(host) && net.ParseIP(host) == nil) ||
		c.CAFile == "" || c.CertFile == "" || c.KeyFile == "" || c.SecretFile == "" ||
		(c.Mode != Live && c.Mode != Shadow) || !validID(c.Tenant) || !validID(c.Channel) ||
		!name.MatchString(c.StreamID) || !name.MatchString(c.Queue) || !name.MatchString(c.Group) ||
		!name.MatchString(c.Service) || !name.MatchString(c.Binding) || c.StateKey != "" && !name.MatchString(c.StateKey) ||
		!c.withinLimits() || len(c.Subtopic) > 256 {
		return false
	}

	return c.validRoute()
}

func (c Config) withinLimits() bool {
	return c.StartOffset >= 0 && c.StartOffset != math.MaxInt64 && c.BatchSize >= 1 && c.BatchSize <= execution.MaxBatch &&
		c.MaxBytes >= 1 && c.MaxBytes <= execution.MaxEventBytes && c.MaxFanOut >= 1 && c.MaxFanOut <= execution.MaxCandidates &&
		c.MaxPending >= c.MaxFanOut && c.MaxPending <= 10000 && c.Retries >= 0 && c.Retries <= 10 &&
		len(c.Publishers) != 0 && len(c.Publishers) <= 1024
}

func (c Config) validRoute() bool {
	for part := range strings.SplitSeq(c.Subtopic, "/") {
		if !name.MatchString(part) {
			return false
		}
		switch strings.ToLower(part) {
		case "control", "artifact", "artifacts", "fl", "outputs", "output", "wasm", "tasks", "proplet", "manager":
			return false
		}
	}
	seen := map[string]bool{}
	for _, id := range c.Publishers {
		if !validID(id) || seen[id] {
			return false
		}
		seen[id] = true
	}

	return true
}

func (c Config) source() execution.Source {
	return execution.Source{Type: "stream", Binding: c.Binding, Channel: c.Channel}
}

func (c Config) group() string { return "propeller-" + c.Mode + "-" + c.Group }

func (c Config) credentials() (amqp.Config, error) {
	ca, err := readFile(c.CAFile, 1<<20)
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		return amqp.Config{}, ErrConfig
	}
	cert, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
	if err != nil || cert.Leaf == nil || len(cert.Leaf.URIs) != 1 {
		return amqp.Config{}, ErrConfig
	}
	b, err := readFile(c.SecretFile, 4096)
	secret := strings.TrimSpace(string(b))
	if err != nil || secret == "" || strings.ContainsAny(secret, "\x00\n\r") {
		return amqp.Config{}, ErrConfig
	}
	host, _, _ := net.SplitHostPort(c.Address)

	return amqp.Config{
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: roots, Certificates: []tls.Certificate{cert}},
		SASL:            []amqp.Authentication{&amqp.PlainAuth{Username: c.Service, Password: secret}},
	}, nil
}

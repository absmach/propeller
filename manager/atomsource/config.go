// Package atomsource reconciles trusted Atom V2 records into durable execution.
package atomsource

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/google/uuid"
)

var (
	errConfig = errors.New("invalid Atom source configuration")
	name      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	field     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
)

type config struct {
	URLFile    string    `json:"urlFile"`
	Exchange   string    `json:"exchange"`
	RoutingKey string    `json:"routingKey"`
	Queue      string    `json:"queue"`
	Interval   int       `json:"intervalSeconds"`
	PageSize   int       `json:"pageSize"`
	Pages      int       `json:"pages"`
	Mappings   []mapping `json:"mappings"`
}

type mapping struct {
	execution.Key

	Binding string            `json:"binding"`
	Model   string            `json:"model"`
	Actor   string            `json:"actorField"`
	Fields  map[string]string `json:"fields"`
	Rule    *rule             `json:"rule,omitempty"`
	Command *command          `json:"command,omitempty"`
}

type rule struct {
	ID           string `json:"recordId,omitempty"`
	KeyField     string `json:"keyField,omitempty"`
	SnapshotFile string `json:"snapshotFile"`
	Enabled      string `json:"enabledField"`
	Revision     string `json:"revisionField"`
	snapshot     execution.Snapshot
}

type command struct {
	Key     string `json:"keyField"`
	State   string `json:"stateField"`
	Pending string `json:"pending"`
}

// Registry is the tenant-scoped subset needed for publication and command admission.
type Registry interface {
	PrepareAtom(ctx context.Context, snapshot execution.Snapshot) (func(context.Context, *sql.Tx) error, error)
	Active(ctx context.Context, key execution.Key) (execution.Snapshot, error)
}

type Service struct {
	initial  map[string]*initialRules
	cfg      config
	db       *sql.DB
	registry Registry
	auth     *authz.Authority
	log      *slog.Logger
	http     *http.Client
}

// Tenants returns a fresh sorted list for validation before Reserve or Start.
func (s *Service) Tenants() []string {
	ids := make(map[string]bool)
	for _, m := range s.cfg.Mappings {
		ids[m.Tenant] = true
	}

	return slices.Sorted(maps.Keys(ids))
}

func validID(s string) bool {
	id, err := uuid.Parse(s)

	return err == nil && id != uuid.Nil && id.String() == s
}

func read(path string, size int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errConfig
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, size+1))
	if err != nil || int64(len(b)) > size {
		return nil, errConfig
	}

	return b, nil
}

func resolve(base, path string) string {
	if filepath.IsAbs(path) {
		return path
	}

	return filepath.Join(filepath.Dir(base), path)
}

func (c config) broker() (string, error) {
	b, err := read(c.URLFile, 8192)
	if err != nil {
		return "", errConfig
	}
	raw := strings.TrimSpace(string(b))
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User.Username() == "" || u.RawQuery != "" || u.Fragment != "" {
		return "", errConfig
	}
	pass, _ := u.User.Password()
	local := u.Scheme == "amqp" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")
	if pass == "" || (!local && u.Scheme != "amqps") {
		return "", errConfig
	}

	return raw, nil
}

func (m mapping) validate(path string) error {
	if !validID(m.Tenant) || !name.MatchString(m.TriggerID) || !name.MatchString(m.Binding) ||
		!field.MatchString(m.Model) || !field.MatchString(m.Actor) || len(m.Fields) > 64 ||
		(m.Rule == nil) == (m.Command == nil) {
		return errConfig
	}
	for dest, src := range m.Fields {
		if !field.MatchString(src) || !field.MatchString(dest) {
			return errConfig
		}
	}
	if c := m.Command; c != nil {
		if !field.MatchString(c.Key) || !field.MatchString(c.State) || c.Key == c.State || c.Key == m.Actor || c.State == m.Actor || !name.MatchString(c.Pending) {
			return errConfig
		}

		return nil
	}
	r := m.Rule
	if (r.ID == "") == (r.KeyField == "") || (r.ID != "" && !validID(r.ID)) || (r.KeyField != "" && !field.MatchString(r.KeyField)) || !field.MatchString(r.Enabled) || !field.MatchString(r.Revision) {
		return errConfig
	}
	b, err := read(resolve(path, r.SnapshotFile), execution.MaxSnapshotBytes)
	if err != nil {
		return errConfig
	}
	snap, err := execution.DecodeSnapshot(b)
	if err != nil || snap.Trigger.Key != m.Key {
		return errConfig
	}
	for param := range m.Fields {
		if len(snap.Trigger.Inputs[param].Value) == 0 {
			return errConfig
		}
	}
	r.snapshot = snap

	return nil
}

// Load validates private deployment files. It starts no goroutines.
func Load(path string, db *sql.DB, registry Registry, a *authz.Authority, logger *slog.Logger) (*Service, error) {
	var c config
	b, err := read(path, 4<<20)
	if err != nil || db == nil || registry == nil || a == nil || logger == nil || json.Unmarshal(b, &c, json.RejectUnknownMembers(true)) != nil ||
		!name.MatchString(c.Exchange) || !name.MatchString(c.RoutingKey) || !name.MatchString(c.Queue) ||
		c.Interval < 1 || c.Interval > 3600 || c.Pages < 1 || c.Pages > 100 || c.PageSize < 1 || c.PageSize > 100 ||
		len(c.Mappings) == 0 || len(c.Mappings) > 256 {
		return nil, errConfig
	}
	c.URLFile = resolve(path, c.URLFile)
	if _, err := c.broker(); err != nil {
		return nil, errConfig
	}
	if err := c.validate(path); err != nil {
		return nil, err
	}

	return &Service{initial: startupRules(c), cfg: c, db: db, registry: registry, auth: a, log: logger, http: &http.Client{
		Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (c config) validate(path string) error {
	for i, m := range c.Mappings {
		if err := m.validate(path); err != nil {
			return err
		}
		for _, p := range c.Mappings[:i] {
			if m.Tenant != p.Tenant {
				continue
			}
			if m.Command != nil || p.Command != nil {
				if m.Model == p.Model || m.Binding == p.Binding {
					return errConfig
				}

				continue
			}
			if m.Key == p.Key || (m.Model == p.Model && (m.Rule.KeyField != p.Rule.KeyField || (m.Rule.ID != "" && m.Rule.ID == p.Rule.ID))) {
				return errConfig
			}
		}
	}

	return nil
}

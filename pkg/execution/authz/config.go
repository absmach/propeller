package authz

import (
	"context"
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"time"
)

// Operation identifies the gate, independently of the application's Cedar
// action. The operator supplies every mapping. Missing mappings always deny.
type Operation string

const (
	Admin             Operation = "admin"
	Publish           Operation = "publish"
	Edit              Operation = "edit"
	Activate          Operation = "activate"
	History           Operation = "history"
	List              Operation = "list"
	Invoke            Operation = "invoke"
	Pause             Operation = "pause"
	Retry             Operation = "retry"
	Cancel            Operation = "cancel"
	Apply             Operation = "apply"
	ReadConfig        Operation = "readConfig"
	Consume           Operation = "consume"
	Poll              Operation = "poll"
	InspectSchedule   Operation = "inspectSchedule"
	ConfigureSchedule Operation = "configureSchedule"
)

type Authority struct {
	base    string
	tenants map[string]*tenant
	client  *http.Client
	log     *slog.Logger
}

type config struct {
	AtomURL string   `json:"atomURL"`
	Tenants []tenant `json:"tenants"`
}

type tenant struct {
	ID          string    `json:"id"`
	CheckerRole string    `json:"checkerRole"`
	Checker     account   `json:"checker"`
	Services    []account `json:"services"`
	Rules       []rule    `json:"rules"`

	services map[string]account
	rules    map[key]rule
}

type key struct {
	Op       Operation `json:"op"`
	ID       string    `json:"id"`
	Template string    `json:"template,omitempty"`
	Output   string    `json:"output,omitempty"`
}

type rule struct {
	key

	Actor      permission `json:"actor,omitzero"`
	RunAs      string     `json:"runAs,omitempty"`
	Principal  permission `json:"principal,omitzero"`
	Service    string     `json:"service,omitempty"`
	Permission permission `json:"permission,omitzero"`
	Task       string     `json:"task,omitempty"`
	Workers    []string   `json:"workers,omitempty"`
	Schedule   string     `json:"schedule,omitempty"`
}

func (op Operation) operator() bool {
	switch op {
	case Admin, Publish, Edit, Activate, History, List, Pause, Retry, Cancel, InspectSchedule, ConfigureSchedule:
		return true
	case Invoke, Apply, ReadConfig, Consume, Poll:
		return false
	default:
		return false
	}
}

func (r rule) valid(tenantID string) bool {
	if r.ID == "" || ((r.Op == Admin || r.Op == List || r.Op == Poll) && r.ID != tenantID) {
		return false
	}
	if r.Op != Apply && (r.Template != "" || r.Output != "") {
		return false
	}
	if r.Op != Invoke && (r.Task != "" || len(r.Workers) != 0 || r.Schedule != "") {
		return false
	}

	return r.validTargets()
}

func (r rule) validTargets() bool {
	noService := r.Service == "" && r.Permission == (permission{})
	noPrincipal := r.RunAs == "" && r.Principal == (permission{})
	switch r.Op {
	case Invoke:
		return r.Actor.valid() && validID(r.RunAs) && r.Principal.valid() && noService &&
			r.Task != "" && len(r.Workers) != 0 && !slices.Contains(r.Workers, "")
	case Apply:
		return r.Actor.valid() && validID(r.RunAs) && r.Principal.valid() && r.Template != "" &&
			r.Output != "" && validID(r.Service) && r.Permission.valid()
	case ReadConfig, Consume, Poll:
		return r.Actor == (permission{}) && noPrincipal && validID(r.Service) && r.Permission.valid()
	case Admin, Publish, Edit, Activate, History, List, Pause, Retry, Cancel, InspectSchedule, ConfigureSchedule:
		return r.Actor.valid() && noPrincipal && noService
	default:
		return false
	}
}

func (t *tenant) index() error {
	if !validID(t.ID) || len(t.Rules) == 0 || !validID(t.Checker.Subject) || !filepath.IsAbs(t.Checker.TokenFile) ||
		slices.Contains([]string{"", "admin", "member", "propeller"}, t.CheckerRole) {
		return errConfig
	}
	t.services = make(map[string]account)
	for _, s := range t.Services {
		if !validID(s.Subject) || !filepath.IsAbs(s.TokenFile) || s.Subject == t.Checker.Subject || t.services[s.Subject].Subject != "" {
			return errConfig
		}
		t.services[s.Subject] = s
	}
	// An account may cover several records of the same class, never two
	// classes. In particular a reader or scheduler cannot be a writer.
	roles := make(map[string]string)
	assign := func(subject, role string) bool {
		if subject == "" {
			return true
		}
		if _, ok := t.services[subject]; !ok || (roles[subject] != "" && roles[subject] != role) {
			return false
		}
		roles[subject] = role

		return true
	}
	t.rules = make(map[key]rule)
	for i := range t.Rules {
		r := &t.Rules[i]
		if !r.valid(t.ID) || t.rules[r.key].ID != "" || !assign(r.RunAs, "runner") || !assign(r.Service, string(r.Op)+"/"+r.Template) {
			return errConfig
		}
		t.rules[r.key] = *r
	}
	for i := range t.Rules {
		r := &t.Rules[i]
		if r.Op == Apply && t.rules[key{Op: Invoke, ID: r.ID}].RunAs != r.RunAs {
			return errConfig
		}
	}

	return nil
}

// Load reads a strict, deployment-owned JSON policy. No identity, permission
// decision or token is cached. Rotation takes effect on the next operation.
func Load(ctx context.Context, path string, logger *slog.Logger) (*Authority, error) {
	b, err := readFile(path, 4<<20)
	if err != nil || logger == nil {
		return nil, errConfig
	}
	var cfg config
	if json.Unmarshal(b, &cfg, json.RejectUnknownMembers(true)) != nil || len(cfg.Tenants) == 0 {
		return nil, errConfig
	}
	base, err := atomURL(cfg.AtomURL)
	if err != nil {
		return nil, err
	}
	a := &Authority{base: base, log: logger, tenants: make(map[string]*tenant), client: &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	for i := range cfg.Tenants {
		t := &cfg.Tenants[i]
		if a.tenants[t.ID] != nil || t.index() != nil {
			return nil, errConfig
		}
		a.tenants[t.ID] = t
	}
	for _, t := range a.tenants {
		if _, err := a.checker(ctx, t); err != nil {
			return nil, err
		}
		for _, s := range t.Services {
			if _, err := a.credential(ctx, t.ID, s); err != nil {
				return nil, err
			}
		}
	}

	return a, nil
}

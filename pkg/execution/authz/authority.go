package authz

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"slices"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/google/uuid"
)

type contextKey struct{}

type session struct {
	Identity

	authority  *Authority
	bearer     string
	background bool
}

// Caller never exposes a credential, and never returns a background service
// as the initiating actor.
func Caller(ctx context.Context) (Identity, bool) {
	s, ok := ctx.Value(contextKey{}).(session)
	if !ok || s.background {
		return Identity{}, false
	}

	return s.Identity, true
}

func fingerprint(s string) string {
	if s == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(s))

	return hex.EncodeToString(sum[:12])
}

// AuditLogger records operator outcomes at the same level as authorization
// decisions, independently of the Manager's operational log threshold.
func (a *Authority) AuditLogger() *slog.Logger { return a.log }

func (a *Authority) audit(ctx context.Context, k key, id Identity, principal string, err error) {
	if a == nil || a.log == nil {
		return
	}
	switch k.Op {
	case "authenticate", "background", Invoke, Apply, ReadConfig, Consume, Poll, Admin, Publish, Edit, Activate, History, List, Pause, Retry, Cancel, InspectSchedule, ConfigureSchedule:
	default:
		k.Op = "unknown"
	}
	outcome := "allowed"
	if err != nil {
		outcome = "denied"
		if errors.Is(err, ErrUnavailable) {
			outcome = "unavailable"
		}
	}
	a.log.LogAttrs(ctx, slog.LevelInfo, "execution authorization",
		slog.String("operation", string(k.Op)), slog.String("decision", outcome),
		slog.String("tenant", fingerprint(id.Tenant)), slog.String("resource", fingerprint(k.ID)),
		slog.String("actor", fingerprint(id.Subject)), slog.String("principal", fingerprint(principal)),
		slog.String("template", fingerprint(k.Template)), slog.String("output", fingerprint(k.Output)))
}

// Authenticate creates an API context only after direct Atom validation.
// A configured service or check_access account is never an API caller.
func (a *Authority) Authenticate(ctx context.Context, bearer string) (_ context.Context, err error) {
	var id Identity
	defer func() { a.audit(ctx, key{Op: "authenticate"}, id, "", err) }()
	if a == nil || a.client == nil || ctx.Value(contextKey{}) != nil {
		return nil, ErrUnauthorized
	}
	id, err = a.inspect(ctx, bearer)
	if err != nil {
		return nil, err
	}
	t := a.tenants[id.Tenant]
	if t == nil || !t.actor(id.Subject) {
		return nil, ErrUnauthorized
	}

	return context.WithValue(ctx, contextKey{}, session{Identity: id, authority: a, bearer: bearer}), nil
}

func (t *tenant) actor(subject string) bool {
	return validID(subject) && subject != t.Checker.Subject && t.services[subject].Subject == ""
}

// Background opens a tenant-bound context for a trusted Manager loop. It
// cannot upgrade an API context. Every operation still needs an explicit
// mapping and a fresh Atom check with the appropriate credential.
func (a *Authority) Background(ctx context.Context, tenantID string) (_ context.Context, err error) {
	id := Identity{Tenant: tenantID}
	defer func() { a.audit(ctx, key{Op: "background"}, id, "", err) }()
	if a == nil || a.tenants[tenantID] == nil || ctx.Value(contextKey{}) != nil {
		return nil, execution.ErrUnapproved
	}
	if _, err := a.checker(ctx, a.tenants[tenantID]); err != nil {
		return nil, err
	}

	return context.WithValue(ctx, contextKey{}, session{Identity: id, authority: a, background: true}), nil
}

func (a *Authority) lookup(ctx context.Context, tenantID string, k key) (*tenant, rule, session, error) {
	s, ok := ctx.Value(contextKey{}).(session)
	if !ok || a == nil || s.authority != a || tenantID != s.Tenant {
		return nil, rule{}, session{}, execution.ErrUnapproved
	}
	t := a.tenants[tenantID]
	r, ok := t.rules[k]
	if !ok {
		return nil, rule{}, session{}, execution.ErrUnapproved
	}

	return t, r, s, nil
}

// A scoped caller must always ask for itself. Only a separately authenticated
// loop may recheck a persisted originating subject using check_access.
func (a *Authority) actor(ctx context.Context, t *tenant, s session, actor string, p permission) error {
	if !t.actor(actor) {
		return execution.ErrUnapproved
	}
	id := Identity{Tenant: t.ID, Subject: actor}
	if s.background {
		c, err := a.checker(ctx, t)
		if err != nil {
			return err
		}

		return a.check(ctx, c.bearer, id, p)
	}
	if id != s.Identity {
		return execution.ErrUnapproved
	}
	current, err := a.inspect(ctx, s.bearer)
	if err != nil {
		return err
	}
	if current != id {
		return execution.ErrUnapproved
	}

	return a.check(ctx, s.bearer, id, p)
}

// Authorize gates operator requests. Retry requires the stored run and
// must use AuthorizeRun. A List decision alone grants no access to a row.
func (a *Authority) Authorize(ctx context.Context, op Operation, tenantID, id string) error {
	caller, _ := Caller(ctx)
	if op == Retry {
		a.audit(ctx, key{Op: op, ID: id}, caller, "", execution.ErrUnapproved)

		return execution.ErrUnapproved
	}

	return a.operator(ctx, op, tenantID, id, caller.Subject, false)
}

// AuthorizeRun gates a single row from a tenant-keyed Get or List. The run
// inherits its trigger's operator policy. Never pair a requested run ID with
// a client-selected trigger or expose data before this check.
func (a *Authority) AuthorizeRun(ctx context.Context, op Operation, run execution.Run) error {
	caller, _ := Caller(ctx)
	if run.ID == uuid.Nil || (op != History && op != Retry && op != Cancel) || (op == Retry && (!validID(run.Actor) || run.TaskID == "")) {
		a.audit(ctx, key{Op: op, ID: run.ID.String()}, caller, "", execution.ErrUnapproved)

		return execution.ErrUnapproved
	}

	// A retry by the original actor is a fresh request using today's
	// bearer and the pinned task. A separately authorized operator can
	// retry a device's work without changing either pinned identity.
	if op == Retry && run.Actor == caller.Subject {
		if _, err := a.execute(ctx, key{Op: Invoke, ID: run.TriggerID}, run, "", ""); err != nil {
			a.audit(ctx, key{Op: op, ID: run.ID.String()}, caller, run.Principal, err)

			return err
		}
	}

	return a.operator(ctx, op, run.Tenant, run.TriggerID, caller.Subject, false)
}

// AuthorizeOrigin is for authenticated Atom configuration events only. It
// cannot grant administrative or history access to a background identity.
func (a *Authority) AuthorizeOrigin(ctx context.Context, op Operation, tenantID, id, actor string) error {
	return a.operator(ctx, op, tenantID, id, actor, true)
}

func (a *Authority) operator(ctx context.Context, op Operation, tenantID, id, actor string, background bool) (err error) {
	k := key{Op: op, ID: id}
	defer func() { a.audit(ctx, k, Identity{Tenant: tenantID, Subject: actor}, "", err) }()
	t, r, s, err := a.lookup(ctx, tenantID, k)
	if err != nil || !op.operator() || s.background != background ||
		(background && op != Edit && op != Activate && op != Pause && op != Publish) {
		return execution.ErrUnapproved
	}

	return a.actor(ctx, t, s, actor, r.Actor)
}

func (a *Authority) service(ctx context.Context, t *tenant, subject string, p permission) (Access, error) {
	c, err := a.credential(ctx, t.ID, t.services[subject])
	if err != nil {
		return Access{}, err
	}
	if err := a.check(ctx, c.bearer, Identity{Tenant: t.ID, Subject: subject}, p); err != nil {
		return Access{}, err
	}

	return c, nil
}

// AuthorizeService grants an adapter a scoped credential for the current
// operation. It does not confer the right to invoke, administer or apply.
func (a *Authority) AuthorizeService(ctx context.Context, op Operation, tenantID, id string) (_ Access, err error) {
	k := key{Op: op, ID: id}
	t, r, s, err := a.lookup(ctx, tenantID, k)
	defer func() { a.audit(ctx, k, Identity{Tenant: tenantID}, r.Service, err) }()
	if err != nil || !s.background || (op != ReadConfig && op != Consume && op != Poll) {
		return Access{}, execution.ErrUnapproved
	}

	return a.service(ctx, t, r.Service, r.Permission)
}

// AuthorizeInvocation requires the synchronous caller's own bearer. Every
// possible output has the same actor permission by construction. The registry
// pins revision and output and subsequent stages recheck the current grants.
func (a *Authority) AuthorizeInvocation(ctx context.Context, k execution.Key, actor, principal string) error {
	if _, ok := Caller(ctx); !ok {
		a.audit(ctx, key{Op: Invoke, ID: k.TriggerID}, Identity{Tenant: k.Tenant, Subject: actor}, principal, execution.ErrUnapproved)

		return execution.ErrUnapproved
	}
	_, err := a.execute(ctx, key{Op: Invoke, ID: k.TriggerID}, execution.Run{
		Tenant: k.Tenant, TriggerID: k.TriggerID, Actor: actor, Principal: principal,
	}, "", "")

	return err
}

// AuthorizeInput is for trusted source adapters only. The trigger must be
// reviewed and the input metadata must come from an authenticated broker or
// a Cedar-protected, immutable command creator. Never decode the origin
// from an event payload. Caller contexts cannot supply this evidence.
func (a *Authority) AuthorizeInput(ctx context.Context, trigger execution.Trigger, in execution.Input) error {
	k := key{Op: Invoke, ID: trigger.TriggerID}
	t, r, s, err := a.lookup(ctx, trigger.Tenant, k)
	if err != nil || !s.background || r.Source == nil || trigger.Revision < 1 ||
		in.Tenant != trigger.Tenant || in.Source != *r.Source || trigger.Source != in.Source ||
		in.EventID == "" || !t.actor(in.Actor) || trigger.RunAs != r.RunAs {
		a.audit(ctx, k, Identity{Tenant: in.Tenant, Subject: in.Actor}, trigger.RunAs, execution.ErrUnapproved)

		return execution.ErrUnapproved
	}
	if out := trigger.OnTrue; out != nil {
		action := key{Op: Apply, ID: trigger.TriggerID, Template: out.ActionTemplate, Output: out.OutputID}
		if _, ok := t.rules[action]; !ok {
			a.audit(ctx, action, Identity{Tenant: in.Tenant, Subject: in.Actor}, trigger.RunAs, execution.ErrUnapproved)

			return execution.ErrUnapproved
		}
	}
	if _, err := a.AuthorizeService(ctx, r.sourceOperation(), in.Tenant, in.Source.Binding); err != nil {
		return err
	}
	_, err = a.execute(ctx, k, execution.Run{
		Tenant: in.Tenant, TriggerID: trigger.TriggerID, Revision: trigger.Revision, Actor: in.Actor, Principal: trigger.RunAs,
	}, "", "")

	return err
}

// ApprovedWorkers checks the trusted deployment against the static policy
// before publication. It confers no actor, service or dispatch rights.
func (a *Authority) ApprovedWorkers(grant execution.Approval) ([]string, error) {
	if a == nil || a.tenants[grant.Tenant] == nil {
		return nil, execution.ErrUnapproved
	}
	t := a.tenants[grant.Tenant]
	r := t.rules[key{Op: Invoke, ID: grant.TriggerID}]
	workers := r.Placements[grant.TaskID]
	if len(workers) == 0 || grant.RunAs != r.RunAs || !r.matchesSource(grant.Source) {
		return nil, execution.ErrUnapproved
	}
	for _, out := range grant.Actions {
		action := key{Op: Apply, ID: grant.TriggerID, Template: out.ActionTemplate, Output: out.OutputID}
		if _, ok := t.rules[action]; !ok {
			return nil, execution.ErrUnapproved
		}
	}

	return slices.Clone(workers), nil
}

// AuthorizeBackgroundDispatch binds an unprivileged queue loop to the
// persisted tenant for one placement check. A caller context is rejected.
func (a *Authority) AuthorizeBackgroundDispatch(ctx context.Context, run execution.Run, worker string) error {
	bg, err := a.Background(ctx, run.Tenant)
	if err != nil {
		return dispatchDecision(err)
	}

	return a.AuthorizeDispatch(bg, run, worker)
}

// Only an indeterminate authority lookup may defer a placement. Preserve the
// reason for callers and signal the dispatcher's bounded pre-send retry.
func dispatchDecision(err error) error {
	if errors.Is(err, ErrUnavailable) {
		return errors.Join(ErrUnavailable, execution.ErrNotReady)
	}

	return err
}

// AuthorizeDispatch implements dispatch.Authorize. The registry and dispatcher
// independently verify the pinned revision, digest and worker's mTLS identity.
func (a *Authority) AuthorizeDispatch(ctx context.Context, run execution.Run, worker string) error {
	k := key{Op: Invoke, ID: run.TriggerID}
	if worker == "" || run.TaskID == "" || run.Revision <= 0 {
		a.audit(ctx, k, Identity{Tenant: run.Tenant, Subject: run.Actor}, run.Principal, execution.ErrUnapproved)

		return execution.ErrUnapproved
	}
	_, err := a.execute(ctx, k, run, worker, "")

	return dispatchDecision(err)
}

// AuthorizeAction checks continuing invocation rights, both identities on
// the exact output and a separate writer. Call immediately before every send
// and reconciliation read, including after restart.
func (a *Authority) AuthorizeAction(ctx context.Context, run execution.Run) (Access, error) {
	k := key{Op: Apply, ID: run.TriggerID}
	if run.Action == nil || run.Revision <= 0 || run.TaskID == "" {
		a.audit(ctx, k, Identity{Tenant: run.Tenant, Subject: run.Actor}, run.Principal, execution.ErrUnapproved)

		return Access{}, execution.ErrUnapproved
	}
	k.Template, k.Output = run.Action.ActionTemplate, run.Action.OutputID
	if _, err := a.execute(ctx, key{Op: Invoke, ID: run.TriggerID}, run, "", ""); err != nil {
		a.audit(ctx, k, Identity{Tenant: run.Tenant, Subject: run.Actor}, run.Principal, err)

		return Access{}, err
	}

	return a.execute(ctx, k, run, "", "")
}

func (a *Authority) execute(ctx context.Context, k key, run execution.Run, worker, schedule string) (_ Access, err error) {
	defer func() { a.audit(ctx, k, Identity{Tenant: run.Tenant, Subject: run.Actor}, run.Principal, err) }()
	t, r, s, err := a.lookup(ctx, run.Tenant, k)
	if err != nil || run.Principal == "" || run.Principal != r.RunAs {
		return Access{}, execution.ErrUnapproved
	}
	workers := r.Placements[run.TaskID]
	if k.Op == Invoke && ((worker != "" && !slices.Contains(workers, worker)) ||
		(run.TaskID != "" && len(workers) == 0) || (schedule != "" && r.Schedule != schedule)) {
		return Access{}, execution.ErrUnapproved
	}
	if err := a.actor(ctx, t, s, run.Actor, r.Actor); err != nil {
		return Access{}, err
	}
	if _, err := a.service(ctx, t, run.Principal, r.Principal); err != nil {
		return Access{}, err
	}
	if k.Op == Apply {
		writer, err := a.service(ctx, t, r.Service, r.Permission)
		if err != nil {
			return Access{}, err
		}
		writer.write = true

		return writer, nil
	}

	return Access{}, nil
}

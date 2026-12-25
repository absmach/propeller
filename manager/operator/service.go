// Package operator gates the private execution API independently of legacy
// task administration. Every entry point resolves its tenant from Atom.
package operator

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"regexp"
	"slices"

	"github.com/absmach/propeller/pkg/api/operations"
	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
)

type Dispatcher interface {
	Cancel(ctx context.Context, id execution.RunID, generation int64) error
}

type SourceState = operations.SourceState

type Config struct {
	Registry   execution.Registry
	Catalog    execution.Catalog
	Dispatcher Dispatcher
	Store      execution.RunStore
	DB         *sql.DB
	Authority  *authz.Authority
	Logger     *slog.Logger
	Tenants    []string
	// Source must return ErrNotFound only for unmanaged keys.
	Source  func(context.Context, execution.Key) (SourceState, error)
	Observe func(context.Context, string) (Observations, error)
}

type Service interface {
	Register(ctx context.Context, id string, r operations.Registration) (operations.Acknowledgement, error)
	Change(ctx context.Context, id, action string, c operations.Command) (operations.Acknowledgement, error)
	Status(ctx context.Context, id string) (operations.TriggerStatus, error)
	Version(ctx context.Context, id, version string) (operations.Version, error)
	Runs(ctx context.Context, filter operations.Filter) (operations.Page, error)
	Run(ctx context.Context, id uuid.UUID, after int64, limit int) (operations.History, error)
	Control(ctx context.Context, id uuid.UUID, op authz.Operation, generation int64) (operations.Acknowledgement, error)
	Metrics(ctx context.Context) (prometheus.Gatherer, error)
}

type service struct {
	cfg    Config
	cursor cipher.AEAD
}

var identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

func New(c Config) (Service, error) {
	if c.Authority == nil || c.Logger == nil || c.DB == nil || c.Store == nil || c.Dispatcher == nil || c.Registry == nil || c.Catalog == nil || len(c.Tenants) == 0 {
		return nil, execution.ErrInvalid
	}
	c.Tenants = slices.Clone(c.Tenants)
	for _, t := range c.Tenants {
		if !identifier.MatchString(t) {
			return nil, execution.ErrInvalid
		}
	}
	// A scan may end on an invisible row. Seal the keyset boundary instead
	// of returning someone else's run UUID or timestamp in a page token.
	key := make([]byte, 32)
	rand.Read(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	cursor, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}

	return &service{cfg: c, cursor: cursor}, nil
}

func (s *service) Status(ctx context.Context, id string) (operations.TriggerStatus, error) {
	var response operations.TriggerStatus
	k, err := s.key(ctx, id, authz.History)
	if err != nil {
		return response, err
	}
	// Source synchronization publishes both records together. Bracket the
	// source read with registry generations so a refresh cannot mix versions.
	for range 3 {
		before, err := s.cfg.Registry.Status(ctx, k)
		missing := errors.Is(err, execution.ErrNotFound)
		if err != nil && !missing {
			return response, err
		}
		source, err := s.source(ctx, k)
		if err != nil {
			return response, err
		}
		st, err := s.cfg.Registry.Status(ctx, k)
		if missing && errors.Is(err, execution.ErrNotFound) && source != nil {
			return operations.TriggerStatus{Upstream: source}, nil
		}
		if err != nil {
			return response, err
		}
		if !missing && st == before {
			st.Failure = safeCode(st.Failure)

			return operations.TriggerStatus{Upstream: source, Registry: &st}, nil
		}
	}

	return response, execution.ErrConflict
}

func (s *service) Version(ctx context.Context, id, version string) (operations.Version, error) {
	var v operations.Version
	k, err := s.key(ctx, id, authz.History)
	if err != nil {
		return v, err
	}
	if !identifier.MatchString(version) {
		return v, execution.ErrInvalid
	}
	if err := s.cfg.Authority.Authorize(ctx, authz.Publish, k.Tenant, version); err != nil {
		return v, err
	}
	a, err := s.cfg.Catalog.Lookup(ctx, k, version)
	if err != nil || a.Key != k || a.Function.ID != version {
		return v, execution.ErrNotFound
	}
	// Apply the same immutable JSONB equality as Registry.Save. Identical
	// component bytes can have different approved limits or capabilities.
	manifest, err := json.Marshal(a.Function)
	if err != nil {
		return v, err
	}
	v.ID, v.Digest = version, a.Function.Digest
	err = s.cfg.DB.QueryRowContext(ctx, `SELECT f.manifest = $4::jsonb,
		bool_or(v.verified), COALESCE(max(v.revision) FILTER (WHERE v.revision=t.active_revision),0)
		FROM execution_trigger_versions v JOIN execution_triggers t USING(tenant,trigger_id)
		JOIN execution_functions f ON f.tenant=v.tenant AND f.version=v.function_version
		WHERE v.tenant=$1 AND v.trigger_id=$2 AND v.function_version=$3
		GROUP BY f.tenant, f.version`,
		k.Tenant, id, version, manifest).Scan(&v.Registered, &v.Verified, &v.ActiveRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return v, nil
	}
	if err == nil && !v.Registered {
		v.ManifestMismatch = true
		v.Verified, v.ActiveRevision = false, 0
	}

	return v, err
}

func (s *service) Register(ctx context.Context, id string, r operations.Registration) (operations.Acknowledgement, error) {
	var ack operations.Acknowledgement
	k, err := s.key(ctx, id, authz.Edit)
	if err != nil {
		return ack, err
	}
	candidate := r.Snapshot
	if r.Generation == nil || *r.Generation < 0 || candidate.Trigger.Key != k || candidate.Function.ID != candidate.Trigger.FunctionVersion {
		return ack, execution.ErrInvalid
	}
	if err := s.cfg.Authority.Authorize(ctx, authz.Publish, k.Tenant, candidate.Function.ID); err != nil {
		return ack, err
	}
	source, err := s.source(ctx, k)
	if err != nil {
		return ack, err
	}
	if source != nil {
		return ack, execution.ErrConflict
	}
	st, err := s.cfg.Registry.Save(ctx, k, *r.Generation, candidate)

	return operations.Acknowledgement{Generation: st.Generation}, err
}

const (
	Activate = "activate"
	Pause    = "pause"
	Resume   = "resume"
)

func (s *service) Change(ctx context.Context, id, action string, c operations.Command) (operations.Acknowledgement, error) {
	var ack operations.Acknowledgement
	if c.Generation == nil || *c.Generation < 1 {
		return ack, execution.ErrInvalid
	}
	op := authz.Pause
	switch action {
	case Activate:
		if c.Revision < 1 {
			return ack, execution.ErrInvalid
		}
		op = authz.Activate
	case Resume, Pause:
		if c.Revision != 0 {
			return ack, execution.ErrInvalid
		}
	default:
		return ack, execution.ErrInvalid
	}
	k, err := s.key(ctx, id, op)
	if err != nil {
		return ack, err
	}
	// A source outage must not prevent an emergency pause.
	if action != Pause {
		source, err := s.source(ctx, k)
		if err != nil {
			return ack, err
		}
		if source != nil && (action == Activate || source.ActiveRevision <= 0 || source.Failure != "") {
			return ack, execution.ErrConflict
		}
		ctx = execution.WithPublicationCheck(ctx, func(ctx context.Context, key execution.Key) error {
			if key != k {
				return execution.ErrUnapproved
			}

			err := s.cfg.Authority.Authorize(ctx, op, key.Tenant, key.TriggerID)
			switch {
			case errors.Is(err, authz.ErrUnauthorized):
				return errors.Join(execution.ErrUnapproved, err)
			case errors.Is(err, authz.ErrUnavailable):
				return errors.Join(execution.ErrApprovalUnavailable, err)
			default:
				return err
			}
		})
	}
	var st execution.Status
	if action == Activate {
		st, err = s.cfg.Registry.Activate(ctx, k, *c.Generation, c.Revision)
	} else {
		state := execution.Paused
		if action == Resume {
			state = execution.Active
		}
		st, err = s.cfg.Registry.SetLifecycle(ctx, k, *c.Generation, state)
	}

	return operations.Acknowledgement{Generation: st.Generation}, err
}

func (s *service) caller(ctx context.Context) (authz.Identity, error) {
	id, ok := authz.Caller(ctx)
	if !ok || !slices.Contains(s.cfg.Tenants, id.Tenant) {
		return authz.Identity{}, execution.ErrUnapproved
	}

	return id, nil
}

func (s *service) key(ctx context.Context, id string, op authz.Operation) (execution.Key, error) {
	caller, err := s.caller(ctx)
	if err != nil {
		return execution.Key{}, err
	}
	if !identifier.MatchString(id) {
		return execution.Key{}, execution.ErrInvalid
	}
	k := execution.Key{Tenant: caller.Tenant, TriggerID: id}

	return k, s.cfg.Authority.Authorize(ctx, op, k.Tenant, id)
}

func (s *service) source(ctx context.Context, k execution.Key) (*SourceState, error) {
	if s.cfg.Source == nil {
		// Deployments without the source migration can operate standalone.
		// Never mistake a missing adapter for an unmanaged trigger after upgrade.
		var installed bool
		if err := s.cfg.DB.QueryRowContext(ctx, hasBindings).Scan(&installed); err != nil {
			return nil, err
		}
		if installed {
			return nil, authz.ErrUnavailable
		}

		return nil, nil //nolint:nilnil // No source schema in this deployment.
	}
	st, err := s.cfg.Source(ctx, k)
	if errors.Is(err, execution.ErrNotFound) {
		return nil, nil //nolint:nilnil // Explicitly unmanaged key.
	}
	if err != nil {
		return nil, err
	}
	st.Failure = safeCode(st.Failure)

	return &st, nil
}

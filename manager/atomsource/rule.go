package atomsource

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"maps"
	"reflect"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/authz"
)

// After an allow decision, keep pool and lock waits short. A timed-out
// transaction must restart at the source, with fresh reads and grants.
const admissionTimeout = 2 * time.Second

const changed = "changed"

var errExpiredObservation = errors.New("atom observation expired")

// State contains no record data. Status is a storage lookup, not an
// authorization check. The operator API must authorize the key first.
type State struct {
	DesiredRevision int64  `json:"desiredRevision"`
	ActiveRevision  int64  `json:"activeRevision"`
	Failure         string `json:"failure,omitempty"`
}

func Status(ctx context.Context, db *sql.DB, key execution.Key) (State, error) {
	var st State
	err := db.QueryRowContext(ctx, `SELECT b.desired_revision,
 CASE WHEN t.atom_until > statement_timestamp() AND t.lifecycle <> 'retired' THEN t.active_revision ELSE 0 END,
 CASE WHEN t.lifecycle='retired' THEN 'retired' WHEN b.failure<>'' THEN b.failure
 WHEN t.atom_until > statement_timestamp() THEN '' ELSE 'expired' END
 FROM execution_atom_bindings b LEFT JOIN execution_triggers t USING(tenant,trigger_id)
 WHERE b.tenant=$1 AND b.trigger_id=$2`, key.Tenant, key.TriggerID).Scan(&st.DesiredRevision, &st.ActiveRevision, &st.Failure)
	if errors.Is(err, sql.ErrNoRows) {
		return State{}, execution.ErrNotFound
	}

	return st, err
}

func (s *Service) register(ctx context.Context, m mapping) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1 || '/' || $2,0))`, m.Tenant, m.TriggerID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO execution_atom_bindings(tenant,trigger_id,binding,model,record_id,key_field)
 VALUES ($1,$2,$3,$4,NULLIF($5,'')::uuid,$6) ON CONFLICT (tenant,trigger_id) DO NOTHING`, m.Tenant, m.TriggerID, m.Binding, m.Model, m.Rule.ID, m.Rule.KeyField); err != nil {
		return err
	}
	// Never import manually published versions or silently repoint a key.
	var matches bool
	if err := tx.QueryRowContext(ctx, `SELECT binding=$3 AND model=$4 AND key_field=$6 AND ($5='' OR record_id::text=$5) AND failure <> 'conflict'
 FROM execution_atom_bindings WHERE tenant=$1 AND trigger_id=$2 FOR UPDATE`, m.Tenant, m.TriggerID, m.Binding, m.Model, m.Rule.ID, m.Rule.KeyField).Scan(&matches); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE execution_triggers SET atom_until='-infinity',generation=generation+1,
 pending_generation=NULL,activation=CASE WHEN activation='pending' THEN 'draft' ELSE activation END
 WHERE tenant=$1 AND trigger_id=$2 AND (atom_until IS NULL OR (NOT $3 AND atom_until>'-infinity'))`, m.Tenant, m.TriggerID, matches)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count > 0 || !matches {
		if _, err = tx.ExecContext(ctx, `UPDATE execution_atom_bindings SET generation=generation+1,failure='conflict'
 WHERE tenant=$1 AND trigger_id=$2 AND failure<>'conflict'`, m.Tenant, m.TriggerID); err != nil {
			return err
		}
	}

	return tx.Commit()
}

type observation struct {
	id       string
	revision int64
	failure  string
	snapshot execution.Snapshot
	install  func(context.Context, *sql.Tx) error
}

// Discover a newly created row only through an application-owned unique
// key. Once observed, pin the UUID even across deletion and restarts.
func (s *Service) discover(ctx context.Context, m mapping) (string, error) {
	query := map[string]any{"limit": 2, "filters": []map[string]string{{"field": m.Rule.KeyField, "op": "eq", "value": m.TriggerID}}}
	var page struct {
		Items []record `json:"items"`
	}
	if err := s.call(ctx, m, "/app/list", query, &page); err != nil {
		return "", err
	}
	if len(page.Items) == 0 {
		return "", errHidden
	}
	if len(page.Items) != 1 || !validID(page.Items[0].text("id")) {
		return "", execution.ErrInvalid
	}

	return page.Items[0].text("id"), nil
}

func (s *Service) observe(ctx context.Context, m mapping, id, target string) (o observation) {
	bg, err := s.auth.Background(ctx, m.Tenant)
	if err != nil {
		o.failure = reason(err)

		return o
	}
	r := m.Rule
	unbound := id == ""
	if unbound {
		id = target
		if id == "" {
			id, err = s.discover(bg, m)
			if err != nil {
				o.failure = reason(err)

				return o
			}
		}
	}
	row, err := s.get(bg, m, id)
	if err != nil {
		o.failure = reason(err)

		return o
	}
	if r.KeyField != "" && row.text(r.KeyField) != m.TriggerID {
		o.failure = invalid
		if unbound && target != "" {
			o.failure = "unrelated"
		}

		return o
	}
	o.id = id
	var enabled *bool
	actor := row.text(m.Actor)
	if json.Unmarshal(row[r.Revision], &o.revision) != nil || o.revision < 1 ||
		json.Unmarshal(row[r.Enabled], &enabled) != nil || enabled == nil || !validID(actor) {
		o.failure = invalid

		return o
	}
	if !*enabled {
		o.failure = "disabled"

		return o
	}
	o.snapshot = r.snapshot
	t := &o.snapshot.Trigger
	t.Revision = o.revision
	t.Inputs = maps.Clone(t.Inputs)
	for param, src := range m.Fields {
		t.Inputs[param] = execution.Mapping{Value: row[src]}
	}
	if err := s.authorizeEditor(bg, m, actor); err != nil {
		o.failure = reason(err)

		return o
	}
	o.install, err = s.registry.PrepareAtom(bg, o.snapshot)
	if err != nil {
		o.failure = reason(err)

		return o
	}
	// Readiness may be slow. Check the scoped record again before publishing.
	latest, err := s.get(bg, m, id)
	switch {
	case err != nil:
		o.failure = reason(err)
	case !reflect.DeepEqual(row, latest):
		o.failure = changed
	default:
		// Read access only establishes the current record. The editor's own
		// grants may have changed while the worker was being verified.
		o.failure = reason(s.authorizeEditor(bg, m, actor))
	}

	return o
}

func (s *Service) authorizeEditor(ctx context.Context, m mapping, actor string) error {
	for _, op := range []authz.Operation{authz.Edit, authz.Activate} {
		if err := s.auth.AuthorizeOrigin(ctx, op, m.Tenant, m.TriggerID, actor); err != nil {
			return err
		}
	}

	return nil
}

func (s *Service) refresh(ctx context.Context, m mapping, target string) error {
	for range 3 {
		var generation, desired int64
		var observedAt time.Time
		var failure, id string
		err := s.db.QueryRowContext(ctx, `SELECT generation,desired_revision,failure,
			COALESCE(record_id::text,''),clock_timestamp() FROM execution_atom_bindings
			WHERE tenant=$1 AND trigger_id=$2 AND binding=$3 AND model=$4`,
			m.Tenant, m.TriggerID, m.Binding, m.Model).Scan(&generation, &desired, &failure, &id, &observedAt)
		if err != nil {
			return err
		}
		if failure == "conflict" || (target != "" && id != "" && target != id) {
			return nil
		}
		attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
		o := s.observe(attempt, m, id, target)
		cancel()
		if o.failure == "unrelated" {
			return nil
		}
		if o.revision > 0 && o.revision < desired {
			o.failure = "stale"
		}
		err = s.commitObservation(ctx, m, generation, observedAt, o)
		if errors.Is(err, execution.ErrConflict) || errors.Is(err, errExpiredObservation) || (err == nil && o.failure == changed) {
			continue
		}

		return err
	}

	return execution.ErrConflict
}

// Compare the generation sampled BEFORE hydration, including negative reads.
// A losing Manager must refetch, even when the other observed a 404.
func (s *Service) commitObservation(ctx context.Context, m mapping, generation int64, observedAt time.Time, o observation) error {
	if o.failure != "" {
		// A refusal only closes the gate. Don't discard an invalidation on
		// account of the stricter time budget for a positive decision.
		return s.persist(ctx, m, generation, observedAt, o)
	}
	attempt, cancel := context.WithTimeout(ctx, admissionTimeout)
	defer cancel()
	err := s.persist(attempt, m, generation, observedAt, o)
	if err != nil && attempt.Err() != nil && ctx.Err() == nil {
		return errExpiredObservation
	}

	return err
}

func (s *Service) persist(ctx context.Context, m mapping, generation int64, observedAt time.Time, o observation) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var next int64
	err = tx.QueryRowContext(ctx, `UPDATE execution_atom_bindings SET generation=generation+1,
 record_id=COALESCE(record_id,NULLIF($5,'')::uuid),desired_revision=GREATEST(desired_revision,$4) WHERE tenant=$1 AND trigger_id=$2 AND generation=$3
 RETURNING generation`, m.Tenant, m.TriggerID, generation, o.revision, o.id).Scan(&next)
	if errors.Is(err, sql.ErrNoRows) {
		return execution.ErrConflict
	}
	if err != nil {
		return err
	}
	if o.failure == "" {
		// Anchor the lease to the database timestamp sampled before the
		// first read. Neither readiness nor a delayed commit buys more time.
		until := observedAt.Add(time.Duration(3*s.cfg.Interval+30) * time.Second)
		if err := o.activate(ctx, tx, observedAt, until); err != nil {
			if !errors.Is(err, execution.ErrConflict) {
				return err
			}
			o.failure = "immutable"
		}
	}
	if o.failure != "" {
		if _, err = tx.ExecContext(ctx, `UPDATE execution_triggers SET atom_until='-infinity',generation=generation+1
 WHERE tenant=$1 AND trigger_id=$2 AND atom_until>'-infinity'`, m.Tenant, m.TriggerID); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE execution_atom_bindings SET failure=$3 WHERE tenant=$1 AND trigger_id=$2`, m.Tenant, m.TriggerID, o.failure); err != nil {
		return err
	}

	return tx.Commit()
}

func (o observation) activate(ctx context.Context, tx *sql.Tx, observedAt, until time.Time) error {
	k := o.snapshot.Trigger.Key
	var rev int64
	var retired bool
	err := tx.QueryRowContext(ctx, `SELECT latest_revision,lifecycle='retired' FROM execution_triggers
 WHERE tenant=$1 AND trigger_id=$2 FOR UPDATE`, k.Tenant, k.TriggerID).Scan(&rev, &retired)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if retired || rev > o.revision {
		return execution.ErrConflict
	}
	if rev == o.revision {
		if err := o.compare(ctx, tx); err != nil {
			return err
		}
	} else if err := o.install(ctx, tx); err != nil {
		return err
	}
	// Never replace the operator lifecycle. Only bump the public generation
	// for a change of revision or a transition out of quarantine.
	// If a previously live lease lapsed during verification or while
	// waiting, only a new observation may reopen it. Roll back any staged
	// version along with the generation change on a missed deadline.
	var published int64
	err = tx.QueryRowContext(ctx, `INSERT INTO execution_triggers AS t
		(tenant,trigger_id,latest_revision,desired_revision,active_revision,lifecycle,activation,atom_until)
		SELECT $1,$2,$3,$3,$3,'active','ready',$4::timestamptz WHERE $4>clock_timestamp()
		ON CONFLICT (tenant,trigger_id) DO UPDATE SET
			latest_revision=$3,desired_revision=$3,active_revision=$3,atom_until=excluded.atom_until,
			generation=t.generation+CASE WHEN t.active_revision<>$3 OR t.atom_until<=$5 THEN 1 ELSE 0 END
		WHERE excluded.atom_until>clock_timestamp() AND (t.atom_until<=$5 OR t.atom_until>clock_timestamp())
		RETURNING active_revision`, k.Tenant, k.TriggerID, o.revision, until, observedAt).Scan(&published)
	if errors.Is(err, sql.ErrNoRows) {
		return errExpiredObservation
	}

	return err
}

func (o observation) compare(ctx context.Context, tx *sql.Tx) error {
	k, rev := o.snapshot.Trigger.Key, o.revision
	// A deployment edit must never change the meaning of a pinned revision.
	def, err := json.Marshal(o.snapshot.Trigger)
	if err != nil {
		return err
	}
	manifest, err := json.Marshal(o.snapshot.Function)
	if err != nil {
		return err
	}
	var equal bool
	err = tx.QueryRowContext(ctx, `SELECT v.definition::jsonb=$4::jsonb AND v.task_id=$5 AND f.manifest=$6::jsonb AND v.verified
 FROM execution_trigger_versions v JOIN execution_functions f ON v.tenant=f.tenant AND v.function_version=f.version
 WHERE v.tenant=$1 AND v.trigger_id=$2 AND v.revision=$3`, k.Tenant, k.TriggerID, rev, def, o.snapshot.TaskID, manifest).Scan(&equal)
	if err != nil {
		return err
	}
	if !equal {
		return execution.ErrConflict
	}

	return nil
}

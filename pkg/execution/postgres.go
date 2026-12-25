package execution

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json/v2"
	"errors"

	migrate "github.com/rubenv/sql-migrate"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Migrate applies forward-only execution migrations. The ordinary task
// database maintains its own migration ledger.
func Migrate(ctx context.Context, db *sql.DB) error {
	set := migrate.MigrationSet{TableName: "execution_migrations"}
	source := migrate.EmbedFileSystemMigrationSource{FileSystem: migrations, Root: "migrations"}
	_, err := set.ExecContext(ctx, db, "postgres", source, migrate.Up)

	return err
}

type PostgresRegistry struct {
	db        *sql.DB
	catalog   Catalog
	readiness Readiness
}

var _ Registry = (*PostgresRegistry)(nil)

func NewPostgresRegistry(db *sql.DB, catalog Catalog, readiness Readiness) (*PostgresRegistry, error) {
	if db == nil || catalog == nil || readiness == nil {
		return nil, ErrInvalid
	}

	return &PostgresRegistry{db: db, catalog: catalog, readiness: readiness}, nil
}

const statusColumns = `generation, latest_revision, desired_revision,
	COALESCE(active_revision, 0) AS active_revision, lifecycle, activation, failure`

func scanStatus(row *sql.Row, missing error) (Status, error) {
	var s Status
	err := row.Scan(&s.Generation, &s.LatestRevision, &s.DesiredRevision, &s.ActiveRevision,
		&s.Lifecycle, &s.Activation, &s.Failure)
	if errors.Is(err, sql.ErrNoRows) {
		return Status{}, missing
	}

	return s, err
}

func (r *PostgresRegistry) Status(ctx context.Context, key Key) (Status, error) {
	return scanStatus(r.db.QueryRowContext(ctx, `SELECT `+statusColumns+`
		FROM execution_triggers WHERE tenant = $1 AND trigger_id = $2`, key.Tenant, key.TriggerID), ErrNotFound)
}

// Save stages a new revision without changing which version serves traffic.
// Claim the pointer first. Deferred foreign keys are checked on commit.
func (r *PostgresRegistry) Save(ctx context.Context, key Key, expectedGeneration int64, candidate Snapshot) (Status, error) {
	if err := r.validate(ctx, key, candidate); err != nil {
		return Status{}, err
	}
	manifest, err := json.Marshal(candidate.Function)
	if err != nil {
		return Status{}, ErrInvalid
	}
	definition, err := json.Marshal(candidate.Trigger)
	if err != nil {
		return Status{}, ErrInvalid
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return Status{}, err
	}
	defer func() { _ = tx.Rollback() }()

	rev := candidate.Trigger.Revision
	var row *sql.Row
	if expectedGeneration == 0 {
		row = tx.QueryRowContext(ctx, `INSERT INTO execution_triggers
			(tenant, trigger_id, latest_revision, desired_revision) VALUES ($1, $2, $3, $3)
			ON CONFLICT DO NOTHING RETURNING `+statusColumns, key.Tenant, key.TriggerID, rev)
	} else {
		row = tx.QueryRowContext(ctx, `UPDATE execution_triggers SET generation = generation + 1,
			latest_revision = $3, desired_revision = $3, activation = 'draft', pending_generation = NULL, failure = ''
			WHERE tenant = $1 AND trigger_id = $2 AND generation = $4 AND latest_revision < $3
			AND lifecycle <> 'retired' RETURNING `+statusColumns, key.Tenant, key.TriggerID, rev, expectedGeneration)
	}
	status, err := scanStatus(row, ErrConflict)
	if err != nil {
		return Status{}, err
	}

	if err := insertVersion(ctx, tx, key, rev, candidate.Function.ID, candidate.TaskID, manifest, definition, false); err != nil {
		return Status{}, err
	}
	if err := tx.Commit(); err != nil {
		return Status{}, err
	}

	return status, nil
}

// PrepareAtom checks the catalog and authenticated readiness before any
// locks. The returned operation installs only those exact immutable bytes
// in the source's short progress and publication transaction.
func (r *PostgresRegistry) PrepareAtom(ctx context.Context, candidate Snapshot) (func(context.Context, *sql.Tx) error, error) {
	key, rev := candidate.Trigger.Key, candidate.Trigger.Revision
	if err := r.check(ctx, key, candidate); err != nil {
		return nil, err
	}
	manifest, err := json.Marshal(candidate.Function)
	if err != nil {
		return nil, ErrInvalid
	}
	definition, err := json.Marshal(candidate.Trigger)
	if err != nil {
		return nil, ErrInvalid
	}

	return func(ctx context.Context, tx *sql.Tx) error {
		return insertVersion(ctx, tx, key, rev, candidate.Function.ID, candidate.TaskID, manifest, definition, true)
	}, nil
}

func insertVersion(ctx context.Context, tx *sql.Tx, key Key, rev int64, function, task string, manifest, definition []byte, verified bool) error {
	// Compare a concurrent function insertion in a fresh statement snapshot.
	_, err := tx.ExecContext(ctx, `INSERT INTO execution_functions (tenant, version, manifest)
		VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, key.Tenant, function, manifest)
	if err != nil {
		return err
	}

	return changed(tx.ExecContext(ctx, `INSERT INTO execution_trigger_versions
		(tenant, trigger_id, revision, function_version, task_id, definition, verified)
		SELECT tenant, $2, $3, version, $5, $6, $8 FROM execution_functions
		WHERE tenant = $1 AND version = $4 AND manifest = $7::jsonb`,
		key.Tenant, key.TriggerID, rev, function, task, definition, manifest, verified))
}

type rowQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func version(ctx context.Context, db rowQueryer, key Key, revision int64, allowDraft bool) (Snapshot, error) {
	row := db.QueryRowContext(ctx, `SELECT f.manifest, v.task_id, v.definition
		FROM execution_trigger_versions v JOIN execution_functions f
		ON f.tenant = v.tenant AND f.version = v.function_version
		WHERE v.tenant = $1 AND v.trigger_id = $2 AND v.revision = $3 AND (v.verified OR $4)`,
		key.Tenant, key.TriggerID, revision, allowDraft)
	var s Snapshot
	var manifest, definition []byte
	if err := row.Scan(&manifest, &s.TaskID, &definition); errors.Is(err, sql.ErrNoRows) {
		return Snapshot{}, ErrNotFound
	} else if err != nil {
		return Snapshot{}, err
	}
	if json.Unmarshal(manifest, &s.Function) != nil || json.Unmarshal(definition, &s.Trigger) != nil {
		return Snapshot{}, ErrInvalid
	}

	return s, nil
}

// Pinned retrieves only previously verified revisions, including after
// retirement. It does not authorize starting work or applying an effect.
func (r *PostgresRegistry) Pinned(ctx context.Context, key Key, revision int64) (Snapshot, error) {
	return version(ctx, r.db, key, revision, false)
}

// Active is for inspection. Use ActiveInTx for durable acceptance.
func (r *PostgresRegistry) Active(ctx context.Context, key Key) (Snapshot, error) {
	snap, err := active(ctx, r.db, key, "", ErrNotFound)
	if !errors.Is(err, ErrNotFound) {
		return snap, err
	}
	// A reserved source key can be held before its first valid publication.
	var reserved bool
	if err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM execution_atom_bindings
			WHERE tenant=$1 AND trigger_id=$2)`, key.Tenant, key.TriggerID).Scan(&reserved); err != nil {
		return Snapshot{}, err
	}
	if reserved {
		return Snapshot{}, ErrInactive
	}

	return Snapshot{}, ErrNotFound
}

// ActiveInTx serializes receipt acceptance with publication, pause and
// retirement. Use a short READ COMMITTED transaction and lock keys in sorted
// order. Do not perform any remote calls while holding this lock.
func ActiveInTx(ctx context.Context, tx *sql.Tx, key Key) (Snapshot, error) {
	return active(ctx, tx, key, " FOR SHARE", ErrInactive)
}

const eligible = `lifecycle = 'active' AND (atom_until IS NULL OR atom_until > clock_timestamp())`

func activeRevision(ctx context.Context, q rowQueryer, key Key, lock string, missing error) (int64, error) {
	var revision int64
	var hold bool
	// A SELECT target expression may run before LockRows waits. Evaluate
	// expiry outside the locking query, once PostgreSQL has the current row.
	err := q.QueryRowContext(ctx, `WITH binding AS MATERIALIZED (
			SELECT tenant, trigger_id, lifecycle, atom_until, active_revision FROM execution_triggers
			WHERE tenant = $1 AND trigger_id = $2`+lock+`
		) SELECT CASE WHEN `+eligible+` THEN active_revision ELSE 0 END, `+held+` FROM binding t`,
		key.Tenant, key.TriggerID).Scan(&revision, &hold)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, missing
	}
	if err != nil {
		return 0, err
	}
	if hold {
		return 0, ErrHeld
	}
	if revision == 0 {
		return 0, ErrInactive
	}

	return revision, nil
}

func active(ctx context.Context, q rowQueryer, key Key, lock string, missing error) (Snapshot, error) {
	revision, err := activeRevision(ctx, q, key, lock, missing)
	if err != nil {
		return Snapshot{}, err
	}
	for range 3 {
		snap, err := version(ctx, q, key, revision, false)
		if err != nil {
			return Snapshot{}, err
		}
		// Loading a version may block long enough for a lease to expire.
		// An unlocked read can also span a rollout. Load the replacement
		// so active-only actions see it and pinned actions are not refused
		// solely because two approved versions exchanged places.
		current, err := activeRevision(ctx, q, key, "", ErrInactive)
		if err != nil {
			return Snapshot{}, err
		}
		if current == revision {
			return snap, nil
		}
		revision = current
	}

	// A continuously changing pointer is inconclusive. Do not authorize
	// a send or report an explicit denial from an inconsistent read.
	return Snapshot{}, ErrNotReady
}

func (r *PostgresRegistry) validate(ctx context.Context, key Key, s Snapshot) error {
	if key != s.Trigger.Key || !identifier.MatchString(key.Tenant) || !identifier.MatchString(key.TriggerID) ||
		!identifier.MatchString(s.Function.ID) {
		return ErrUnapproved
	}
	approval, err := r.catalog.Lookup(ctx, key, s.Function.ID)
	if err != nil {
		return ErrUnapproved
	}

	return s.Validate(approval)
}

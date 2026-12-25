package execution

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"time"
)

func (s *PostgresStore) Accept(ctx context.Context, in Input, candidates []string) (Receipt, error) {
	var receipt Receipt
	err := s.transact(ctx, func(tx *sql.Tx) error {
		var err error
		receipt, err = accept(ctx, tx, in, candidates)

		return err
	})
	if err != nil {
		return Receipt{}, err
	}

	return receipt, nil
}

// AcceptInTx couples a bounded selection to caller-owned source progress.
// Use READ COMMITTED, roll back on any error and acknowledge only after commit.
// Candidate IDs belong to in.Tenant. Empty selections are durable too.
func AcceptInTx(ctx context.Context, tx *sql.Tx, in Input, candidates []string) (Receipt, error) {
	if tx == nil {
		return Receipt{}, ErrInvalid
	}
	// An adapter may separately account for malformed messages. A Go
	// validation error must not leave partial runs in its transaction.
	if _, err := tx.ExecContext(ctx, "SAVEPOINT execution_accept"); err != nil {
		return Receipt{}, err
	}
	r, err := accept(ctx, tx, in, candidates)
	if err != nil {
		if _, rollbackErr := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT execution_accept"); rollbackErr != nil {
			return Receipt{}, errors.Join(err, rollbackErr)
		}
	}
	if _, releaseErr := tx.ExecContext(ctx, "RELEASE SAVEPOINT execution_accept"); releaseErr != nil {
		return Receipt{}, errors.Join(err, releaseErr)
	}

	return r, err
}

func accept(ctx context.Context, tx *sql.Tx, in Input, candidates []string) (Receipt, error) {
	if !identifier.MatchString(in.Tenant) || !in.Source.valid() ||
		!witName.MatchString(in.Actor) || !witName.MatchString(in.EventID) ||
		in.EventTime.IsZero() || (in.TraceID != "" && !witName.MatchString(in.TraceID)) ||
		len(in.Payload) == 0 || len(in.Payload) > MaxEventBytes || len(candidates) > MaxCandidates {
		return Receipt{}, ErrInvalid
	}
	in.EventTime = in.EventTime.UTC().Truncate(time.Microsecond)
	sum := sha256.Sum256(in.Payload)
	var r Receipt
	err := tx.QueryRowContext(ctx, `INSERT INTO execution_receipts
		(tenant, source_type, binding, channel, event_id, actor, event_time, trace_id, payload_digest, payload)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		ON CONFLICT (tenant, source_type, binding, channel, event_id) DO NOTHING RETURNING receipt_id`,
		in.Tenant, in.Source.Type, in.Source.Binding, in.Source.Channel, in.EventID,
		in.Actor, in.EventTime, in.TraceID, sum[:], []byte(in.Payload)).Scan(&r.ID)
	if errors.Is(err, sql.ErrNoRows) {
		// A new statement sees the winner of a concurrent insertion.
		return duplicate(ctx, tx, in, sum[:])
	}
	if err != nil {
		return Receipt{}, err
	}

	var fields map[string]jsontext.Value
	if json.Unmarshal(in.Payload, &fields) != nil || fields == nil {
		return Receipt{}, ErrInvalid
	}
	selected, err := selectActive(ctx, tx, in.Tenant, candidates)
	if err != nil {
		return Receipt{}, err
	}
	remaining := maxPayloadBytes
	for _, binding := range selected {
		id := binding.key.TriggerID
		snapshot, err := version(ctx, tx, binding.key, binding.revision, false)
		if err != nil {
			return Receipt{}, err
		}
		args, match, err := snapshot.Resolve(in.Tenant, in.Source, fields)
		if err != nil {
			return Receipt{}, err
		}
		if !match {
			continue
		}
		data, err := json.Marshal(args)
		remaining -= len(data)
		if err != nil || remaining < 0 {
			return Receipt{}, ErrInvalid
		}
		run := RunID{Tenant: in.Tenant}
		err = tx.QueryRowContext(ctx, `INSERT INTO execution_runs
			(tenant, receipt_id, trigger_id, revision, principal, arguments)
			SELECT $1,$2,$3,$4,$5,$6 FROM execution_triggers
			WHERE tenant=$1 AND trigger_id=$3 AND active_revision=$4 AND `+eligible+`
			RETURNING run_id`,
			in.Tenant, r.ID, id, snapshot.Trigger.Revision, snapshot.Trigger.RunAs, data).Scan(&run.ID)
		// A lease can expire while loading a version, even with the
		// binding locked. Report the actual selection to the caller.
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return Receipt{}, err
		}
		r.Runs = append(r.Runs, run)
	}
	if len(r.Runs) > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE execution_receipts SET open_runs = $3, purge_after = NULL
			WHERE tenant = $1 AND receipt_id = $2`, in.Tenant, r.ID, len(r.Runs)); err != nil {
			return Receipt{}, err
		}
	}

	return r, nil
}

func duplicate(ctx context.Context, tx *sql.Tx, in Input, sum []byte) (Receipt, error) {
	r := Receipt{Duplicate: true}
	var (
		existing []byte
		actor    string
		when     time.Time
	)
	err := tx.QueryRowContext(ctx, `SELECT receipt_id, payload_digest, actor, event_time
		FROM execution_receipts WHERE tenant = $1 AND source_type = $2 AND binding = $3
		AND channel = $4 AND event_id = $5 FOR KEY SHARE`,
		in.Tenant, in.Source.Type, in.Source.Binding, in.Source.Channel, in.EventID).
		Scan(&r.ID, &existing, &actor, &when)
	if err != nil {
		return Receipt{}, err
	}
	if !bytes.Equal(sum, existing) || actor != in.Actor || !when.Equal(in.EventTime) {
		return Receipt{}, ErrReceiptConflict
	}
	rows, err := tx.QueryContext(ctx, `SELECT run_id FROM execution_runs
		WHERE tenant = $1 AND receipt_id = $2 ORDER BY trigger_id COLLATE "C"`, in.Tenant, r.ID)
	if err != nil {
		return Receipt{}, err
	}
	defer rows.Close()
	for rows.Next() {
		run := RunID{Tenant: in.Tenant}
		if err := rows.Scan(&run.ID); err != nil {
			return Receipt{}, err
		}
		r.Runs = append(r.Runs, run)
	}

	return r, rows.Err()
}

type selection struct {
	key      Key
	revision int64
}

// A paused binding may resume while a later match is disabled. Lock all
// existing candidates, including drafts and pauses, in the same order for
// every consumer. Then read the selected revisions in one statement snapshot,
// including any new keys that committed while we waited for the locks.
func selectActive(ctx context.Context, tx *sql.Tx, tenant string, ids []string) ([]selection, error) {
	for _, id := range ids {
		if !identifier.MatchString(id) {
			return nil, ErrInvalid
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	if _, err := tx.ExecContext(ctx, `SELECT trigger_id FROM execution_triggers
		WHERE tenant = $1 AND trigger_id = ANY($2::text[])
		ORDER BY trigger_id COLLATE "C" FOR SHARE`, tenant, ids); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT trigger_id, active_revision FROM execution_triggers
		WHERE tenant = $1 AND trigger_id = ANY($2::text[]) AND `+eligible+`
		ORDER BY trigger_id COLLATE "C"`, tenant, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var selected []selection
	for rows.Next() {
		binding := selection{key: Key{Tenant: tenant}}
		if err := rows.Scan(&binding.key.TriggerID, &binding.revision); err != nil {
			return nil, err
		}
		selected = append(selected, binding)
	}

	return selected, rows.Err()
}

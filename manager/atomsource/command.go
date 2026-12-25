package atomsource

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"reflect"
	"time"

	"github.com/absmach/propeller/pkg/execution"
)

// Commands use an application-unique, immutable request key. The transport
// ID identifies a notification only. Recovery has no envelope at all.
func (s *Service) submit(ctx context.Context, m mapping, id, origin string) error {
	// AMQP delivery can race the first reconciliation. The pending scan
	// will revisit this command after the tenant's rules are current.
	if !s.RulesReady(m.Tenant) {
		return execution.ErrInactive
	}
	bg, err := s.auth.Background(ctx, m.Tenant)
	if err != nil {
		return err
	}
	row, err := s.get(bg, m, id)
	if err != nil {
		return err
	}
	actor, key := row.text(m.Actor), row.text(m.Command.Key)
	if !validID(actor) || !name.MatchString(key) || (origin != "" && origin != actor) {
		return execution.ErrUnapproved
	}
	if row.text(m.Command.State) != m.Command.Pending {
		return nil
	}
	var seen bool
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM execution_atom_commands
 WHERE tenant=$1 AND binding=$2 AND request_id=$3)`, m.Tenant, m.Binding, key).Scan(&seen)
	if err != nil || seen {
		return err
	}
	payload := make(record, len(m.Fields))
	for dest, src := range m.Fields {
		if row[src] == nil {
			return execution.ErrInvalid
		}
		payload[dest] = row[src]
	}
	raw, err := json.Marshal(payload, json.Deterministic(true))
	if err != nil || len(raw) > execution.MaxEventBytes {
		return execution.ErrInvalid
	}
	in := execution.Input{
		Tenant: m.Tenant, Actor: actor, Source: execution.Source{Type: "atom", Binding: m.Binding},
		EventID: key, EventTime: time.Now().UTC(), Payload: raw,
	}
	snap, err := s.registry.Active(ctx, m.Key)
	if err != nil {
		return err
	}
	if err := s.auth.AuthorizeInput(bg, snap.Trigger, in); err != nil {
		return err
	}
	latest, err := s.get(bg, m, id)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(row, latest) {
		return execution.ErrConflict
	}

	// The final point read rechecks the reader, not the creator or
	// runner. Revalidate all three before opening the short transaction.
	if err := s.auth.AuthorizeInput(bg, snap.Trigger, in); err != nil {
		return err
	}
	attempt, cancel := context.WithTimeout(ctx, admissionTimeout)
	defer cancel()

	return s.accept(attempt, snap.Trigger, in, id)
}

func (s *Service) accept(ctx context.Context, t execution.Trigger, in execution.Input, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var inserted string
	err = tx.QueryRowContext(ctx, `INSERT INTO execution_atom_commands(tenant,binding,request_id,record_id)
 VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING RETURNING request_id`, in.Tenant, in.Source.Binding, in.EventID, id).Scan(&inserted)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	active, err := execution.ActiveInTx(ctx, tx, t.Key)
	if err != nil {
		return err
	}
	if active.Trigger.Revision != t.Revision {
		return execution.ErrConflict
	}
	receipt, err := execution.AcceptInTx(ctx, tx, in, []string{t.TriggerID})
	if err != nil {
		return err
	}
	if len(receipt.Runs) != 1 {
		return execution.ErrInvalid
	}

	return tx.Commit()
}

// Persist the cursor after each page, wrapping at the end. A permanently
// pending or invalid prefix must not starve later commands. Misses before
// the cursor and temporary refusals are revisited on subsequent passes.
func (s *Service) commands(ctx context.Context, m mapping) error {
	var cursor string
	err := s.db.QueryRowContext(ctx, `SELECT last_id FROM execution_atom_cursors WHERE tenant=$1 AND binding=$2`, m.Tenant, m.Binding).Scan(&cursor)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	bg, err := s.auth.Background(ctx, m.Tenant)
	if err != nil {
		return err
	}
	// Keep the reduced limit for this scan. A retry retains the cursor
	// and costs at most floor(log2(pageSize)) additional calls per scan.
	limit := s.cfg.PageSize
	for pages := 0; pages < s.cfg.Pages; {
		query := map[string]any{"limit": limit, "filters": []map[string]string{{"field": m.Command.State, "op": "eq", "value": m.Command.Pending}}}
		if cursor != "" {
			query["after"] = map[string]string{"id": cursor}
		}
		var page struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
		}
		if err := s.call(bg, m, "/app/list", query, &page); err != nil {
			if errors.Is(err, errOversized) && limit > 1 {
				limit /= 2

				continue
			}

			return err
		}
		if page.Items == nil || len(page.Items) > limit {
			return execution.ErrInvalid
		}
		for _, item := range page.Items {
			if !validID(item.ID) || item.ID <= cursor {
				return execution.ErrInvalid
			}
			if err := s.submit(ctx, m, item.ID, ""); err != nil {
				s.log.WarnContext(ctx, "Atom command deferred", "reason", reason(err))
			}
			cursor = item.ID
		}
		pages++
		if len(page.Items) < limit {
			cursor = ""
		}
		if _, err = s.db.ExecContext(ctx, `INSERT INTO execution_atom_cursors VALUES($1,$2,$3)
 ON CONFLICT (tenant,binding) DO UPDATE SET last_id=$3`, m.Tenant, m.Binding, cursor); err != nil {
			return err
		}
		if cursor == "" {
			break
		}
	}

	return nil
}

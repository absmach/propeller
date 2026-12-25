package reports

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/actions"
	"github.com/absmach/propeller/pkg/execution/authz"
	"github.com/absmach/propeller/pkg/execution/delivery"
)

const mailbox = "energy@example.invalid"

type report struct {
	*application
	csv, pdf *delivery.Artifact
	mail     *delivery.Notification
	// Test controls belong to the host. No record or guest can choose them.
	before func(context.Context, actions.Effect, string) error
	render func(context.Context, actions.Effect, []byte, io.Writer) error
}

func (a *application) bind(db *sql.DB, trigger string, ep delivery.Endpoint) (*report, error) {
	r := &report{application: a}
	cfg := delivery.Config{Name: trigger + "-csv-v1", Tenant: a.Tenant, TriggerID: trigger, Principal: a.IDs["runner"],
		Action: execution.Action{ActionTemplate: "energy-v1", OutputID: "report"},
		Fields: []string{"start", "end", "definition"}, Timeout: 20 * time.Second, Authorize: r.authorize}
	dir := filepath.Join(a.dir, "private")
	var err error
	r.csv, err = delivery.NewArtifact(db, cfg, dir, "text/csv", 4096, r.calculate)
	if err != nil {
		return nil, err
	}
	cfg.Name = trigger + "-pdf-v1"
	r.pdf, err = delivery.NewArtifact(db, cfg, dir, "application/pdf", 16384, r.renderPDF)
	if err != nil {
		_ = r.csv.Close()
		return nil, err
	}
	cfg.Name = trigger + "-mail-v1"
	r.mail, err = delivery.NewMail(db, cfg, ep, mailbox, r.pdf)
	if err != nil {
		_ = r.Close()
		return nil, err
	}
	return r, nil
}

func (r *report) Close() error { return errors.Join(r.csv.Close(), r.pdf.Close()) }

func (r *report) authorize(ctx context.Context, access delivery.Access) error {
	if access.Tenant != r.Tenant || access.Principal != r.IDs["runner"] {
		return delivery.ErrDenied
	}
	if access.Operation == delivery.Download {
		// Only the internal renderer sees CSV. Browser identities are derived
		// from the bearer at the application boundary, never a request field.
		if access.File.MediaType == "text/csv" {
			if access.Actor != r.IDs["runner"] {
				return delivery.ErrDenied
			}
			return r.check(ctx, access.Actor, "readData")
		}
		return r.check(ctx, access.Actor, "download")
	}
	if access.Operation != delivery.Render && access.Operation != delivery.Inspect && access.Operation != delivery.Notify {
		return delivery.ErrDenied
	}
	if access.Revision != 1 || access.Actor != r.IDs["requester"] {
		return delivery.ErrDenied
	}
	if err := r.check(ctx, access.Actor, "readData"); err != nil {
		return err
	}
	if err := r.check(ctx, access.Principal, "readData"); err != nil {
		return err
	}
	if access.Operation == delivery.Notify || access.Recipient != "" {
		if access.Recipient != mailbox || access.File.MediaType != "application/pdf" {
			return delivery.ErrDenied
		}
		if err := r.check(ctx, access.Actor, "deliver"); err != nil {
			return err
		}
		if err := r.check(ctx, r.IDs["recipient"], "receive"); err != nil {
			return err
		}
		return r.check(ctx, r.IDs["recipient"], "download")
	}
	return nil
}

func (r *report) download(ctx context.Context, bearer string, ref delivery.Reference) ([]byte, error) {
	decision := "denied"
	defer func() {
		// Fingerprint the public identifier only. Log neither a bearer nor
		// the private reference, user identity, mailbox or underlying bytes.
		hash := sha256.Sum256(ref.ID[:])
		r.authority.AuditLogger().InfoContext(ctx, "report download", "decision", decision, "object", fmt.Sprintf("%x", hash[:12]))
	}()
	session, err := r.authority.Authenticate(ctx, bearer)
	if err != nil {
		return nil, delivery.ErrDenied
	}
	actor, ok := authz.Caller(session)
	if !ok || actor.Tenant != r.Tenant || r.checkWith(ctx, bearer, actor.Subject, "download") != nil {
		return nil, delivery.ErrDenied
	}
	data, err := r.pdf.Download(ctx, actor.Tenant, actor.Subject, ref)
	if err != nil || r.checkWith(ctx, bearer, actor.Subject, "download") != nil {
		return nil, delivery.ErrDenied
	}
	decision = "allowed"
	return data, nil
}

func (a *application) progress(ctx context.Context, e actions.Effect, phase, message string) error {
	return a.append(ctx, "Progress", "step", record{
		"step": fmt.Sprintf("%s-%d-%s", e.Key, e.Generation, phase), "requestKey": e.EventID,
		"definition": a.Definition, "actor": e.Actor, "principal": e.Principal,
		"generation": float64(e.Generation), "message": message,
	})
}

func field(e actions.Effect, k string) string {
	var s string
	_ = json.Unmarshal(e.Fields[k], &s)
	return s
}

func (r *report) Send(ctx context.Context, e actions.Effect) execution.Delivery {
	if e.Tenant != r.Tenant || e.Actor != r.IDs["requester"] || e.Principal != r.IDs["runner"] ||
		field(e, "definition") != r.Definition || e.Revision != 1 {
		return execution.Refused
	}
	if e.Source.Type == "schedule" {
		if err := r.append(ctx, "ScheduledRequest", "requestKey", record{"requestKey": e.EventID, "creator": e.Actor,
			"definition": r.Definition, "windowStart": field(e, "start"), "windowEnd": field(e, "end")}); err != nil {
			return execution.NotSent
		}
	}
	if r.progress(ctx, e, "start", "Preparing hourly energy readings") != nil {
		return execution.NotSent
	}
	for _, step := range []struct {
		phase, denial string
		adapter       actions.Adapter
	}{
		{"csv", "Data access denied", r.csv},
		{"pdf", "Rendering denied", r.pdf},
		{"mail", "Delivery denied", r.mail},
	} {
		if r.before != nil && r.before(ctx, e, step.phase) != nil {
			return execution.NotSent
		}
		outcome := step.adapter.Send(ctx, e)
		if outcome != execution.Confirmed {
			message := step.denial
			switch outcome {
			case execution.NotSent:
				message = "Attempt interrupted, retry pending"
			case execution.Unknown:
				message = "Delivery unconfirmed, checking receipt"
			}
			_ = r.progress(ctx, e, step.phase, message)
			return outcome
		}
		if step.phase == "pdf" {
			ref, err := r.pdf.Winner(ctx, e)
			if err != nil {
				return execution.NotSent
			}
			if err = r.append(ctx, "ReportFile", "businessKey", record{"businessKey": e.Key, "requestKey": e.EventID,
				"definition": r.Definition, "reference": ref.ID.String(), "mediaType": ref.MediaType,
				"size": float64(ref.Size), "digest": ref.SHA256}); err != nil {
				return execution.NotSent
			}
			if r.progress(ctx, e, "ready", "Private PDF ready") != nil {
				return execution.NotSent
			}
		}
	}
	return execution.Confirmed
}

// Lookup is deliberately read-only. File publication says nothing about mail.
func (r *report) Lookup(ctx context.Context, e actions.Effect) execution.Delivery {
	return r.mail.Lookup(ctx, e)
}

func (a *application) worker(ctx context.Context, args ...string) *exec.Cmd {
	path, _ := filepath.Abs("worker.py")
	cmd := exec.CommandContext(ctx, "python3", append([]string{"-I", path}, args...)...)
	cmd.Dir = filepath.Join(a.dir, "worker")
	// Preserve the virtual environment when PATH is absent in the child.
	cmd.Args[0] = cmd.Path
	cmd.Env = []string{"PYTHONDONTWRITEBYTECODE=1"}
	return cmd
}

func window(from, until string) (time.Time, time.Time, error) {
	start, err := time.Parse(time.RFC3339, from)
	if err != nil || start.UTC().Format(time.RFC3339) != from || start.UTC().Format("15:04:05") != "08:00:00" {
		return time.Time{}, time.Time{}, delivery.ErrDenied
	}
	end := start.Add(24 * time.Hour)
	if end.Format(time.RFC3339) != until {
		return time.Time{}, time.Time{}, delivery.ErrDenied
	}
	return start, end, nil
}

func (r *report) calculate(ctx context.Context, e actions.Effect, out io.Writer) error {
	start, end, err := window(field(e, "start"), field(e, "end"))
	if err != nil {
		return err
	}
	cmd := r.worker(ctx, "csv", r.Digest, strconv.FormatInt(start.Unix(), 10), strconv.FormatInt(end.Unix(), 10))
	cmd.Stdout = out
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	readErr := r.readPages(ctx, field(e, "start"), stdin)
	closeErr := stdin.Close()
	return errors.Join(readErr, closeErr, cmd.Wait())
}

// Bound the response, pages, rows, values and calculation budget independently.
// Each page needs a new scoped permission check and live Cedar read.
func (a *application) readPages(ctx context.Context, period string, out io.Writer) error {
	const pageSize = 64
	query := record{"tenant_id": a.Tenant, "model": "Reading", "limit": pageSize,
		"filters": []record{{"field": "period", "op": "eq", "value": period}}}
	cursor := ""
	for range 17 {
		grant, err := a.authority.AuthorizeService(ctx, authz.ReadConfig, a.Tenant, "energy")
		if err != nil {
			return err
		}
		raw, err := json.Marshal(query)
		if err != nil {
			return err
		}
		req, err := grant.Request(ctx, "/app/list", bytes.NewReader(raw))
		if err != nil {
			return err
		}
		var page struct {
			Items []struct {
				ID, Tenant, Definition, Period string
				Measured, Arrived, Energy      int64
			}
		}
		if err = request(req, &page); err != nil {
			return err
		}
		if page.Items == nil || len(page.Items) > pageSize {
			return delivery.ErrDenied
		}
		chunk := make([][3]int64, 0, len(page.Items))
		for _, row := range page.Items {
			if row.Tenant != a.Tenant || row.Definition != a.Definition || row.Period != period ||
				row.ID <= cursor || row.Arrived < row.Measured || row.Energy < 1 || row.Energy > 1000000 {
				return delivery.ErrDenied
			}
			cursor = row.ID
			chunk = append(chunk, [3]int64{row.Measured, row.Arrived, row.Energy})
		}
		if err = json.NewEncoder(out).Encode(chunk); err != nil {
			return err
		}
		if len(chunk) < pageSize {
			return nil
		}
		query["after"] = record{"id": cursor}
	}
	return delivery.ErrDenied
}

func (r *report) renderPDF(ctx context.Context, e actions.Effect, out io.Writer) error {
	ref, err := r.csv.Winner(ctx, e)
	if err != nil {
		return err
	}
	data, err := r.csv.Download(ctx, e.Tenant, e.Principal, ref)
	if err != nil {
		return err
	}
	if r.render != nil {
		return r.render(ctx, e, data, out)
	}
	return r.writePDF(ctx, data, out)
}

func (r *report) writePDF(ctx context.Context, data []byte, out io.Writer) error {
	cmd := r.worker(ctx, "pdf")
	cmd.Stdin, cmd.Stdout = bytes.NewReader(data), out
	return cmd.Run()
}

// The status projector can replay a settled run after a restart. In particular,
// a positive lookup must become visible without writing from Adapter.Lookup.
func (a *application) project(ctx context.Context, run execution.Run) error {
	if run.Tenant != a.Tenant || run.Actor != a.IDs["requester"] || run.Principal != a.IDs["runner"] ||
		run.Revision != 1 || run.Digest != a.Digest || run.State != execution.Succeeded ||
		run.Action == nil || run.Action.State != execution.ActionConfirmed {
		return execution.ErrUnapproved
	}
	return a.append(ctx, "Progress", "step", record{
		"step": run.ID.String() + "-confirmed", "requestKey": run.EventID, "definition": a.Definition,
		"actor": run.Actor, "principal": run.Principal, "generation": float64(run.Generation), "message": "Delivery confirmed",
	})
}

// This fixture's seven runs fit in a single bounded page. Rescan after a
// restart to cover a lost completion or an interrupted Atom status write.
func (a *application) projectSettled(ctx context.Context, store execution.Store) {
	projected := map[execution.RunID]bool{}
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		page, err := store.List(ctx, a.Tenant, execution.History{State: execution.Succeeded, Limit: execution.MaxBatch})
		if err == nil {
			for _, run := range page {
				if !projected[run.RunID] && a.project(ctx, run) == nil {
					projected[run.RunID] = true
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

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

func step(id execution.RunID, generation int64, phase string) string {
	return fmt.Sprintf("%s-%d-%s", id.ID, generation, phase)
}

func (a *application) progress(ctx context.Context, e actions.Effect, phase, message string) error {
	return a.append(ctx, "Progress", "step", record{
		"step": step(e.RunID, e.Generation, phase), "requestKey": e.EventID,
		"definition": a.Definition, "actor": e.Actor, "principal": e.Principal,
		"generation": float64(e.Generation), "message": message,
	})
}

func field(e actions.Effect, k string) string {
	var s string
	_ = json.Unmarshal(e.Fields[k], &s)
	return s
}

// Only the live path before the mail adapter starts can attest to non-submission.
func beforeMail(err error) execution.Delivery {
	if errors.Is(err, delivery.ErrDenied) {
		return execution.Refused
	}
	return execution.NotSent
}

func (r *report) Send(ctx context.Context, e actions.Effect) execution.Delivery {
	if e.Tenant != r.Tenant || e.Actor != r.IDs["requester"] || e.Principal != r.IDs["runner"] ||
		field(e, "definition") != r.Definition || e.Revision != 1 {
		return execution.Refused
	}
	// The schema checks the envelope. Check calendar dates and the exact
	// range before reserving an artifact or accessing any meter readings.
	if _, _, err := window(field(e, "start"), field(e, "end")); err != nil {
		return execution.Refused
	}
	if e.Source.Type == "schedule" {
		if err := r.append(ctx, "ScheduledRequest", "requestKey", record{"requestKey": e.EventID, "creator": e.Actor,
			"definition": r.Definition, "windowStart": field(e, "start"), "windowEnd": field(e, "end")}); err != nil {
			return beforeMail(err)
		}
	}
	if err := r.progress(ctx, e, "start", "Preparing hourly energy readings"); err != nil {
		return beforeMail(err)
	}
	for _, stage := range []struct {
		phase   string
		adapter actions.Adapter
	}{
		{"csv", r.csv},
		{"pdf", r.pdf},
		{"mail", r.mail},
	} {
		if stage.phase == "pdf" {
			if err := r.progress(ctx, e, "render", "Rendering private PDF"); err != nil {
				return beforeMail(err)
			}
		}
		if r.before != nil {
			if err := r.before(ctx, e, stage.phase); err != nil {
				return beforeMail(err)
			}
		}
		if outcome := stage.adapter.Send(ctx, e); outcome != execution.Confirmed {
			// Only this live, sequential path knows mail has not started.
			// A retry rechecks the same private winner under the same key.
			if outcome == execution.Unknown && (stage.phase == "csv" || stage.phase == "pdf") {
				return execution.NotSent
			}
			return outcome
		}
		if stage.phase == "pdf" {
			ref, err := r.pdf.Winner(ctx, e)
			if err != nil {
				return beforeMail(err)
			}
			if err = r.append(ctx, "ReportFile", "businessKey", record{"businessKey": e.Key, "requestKey": e.EventID,
				"definition": r.Definition, "reference": ref.ID.String(), "mediaType": ref.MediaType,
				"size": float64(ref.Size), "digest": ref.SHA256}); err != nil {
				return beforeMail(err)
			}
			if err := r.progress(ctx, e, "ready", "Private PDF ready"); err != nil {
				return beforeMail(err)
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
			if errors.Is(err, execution.ErrUnapproved) || errors.Is(err, authz.ErrUnauthorized) {
				return delivery.ErrDenied
			}
			return err
		}
		raw, err := json.Marshal(query)
		if err != nil {
			return err
		}
		req, err := grant.Request(ctx, "/app/list", bytes.NewReader(raw))
		if err != nil {
			return delivery.ErrDenied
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
		if page.Items == nil {
			return delivery.ErrUnavailable
		}
		if len(page.Items) > pageSize {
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

// Each phase has a required, immutable checkpoint before its adapter runs.
// A refusal has no provider detail in history. Recover its phase from this
// generation's checkpoints, without re-evaluating now-changed permissions.
func (a *application) refusal(ctx context.Context, run execution.Run) (string, error) {
	rows, err := a.list(ctx, "writer", "Progress", "requestKey", run.EventID)
	if err != nil {
		return "", err
	}
	seen := make(map[string]bool)
	for _, row := range rows {
		if key, ok := row["step"].(string); ok {
			seen[key] = true
		}
	}
	switch {
	case seen[step(run.RunID, run.Generation, "ready")]:
		return "Delivery denied", nil
	case seen[step(run.RunID, run.Generation, "render")]:
		return "Rendering denied", nil
	case seen[step(run.RunID, run.Generation, "start")]:
		return "Data access denied", nil
	default:
		return "Request refused, check the window and permissions", nil
	}
}

func (a *application) outcome(ctx context.Context, run execution.Run) (string, error) {
	switch run.State {
	case execution.Succeeded:
		// A false component result selects no action. It is never evidence
		// of delivery, even though computation itself succeeded.
		if run.Action == nil {
			return "Report rejected by window validation", nil
		}
		if run.Action.State == execution.ActionConfirmed {
			return "Delivery confirmed", nil
		}
	case execution.Uncertain:
		return "Delivery unconfirmed, checking receipt", nil
	case execution.Retryable:
		return "Attempt interrupted, retry pending", nil
	case execution.Failed:
		if run.Reason == "refused" {
			return a.refusal(ctx, run)
		}
		return "Report failed, no automatic retries remain", nil
	case execution.Canceled:
		return "Report canceled", nil
	}
	return "", execution.ErrUnapproved
}

// Only the scoped projector publishes durable outcomes. It never calls Send
// or Lookup. Reconciliation can change uncertain to confirmed in the same
// generation, so each outcome needs its own immutable step.
func (a *application) project(ctx context.Context, run execution.Run) error {
	if run.Tenant != a.Tenant || run.Actor != a.IDs["requester"] || run.Principal != a.IDs["runner"] ||
		run.Revision != 1 || run.Digest != a.Digest || (run.TriggerID != "daily" && run.TriggerID != "demand") {
		return execution.ErrUnapproved
	}
	message, err := a.outcome(ctx, run)
	if err != nil {
		return err
	}
	return a.append(ctx, "Progress", "step", record{
		"step": step(run.RunID, run.Generation, string(run.State)), "requestKey": run.EventID, "definition": a.Definition,
		"actor": run.Actor, "principal": run.Principal, "generation": float64(run.Generation), "message": message,
	})
}

// Cache only recent acknowledgements. Eviction or a restart can repeat an
// append, which verifies the immutable step in Atom on a conflict.
type projectionScan struct {
	before       *execution.Cursor
	refresh      bool
	acknowledged map[string]bool
	recent       [4 * execution.MaxBatch]string
	next         int
}

// Read one page per poll. Alternate deeper pages with a fresh head so a
// long history cannot delay new outcomes for an entire sweep.
func (s *projectionScan) poll(ctx context.Context, a *application, store execution.Store) {
	history := execution.History{Limit: execution.MaxBatch}
	if !s.refresh {
		history.Before = s.before
	}
	page, err := store.List(ctx, a.Tenant, history)
	if err == nil {
		if !s.refresh {
			s.before = nil
			if len(page) == history.Limit {
				last := page[len(page)-1]
				s.before = &execution.Cursor{CreatedAt: last.CreatedAt, ID: last.ID}
			}
		}
		for _, run := range page {
			if ctx.Err() != nil {
				return
			}
			key := step(run.RunID, run.Generation, string(run.State))
			if s.acknowledged[key] || a.project(ctx, run) != nil {
				continue
			}
			delete(s.acknowledged, s.recent[s.next])
			s.recent[s.next] = key
			s.next = (s.next + 1) % len(s.recent)
			s.acknowledged[key] = true
		}
	}
	// List errors retain the cursor. Failed writes stay uncached and retry
	// on the next visit without blocking progress to older runs.
	s.refresh = history.Before != nil && s.before != nil
}

func (a *application) projectSettled(ctx context.Context, store execution.Store) {
	scan := projectionScan{acknowledged: make(map[string]bool)}
	for ctx.Err() == nil {
		scan.poll(ctx, a, store)
		select {
		case <-ctx.Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}

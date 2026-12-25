package delivery_test

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/actions"
	"github.com/absmach/propeller/pkg/execution/delivery"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
)

func artifact(t *testing.T, db *sql.DB, c delivery.Config, media string, render func(context.Context, actions.Effect, io.Writer) error) (bucket *delivery.Artifact, directory string) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	a, err := delivery.NewArtifact(db, c, dir, media, 1024, render)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, a.Close()) })

	return a, dir
}

func TestPrivateWinnerRace(t *testing.T) {
	t.Parallel()
	db := database(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cfg := config()
	e := effect(cfg)
	arrived := make(chan struct{}, 2)
	ready := make(chan struct{})
	var denied atomic.Bool
	cfg.Authorize = func(_ context.Context, r delivery.Access) error {
		if denied.Load() || r.Actor != e.Actor || r.Tenant != e.Tenant {
			return delivery.ErrDenied
		}

		return nil
	}
	a, dir := artifact(t, db, cfg, "text/csv", func(ctx context.Context, e actions.Effect, w io.Writer) error {
		arrived <- struct{}{}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ready:
		}
		_, err := io.WriteString(w, e.AttemptID.String())

		return err
	})
	second := retry(e)
	var group sync.WaitGroup
	var left, right execution.Delivery
	group.Go(func() { left = a.Send(ctx, e) })
	group.Go(func() { right = a.Send(ctx, second) })
	for range 2 {
		select {
		case <-arrived:
		case <-ctx.Done():
			t.Fatal("both uploads must be in flight")
		}
	}
	_, err := a.Winner(ctx, e)
	require.ErrorIs(t, err, execution.ErrNotFound)
	close(ready)
	group.Wait()
	require.Equal(t, execution.Confirmed, left)
	require.Equal(t, execution.Confirmed, right)
	ref, err := a.Winner(ctx, e)
	require.NoError(t, err)
	require.Equal(t, execution.Confirmed, a.Send(ctx, retry(e)))
	got, err := a.Download(ctx, e.Tenant, e.Actor, ref)
	require.NoError(t, err)
	require.Contains(t, []string{e.AttemptID.String(), second.AttemptID.String()}, string(got))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	info, err := entries[0].Info()
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	require.Contains(t, entries[0].Name(), string(got))
	_, err = a.Download(ctx, "foreign", e.Actor, ref)
	require.ErrorIs(t, err, delivery.ErrDenied)
	_, err = a.Download(ctx, e.Tenant, "other", ref)
	require.ErrorIs(t, err, delivery.ErrDenied)
	fake := ref
	fake.Size++
	_, err = a.Download(ctx, e.Tenant, e.Actor, fake)
	require.ErrorIs(t, err, delivery.ErrDenied)
	denied.Store(true)
	_, err = a.Download(ctx, e.Tenant, e.Actor, ref)
	require.ErrorIs(t, err, delivery.ErrDenied)
	require.Equal(t, execution.Unknown, a.Lookup(ctx, e))
	denied.Store(false)
	require.NoError(t, os.WriteFile(filepath.Join(dir, entries[0].Name()), []byte(uuid.NewString()), 0o600))
	_, err = a.Download(ctx, e.Tenant, e.Actor, ref)
	require.ErrorIs(t, err, delivery.ErrUnavailable)
	require.Equal(t, execution.Unknown, a.Lookup(ctx, e))
}

func TestFailedUploadAndCleanup(t *testing.T) {
	t.Parallel()
	ctx, db, cfg := t.Context(), database(t), config()
	e := effect(cfg)
	var calls int
	var revoked bool
	cfg.Authorize = func(context.Context, delivery.Access) error {
		if revoked {
			return delivery.ErrDenied
		}

		return nil
	}
	a, dir := artifact(t, db, cfg, "application/pdf", func(_ context.Context, _ actions.Effect, w io.Writer) error {
		calls++
		_, err := io.WriteString(w, "%PDF-1.7\n")
		switch calls {
		case 1:
			return errors.New("renderer stopped")
		case 2:
			_, _ = w.Write(make([]byte, 1025)) // even a renderer that swallows the limit error must fail
		case 3:
			revoked = true
		}

		return err
	})
	for _, want := range []execution.Delivery{execution.NotSent, execution.Refused, execution.Refused, execution.Refused} {
		require.Equal(t, want, a.Send(ctx, retry(e)))
		files, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Empty(t, files)
		require.Equal(t, execution.Unknown, a.Lookup(ctx, e))
	}
	require.Equal(t, 3, calls)
	revoked = false
	require.Equal(t, execution.Confirmed, a.Send(ctx, retry(e)))
	// Crash before promotion and crash between orphan claim and unlink.
	for _, state := range []string{"temporary", "orphan"} {
		id, attempt := uuid.New(), uuid.New()
		_, err := db.ExecContext(ctx, `INSERT INTO execution_artifacts
		(tenant,destination,delivery_key,media_type,request_digest,attempt,expires_at,object_id,state)
		VALUES ($1,$2,$3,'application/pdf',$4,$5,now()-interval '1 second',$6,$7)`,
			e.Tenant, cfg.Name, e.Key, make([]byte, 32), attempt, id, state)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, attempt.String()+"-"+id.String()), []byte("partial"), 0o600))
	}
	for i := range 3 {
		n, err := a.Cleanup(ctx, 1)
		require.NoError(t, err)
		require.Equal(t, min(1, 2-i), n)
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, execution.Confirmed, a.Lookup(ctx, e))
}

func TestWinnerInspectionDenial(t *testing.T) {
	t.Parallel()
	ctx, db, cfg := t.Context(), database(t), config()
	e := effect(cfg)
	inspectErr := delivery.ErrDenied
	cfg.Authorize = func(_ context.Context, access delivery.Access) error {
		if access.Operation == delivery.Inspect {
			return inspectErr
		}

		return nil
	}
	a, _ := artifact(t, db, cfg, "text/csv", func(_ context.Context, _ actions.Effect, w io.Writer) error {
		_, err := io.WriteString(w, "private")

		return err
	})
	require.Equal(t, execution.Refused, a.Send(ctx, e))
	require.Equal(t, execution.Unknown, a.Lookup(ctx, e))
	ref, err := a.Winner(ctx, e)
	require.ErrorIs(t, err, delivery.ErrDenied)
	require.Empty(t, ref)

	inspectErr = delivery.ErrUnavailable
	other := effect(cfg)
	require.Equal(t, execution.Unknown, a.Send(ctx, other))
	require.Equal(t, execution.Unknown, a.Lookup(ctx, other))
	inspectErr = nil
	require.Equal(t, execution.Confirmed, a.Lookup(ctx, other))
	ref, err = a.Winner(ctx, e)
	require.NoError(t, err)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	data, err := a.Download(canceled, e.Tenant, e.Actor, ref)
	require.ErrorIs(t, err, delivery.ErrUnavailable)
	require.Empty(t, data)
	ref.ID = uuid.New()
	data, err = a.Download(ctx, e.Tenant, e.Actor, ref)
	require.ErrorIs(t, err, delivery.ErrDenied)
	require.Empty(t, data)
}

func TestCleanupRetainsOrphanUntilDirectorySync(t *testing.T) {
	t.Parallel()
	ctx, db, cfg := t.Context(), database(t), config()
	a, dir := artifact(t, db, cfg, "text/csv", func(context.Context, actions.Effect, io.Writer) error { return nil })
	id, attempt := uuid.New(), uuid.New()
	_, err := db.ExecContext(ctx, `INSERT INTO execution_artifacts
		(tenant,destination,delivery_key,media_type,request_digest,attempt,expires_at,object_id)
		VALUES ($1,$2,$3,'text/csv',$4,$5,now()-interval '1 second',$6)`,
		cfg.Tenant, cfg.Name, effect(cfg).Key, make([]byte, 32), attempt, id)
	require.NoError(t, err)
	path := filepath.Join(dir, attempt.String()+"-"+id.String())
	require.NoError(t, os.WriteFile(path, []byte("partial"), 0o600))
	// Allow unlink but deny opening the directory for fsync.
	require.NoError(t, os.Chmod(dir, 0o300))
	defer func() { require.NoError(t, os.Chmod(dir, 0o700)) }()
	if f, err := os.Open(dir); err == nil {
		require.NoError(t, f.Close())
		t.Skip("directory read permission is not enforced")
	}
	_, err = a.Cleanup(ctx, 1)
	require.ErrorIs(t, err, delivery.ErrUnavailable)
	require.NoFileExists(t, path)
	require.NoError(t, os.Chmod(dir, 0o700))
	n, err := a.Cleanup(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, 1, n)
}

func TestCollectionBeforeCreate(t *testing.T) {
	t.Parallel()
	ctx, db, cfg := t.Context(), database(t), config()
	e := effect(cfg)
	var bucket *delivery.Artifact
	var dir string
	var checks int
	cfg.Authorize = func(ctx context.Context, access delivery.Access) error {
		if access.Operation == delivery.Render {
			checks++
		}
		if checks == 2 {
			// Resume the writer after another replica collected the reservation.
			res, err := db.ExecContext(ctx, `UPDATE execution_artifacts SET expires_at=clock_timestamp()-interval '1 second' WHERE attempt=$1`, e.AttemptID)
			require.NoError(t, err)
			n, err := res.RowsAffected()
			require.NoError(t, err)
			require.Equal(t, int64(1), n)
			collected, err := bucket.Cleanup(ctx, 1)
			require.NoError(t, err)
			require.Equal(t, 1, collected)
		}

		return nil
	}
	bucket, dir = artifact(t, db, cfg, "text/csv", func(context.Context, actions.Effect, io.Writer) error {
		t.Fatal("expired reservation started rendering")

		return nil
	})
	require.Equal(t, execution.NotSent, bucket.Send(ctx, e))
	require.Equal(t, 2, checks)
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, files)
	var remaining int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM execution_artifacts").Scan(&remaining))
	require.Zero(t, remaining)
}

// Cancel as soon as PostgreSQL acknowledges COMMIT, before control returns
// to the adapter. All transaction operations must share the caller's budget.
type creationTrace struct {
	cancel     context.CancelFunc
	committing bool
	deadlines  []time.Time
}

func (tr *creationTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	tr.committing = strings.EqualFold(q.SQL, "commit")
	if strings.EqualFold(q.SQL, "begin") || strings.Contains(q.SQL, "FOR UPDATE") || tr.committing {
		deadline, _ := ctx.Deadline()
		tr.deadlines = append(tr.deadlines, deadline)
	}

	return ctx
}

func (tr *creationTrace) TraceQueryEnd(_ context.Context, _ *pgx.Conn, result pgx.TraceQueryEndData) {
	if tr.committing && result.Err == nil {
		tr.cancel()
	}
}

func TestCreationDeadlineAndCancellation(t *testing.T) {
	t.Parallel()
	owner := database(t)
	pg, err := pgx.ParseConfig(os.Getenv("PROPELLER_EXECUTION_TEST_DSN"))
	require.NoError(t, err)
	var schema string
	require.NoError(t, owner.QueryRowContext(t.Context(), "SELECT current_schema()").Scan(&schema))
	pg.RuntimeParams["search_path"] = schema
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	trace := &creationTrace{cancel: cancel}
	pg.Tracer = trace
	db := stdlib.OpenDB(*pg)
	defer db.Close()
	cfg := config()
	a, dir := artifact(t, db, cfg, "text/csv", func(context.Context, actions.Effect, io.Writer) error {
		t.Fatal("renderer started after cancellation")

		return nil
	})
	require.Equal(t, execution.NotSent, a.Send(ctx, effect(cfg)))
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	deadline, _ := ctx.Deadline()
	require.Equal(t, []time.Time{deadline, deadline, deadline}, trace.deadlines)
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, files)
}

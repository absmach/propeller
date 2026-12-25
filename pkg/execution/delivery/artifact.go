package delivery

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"os"
	"path/filepath"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/absmach/propeller/pkg/execution/actions"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// Reference contains no bucket path, download URL or authorization.
type Reference struct {
	ID        uuid.UUID `json:"id"`
	MediaType string    `json:"mediaType"`
	Size      int64     `json:"size"`
	SHA256    string    `json:"sha256"`
}

type Artifact struct {
	binding

	root      *os.Root
	mediaType string
	maxBytes  int64
	render    func(context.Context, actions.Effect, io.Writer) error
}

// NewArtifact opens an existing private bucket. Use a distinct immutable
// destination name for each rendition and a shared mount on all replicas.
func NewArtifact(db *sql.DB, cfg Config, dir, mediaType string, maxBytes int64, render func(context.Context, actions.Effect, io.Writer) error) (*Artifact, error) {
	b, err := bind(db, cfg)
	if err != nil || render == nil || !filepath.IsAbs(dir) || maxBytes <= 0 || maxBytes > 64<<20 ||
		(mediaType != "text/csv" && mediaType != "application/pdf") {
		return nil, ErrConfig
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, ErrConfig
	}
	info, err := root.Stat(".")
	if err != nil || info.Mode().Perm() != 0o700 {
		_ = root.Close()

		return nil, ErrConfig
	}

	return &Artifact{binding: b, root: root, mediaType: mediaType, maxBytes: maxBytes, render: render}, nil
}

func (a *Artifact) Close() error { return a.root.Close() }

type object struct {
	Reference

	attempt, id uuid.UUID
	key         string
	request     []byte
}

func (o object) name() string { return o.attempt.String() + "-" + o.id.String() }

// Download accepts only an authenticated reader identity supplied by the
// application. The reference itself conveys no permission.
func (a *Artifact) Download(ctx context.Context, tenant, actor string, ref Reference) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	if tenant != a.cfg.Tenant || actor == "" || ref.ID == uuid.Nil {
		return nil, ErrDenied
	}
	o, err := a.find(ctx, "", ref.ID)
	if errors.Is(err, ErrUnavailable) {
		return nil, ErrUnavailable
	}
	if err != nil || o.Reference != ref {
		return nil, ErrDenied
	}
	access := a.access(Download, actions.Effect{Actor: actor, Key: o.key})
	access.File = ref
	if err := a.check(ctx, access); err != nil {
		return nil, err
	}
	data, err := a.read(ctx, o)
	if err != nil {
		return nil, err
	}
	if err := a.check(ctx, access); err != nil {
		return nil, err
	}

	return data, nil
}

func (a *Artifact) Winner(ctx context.Context, e actions.Effect) (Reference, error) {
	ctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	if !a.valid(e) {
		return Reference{}, ErrDenied
	}
	digest, err := a.digest(e, a.mediaType)
	if err != nil {
		return Reference{}, err
	}

	return a.winner(ctx, e, digest)
}

func (a *Artifact) Lookup(ctx context.Context, e actions.Effect) execution.Delivery {
	if _, err := a.Winner(ctx, e); err != nil {
		return execution.Unknown
	}

	return execution.Confirmed
}

func (a *Artifact) Send(ctx context.Context, e actions.Effect) execution.Delivery {
	ctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	if !a.valid(e) {
		return execution.Refused
	}
	digest, err := a.digest(e, a.mediaType)
	if err != nil {
		return before(err)
	}
	access := a.access(Render, e)
	if err := a.check(ctx, access); err != nil {
		return before(err)
	}
	if _, err := a.winner(ctx, e, digest); !errors.Is(err, execution.ErrNotFound) {
		if err == nil {
			return execution.Confirmed
		}

		return before(err)
	}

	o := object{attempt: e.AttemptID}
	err = a.db.QueryRowContext(ctx, `INSERT INTO execution_artifacts
		(tenant,destination,delivery_key,request_digest,attempt,media_type,expires_at)
		VALUES ($1,$2,$3,$4,$5,$6,clock_timestamp()+interval '10 minutes') RETURNING object_id`,
		e.Tenant, a.cfg.Name, e.Key, digest, e.AttemptID, a.mediaType).Scan(&o.id)
	if err != nil {
		return execution.NotSent
	}
	// A failed or ambiguous promotion may already have committed. Never
	// unlink directly without first winning the orphan transition.
	promoted := false
	defer func() {
		if !promoted {
			_ = a.discard(ctx, o)
		}
	}()
	if err := a.check(ctx, access); err != nil {
		return before(err)
	}
	if err := a.upload(ctx, e, &o); err != nil {
		return before(err)
	}
	if err := a.check(ctx, access); err != nil {
		return before(err)
	}
	content, _ := hex.DecodeString(o.SHA256)
	result, err := a.db.ExecContext(ctx, `UPDATE execution_artifacts SET state='winner',
		reference=gen_random_uuid(),size_bytes=$4,content_digest=$5
		WHERE tenant=$1 AND destination=$2 AND object_id=$3 AND state='temporary'
			AND expires_at > clock_timestamp()`, e.Tenant, a.cfg.Name, o.id, o.Size, content)
	// A unique-index race, lost acknowledgement or prior winner all require
	// the same evidence. Never substitute this attempt's temporary object.
	if err == nil {
		n, countErr := result.RowsAffected()
		promoted = countErr == nil && n == 1
	} else if ctx.Err() != nil {
		return execution.Unknown
	}

	// A live send can refuse to release a winner after access is revoked.
	// Recovery Lookup still needs positive evidence to resolve an attempt.
	if _, err := a.winner(ctx, e, digest); err != nil {
		if errors.Is(err, ErrDenied) {
			return execution.Refused
		}

		return execution.Unknown
	}

	return execution.Confirmed
}

func (a *Artifact) find(ctx context.Context, key string, ref uuid.UUID) (object, error) {
	var (
		o       object
		content []byte
	)
	query := `SELECT attempt,object_id,delivery_key,request_digest,reference,size_bytes,content_digest
		FROM execution_artifacts WHERE tenant=$1 AND destination=$2 AND media_type=$4 AND state='winner' AND `
	var param any = key
	if key != "" {
		query += "delivery_key=$3"
	} else {
		query += "reference=$3"
		param = ref
	}
	err := a.db.QueryRowContext(ctx, query, a.cfg.Tenant, a.cfg.Name, param, a.mediaType).
		Scan(&o.attempt, &o.id, &o.key, &o.request, &o.ID, &o.Size, &content)
	if errors.Is(err, sql.ErrNoRows) {
		return object{}, execution.ErrNotFound
	}
	if err != nil {
		return object{}, ErrUnavailable
	}
	o.MediaType = a.mediaType
	o.SHA256 = hex.EncodeToString(content)

	return o, nil
}

// Verify the whole bounded object before releasing any bytes to a caller.
func (a *Artifact) read(ctx context.Context, o object) ([]byte, error) {
	if o.Size < 1 || o.Size > a.maxBytes || ctx.Err() != nil {
		return nil, ErrUnavailable
	}
	f, err := a.root.Open(o.name())
	if err != nil {
		return nil, ErrUnavailable
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, o.Size+1))
	if err != nil || int64(len(data)) != o.Size || ctx.Err() != nil {
		return nil, ErrUnavailable
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != o.SHA256 {
		return nil, ErrUnavailable
	}

	return data, nil
}

func (a *Artifact) winner(ctx context.Context, e actions.Effect, digest []byte) (Reference, error) {
	o, err := a.find(ctx, e.Key, uuid.Nil)
	if err != nil {
		return Reference{}, err
	}
	if !bytes.Equal(digest, o.request) {
		return Reference{}, ErrDenied
	}
	access := a.access(Inspect, e)
	access.File = o.Reference
	if err := a.check(ctx, access); err != nil {
		return Reference{}, err
	}
	if _, err := a.read(ctx, o); err != nil {
		return Reference{}, err
	}

	return o.Reference, nil
}

type limitedUpload struct {
	done      func() error
	file      *os.File
	hash      hash.Hash
	remaining int64
	err       error
}

func (u *limitedUpload) Write(p []byte) (int, error) {
	if u.err != nil {
		return 0, u.err
	}
	if int64(len(p)) > u.remaining {
		u.err = ErrDenied

		return 0, u.err
	}
	if u.done() != nil {
		u.err = ErrUnavailable

		return 0, u.err
	}
	n, err := u.file.Write(p)
	if err != nil || n != len(p) {
		u.err = ErrUnavailable

		return n, u.err
	}
	u.remaining -= int64(n)
	_, _ = u.hash.Write(p)

	return n, nil
}

// Lock the live reservation only across exclusive creation. After open, a
// collector can safely unlink the file even if the renderer is still writing.
func (a *Artifact) create(ctx context.Context, o *object) (*os.File, error) {
	conn, err := a.db.Conn(ctx)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer conn.Close()
	// pgx applies ctx to BEGIN, COMMIT and ROLLBACK. Cancellation between
	// statements cannot trigger an asynchronous rollback during OpenFile.
	var f *os.File
	err = conn.Raw(func(raw any) error {
		pg, ok := raw.(*stdlib.Conn)
		if !ok {
			return ErrUnavailable
		}

		return pgx.BeginFunc(ctx, pg.Conn(), func(tx pgx.Tx) error {
			var id uuid.UUID
			err := tx.QueryRow(ctx, `SELECT object_id FROM execution_artifacts
				WHERE tenant=$1 AND destination=$2 AND object_id=$3 AND attempt=$4
					AND state='temporary' AND expires_at>clock_timestamp() FOR UPDATE`,
				a.cfg.Tenant, a.cfg.Name, o.id, o.attempt).Scan(&id)
			if err != nil || ctx.Err() != nil {
				return ErrUnavailable
			}
			f, err = a.root.OpenFile(o.name(), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)

			return err
		})
	})
	if err != nil || ctx.Err() != nil {
		if f != nil {
			_ = f.Close()
			// Only this attempt can promote the new file and it never will.
			_ = a.root.Remove(o.name())
		}

		return nil, ErrUnavailable
	}

	return f, nil
}

func (a *Artifact) upload(ctx context.Context, e actions.Effect, o *object) error {
	f, err := a.create(ctx, o)
	if err != nil {
		return ErrUnavailable
	}
	u := &limitedUpload{done: ctx.Err, file: f, hash: sha256.New(), remaining: a.maxBytes}
	if ctx.Err() != nil {
		_ = f.Close()

		return ErrUnavailable
	}
	err = a.render(ctx, e, u)
	if err != nil || u.err != nil || f.Sync() != nil {
		_ = f.Close()
		if errors.Is(err, ErrDenied) || errors.Is(u.err, ErrDenied) {
			return ErrDenied
		}

		return ErrUnavailable
	}
	if f.Close() != nil {
		return ErrUnavailable
	}
	if err := a.syncBucket(); err != nil {
		return err
	}
	o.Size = a.maxBytes - u.remaining
	o.SHA256 = hex.EncodeToString(u.hash.Sum(nil))
	_, err = a.read(ctx, *o)

	return err
}

func (a *Artifact) syncBucket() error {
	dir, err := a.root.Open(".")
	if err != nil {
		return ErrUnavailable
	}
	defer dir.Close()
	if dir.Sync() != nil {
		return ErrUnavailable
	}

	return nil
}

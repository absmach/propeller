package execution

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	MaxEventBytes = 1 << 20
	MaxCandidates = 128
	MaxBatch      = 64
	MaxAttempts   = 5 // per stage, including the first lease
	MaxLease      = 2 * time.Hour
)

var (
	ErrReceiptConflict = errors.New("event identity reused with different content or origin")
	ErrStopped         = errors.New("execution claims stopped")
	// ErrHeld is a temporary admission fence. No invocation or effect may start.
	ErrHeld = fmt.Errorf("%w: temporarily held", ErrInactive)
)

type RunState string

const (
	Queued    RunState = "queued"
	Running   RunState = "running"
	Applying  RunState = "applying"
	Succeeded RunState = "succeeded"
	Retryable RunState = "retryable"
	Failed    RunState = "failed"
	Canceled  RunState = "canceled"
	Uncertain RunState = "uncertain"
)

type Stage string

const (
	Compute Stage = "compute"
	Apply   Stage = "apply"
)

// Input comes from an authenticated adapter. Payload is the exact event object,
// independent of the trusted metadata. Do not include resolved credentials.
type Input struct {
	Tenant    string
	Source    Source
	EventID   string
	Actor     string
	EventTime time.Time
	TraceID   string
	Payload   jsontext.Value `json:"-"`
}

type Receipt struct {
	ID        uuid.UUID
	Duplicate bool
	Runs      []RunID
}

type RunID struct {
	Tenant string
	ID     uuid.UUID
}

type Token struct {
	RunID

	Generation int64
	AttemptID  uuid.UUID
}

type Claim struct {
	Token

	Stage      Stage
	LeaseUntil time.Time
}

// Assignment must be reconstructed from the authenticated worker and reply.
type Assignment struct {
	WorkerID string
	TaskID   string
	Digest   string
}

type ActionState string

const (
	ActionPending   ActionState = "pending"
	ActionSending   ActionState = "sending"
	ActionConfirmed ActionState = "confirmed"
	ActionFailed    ActionState = "failed"
	ActionCanceled  ActionState = "canceled"
	ActionUncertain ActionState = "uncertain"
)

type PendingAction struct {
	Action

	Key   uuid.UUID
	State ActionState
}

// Run contains internal metadata. Never expose it directly to an API client.
type Run struct {
	RunID

	ReceiptID                     uuid.UUID
	EventID                       string
	TraceID                       string
	Actor                         string
	Principal                     string
	TriggerID                     string
	Revision                      int64
	FunctionVersion               string
	Digest                        string
	TaskID                        string
	State                         RunState
	Generation                    int64
	Reason                        string
	CreatedAt                     time.Time
	DueAt, LeaseUntil, FinishedAt *time.Time
	Action                        *PendingAction
}

// Work is private to the current attempt or a restricted reconciliation read.
type Work struct {
	Run

	Input     Input          `json:"-"`
	Arguments []Argument     `json:"-"`
	Result    jsontext.Value `json:"-"`
}

type Attempt struct {
	Claim

	WorkerID                 string
	StartedAt                time.Time
	DispatchedAt, FinishedAt *time.Time
	Outcome                  string
}

type Cursor struct {
	CreatedAt time.Time
	ID        uuid.UUID
}

type History struct {
	Before      *Cursor
	From, Until time.Time
	TriggerID   string
	State       RunState
	Limit       int
}

// Failure is a closed set of safe reason codes. Never store provider errors.
type Failure string

const (
	Unavailable   Failure = "unavailable"
	WorkerTimeout Failure = "worker_timeout"
	Denied        Failure = "denied"
	InvalidResult Failure = "invalid_result"
	Rejected      Failure = "rejected"
)

type Delivery string

const (
	Confirmed Delivery = "confirmed"
	NotSent   Delivery = "not_sent"
	Refused   Delivery = "refused"
	Unknown   Delivery = "unknown"
)

// Acceptor commits before returning success. Use AcceptInTx for adapters
// that also persist offsets or schedule progress in the same transaction.
type Acceptor interface {
	Accept(ctx context.Context, in Input, candidates []string) (Receipt, error)
}

type WorkQueue interface {
	Claim(ctx context.Context, tenant string, limit int, ttl time.Duration) ([]Claim, error)
	StopClaims()
	ReapExpired(ctx context.Context, tenant string, limit int) (int64, error)
	Work(ctx context.Context, tok Token) (Work, error)
	Release(ctx context.Context, tok Token, worker Assignment, reservedKey uuid.UUID) error
	FailAdmission(ctx context.Context, tok Token, worker Assignment, reservedKey uuid.UUID) error
	Fail(ctx context.Context, tok Token, worker Assignment, why Failure) error
}

type InvocationStore interface {
	Assign(ctx context.Context, tok Token, worker Assignment) error
	CheckAssignment(ctx context.Context, tok Token, workerID string) error
	Complete(ctx context.Context, tok Token, worker Assignment, result jsontext.Value) error
}

type ActionStore interface {
	UncertainWork(ctx context.Context, id RunID, generation int64, key uuid.UUID) (Work, error)
	BeginAction(ctx context.Context, tok Token, key uuid.UUID) error
	FinishAction(ctx context.Context, tok Token, key uuid.UUID, delivery Delivery) error
	Reconcile(ctx context.Context, id RunID, generation int64, key uuid.UUID, evidence Delivery) error
}

type RunStore interface {
	Cancel(ctx context.Context, id RunID, generation int64) error
	Retry(ctx context.Context, id RunID, generation int64) error
	Get(ctx context.Context, id RunID) (Run, error)
	List(ctx context.Context, tenant string, h History) ([]Run, error)
	Attempts(ctx context.Context, id RunID, after int64, limit int) ([]Attempt, error)
}

// Store combines the storage contracts for sources, dispatch, effects and operators.
type Store interface {
	Acceptor
	WorkQueue
	InvocationStore
	ActionStore
	RunStore

	Cleanup(ctx context.Context, tenant string, limit int) (int64, error)
}

type PostgresStore struct {
	db      *sql.DB
	gate    sync.RWMutex
	stopped bool
}

var _ Store = (*PostgresStore)(nil)

func NewPostgresStore(db *sql.DB) (*PostgresStore, error) {
	if db == nil {
		return nil, ErrInvalid
	}

	return &PostgresStore{db: db}, nil
}

// transact never runs caller callbacks or remote checks under database locks.
func (s *PostgresStore) transact(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}

	return tx.Commit()
}

func validBatch(tenant string, limit int) bool {
	return identifier.MatchString(tenant) && limit > 0 && limit <= MaxBatch
}

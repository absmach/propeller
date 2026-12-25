// Package operations contains the private execution API's wire types. Keep
// read models independent of Work, Approval and other privileged structures.
package operations

import (
	"time"

	"github.com/absmach/propeller/pkg/execution"
	"github.com/google/uuid"
)

const MaxPage = execution.MaxBatch - 1

type Registration struct {
	Generation *int64             `json:"generation"`
	Snapshot   execution.Snapshot `json:"snapshot"`
}

type Command struct {
	Generation *int64 `json:"generation"`
	Revision   int64  `json:"revision,omitzero"`
}

type Acknowledgement struct {
	Generation int64  `json:"generation"`
	Warning    string `json:"warning,omitempty"`
}

type SourceState struct {
	DesiredRevision int64  `json:"desiredRevision"`
	ActiveRevision  int64  `json:"activeRevision"`
	Failure         string `json:"failure,omitempty"`
}

type TriggerStatus struct {
	Registry *execution.Status `json:"registry,omitempty"`
	Upstream *SourceState      `json:"upstream,omitempty"`
}

type Version struct {
	ID               string `json:"id"`
	Digest           string `json:"digest"`
	Registered       bool   `json:"registered"`
	ManifestMismatch bool   `json:"manifestMismatch,omitempty"`
	Verified         bool   `json:"verified"`
	ActiveRevision   int64  `json:"activeRevision"`
}

type Filter struct {
	From, Until time.Time
	Trigger     string
	Status      execution.RunState
	Cursor      string
	Limit       int
}

type Page struct {
	Runs []Run  `json:"runs"`
	Next string `json:"next,omitempty"`
}

type Run struct {
	ID              uuid.UUID          `json:"id"`
	ReceiptID       uuid.UUID          `json:"receiptId"`
	EventID         string             `json:"eventId"`
	TraceID         string             `json:"traceId,omitempty"`
	Trigger         string             `json:"trigger"`
	Revision        int64              `json:"revision"`
	FunctionVersion string             `json:"functionVersion"`
	Digest          string             `json:"digest"`
	Generation      int64              `json:"generation"`
	Status          execution.RunState `json:"status"`
	Error           string             `json:"error,omitempty"`
	CreatedAt       time.Time          `json:"createdAt"`
	DueAt           *time.Time         `json:"dueAt,omitempty"`
	FinishedAt      *time.Time         `json:"finishedAt,omitempty"`
	Action          *Action            `json:"action,omitempty"`
}

type Action struct {
	ID     uuid.UUID             `json:"id"`
	Status execution.ActionState `json:"status"`
}

type Attempt struct {
	ID           uuid.UUID       `json:"id"`
	Generation   int64           `json:"generation"`
	Stage        execution.Stage `json:"stage"`
	StartedAt    time.Time       `json:"startedAt"`
	DispatchedAt *time.Time      `json:"dispatchedAt,omitempty"`
	LeaseUntil   time.Time       `json:"leaseUntil"`
	FinishedAt   *time.Time      `json:"finishedAt,omitempty"`
	Outcome      string          `json:"outcome,omitempty"`
}

type History struct {
	Run       Run       `json:"run"`
	Attempts  []Attempt `json:"attempts"`
	NextAfter int64     `json:"nextAfter,omitzero"`
}

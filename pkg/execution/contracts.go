// Package execution defines reviewed component bindings for opt-in event execution.
package execution

import (
	"context"
	"encoding/json/jsontext"
	"errors"
)

var (
	ErrInvalid    = errors.New("invalid execution contract")
	ErrUnapproved = errors.New("execution binding not approved")
	ErrNotReady   = errors.New("deployment not ready")
	ErrMismatch   = errors.New("deployment does not match reviewed function")
	ErrConflict   = errors.New("stale generation, immutable version or invalid transition")
	ErrNotFound   = errors.New("execution binding not found")
	ErrInactive   = errors.New("trigger not active")
)

// ValueType names a WIT scalar. WAVE encoding belongs to the dispatch adapter.
type ValueType string

const (
	F64    ValueType = "f64"
	Bool   ValueType = "bool"
	String ValueType = "string"
)

type Parameter struct {
	Name   string    `json:"name"`
	Type   ValueType `json:"type"`
	Secret bool      `json:"secret,omitempty"`
}

type Limits struct {
	DeadlineMS    int64 `json:"deadlineMs"`
	HostCallMS    int64 `json:"hostCallMs"`
	MemoryBytes   int64 `json:"memoryBytes"`
	TableElements int64 `json:"tableElements"`
	Instances     int64 `json:"instances"`
	InputBytes    int64 `json:"inputBytes"`
	ResultBytes   int64 `json:"resultBytes"`
}

// FunctionVersion is immutable within a tenant. Inputs are in export order.
type FunctionVersion struct {
	ID               string      `json:"id"`
	Digest           string      `json:"digest"`
	Export           string      `json:"export"`
	InterfaceVersion string      `json:"interfaceVersion"`
	Inputs           []Parameter `json:"inputs"`
	Result           ValueType   `json:"result"`
	AllowedImports   []string    `json:"allowedImports"`
	Pool             string      `json:"pool"`
	Limits           Limits      `json:"limits"`
}

type Key struct {
	Tenant    string `json:"tenant"`
	TriggerID string `json:"triggerId"`
}

type Source struct {
	Type    string `json:"type"`
	Binding string `json:"binding"`
	Channel string `json:"channel,omitempty"`
}

// Mapping selects exactly one input source. A reference is an opaque grant ID.
type Mapping struct {
	From      string         `json:"from,omitempty"`
	Value     jsontext.Value `json:"value,omitzero"`
	SecretRef string         `json:"secretRef,omitempty"`
}

type Action struct {
	ActionTemplate string `json:"actionTemplate"`
	OutputID       string `json:"outputId"`
}

type Trigger struct {
	Key

	Revision        int64                     `json:"revision"`
	Source          Source                    `json:"source"`
	Filter          map[string]jsontext.Value `json:"filter,omitempty"`
	FunctionVersion string                    `json:"functionVersion"`
	Inputs          map[string]Mapping        `json:"inputs"`
	RunAs           string                    `json:"runAs"`
	OnTrue          *Action                   `json:"onTrue,omitempty"`
}

// Snapshot pins a binding and its reviewed code. TaskID is the replaceable
// deployment reference (task.Task.ID), never the identity of the code.
type Snapshot struct {
	Function FunctionVersion `json:"function"`
	TaskID   string          `json:"taskId"`
	Trigger  Trigger         `json:"trigger"`
}

// Approval comes from trusted deployment configuration, never the trigger or
// source event. Grants apply only to this key, principal, source and function.
type Approval struct {
	Key

	Function FunctionVersion
	TaskID   string
	RunAs    string
	Source   Source
	Fields   map[string]ValueType // event.<field> -> type
	Secrets  map[string]string    // parameter -> approved secret reference
	Actions  []Action             // exact template and output pairs
}

type Catalog interface {
	Lookup(ctx context.Context, key Key, version string) (Approval, error)
}

// Readiness must check the actual loaded bytes, signature, imports and limits
// on an authenticated worker. A successful check must also return its observations.
type Readiness interface {
	Check(ctx context.Context, tenant, taskID string, function FunctionVersion) (Confirmation, error)
}

type Confirmation struct {
	Ready            bool
	TaskID           string
	Digest           string
	Export           string
	InterfaceVersion string
	Pool             string
}

type Lifecycle string

const (
	Draft   Lifecycle = "draft"
	Active  Lifecycle = "active"
	Paused  Lifecycle = "paused"
	Retired Lifecycle = "retired"
)

type Activation string

const (
	ActivationDraft   Activation = "draft"
	ActivationPending Activation = "pending"
	ActivationFailed  Activation = "failed"
	ActivationReady   Activation = "ready"
)

// Status separates publication from operational state. Zero indicates there
// has been no successful activation. Generation is the compare-and-swap token.
type Status struct {
	Generation      int64      `json:"generation"`
	LatestRevision  int64      `json:"latestRevision"`
	DesiredRevision int64      `json:"desiredRevision"`
	ActiveRevision  int64      `json:"activeRevision"`
	Lifecycle       Lifecycle  `json:"lifecycle"`
	Activation      Activation `json:"activation"`
	Failure         string     `json:"failure,omitempty"`
}

type Registry interface {
	Save(ctx context.Context, key Key, expectedGeneration int64, candidate Snapshot) (Status, error)
	Activate(ctx context.Context, key Key, expectedGeneration, revision int64) (Status, error)
	SetLifecycle(ctx context.Context, key Key, expectedGeneration int64, state Lifecycle) (Status, error)
	Status(ctx context.Context, key Key) (Status, error)
	Active(ctx context.Context, key Key) (Snapshot, error)
	Pinned(ctx context.Context, key Key, revision int64) (Snapshot, error)
}

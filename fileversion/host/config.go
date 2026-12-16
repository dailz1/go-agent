// Package host is the agent-facing half of the file-versioning satellite:
// it owns the session store's process ownership, the managed run, the
// frozen tool registrations, the approvals and the model-facing tools.
//
// The kernel is used as it is: this package supplies the agent, the
// provider and the tools, and it never changes the kernel's contracts.
package host

import (
	"context"
	"encoding/json"
	"time"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/store"
	"github.com/dailz1/go-agent/tool"
)

// DurableStore is the conversation backend of a managed session. It is the
// kernel's store plus the exact-record durability confirmation the
// recovery lane needs.
type DurableStore interface {
	store.Store

	// SyncThreadRecord confirms that one exact record is durable in the
	// thread, so a caller can tell that the kernel proposed those bytes
	// from that those bytes landed.
	SyncThreadRecord(ctx context.Context, thread string, rec store.Record) error
}

// StoreConfig describes the session store one session borrows.
type StoreConfig struct {
	// Namespace is the stable namespace this store owns. It identifies a
	// registered physical store directory, not a path to reopen.
	Namespace string

	// OwnershipRoot is the path the ownership lease is taken on. The
	// lease is taken before the store is opened.
	OwnershipRoot string

	// Open opens the store. It runs after the ownership lease has been
	// acquired, never before.
	Open func(ctx context.Context) (DurableStore, error)
}

// OwnedStore is one session store whose ownership lease this process
// holds. Sessions borrow it; the lease keeps a second host out.
type OwnedStore struct {
	// Namespace is the stable namespace of the owned store.
	Namespace string

	// OwnershipRoot is the path the ownership lease is taken on.
	OwnershipRoot string

	// Store is the opened durable store.
	Store DurableStore

	// lease is the exclusive lease of the store. It is taken before the
	// store is opened and released with the handle.
	lease *ownershipLease
}

// ProgramAdapter is the host's handle on one resident modeling program.
type ProgramAdapter interface {
	// ProgramID names the program this adapter drives.
	ProgramID() string
}

// Config configures one managed session.
type Config struct {
	// RepositoryPath is the version repository's directory.
	RepositoryPath string

	// RootRegistryPath is the file holding the central root
	// registrations.
	RootRegistryPath string

	// WorkspacePath is the managed physical workspace directory.
	WorkspacePath string

	// Project names the project ledger of the session. It is the control
	// project of the session store and the thread, and the uniqueness
	// check refuses a second project for the same pair.
	Project string

	// CopyID names the physical copy the session drives.
	CopyID string

	// ThreadID names the durable thread the session serves.
	ThreadID string

	// Store is the owned session store the session borrows.
	Store *OwnedStore

	// Provider is the model provider the managed agent uses.
	Provider llm.Provider

	// AgentOptions are the options the managed agent is built with. The
	// mandatory options are installed last and cannot be replaced
	// through managed execution.
	AgentOptions []agent.Option

	// Registrations are the tools the managed run may execute. The
	// frozen registrations of a run carry the policy that governs
	// their workspace access.
	Registrations []Registration

	// ProgramAdapters are the resident modeling programs this host
	// drives.
	ProgramAdapters []ProgramAdapter

	// Approval decides one tool call that asks for approval. A tool that
	// needs an approval and has no callback is refused.
	Approval func(info tool.ToolInfo, args json.RawMessage) bool

	// Preview receives the preview of one approval request before the
	// owner confirms it. The preview carries the edit list the round-start
	// scan captured and the paths of the call, all of them escaped.
	Preview func(Preview)

	// Writeback decides one concrete net write-back plan of an unknown
	// write set. It is the host's own channel: the kernel's approval
	// callback is never asked for it, and a plan without an approval of
	// its own is never imported.
	Writeback func(WritebackPlan) bool

	// ApprovalTTL is the life of one grant. Zero means the default of the
	// host.
	ApprovalTTL time.Duration

	// OperationTimeout bounds one managed operation.
	OperationTimeout time.Duration

	// ScanTimeout bounds one full scan of the workspace.
	ScanTimeout time.Duration

	// Capacity declares the arenas the reservations of a switch, a rollback
	// and a materialization allocate in: where the placeholders of the
	// workspace class and of the recovery space live and what budget they
	// hold. A config that names none gets two directories beside the
	// workspace with no budget of their own; the limits of every operation
	// still bound its writes.
	Capacity *fileversion.CapacityPlan
}

// RunRequest is one managed run's request. It carries no arbitrary
// agent.RunOption list, and it exposes no history-based or ephemeral entry
// point: a managed run always names a durable thread.
type RunRequest struct {
	// ThreadID names the durable thread. It must not be empty.
	ThreadID string

	// Input is the user's input for this run.
	Input string

	// HostRequestID identifies the request at the host side.
	HostRequestID string

	// MaxIterations caps the run's iterations; zero means the agent's
	// own default. A value below one keeps the agent's own default, the
	// way the kernel normalizes its own iteration budgets.
	MaxIterations int
}

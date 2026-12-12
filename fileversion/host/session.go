package host

// The managed session.
//
// A session borrows an owned session store and drives one physical
// workspace. The order of the startup is fixed: the session store's
// process ownership is held first, then the root registry lock, the copy
// locks in sorted copy order and the project lock. Under the project lock
// the registered physical root is verified and occupied, the storage core
// takes over, the ledger is folded in log order and the recovery runs in
// prerequisite order. Only then the executable agent is built.
//
// Every managed entry point is open to an explicit durable thread alone:
// an ephemeral run, a run without a thread and the two history-based
// kernel entries are all refused.

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/tool"
)

// startSession and buildAgent are the seams of the startup: a test
// observes that the recovery ran before the agent was built.
var (
	startSession = func(ctx context.Context, workspace *fileversion.Workspace) (fileversion.StartupReport, error) {
		return workspace.StartSession(ctx)
	}

	buildAgent = func(provider llm.Provider, registry *tool.Registry, options ...agent.Option) (*agent.Agent, error) {
		return agent.New(provider, registry, options...), nil
	}
)

// ledgerReader is the part of the version layer the session reads. The
// workspace is the implementation; the seam keeps the session testable
// without a repository.
type ledgerReader interface {
	// ReadLedger reads the folded state of the project ledger.
	ReadLedger(ctx context.Context) (fileversion.LedgerState, error)
}

// Session is one managed host session over a physical workspace.
type Session struct {
	// store is the owned session store the session borrows.
	store *OwnedStore

	// workspace is the version side of the session.
	workspace *fileversion.Workspace

	// ledger reads the folded state of the project ledger.
	ledger ledgerReader

	// managed is the executable agent. It is built after the startup
	// recovery and never before.
	managed *agent.Agent

	// approval is the callback of the owner that decides one tool call
	// that asks for approval.
	approval func(info tool.ToolInfo, args json.RawMessage) bool

	// preview receives the preview of one approval request before the
	// owner confirms it. The preview carries the edit list the
	// round-start scan captured and the paths of the call, escaped.
	preview func(Preview)

	// writeback decides one concrete net write-back plan of an unknown
	// write set. It is the host's own channel: the kernel's approval
	// callback is never asked for it.
	writeback func(WritebackPlan) bool

	// approvalTTL is the life of one grant.
	approvalTTL time.Duration

	// registrations are the frozen registrations the session serves. The
	// approval layer finds the registration of a call in them.
	registrations []Registration

	// holderID names the holder of the seat of this session. A successor
	// that takes a duty over holds a different one.
	holderID string

	// scanTimeout bounds one full scan of the workspace.
	scanTimeout time.Duration

	// current is the run that owns the session right now. The kernel
	// serializes the runs of one thread, so at most one run is live.
	current *Run

	// registration is the durable identity of the physical root.
	registration fileversion.Registration

	project string
	thread  string
	copyID  string

	// projectMu serializes the calls of the host into the version layer.
	// The workspace of the session refuses a second project lock instead
	// of waiting for it, so the host never runs two of its own calls at
	// the same time.
	projectMu sync.Mutex

	// mu guards the fields below.
	mu     sync.Mutex
	closed bool
	work   int
}

// Open opens one managed session.
//
// The ownership of the session store is held first: the lease is
// re-checked against the identity it was taken on, and a store this
// process does not own is refused. Then the root registry lock, the copy
// locks in sorted copy order and the project lock are taken. Under the
// project lock the registered physical root is verified and occupied, the
// storage core takes over, the ledger is folded in log order and the
// recovery runs in prerequisite order. Only then the executable agent is
// built.
//
// The session borrows the owned store: the store keeps the lease and the
// handle, and closing the session closes the workspace.
func Open(ctx context.Context, cfg Config) (*Session, error) {
	if cfg.Store == nil {
		return nil, fmt.Errorf("fileversion/host: the session has no owned store: %w", ErrStoreNotOwned)
	}
	if err := cfg.Store.Verify(); err != nil {
		return nil, err
	}
	if cfg.Store.Store == nil {
		return nil, fmt.Errorf("fileversion/host: the owned store carries no store: %w", ErrInvalidConfig)
	}
	if cfg.Provider == nil {
		return nil, fmt.Errorf("fileversion/host: the session has no provider: %w", ErrInvalidConfig)
	}
	if cfg.Project == "" || cfg.ThreadID == "" {
		return nil, fmt.Errorf("fileversion/host: the session has no control project identity: %w", ErrInvalidConfig)
	}
	workspace, err := fileversion.OpenWorkspace(ctx, fileversion.WorkspaceConfig{
		RepositoryPath:   cfg.RepositoryPath,
		RootRegistryPath: cfg.RootRegistryPath,
		WorkspacePath:    cfg.WorkspacePath,
		Project:          cfg.Project,
		StoreNamespace:   cfg.Store.Namespace,
		ThreadID:         cfg.ThreadID,
	})
	if err != nil {
		return nil, err
	}
	report, err := startSession(ctx, workspace)
	if err != nil {
		_ = workspace.Close()
		return nil, err
	}
	if err := workspace.RegisterControlProject(ctx); err != nil {
		_ = workspace.Close()
		return nil, err
	}
	registry, err := buildRegistry(cfg.Registrations)
	if err != nil {
		_ = workspace.Close()
		return nil, err
	}
	holder, err := newHolderID()
	if err != nil {
		_ = workspace.Close()
		return nil, err
	}
	session := &Session{
		store:         cfg.Store,
		workspace:     workspace,
		ledger:        workspace,
		registration:  report.Registration,
		project:       cfg.Project,
		thread:        cfg.ThreadID,
		copyID:        cfg.CopyID,
		approval:      cfg.Approval,
		preview:       cfg.Preview,
		writeback:     cfg.Writeback,
		approvalTTL:   cfg.ApprovalTTL,
		registrations: slices.Clone(cfg.Registrations),
		holderID:      holder,
		scanTimeout:   cfg.ScanTimeout,
	}
	// The mandatory options are installed last: a managed execution
	// cannot replace them.
	options := append([]agent.Option{}, cfg.AgentOptions...)
	options = append(options,
		agent.WithStore(cfg.Store.Store),
		agent.WithToolExecutionHook(session.toolHook),
		agent.WithApprovalFn(session.approvalFn),
		agent.WithRoundContextProvider(session.roundContext),
		agent.WithRunExitFn(session.runExit),
	)
	managed, err := buildAgent(cfg.Provider, registry, options...)
	if err != nil {
		_ = workspace.Close()
		return nil, err
	}
	session.managed = managed
	return session, nil
}

// buildRegistry freezes the registrations of the session into the tool
// registry of the agent.
//
// A registration without a tool is refused: the agent would announce a
// tool it cannot execute.
func buildRegistry(registrations []Registration) (*tool.Registry, error) {
	registry := tool.NewRegistry()
	for _, registration := range registrations {
		if registration.Tool == nil {
			return nil, fmt.Errorf("fileversion/host: the registration %q has no tool: %w",
				registration.ID, ErrInvalidConfig)
		}
		if err := registry.Register(registration.Tool); err != nil {
			return nil, fmt.Errorf("fileversion/host: register the tool of %q: %w", registration.ID, err)
		}
	}
	return registry, nil
}

// requireExplicitThread refuses a managed entry point that does not name a
// durable thread.
//
// The managed session opens one explicit thread at a time. Run, RunStream
// and ResumeThread are open to an explicit thread alone: an ephemeral run
// and a run without a thread identifier are refused. The session has no
// history-based entry point at all, so the two history-based kernel
// entries are not reachable from here.
func requireExplicitThread(thread string) error {
	if strings.TrimSpace(thread) == "" {
		return fmt.Errorf("fileversion/host: the managed entry point names no durable thread: %w",
			fileversion.ErrExplicitThreadRequired)
	}
	return nil
}

// checkOpen refuses an operation on a closed session.
func (s *Session) checkOpen() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return fmt.Errorf("fileversion/host: the session is closed: %w", ErrSessionClosed)
	}
	return nil
}

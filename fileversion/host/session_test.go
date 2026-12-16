package host

// The tests of the managed session.
//
// The session is opened over a real repository, a real managed directory
// and a real session store, so the startup order and the refusals are
// observed on the real surface.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/llm"
)

// fakeLedger is a ledger that reports what a test needs.
type fakeLedger struct {
	state fileversion.LedgerState
}

// ReadLedger returns the state of the fake ledger.
func (f fakeLedger) ReadLedger(context.Context) (fileversion.LedgerState, error) {
	return f.state, nil
}

// TestOpenRecoversBeforeAgentExists checks that the executable agent is
// built only after the startup recovery ran.
func TestOpenRecoversBeforeAgentExists(t *testing.T) {
	f := newSessionFixture(t)
	owned := f.ownStore(t, f.store)
	var order []string
	restoreStart, restoreAgent := startSession, buildAgent
	t.Cleanup(func() { startSession, buildAgent = restoreStart, restoreAgent })
	startSession = func(ctx context.Context, workspace *fileversion.Workspace) (fileversion.StartupReport, error) {
		order = append(order, "recovery")
		return restoreStart(ctx, workspace)
	}
	buildAgent = func(provider llm.Provider, registry *Registry, options ...agent.Option) (*agent.Agent, error) {
		order = append(order, "agent")
		return restoreAgent(provider, registry, options...)
	}
	session, err := Open(t.Context(), f.config(owned))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = session.Close(t.Context()) })
	if len(order) != 2 || order[0] != "recovery" || order[1] != "agent" {
		t.Fatalf("the startup ran %v, want the recovery before the agent", order)
	}
}

// TestSessionRegistersOneControlProject checks that the session store and
// the thread get exactly one control project.
func TestSessionRegistersOneControlProject(t *testing.T) {
	f := newSessionFixture(t)
	owned := f.ownStore(t, f.store)
	session, err := Open(t.Context(), f.config(owned))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = session.Close(t.Context()) })
	registry, err := fileversion.OpenRootRegistry(f.registry)
	if err != nil {
		t.Fatalf("fileversion.OpenRootRegistry: %v", err)
	}
	project, ok := registry.CheckControlProject("ns-1", "th-1")
	if !ok {
		t.Fatal("the session store and the thread have no control project")
	}
	if project != "proj-1" {
		t.Fatalf("the control project is %q, want %q", project, "proj-1")
	}
	second := f.config(f.ownStore(t, f.storeTwo))
	second.Project = "proj-2"
	if _, err := Open(t.Context(), second); !errors.Is(err, fileversion.ErrControlProjectConflict) {
		t.Fatalf("the second control project returned %v, want ErrControlProjectConflict", err)
	}
}

// TestSessionRefusesAnUnownedStore checks that a session over a store
// whose ownership lease was lost is refused.
func TestSessionRefusesAnUnownedStore(t *testing.T) {
	f := newSessionFixture(t)
	owned := f.ownStore(t, f.store)
	lease := filepath.Join(f.store, ownershipLeaseName)
	replacement := filepath.Join(f.store, "replacement")
	if err := os.WriteFile(replacement, nil, 0o600); err != nil {
		t.Fatalf("write the replacement lease: %v", err)
	}
	if err := os.Rename(replacement, lease); err != nil {
		t.Fatalf("replace the ownership lease: %v", err)
	}
	if _, err := Open(t.Context(), f.config(owned)); !errors.Is(err, ErrStoreNotOwned) {
		t.Fatalf("the session over an unowned store returned %v, want ErrStoreNotOwned", err)
	}
}

// TestSessionRefusesEntriesWithoutAThread checks that the managed entry
// points are open to an explicit thread alone.
func TestSessionRefusesEntriesWithoutAThread(t *testing.T) {
	f := newSessionFixture(t)
	owned := f.ownStore(t, f.store)
	session, err := Open(t.Context(), f.config(owned))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = session.Close(t.Context()) })
	if _, err := session.NewRun(RunRequest{Input: "hello"}); !errors.Is(err, fileversion.ErrExplicitThreadRequired) {
		t.Fatalf("the run without a thread returned %v, want ErrExplicitThreadRequired", err)
	}
	if _, err := session.ResumeThread(t.Context(), " "); !errors.Is(err, fileversion.ErrExplicitThreadRequired) {
		t.Fatalf("the resume without a thread returned %v, want ErrExplicitThreadRequired", err)
	}
	if _, err := session.CancelAndRedirect(t.Context(), RedirectRequest{}); !errors.Is(err, fileversion.ErrExplicitThreadRequired) {
		t.Fatalf("the redirect without a thread returned %v, want ErrExplicitThreadRequired", err)
	}
	if _, err := session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello"}); err != nil {
		t.Fatalf("the run with a thread returned %v", err)
	}
}

// TestSessionRefusesUnwiredEntries checks that the entries whose
// machinery belongs to a later lane refuse instead of running half of a
// workflow.
func TestSessionRefusesUnwiredEntries(t *testing.T) {
	f := newSessionFixture(t)
	owned := f.ownStore(t, f.store)
	session, err := Open(t.Context(), f.config(owned))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = session.Close(t.Context()) })
	if _, err := session.ResumeThread(t.Context(), "th-1"); errors.Is(err, ErrNotWired) {
		t.Fatalf("the managed resume returned %v, want the wired entry point", err)
	}
	recovered, err := session.Recover(t.Context())
	if err != nil {
		t.Fatalf("the recovery returned %v, want the wired entry on a clean ledger", err)
	}
	if recovered.Blocking || len(recovered.Decisions) != 0 || len(recovered.Notices) != 0 {
		t.Fatalf("the recovery of a clean session reported %+v, want nothing outstanding", recovered)
	}
	if _, err := session.CancelAndRedirect(t.Context(), RedirectRequest{Thread: "th-1"}); !errors.Is(err, ErrRedirectSubject) {
		t.Fatalf("the redirect returned %v, want the wired entry refusing a thread without an open duty", err)
	}
	if _, err := session.ResolveStartConflict(t.Context(), ConflictDecision{
		Thread: "th-1", ConflictID: "conflict-none", Operation: "op-1",
	}); !errors.Is(err, fileversion.ErrNotFound) {
		t.Fatalf("the conflict decision returned %v, want the wired entry refusing an unknown conflict", err)
	}
	if _, err := session.WaitOperation(t.Context(), "op-1"); !errors.Is(err, ErrNotWired) {
		t.Fatalf("the wait returned %v, want ErrNotWired", err)
	}
}

// TestCloseRefusesWhileWorkPending checks that the session refuses to
// close while its own work or an obligation is outstanding.
func TestCloseRefusesWhileWorkPending(t *testing.T) {
	f := newSessionFixture(t)
	workspace, err := fileversion.OpenWorkspace(t.Context(), fileversion.WorkspaceConfig{
		RepositoryPath:   f.repo,
		RootRegistryPath: f.registry,
		WorkspacePath:    f.work,
		Project:          "proj-1",
		StoreNamespace:   "ns-1",
		ThreadID:         "th-1",
	})
	if err != nil {
		t.Fatalf("fileversion.OpenWorkspace: %v", err)
	}
	session := &Session{workspace: workspace, ledger: fakeLedger{}}
	session.work = 1
	err = session.Close(t.Context())
	if !errors.Is(err, fileversion.ErrPendingWork) {
		t.Fatalf("the close with owned work returned %v, want ErrPendingWork", err)
	}
	session.work = 0
	session.ledger = fakeLedger{state: fileversion.LedgerState{
		Obligations: []fileversion.ObligationSummary{{Obligation: "ob-1"}},
	}}
	err = session.Close(t.Context())
	if !errors.Is(err, fileversion.ErrPendingWork) {
		t.Fatalf("the close with an open obligation returned %v, want ErrPendingWork", err)
	}
	session.ledger = fakeLedger{}
	if err := session.Close(t.Context()); err != nil {
		t.Fatalf("the close without pending work returned %v", err)
	}
	if err := session.Close(t.Context()); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("the close of a closed session returned %v, want ErrSessionClosed", err)
	}
}

// TestStatusReportsTheLedger checks that the status of a session carries
// the ledger it read.
func TestStatusReportsTheLedger(t *testing.T) {
	f := newSessionFixture(t)
	owned := f.ownStore(t, f.store)
	session, err := Open(t.Context(), f.config(owned))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = session.Close(t.Context()) })
	status, err := session.Status(t.Context())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.Namespace != "ns-1" || status.Thread != "th-1" || status.Project != "proj-1" {
		t.Fatalf("the status is %q, %q, %q, want ns-1, th-1, proj-1",
			status.Namespace, status.Thread, status.Project)
	}
	if status.Copy != "copy-1" {
		t.Fatalf("the status names the copy %q, want copy-1", status.Copy)
	}
	if status.Registration.RegistrationID == "" {
		t.Fatal("the status carries no registration of the physical root")
	}
}

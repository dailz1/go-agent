package host

// The tests of the tool hook adapter of a managed run.
//
// The fixture is the real surface: a real repository, a real registered
// copy, a real bound thread and a real session store. The tool of the
// fixture writes through the write gate of its operation, so every live
// change goes through the write service of the version layer and the
// capture credits the change to the tool.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/tool"
)

// hookCounter counts the executions and the writes of the fixture.
type hookCounter struct {
	mu       sync.Mutex
	executes int
	writes   int
}

// executed reports how often the tool ran.
func (c *hookCounter) executed() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.executes
}

// written reports how often the tool changed a file.
func (c *hookCounter) written() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writes
}

// hookTool is the tool of the fixture.
//
// The tool writes through the write gate of the operation it was given,
// so the write service of the version layer is the only path its change
// takes.
type hookTool struct {
	name    string
	counter *hookCounter

	// soft reports that the tool fails with a soft error after its write.
	soft bool

	// undeclared reports that the tool writes without announcing that it
	// needs an approval.
	undeclared bool

	// cancel ends the round after the write of the tool. The kernel calls
	// the Post even when the execution context was cancelled.
	cancel context.CancelFunc

	// panicText reports that the tool answers with a text that only looks
	// like a panic.
	panicText bool
}

// Info announces the tool.
func (t *hookTool) Info() tool.ToolInfo {
	return tool.ToolInfo{
		Name:             t.name,
		Description:      "writes one path of the managed root",
		RequiresApproval: !t.undeclared,
	}
}

// Execute writes through the write gate of the operation.
func (t *hookTool) Execute(ctx context.Context, _ json.RawMessage) (*tool.ToolResult, error) {
	t.counter.mu.Lock()
	t.counter.executes++
	t.counter.mu.Unlock()
	op, err := OperationFromContext(ctx)
	if err != nil {
		return tool.NewErrorResult("the call ran without an operation: %v", err), nil
	}
	if op.Write == nil {
		return tool.NewErrorResult("the operation of the call carries no write gate"), nil
	}
	receipt, err := op.Write.Write(ctx, "a.txt", []byte("two"))
	if err != nil {
		return tool.NewErrorResult("the write of the call failed: %v", err), nil
	}
	if !receipt.Verified() {
		return tool.NewErrorResult("the write of the call was not verified: %s", receipt.Status), nil
	}
	t.counter.mu.Lock()
	t.counter.writes++
	t.counter.mu.Unlock()
	if t.cancel != nil {
		t.cancel()
	}
	if t.soft {
		return tool.NewErrorResult("the tool failed"), nil
	}
	if t.panicText {
		return tool.NewTextResult("tool \"writer\" panicked: boom"), nil
	}
	return tool.NewTextResult("done"), nil
}

// hookStopper proves that the writers of a call stopped.
//
// The proof carries the operation it belongs to, so the host can tell a
// proof of its own call from a proof of another one.
type hookStopper struct {
	counter *hookCounter

	mu    sync.Mutex
	asked []fileversion.OperationID

	// failing reports that the writers cannot be proven to have stopped.
	failing bool

	// receiptBlob is the content object the proof of a joined operation
	// names.
	receiptBlob string
}

// VerifyStop answers with the proof of the stop.
func (s *hookStopper) VerifyStop(_ context.Context, op fileversion.OperationID) (fileversion.StopProof, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = append(s.asked, op)
	if s.failing {
		return fileversion.StopProof{}, fmt.Errorf("the writers of %q did not stop", op)
	}
	proof := fileversion.StopProof{
		Stop: fileversion.StopEvidence{
			Method: "test", IssuerID: "host-hook-test", InstanceID: "test-1",
			ExecutionDomain: "test", ArmID: string(op), OperationID: op,
		},
		Disposition: fileversion.DispositionNeverStarted,
		SealID:      "seal-hook",
	}
	if s.counter.written() > 0 {
		proof.Disposition = fileversion.DispositionJoined
		proof.LastWriteOrdinal = uint64(s.counter.written())
		proof.ReceiptBlob = s.receiptBlob
	}
	return proof, nil
}

// askedOperations returns the operations the stop was asked about.
func (s *hookStopper) askedOperations() []fileversion.OperationID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]fileversion.OperationID(nil), s.asked...)
}

// hookFixture is a managed session with one registered writer.
type hookFixture struct {
	*sessionFixture

	// session is the managed session of the fixture.
	session *Session

	// provider answers the model calls of the fixture.
	provider *approvalProvider

	// tool is the registered writer of the fixture.
	tool *hookTool

	// stopper is the stopping capability of the policy.
	stopper *hookStopper

	// counter counts the executions and the writes of the fixture.
	counter *hookCounter
}

// newHookFixture builds the fixture of the tool hook.
func newHookFixture(t *testing.T) *hookFixture {
	t.Helper()
	counter := &hookCounter{}
	return newHookFixtureWith(t, &hookTool{name: "writer", counter: counter}, counter)
}

// newHookFixtureWith builds the fixture with the tool the caller names.
func newHookFixtureWith(t *testing.T, live *hookTool, counter *hookCounter) *hookFixture {
	t.Helper()
	f := newSessionFixture(t)
	owned := f.ownStore(t, f.store)
	stopper := &hookStopper{counter: counter, receiptBlob: qaBlobHash([]byte("two")).String()}
	policy := Policy{
		Access:         KnownTargets,
		Targets:        func(json.RawMessage) ([]string, error) { return []string{"a.txt"}, nil },
		MaxOutputBytes: 1024,
		Stopper:        stopper,
		Writes:         &fakeWriteGate{},
	}
	provider := &approvalProvider{name: "writer", args: json.RawMessage(`{"path":"a.txt"}`)}
	config := f.config(owned)
	config.Provider = provider
	config.Registrations = []Registration{{ID: "reg-hook", Tool: live, Policy: policy}}
	config.Approval = func(tool.ToolInfo, json.RawMessage) bool { return true }
	session, err := Open(t.Context(), config)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = session.Close(t.Context()) })
	handle, err := fileversion.Open(t.Context(), f.repo)
	if err != nil {
		t.Fatalf("fileversion.Open: %v", err)
	}
	t.Cleanup(func() { _ = handle.Close() })
	first := qaCommitNode(t, t.Context(), handle, "hook:node-1", fileversion.NodeRequest{
		NewLine: "main",
		Changes: []fileversion.Change{{Path: "a.txt", Src: fileversion.Source{Data: []byte("one")}}},
	})
	registry, err := fileversion.OpenRootRegistry(f.registry)
	if err != nil {
		t.Fatalf("fileversion.OpenRootRegistry: %v", err)
	}
	registration, ok := registry.LookupRoot(f.work)
	if !ok {
		t.Fatal("the managed directory is not registered")
	}
	qaAppend(t, t.Context(), handle, "hook:project", &fileversion.ProjectOpenAsk{
		Project: "proj-1", MetaProjectID: "meta-1", ShortRadix: 36, ShortWidth: 6,
	}, &fileversion.ProjectOpenOut{AtUTCns: 1})
	qaAppend(t, t.Context(), handle, "hook:copy", &fileversion.CopyRegisterAsk{
		Project: "proj-1", CopyID: "copy-1", Registration: &registration,
		ScopeHash: "scope-1", Visibility: "online",
		InitialV:      fileversion.VersionRef{LineID: first.Line, NodeID: first.ID},
		BaselineImage: fileversion.NodeImage{Kind: "existing", NodeID: first.ID},
	}, &fileversion.CopyRegisterOut{
		AtUTCns: 2, NewCopyCodes: []uint64{1}, Generation: 1, CopyCode: 1,
		Node: first.ID, Line: first.Line,
	})
	if err := registry.RegisterCopy(t.Context(), registration.RegistrationID, "copy-1"); err != nil {
		t.Fatalf("RegisterCopy: %v", err)
	}
	qaAppend(t, t.Context(), handle, "hook:bind", &fileversion.BindAsk{
		Project: "proj-1",
		Effect: fileversion.BindEffect{
			Reason: "register", CopyID: "copy-1", NewR: registration, NewGeneration: 1,
			NewV:   fileversion.VersionRef{LineID: first.Line, NodeID: first.ID},
			Thread: fileversion.ThreadRef{StoreNamespace: "ns-1", ThreadID: "th-1"},
			ExpectedAfter: fileversion.Expectation{
				CopyID: "copy-1", ExpectedLine: first.Line,
				ExpectedGeneration: 1, AnchorNode: first.ID,
			},
		},
	}, &fileversion.BindOut{AtUTCns: 3, Generation: 1})
	writeRunFile(t, f.work, "a.txt", "one")
	return &hookFixture{
		sessionFixture: f, session: session, provider: provider,
		tool: live, stopper: stopper, counter: counter,
	}
}

// copyNode returns the node the copy of the fixture shows.
func (f *hookFixture) copyNode(t *testing.T) fileversion.NodeID {
	t.Helper()
	state, err := f.session.ledger.ReadLedger(t.Context())
	if err != nil {
		t.Fatalf("ReadLedger: %v", err)
	}
	for _, copy := range state.Copies {
		if copy.CopyID == "copy-1" {
			return copy.Node
		}
	}
	t.Fatal("the copy of the fixture is not registered")
	return 0
}

// contentHash returns the content hash of one path of a committed node.
func (f *hookFixture) contentHash(t *testing.T, node fileversion.NodeID, path string) fileversion.Hash {
	t.Helper()
	handle, err := fileversion.Open(t.Context(), f.repo)
	if err != nil {
		t.Fatalf("fileversion.Open: %v", err)
	}
	defer handle.Close()
	entries, err := handle.Manifest(t.Context(), node)
	if err != nil {
		t.Fatalf("Manifest: %v", err)
	}
	for _, entry := range entries {
		if entry.Path == path {
			return entry.Entry.Hash
		}
	}
	return fileversion.Hash{}
}

// startRun starts the managed run of the fixture.
func (f *hookFixture) startRun(t *testing.T, ctx context.Context) *Run {
	t.Helper()
	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-hook"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	return run
}

// TestHookNeverReexecutesTool checks that the hook runs the tool exactly
// once.
//
// The kernel calls the tool itself and the adapter only admits the call:
// a hook that executed the tool itself would write the file twice, and
// the second write would carry the ordinal of a write nobody approved.
func TestHookNeverReexecutesTool(t *testing.T) {
	f := newHookFixture(t)
	run := f.startRun(t, t.Context())
	result, err := run.Run(t.Context())
	if err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	if result == nil {
		t.Fatal("the run produced no result")
	}
	if got := f.counter.executed(); got != 1 {
		t.Fatalf("the tool ran %d times, want exactly one", got)
	}
	if got := f.counter.written(); got != 1 {
		t.Fatalf("the tool wrote %d times, want exactly one", got)
	}
	// The capture settled and it credits the change to the tool: the
	// copy shows the written bytes.
	node := f.copyNode(t)
	if hash := f.contentHash(t, node, "a.txt"); hash != qaBlobHash([]byte("two")) {
		t.Fatalf("the copy shows %v, want the written bytes", hash)
	}
}

// TestPostReadsOnlyAfterStop checks that the live state of the targets is
// read only after the writers of the call stopped.
//
// The stop comes first: the capture settles only after the proof arrived.
// A stop that cannot be proven is a hard error, and the capture stays
// where it is: the live tree is never read without a proof.
func TestPostReadsOnlyAfterStop(t *testing.T) {
	f := newHookFixture(t)
	run := f.startRun(t, t.Context())
	if _, err := run.Run(t.Context()); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	asked := f.stopper.askedOperations()
	if len(asked) != 1 {
		t.Fatalf("the stop was asked %d times, want once", len(asked))
	}
	node := f.copyNode(t)
	if hash := f.contentHash(t, node, "a.txt"); hash != qaBlobHash([]byte("two")) {
		t.Fatalf("the copy shows %v, want the bytes the live read found", hash)
	}

	// A stop that is not confirmed ends the call and leaves the capture
	// where it is.
	other := newHookFixture(t)
	other.stopper.failing = true
	failed := other.startRun(t, t.Context())
	if _, err := failed.Run(t.Context()); err == nil {
		t.Fatal("the run succeeded without a confirmed stop")
	} else if !errors.Is(err, ErrStopUnconfirmed) {
		t.Fatalf("the run failed with %v, want the failure of the stop", err)
	}
	node = other.copyNode(t)
	if hash := other.contentHash(t, node, "a.txt"); hash != qaBlobHash([]byte("one")) {
		t.Fatalf("the copy shows %v, want the bytes of the state before the call", hash)
	}
}

// TestHookCancellationGapIsSealedNotReexecuted checks the cancellation
// gap of the kernel.
//
// The kernel calls the tool itself, and a Pre that ends the round never
// reaches the Post: a call that was admitted and then cancelled leaves a
// prepared record behind. The host side seals that record and it never
// executes the call.
func TestHookCancellationGapIsSealedNotReexecuted(t *testing.T) {
	f := newHookFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	restore := hookStep
	hookStep = func(step string) {
		if step == "pre" {
			cancel()
		}
	}
	t.Cleanup(func() { hookStep = restore })
	run := f.startRun(t, ctx)
	if _, err := run.Run(ctx); err == nil {
		t.Fatal("the cancelled run reported no failure")
	}
	if got := f.counter.executed(); got != 0 {
		t.Fatalf("the tool ran %d times, want none", got)
	}
	if got := f.counter.written(); got != 0 {
		t.Fatalf("the tool wrote %d times, want none", got)
	}
	if _, pending := run.PendingCapture(); pending {
		t.Fatal("the prepared record of the cancelled call was not sealed")
	}
	if asked := f.stopper.askedOperations(); len(asked) != 1 {
		t.Fatalf("the stop was asked %d times, want once", len(asked))
	}
	if _, err := run.WaitSaved(t.Context()); err != nil {
		t.Fatalf("the finishing work of the run failed: %v", err)
	}
}

// TestPostNeverReturnsRefusal checks that the Post keeps the shape of the
// result of the tool.
//
// A tool that fails with a soft error keeps its own error: the Post never
// turns the result of a tool into a refusal, and the capture still
// settles with the outcome of the call.
func TestPostNeverReturnsRefusal(t *testing.T) {
	f := newHookFixture(t)
	f.tool.soft = true
	run := f.startRun(t, t.Context())
	result, err := run.Run(t.Context())
	if err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	if !historyHas(result.History, "the tool failed") {
		t.Fatalf("the history does not carry the error of the tool: %v", result.History)
	}
	if got := f.counter.executed(); got != 1 {
		t.Fatalf("the tool ran %d times, want exactly one", got)
	}
	node := f.copyNode(t)
	if hash := f.contentHash(t, node, "a.txt"); hash != qaBlobHash([]byte("two")) {
		t.Fatalf("the copy shows %v, want the written bytes", hash)
	}
}

// TestSwitchPathAddsNoSecondCapture checks that the switch path adds no
// capture of its own.
//
// The switch operation owns its capture and its approval: the generic
// hook admits the call, hands the operation over and prepares nothing.
func TestSwitchPathAddsNoSecondCapture(t *testing.T) {
	f := newHookFixture(t)
	run := f.startRun(t, t.Context())
	run.MarkSwitchCall()
	if _, err := run.Run(t.Context()); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	if got := f.counter.executed(); got != 1 {
		t.Fatalf("the tool ran %d times, want exactly one", got)
	}
	if _, pending := run.PendingCapture(); pending {
		t.Fatal("the switch path prepared a capture of its own")
	}
	if asked := f.stopper.askedOperations(); len(asked) != 0 {
		t.Fatalf("the stop was asked %d times, want none", len(asked))
	}
	node := f.copyNode(t)
	if hash := f.contentHash(t, node, "a.txt"); hash != qaBlobHash([]byte("one")) {
		t.Fatalf("the copy shows %v, want the bytes of the state before the call", hash)
	}
}

// TestPreRefusesUndeclaredWriter checks the declaration check that the
// Pre owns.
//
// A registration that writes and does not announce that it needs an
// approval is refused before the call runs: the kernel would never ask,
// and the write would run unapproved.
func TestPreRefusesUndeclaredWriter(t *testing.T) {
	counter := &hookCounter{}
	undeclared := &hookTool{name: "writer", counter: counter, undeclared: true}
	f := newHookFixtureWith(t, undeclared, counter)
	run := f.startRun(t, t.Context())
	result, err := run.Run(t.Context())
	if err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	if got := counter.executed(); got != 0 {
		t.Fatalf("the undeclared writer ran %d times, want none", got)
	}
	if !historyHas(result.History, ErrInvalidPolicy.Error()) {
		t.Fatalf("the history does not carry the refusal: %v", result.History)
	}
}

// TestPostHardErrorLeavesPendingWork checks that a hard error of the Post
// leaves pending work.
//
// A stop that cannot be proven is a hard error, and the prepared record
// of the call is not lost: the finishing work of the run settles it, and
// the session refuses to close while it is outstanding.
func TestPostHardErrorLeavesPendingWork(t *testing.T) {
	f := newHookFixture(t)
	f.stopper.failing = true
	run := f.startRun(t, t.Context())
	if _, err := run.Run(t.Context()); err == nil {
		t.Fatal("the run succeeded without a confirmed stop")
	}
	handle, pending := run.PendingCapture()
	if !pending {
		t.Fatal("the prepared record of the failed call was dropped")
	}
	if handle.Operation == "" {
		t.Fatal("the pending record carries no operation")
	}
	// Nothing was silently settled: the copy still shows the state
	// before the call.
	node := f.copyNode(t)
	if hash := f.contentHash(t, node, "a.txt"); hash != qaBlobHash([]byte("one")) {
		t.Fatalf("the copy shows %v, want the bytes of the state before the call", hash)
	}
	// The session still owes the work of the record, and the Close names
	// the records it owes.
	err := f.session.Close(t.Context())
	if !errors.Is(err, fileversion.ErrPendingWork) {
		t.Fatalf("the close of the session returned %v, want ErrPendingWork", err)
	}
	if count, mentioned := owedRecordsOf(err); !mentioned || count != 1 {
		t.Fatalf("the close of the session returned %v, want the count of the records it owes", err)
	}
}

// TestPostSettlesTheCallCancelledAfterEntry checks that a call that was
// cancelled after it entered its execution still records its effect.
//
// The kernel calls the Post even when the execution context was
// cancelled: the stop and the capture run on a context that is not
// cancelled, so the change the tool made is captured.
func TestPostSettlesTheCallCancelledAfterEntry(t *testing.T) {
	f := newHookFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.tool.cancel = cancel
	run := f.startRun(t, ctx)
	_, _ = run.Run(ctx)
	if got := f.counter.executed(); got != 1 {
		t.Fatalf("the tool ran %d times, want exactly one", got)
	}
	if got := f.counter.written(); got != 1 {
		t.Fatalf("the tool wrote %d times, want exactly one", got)
	}
	// The capture settled: the copy shows the bytes the tool wrote.
	node := f.copyNode(t)
	if hash := f.contentHash(t, node, "a.txt"); hash != qaBlobHash([]byte("two")) {
		t.Fatalf("the copy shows %v, want the written bytes", hash)
	}
	if _, pending := run.PendingCapture(); pending {
		t.Fatal("the settled call still owes its prepared record")
	}
}

// TestAResultThatOnlyLooksLikeAPanicStaysASuccess checks that no panic is
// inferred from the text of a result.
//
// The kernel turns a panic into an error result, so the host reads the
// error of the call and never the text it carries.
func TestAResultThatOnlyLooksLikeAPanicStaysASuccess(t *testing.T) {
	call := agent.ToolHookCall{
		Phase:  agent.ToolHookPost,
		Result: tool.NewTextResult("tool \"writer\" panicked: boom"),
	}
	if got := outcomeOf(call, t.Context()); got != "completed" {
		t.Fatalf("the outcome of the call is %q, want %q", got, "completed")
	}
	call.Err = errors.New("the tool failed hard")
	if got := outcomeOf(call, t.Context()); got != "toolError" {
		t.Fatalf("the outcome of the failed call is %q, want %q", got, "toolError")
	}

	f := newHookFixture(t)
	f.tool.panicText = true
	run := f.startRun(t, t.Context())
	result, err := run.Run(t.Context())
	if err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	if !historyHas(result.History, "panicked") {
		t.Fatalf("the history does not carry the result of the tool: %v", result.History)
	}
	node := f.copyNode(t)
	if hash := f.contentHash(t, node, "a.txt"); hash != qaBlobHash([]byte("two")) {
		t.Fatalf("the copy shows %v, want the written bytes", hash)
	}
}

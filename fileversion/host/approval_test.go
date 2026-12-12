package host

// The tests of the approval layer of a managed run.
//
// The fixture is the real surface: a real repository, a real registered
// copy, a real bound thread and a real session store. The provider of the
// fixture asks for one tool call, so the kernel runs the approval callback
// and the Pre of the very same call.

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/tool"
)

// approvalTool is the tool the fixture registers.
type approvalTool struct {
	name string

	mu       sync.Mutex
	executed int
}

// Info announces the tool.
func (t *approvalTool) Info() tool.ToolInfo {
	return tool.ToolInfo{
		Name:             t.name,
		Description:      "writes one path of the managed root",
		RequiresApproval: true,
	}
}

// Execute records the execution.
func (t *approvalTool) Execute(context.Context, json.RawMessage) (*tool.ToolResult, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.executed++
	return tool.NewTextResult("done"), nil
}

// runs reports how often the tool ran.
func (t *approvalTool) runs() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.executed
}

// approvalProvider answers the model calls of the fixture.
//
// The first call may ask for a tool call and may wait for the gate of the
// test. Every later call answers with a text message.
type approvalProvider struct {
	// name is the tool the first call asks for.
	name string

	// args are the arguments of the tool call.
	args json.RawMessage

	// gate holds the first call until the test releases it.
	gate chan struct{}

	// released closes the gate exactly once.
	released sync.Once

	mu    sync.Mutex
	calls int
}

// Name names the provider.
func (p *approvalProvider) Name() string { return "host_approval_test" }

// Chat answers the call.
func (p *approvalProvider) Chat(ctx context.Context, _ []llm.Message, _ []tool.ToolInfo, _ ...llm.Option) (*llm.Message, *llm.Usage, error) {
	p.mu.Lock()
	p.calls++
	first := p.calls == 1
	p.mu.Unlock()
	if p.gate != nil {
		select {
		case <-p.gate:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	if first && p.args != nil {
		message := llm.AssistantToolCallMessage(&llm.ToolUseBlock{
			ID:    "call-1",
			Name:  p.name,
			Input: p.args,
		})
		return &message, &llm.Usage{}, nil
	}
	message := llm.AssistantMessage("done")
	return &message, &llm.Usage{}, nil
}

// ChatStream refuses to stream, so the agent asks Chat instead.
func (p *approvalProvider) ChatStream(context.Context, []llm.Message, []tool.ToolInfo, ...llm.Option) (iter.Seq2[llm.Chunk, error], error) {
	return nil, llm.ErrStreamingNotSupported
}

// release lets the first model call go.
func (p *approvalProvider) release() {
	if p.gate == nil {
		return
	}
	p.released.Do(func() { close(p.gate) })
}

// approvalFixture is a session with a registered writer and the channels
// of the owner.
type approvalFixture struct {
	*sessionFixture

	// session is the managed session of the fixture.
	session *Session

	// provider answers the model calls of the fixture.
	provider *approvalProvider

	// writer is the registered tool of the fixture.
	writer *approvalTool

	// registration is the frozen registration of the writer.
	registration Registration

	// node is the committed version the copy shows.
	node fileversion.NodeID

	// line is the line the copy shows.
	line fileversion.LineID

	// done is closed when the run of the fixture is over.
	done chan struct{}

	mu        sync.Mutex
	previews  []Preview
	approvals int
	writeback []WritebackPlan
}

// newApprovalFixture builds the fixture of the approval layer.
//
// The policy of the writer decides what the fixture registers: a
// known-target writer approves the path it names, an unknown write set
// approves the frozen scope of the operation.
func newApprovalFixture(t *testing.T, policy Policy, gate bool) *approvalFixture {
	t.Helper()
	f := newSessionFixture(t)
	owned := f.ownStore(t, f.store)
	fixture := &approvalFixture{
		sessionFixture: f,
		writer:         &approvalTool{name: "writer"},
	}
	provider := &approvalProvider{name: "writer", args: json.RawMessage(`{"path":"a.txt"}`)}
	if gate {
		provider.gate = make(chan struct{})
	}
	fixture.provider = provider
	fixture.registration = Registration{
		ID:          "reg-approval",
		Tool:        fixture.writer,
		Policy:      policy,
		Description: "writes one path of the managed root",
	}
	config := f.config(owned)
	config.Provider = provider
	config.Registrations = []Registration{fixture.registration}
	config.Approval = func(tool.ToolInfo, json.RawMessage) bool {
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		fixture.approvals++
		return true
	}
	config.Preview = func(preview Preview) {
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		fixture.previews = append(fixture.previews, preview)
	}
	session, err := Open(t.Context(), config)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = session.Close(t.Context()) })
	fixture.session = session

	handle, err := fileversion.Open(t.Context(), f.repo)
	if err != nil {
		t.Fatalf("fileversion.Open: %v", err)
	}
	t.Cleanup(func() { _ = handle.Close() })
	first := qaCommitNode(t, t.Context(), handle, "approval:node-1", fileversion.NodeRequest{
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
	qaAppend(t, t.Context(), handle, "approval:project", &fileversion.ProjectOpenAsk{
		Project: "proj-1", MetaProjectID: "meta-1", ShortRadix: 36, ShortWidth: 6,
	}, &fileversion.ProjectOpenOut{AtUTCns: 1})
	qaAppend(t, t.Context(), handle, "approval:copy", &fileversion.CopyRegisterAsk{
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
	qaAppend(t, t.Context(), handle, "approval:bind", &fileversion.BindAsk{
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
	fixture.node = first.ID
	fixture.line = first.Line
	return fixture
}

// lastPreview returns the preview the owner saw last.
func (f *approvalFixture) lastPreview(t *testing.T) Preview {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.previews) == 0 {
		t.Fatal("the owner saw no preview")
	}
	return f.previews[len(f.previews)-1]
}

// previewCount returns how many previews the owner saw.
func (f *approvalFixture) previewCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.previews)
}

// approvalCount returns how often the owner decided an approval.
func (f *approvalFixture) approvalCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.approvals
}

// startRun starts the managed run of the fixture and waits for its
// published opening.
//
// The provider of the fixture holds the first model call, so the run stays
// live while the test drives the approval layer.
func (f *approvalFixture) startRun(t *testing.T) *Run {
	t.Helper()
	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-1"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	done := make(chan struct{})
	f.done = done
	go func() {
		defer close(done)
		for range run.Stream(t.Context()) {
		}
	}()
	t.Cleanup(func() {
		f.provider.release()
		<-done
	})
	if _, err := run.WaitStart(t.Context()); err != nil {
		t.Fatalf("WaitStart: %v", err)
	}
	return run
}

// moveGeneration moves the copy of the fixture to another line, so the
// generation of the copy changes.
func (f *approvalFixture) moveGeneration(t *testing.T) {
	t.Helper()
	handle, err := fileversion.Open(t.Context(), f.repo)
	if err != nil {
		t.Fatalf("fileversion.Open: %v", err)
	}
	defer handle.Close()
	other := qaCommitNode(t, t.Context(), handle, "approval:node-2", fileversion.NodeRequest{
		NewLine: "other", Parent: f.node,
		Changes: []fileversion.Change{{Path: "a.txt", Src: fileversion.Source{Data: []byte("three")}}},
	})
	registry, err := fileversion.OpenRootRegistry(f.registry)
	if err != nil {
		t.Fatalf("fileversion.OpenRootRegistry: %v", err)
	}
	registration, ok := registry.LookupRoot(f.work)
	if !ok {
		t.Fatal("the managed directory is not registered")
	}
	if _, err := f.session.workspace.TransferBinding(t.Context(), fileversion.BindingTransfer{
		Project: "proj-1", CopyID: "copy-1",
		Thread:       fileversion.ThreadRef{StoreNamespace: "ns-1", ThreadID: "th-1"},
		Cause:        fileversion.BindCauseLineSwitch,
		Expectation:  fileversion.Expectation{CopyID: "copy-1", ExpectedLine: f.line, ExpectedGeneration: 1},
		Registration: registration,
		Version:      fileversion.VersionRef{LineID: other.Line, NodeID: other.ID},
		Operation:    "approval:bind:switch",
	}); err != nil {
		t.Fatalf("TransferBinding: %v", err)
	}
}

// writerCall returns the hook call of the writer.
func writerCall(args json.RawMessage) agent.ToolHookCall {
	return agent.ToolHookCall{
		Phase:  agent.ToolHookPre,
		CallID: "call-1",
		Name:   "writer",
		Args:   args,
	}
}

// TestGrantIsOneUseAndBoundToCall checks that a grant is consumed once and
// only by the call it was taken for.
//
// The grant of one approval is one use: the Pre that follows consumes it,
// and a second Pre finds nothing. A call whose arguments differ by one
// byte is refused, and the unused grant dies with it.
func TestGrantIsOneUseAndBoundToCall(t *testing.T) {
	f := newApprovalFixture(t, knownTargetsPolicy("a.txt"), true)
	run := f.startRun(t)
	args := json.RawMessage(`{"path":"a.txt"}`)
	if !run.Approval(tool.ToolInfo{Name: "writer", RequiresApproval: true}, args) {
		t.Fatal("the owner refused the approval")
	}
	operation := &Operation{Registration: f.registration}
	consumed, err := run.ConsumeGrant(t.Context(), writerCall(args), operation)
	if err != nil {
		t.Fatalf("ConsumeGrant: %v", err)
	}
	if consumed.Call.CallID != "call-1" {
		t.Fatalf("the consumed grant carries the call %q, want %q", consumed.Call.CallID, "call-1")
	}
	if consumed.Call.DispatchOrdinal == 0 {
		t.Fatal("the consumed grant carries no ordinal")
	}
	if consumed.Grant.GrantID == "" {
		t.Fatal("the consumed grant carries no identity")
	}
	if consumed.Grant.Request != consumed.Call.Request {
		t.Fatal("the consumed grant belongs to another attempt than the call")
	}

	// The grant is one use: a second Pre finds nothing.
	if _, err := run.ConsumeGrant(t.Context(), writerCall(args), operation); !errors.Is(err, ErrGrantMissing) {
		t.Fatalf("the second Pre returned %v, want ErrGrantMissing", err)
	}

	// The copied arguments are compared byte for byte.
	if !run.Approval(tool.ToolInfo{Name: "writer", RequiresApproval: true}, args) {
		t.Fatal("the owner refused the second approval")
	}
	other := json.RawMessage(`{"path":"a.txt "}`)
	if _, err := run.ConsumeGrant(t.Context(), writerCall(other), operation); !errors.Is(err, ErrGrantMismatch) {
		t.Fatalf("the call with other arguments returned %v, want ErrGrantMismatch", err)
	}
	// The refused call destroyed the unused grant.
	if _, err := run.ConsumeGrant(t.Context(), writerCall(args), operation); !errors.Is(err, ErrGrantMissing) {
		t.Fatalf("the grant after a mismatch returned %v, want ErrGrantMissing", err)
	}
}

// TestApprovalWaitsForOpening checks that no preview is built before the
// round-start result is published.
//
// The order is built with a channel: the approval reports that it waits
// for the publication, and the preview the owner would see is only
// delivered after the result is there.
func TestApprovalWaitsForOpening(t *testing.T) {
	f := newApprovalFixture(t, knownTargetsPolicy("a.txt"), true)
	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-2"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	if err := run.begin(t.Context()); err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() { f.provider.release() })

	entered := make(chan struct{})
	restore := awaitOpening
	awaitOpening = func(ctx context.Context, barrier *startBarrier) (StartResult, error) {
		close(entered)
		return restore(ctx, barrier)
	}
	t.Cleanup(func() { awaitOpening = restore })

	answered := make(chan bool, 1)
	go func() {
		answered <- run.Approval(tool.ToolInfo{Name: "writer", RequiresApproval: true}, json.RawMessage(`{}`))
	}()
	<-entered
	if f.previewCount() != 0 {
		t.Fatal("the preview was built before the round-start result was published")
	}
	state, err := f.session.copyState(t.Context())
	if err != nil {
		t.Fatalf("copyState: %v", err)
	}
	run.barrier.complete(StartResult{Generation: state.Generation}, nil)
	select {
	case approved := <-answered:
		if !approved {
			t.Fatal("the owner refused the approval")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the approval was never answered")
	}
	if f.previewCount() != 1 {
		t.Fatal("the owner saw no preview after the round-start result was published")
	}
}

// TestSwitchThenReadShellSwitchNoPreviewOrCredential checks that a
// switched reply reads nothing, writes nothing and asks nothing.
//
// The flag is sticky for the round: the switched reply no longer
// describes the workspace the call would touch. The credential of a read
// that was taken before the switch is stale as well.
func TestSwitchThenReadShellSwitchNoPreviewOrCredential(t *testing.T) {
	f := newApprovalFixture(t, knownTargetsPolicy("a.txt"), true)
	run := f.startRun(t)
	read, err := run.ReadPath(t.Context(), "a.txt")
	if err != nil {
		t.Fatalf("ReadPath: %v", err)
	}
	if err := run.CheckRead(t.Context(), read.Credential); err != nil {
		t.Fatalf("the fresh credential was refused: %v", err)
	}

	run.MarkSwitched(run.noteRoundOf(t))
	if run.Switched() != true {
		t.Fatal("the run does not report the switch")
	}
	if _, err := run.ReadPath(t.Context(), "a.txt"); !errors.Is(err, ErrSwitched) {
		t.Fatalf("the read of the switched reply returned %v, want ErrSwitched", err)
	}
	if err := run.CheckRead(t.Context(), read.Credential); !errors.Is(err, ErrSwitched) {
		t.Fatalf("the credential of the switched reply returned %v, want ErrSwitched", err)
	}
	if run.Approval(tool.ToolInfo{Name: "writer", RequiresApproval: true}, json.RawMessage(`{}`)) {
		t.Fatal("the switched reply was approved")
	}
	if f.previewCount() != 0 {
		t.Fatal("the switched reply showed a preview")
	}
	if f.approvalCount() != 0 {
		t.Fatal("the switched reply asked the owner")
	}
	if _, err := run.ConsumeGrant(t.Context(), writerCall(json.RawMessage(`{}`)), &Operation{Registration: f.registration}); !errors.Is(err, ErrSwitched) {
		t.Fatalf("the write of the switched reply returned %v, want ErrSwitched", err)
	}
}

// noteRoundOf returns the logical round the run observed.
func (r *Run) noteRoundOf(t *testing.T) int {
	t.Helper()
	r.approvals.mu.Lock()
	defer r.approvals.mu.Unlock()
	return r.approvals.round
}

// TestUnknownWriterTwoApprovals checks that an unknown write set needs two
// approval objects.
//
// The first one is the permission to execute inside the bounded stage. The
// second one is the approval of the exact net write-back plan, and the
// host takes it itself: the kernel's approval callback is never asked a
// second time. The plan may never reach beyond the scope the staged
// execution ran under, and the cover is per path.
func TestUnknownWriterTwoApprovals(t *testing.T) {
	f := newApprovalFixture(t, unknownWritesPolicy(), true)
	f.session.writeback = func(plan WritebackPlan) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.writeback = append(f.writeback, plan)
		return true
	}
	run := f.startRun(t)
	if !run.Approval(tool.ToolInfo{Name: "writer", RequiresApproval: true}, json.RawMessage(`{}`)) {
		t.Fatal("the owner refused the approval of the stage")
	}
	if f.approvalCount() != 1 {
		t.Fatalf("the owner decided %d approvals, want exactly the one of the stage", f.approvalCount())
	}
	stage := run.approvals.stageGrant()
	if stage == nil {
		t.Fatal("the approval of the stage holds no scope")
	}

	// A plan that does not name its own paths is refused.
	plan := WritebackPlan{Paths: []string{"a.txt"}, Copy: stage.Copy, Generation: stage.Generation, Scope: stage.Scope}
	if _, err := run.ApproveWriteback(t.Context(), plan); !errors.Is(err, ErrWritebackRefused) {
		t.Fatalf("the plan without a digest returned %v, want ErrWritebackRefused", err)
	}
	// A plan that reaches beyond the scope of the stage is refused.
	beyond := WritebackPlan{
		Paths: []string{"a.txt"}, Copy: stage.Copy, Generation: stage.Generation,
		Scope: "scope-other", Digest: digestOfPaths([]string{"a.txt"}),
	}
	if _, err := run.ApproveWriteback(t.Context(), beyond); !errors.Is(err, ErrWritebackRefused) {
		t.Fatalf("the plan beyond the scope returned %v, want ErrWritebackRefused", err)
	}
	// The exact plan is approved, and the host takes the credential itself.
	exact := WritebackPlan{
		Paths: []string{"a.txt"}, Copy: stage.Copy, Generation: stage.Generation,
		Scope: stage.Scope, Digest: digestOfPaths([]string{"a.txt"}),
	}
	grant, err := run.ApproveWriteback(t.Context(), exact)
	if err != nil {
		t.Fatalf("ApproveWriteback: %v", err)
	}
	if grant.Plan != exact.Digest {
		t.Fatalf("the credential carries the plan %q, want %q", grant.Plan, exact.Digest)
	}
	if f.approvalCount() != 1 {
		t.Fatalf("the owner decided %d approvals, want no second kernel approval", f.approvalCount())
	}
	if len(f.writeback) != 1 {
		t.Fatalf("the write-back channel saw %d plans, want one", len(f.writeback))
	}
	// The cover is per path.
	if err := run.CheckWriteback("a.txt"); err != nil {
		t.Fatalf("the covered path was refused: %v", err)
	}
	if err := run.CheckWriteback("b.txt"); !errors.Is(err, ErrWritebackRefused) {
		t.Fatalf("the uncovered path returned %v, want ErrWritebackRefused", err)
	}
}

// TestStaleReadNotRefreshedByNewApproval checks that a new approval does
// not refresh an obsolete read.
//
// The credential of a read stands for the bytes the read witnessed. A
// newer read replaces it, and the earlier credential stays stale: the
// write service refuses a write that acts on it.
func TestStaleReadNotRefreshedByNewApproval(t *testing.T) {
	f := newApprovalFixture(t, knownTargetsPolicy("a.txt"), true)
	run := f.startRun(t)
	first, err := run.ReadPath(t.Context(), "a.txt")
	if err != nil {
		t.Fatalf("ReadPath: %v", err)
	}
	// The file changes: the credential of the first read stands for bytes
	// that are no longer there.
	writeRunFile(t, f.work, "a.txt", "two")
	if !run.Approval(tool.ToolInfo{Name: "writer", RequiresApproval: true}, json.RawMessage(`{"path":"a.txt"}`)) {
		t.Fatal("the owner refused the approval")
	}
	if err := run.CheckRead(t.Context(), first.Credential); !errors.Is(err, ErrStaleRead) {
		t.Fatalf("the obsolete credential returned %v, want ErrStaleRead", err)
	}
	// The approval read the path again and holds its own credential.
	second, err := run.ReadPath(t.Context(), "a.txt")
	if err != nil {
		t.Fatalf("ReadPath: %v", err)
	}
	if second.Credential.ReadID == first.Credential.ReadID {
		t.Fatal("the new read carries the credential of the old one")
	}
	if err := run.CheckRead(t.Context(), second.Credential); err != nil {
		t.Fatalf("the fresh credential was refused: %v", err)
	}
}

// TestPreviewEscapesPaths checks that every path of a preview is escaped.
//
// The paths come from the workspace and are untrusted text: a newline in
// one would break the lines of the preview.
func TestPreviewEscapesPaths(t *testing.T) {
	f := newApprovalFixture(t, knownTargetsPolicy("a.txt"), false)
	// A manual edit whose name carries a newline: the round-start scan
	// finds it and the preview must not break its own lines with it.
	writeRunFile(t, f.work, "we\nird.txt", "manual")
	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-4"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range run.Stream(t.Context()) {
		}
	}()
	<-done
	if f.previewCount() == 0 {
		t.Fatal("the owner saw no preview")
	}
	preview := f.lastPreview(t)
	found := false
	for _, path := range preview.Manual {
		if strings.Contains(path, "\n") {
			t.Fatalf("the preview carries a raw newline of a path: %q", path)
		}
		if path == `we\nird.txt` {
			found = true
		}
	}
	if !found {
		t.Fatalf("the preview does not carry the escaped path: %v", preview.Manual)
	}
	rendered := preview.String()
	if !strings.Contains(rendered, `we\nird.txt`) {
		t.Fatalf("the preview does not carry the escaped path: %s", rendered)
	}
	if escapePath(`qu"ote.txt`) != `qu\"ote.txt` {
		t.Fatalf("the quote is escaped as %q", escapePath(`qu"ote.txt`))
	}
	if escapePath("tab\there.txt") != `tab\there.txt` {
		t.Fatalf("the tab is escaped as %q", escapePath("tab\there.txt"))
	}
	if escapePath(`back\slash.txt`) != `back\\slash.txt` {
		t.Fatalf("the backslash is escaped as %q", escapePath(`back\slash.txt`))
	}
}

// TestPreviewListsCapturedManualEdits checks that the preview shows the
// edits the round-start scan captured.
//
// The owner confirms the call after it saw the list of the paths that
// changed outside the agent.
func TestPreviewListsCapturedManualEdits(t *testing.T) {
	f := newApprovalFixture(t, knownTargetsPolicy("a.txt"), false)
	// A manual edit outside the agent: the round-start scan finds it.
	writeRunFile(t, f.work, "b.txt", "manual")
	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-3"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range run.Stream(t.Context()) {
		}
	}()
	<-done
	if f.previewCount() == 0 {
		t.Fatal("the owner saw no preview")
	}
	preview := f.lastPreview(t)
	found := false
	for _, path := range preview.Manual {
		if path == "b.txt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the preview does not list the captured edit: %v", preview.Manual)
	}
	if preview.Tool != "writer" {
		t.Fatalf("the preview names the tool %q, want %q", preview.Tool, "writer")
	}
	if preview.Registration != f.registration.ID {
		t.Fatalf("the preview names the registration %q, want %q", preview.Registration, f.registration.ID)
	}
	if f.writer.runs() != 1 {
		t.Fatalf("the writer ran %d times, want once", f.writer.runs())
	}
}

// TestReadCredentialLapsesOnRunExit checks that a read credential dies
// with the run that issued it.
//
// The credential stands for the bytes a trusted read witnessed. The run
// is over, so nothing may act on them any more: the credential of the
// finished run is stale.
func TestReadCredentialLapsesOnRunExit(t *testing.T) {
	f := newApprovalFixture(t, knownTargetsPolicy("a.txt"), true)
	run := f.startRun(t)
	read, err := run.ReadPath(t.Context(), "a.txt")
	if err != nil {
		t.Fatalf("ReadPath: %v", err)
	}
	if err := run.CheckRead(t.Context(), read.Credential); err != nil {
		t.Fatalf("the fresh credential was refused: %v", err)
	}
	f.provider.release()
	<-f.done
	if err := run.CheckRead(t.Context(), read.Credential); !errors.Is(err, ErrStaleRead) {
		t.Fatalf("the credential of the finished run returned %v, want ErrStaleRead", err)
	}
}

// TestGrantIsBoundToSourceGeneration checks that a grant of another
// generation is refused and destroyed.
//
// The grant is taken against the copy at one generation. A copy that
// moved on leaves the grant describing a state nobody may act on, so
// the Pre that presents it finds nothing.
func TestGrantIsBoundToSourceGeneration(t *testing.T) {
	f := newApprovalFixture(t, knownTargetsPolicy("a.txt"), true)
	run := f.startRun(t)
	args := json.RawMessage(`{"path":"a.txt"}`)
	if !run.Approval(tool.ToolInfo{Name: "writer", RequiresApproval: true}, args) {
		t.Fatal("the owner refused the approval")
	}
	operation := &Operation{Registration: f.registration}
	// The copy moves to another line: its generation changes.
	f.moveGeneration(t)
	if _, err := run.ConsumeGrant(t.Context(), writerCall(args), operation); !errors.Is(err, fileversion.ErrGenerationChanged) {
		t.Fatalf("the grant of another generation returned %v, want ErrGenerationChanged", err)
	}
	// The refused call destroyed the unused grant.
	if _, err := run.ConsumeGrant(t.Context(), writerCall(args), operation); !errors.Is(err, ErrGrantMissing) {
		t.Fatalf("the grant after the mismatch returned %v, want ErrGrantMissing", err)
	}
}

// TestWriteServiceRefusesWithoutGrant checks that the write service
// refuses a write that carries no grant of its own.
//
// The truth value of an approval is never a write authorization: the
// version layer checks the grant itself, and a capture or a write
// without one is refused before anything is read or written.
func TestWriteServiceRefusesWithoutGrant(t *testing.T) {
	f := newApprovalFixture(t, knownTargetsPolicy("a.txt"), true)
	run := f.startRun(t)
	args := json.RawMessage(`{"path":"a.txt"}`)
	if !run.Approval(tool.ToolInfo{Name: "writer", RequiresApproval: true}, args) {
		t.Fatal("the owner refused the approval")
	}
	operation := &Operation{Registration: f.registration}
	consumed, err := run.ConsumeGrant(t.Context(), writerCall(args), operation)
	if err != nil {
		t.Fatalf("ConsumeGrant: %v", err)
	}
	seal, err := fileversion.SealPlanRows("plan-"+f.registration.ID, consumed.Rows)
	if err != nil {
		t.Fatalf("SealPlanRows: %v", err)
	}
	granted := fileversion.OperationID(string(run.obligation.Obligation) + ":granted")
	bare := fileversion.OperationID(string(run.obligation.Obligation) + ":bare")
	limits := fileversion.CaptureLimits{MaxPaths: 8, MaxWrites: 8, MaxFileBytes: 1 << 20}
	stop := fileversion.StopEvidence{
		Method: "test", IssuerID: "host", InstanceID: "test-1",
		ExecutionDomain: "test", ArmID: "test", OperationID: granted,
		Copy: consumed.Grant.SourceC,
	}
	window := fileversion.ScanWindow{Attempt: 1, StartUTCns: 1, EndUTCns: 2, ElapsedNS: 1}
	request := func(operation fileversion.OperationID, grant fileversion.Grant) fileversion.CaptureRequest {
		return fileversion.CaptureRequest{
			Seat:        run.seatOf(),
			Operation:   operation,
			Obligation:  run.obligation.Obligation,
			Copy:        consumed.Grant.SourceC,
			Call:        consumed.Call,
			Grant:       grant,
			Base:        consumed.Grant.SourceV,
			Targets:     consumed.Targets,
			Rows:        consumed.Rows,
			Plan:        seal,
			Scope:       consumed.Scope,
			Limits:      limits,
			Stop:        stop,
			Window:      window,
			HostRunNo:   consumed.Grant.Request.HostRunNo,
			Description: "the edit", DescriptionBy: "model",
		}
	}

	// The capture that carries the grant of the approval is admitted.
	if _, err := f.session.workspace.Prepare(t.Context(), request(granted, consumed.Grant)); err != nil {
		t.Fatalf("the capture with the grant was refused: %v", err)
	}
	// The capture without a grant is refused by the write service itself.
	if _, err := f.session.workspace.Prepare(t.Context(), request(bare, fileversion.Grant{})); !errors.Is(err, fileversion.ErrApprovalRequired) {
		t.Fatalf("the capture without a grant returned %v, want ErrApprovalRequired", err)
	}
	// The write without a grant is refused as well.
	if _, err := f.session.workspace.Replace(t.Context(), run.seatOf(), fileversion.WriteRequest{
		Operation: granted,
		Ordinal:   1,
		Row:       consumed.Rows[0],
		Read:      consumed.Reads[0],
		Grant:     fileversion.Grant{},
		Limits:    limits,
		Data:      []byte("two"),
		Mode:      0o644,
	}); !errors.Is(err, fileversion.ErrApprovalRequired) {
		t.Fatalf("the write without a grant returned %v, want ErrApprovalRequired", err)
	}
}

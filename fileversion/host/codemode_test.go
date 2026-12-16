package host

// The tests of the one-shot codemode instances.
//
// The fixture is the real surface: a real repository, a real registered
// copy, a real bound thread and a real session store. The model calls
// the codemode tool, the tool builds the exclusive instance of that
// call, and the script of the instance calls a tool of the run.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dailz1/go-agent/codemode"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/tool"
)

// codemodeScript is the script of the fixture: it calls the inner tool
// of the run and returns what the tool answered.
const codemodeScript = `return (await tools["inner_write"]({"path":"a.txt"})).value;`

// codemodeJoinWindow bounds the wait for the run to finish while the
// join of the instance is open. The run may not finish in that window:
// the host waits for the join before the live state is read.
const codemodeJoinWindow = 3 * time.Second

// codemodeProvider answers the model calls of the fixture.
//
// Every planned call asks for one tool call, and the call after the plan
// answers with a text message. The provider keeps the messages of the
// last call, so a test reads the tool result the model saw.
type codemodeProvider struct {
	mu sync.Mutex

	// plan are the tool calls the provider asks for, one entry per model
	// call. The calls of one entry run in the same round.
	plan [][]llm.ToolUseBlock

	// issued counts the model calls the provider answered.
	issued int

	// seen are the messages of the last model call.
	seen []llm.Message
}

// Name names the provider.
func (p *codemodeProvider) Name() string { return "host_codemode_test" }

// Chat answers the model call.
func (p *codemodeProvider) Chat(_ context.Context, messages []llm.Message, _ []tool.ToolInfo, _ ...llm.Option) (*llm.Message, *llm.Usage, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seen = messages
	index := p.issued
	p.issued++
	if index < len(p.plan) {
		blocks := p.plan[index]
		uses := make([]*llm.ToolUseBlock, 0, len(blocks))
		for i, block := range blocks {
			uses = append(uses, &llm.ToolUseBlock{
				ID:    fmt.Sprintf("call-%d-%d", index+1, i+1),
				Name:  block.Name,
				Input: block.Input,
			})
		}
		message := llm.AssistantToolCallMessage(uses...)
		return &message, &llm.Usage{}, nil
	}
	message := llm.AssistantMessage("done")
	return &message, &llm.Usage{}, nil
}

// ChatStream refuses to stream, so the agent asks Chat instead.
func (p *codemodeProvider) ChatStream(context.Context, []llm.Message, []tool.ToolInfo, ...llm.Option) (iter.Seq2[llm.Chunk, error], error) {
	return nil, llm.ErrStreamingNotSupported
}

// saw reports whether the model saw the given text in a tool result.
func (p *codemodeProvider) saw(text string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, message := range p.seen {
		for _, block := range message.Content {
			result, ok := block.(*llm.ToolResultBlock)
			if !ok {
				continue
			}
			if strings.Contains(result.Content, text) {
				return true
			}
		}
	}
	return false
}

// sawFailure reports whether the model saw a failed tool result.
func (p *codemodeProvider) sawFailure() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, message := range p.seen {
		for _, block := range message.Content {
			result, ok := block.(*llm.ToolResultBlock)
			if !ok {
				continue
			}
			if result.IsError {
				return true
			}
		}
	}
	return false
}

// codemodeInnerTool is the tool the script of the fixture calls.
//
// The tool writes one path through the operation it inherited and reads
// the domain the instance inherited, so the test observes that the
// instance runs under the operation of the parent.
type codemodeInnerTool struct {
	// counter counts the executions and the writes of the fixture.
	counter *hookCounter

	// path is the path the tool writes.
	path string

	// mu guards the fields below.
	mu sync.Mutex

	// executes counts the executions of the tool.
	executes int

	// domain is the domain the inner call inherited.
	domain Domain

	// writeErr holds the failure of the write of the inner call.
	writeErr error
}

// Info announces the tool.
func (t *codemodeInnerTool) Info() tool.ToolInfo {
	parameters := tool.NewParameterSchema()
	parameters.Properties["path"] = tool.Param("string", "the path the tool writes")
	parameters.Required = []string{"path"}
	return tool.ToolInfo{
		Name:             "inner_write",
		Description:      "writes one path under the operation of the parent",
		Parameters:       parameters,
		RequiresApproval: true,
	}
}

// Execute writes through the inherited operation.
func (t *codemodeInnerTool) Execute(ctx context.Context, _ json.RawMessage) (*tool.ToolResult, error) {
	t.counter.mu.Lock()
	t.counter.executes++
	t.counter.mu.Unlock()
	t.mu.Lock()
	t.executes++
	t.mu.Unlock()
	domain, err := DomainFromContext(ctx)
	if err != nil {
		return tool.NewErrorResult("the inner call inherited no domain: %v", err), nil
	}
	op, err := OperationFromContext(ctx)
	if err != nil {
		return tool.NewErrorResult("the inner call ran without an operation: %v", err), nil
	}
	t.mu.Lock()
	t.domain = domain
	t.mu.Unlock()
	if _, err := op.Write.Write(ctx, t.path, []byte("inner")); err != nil {
		t.mu.Lock()
		t.writeErr = err
		t.mu.Unlock()
		return tool.NewErrorResult("the write of the inner call failed: %v", err), nil
	}
	return tool.NewTextResult("inner done"), nil
}

// executed reports how often the inner tool ran.
func (t *codemodeInnerTool) executed() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.executes
}

// inherited returns the domain the inner call inherited.
func (t *codemodeInnerTool) inherited() Domain {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.domain
}

// writeFailure returns the failure of the write of the inner call.
func (t *codemodeInnerTool) writeFailure() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.writeErr
}

// codemodeFixture is a managed session with a codemode tool and an inner
// tool the script of the instance may call.
type codemodeFixture struct {
	*sessionFixture

	// session is the managed session of the fixture.
	session *Session

	// provider answers the model calls of the fixture.
	provider *codemodeProvider

	// adapter is the one-shot codemode adapter of the fixture.
	adapter *Codemode

	// inner is the tool the script of the instance calls.
	inner *codemodeInnerTool

	// stopper is the stopping capability of the policies.
	stopper *hookStopper

	// counter counts the executions and the writes of the fixture.
	counter *hookCounter

	// node is the committed version the copy shows.
	node fileversion.NodeID

	// line is the line the copy shows.
	line fileversion.LineID

	// approval decides the calls of the owner.
	approval func(info tool.ToolInfo, args json.RawMessage) bool

	// asked names the tools the owner was asked about.
	asked []string
}

// newCodemodeFixture builds the fixture of the one-shot codemode.
func newCodemodeFixture(t *testing.T) *codemodeFixture {
	t.Helper()
	f := newSessionFixture(t)
	owned := f.ownStore(t, f.store)
	counter := &hookCounter{}
	stopper := &hookStopper{counter: counter, receiptBlob: qaBlobHash([]byte("inner")).String()}
	inner := &codemodeInnerTool{counter: counter, path: "a.txt"}
	adapter, err := NewCodemode(codemode.Config{})
	if err != nil {
		t.Fatalf("NewCodemode: %v", err)
	}
	provider := &codemodeProvider{}
	fixture := &codemodeFixture{
		sessionFixture: f,
		provider:       provider,
		adapter:        adapter,
		inner:          inner,
		stopper:        stopper,
		counter:        counter,
		approval:       func(tool.ToolInfo, json.RawMessage) bool { return true },
	}
	config := f.config(owned)
	config.Provider = provider
	config.Registrations = []Registration{
		{ID: "reg-codemode", Tool: adapter.Tool(), Policy: knownTargetsCodemodePolicy(stopper, "a.txt")},
		{ID: "reg-inner", Tool: inner, Policy: knownTargetsCodemodePolicy(stopper, "a.txt")},
	}
	config.Approval = func(info tool.ToolInfo, args json.RawMessage) bool {
		fixture.asked = append(fixture.asked, info.Name)
		return fixture.approval(info, args)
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
	first := qaCommitNode(t, t.Context(), handle, "codemode:node-1", fileversion.NodeRequest{
		NewLine: "main",
		Changes: []fileversion.Change{
			{Path: "a.txt", Src: fileversion.Source{Data: []byte("one")}},
			{Path: "b.txt", Src: fileversion.Source{Data: []byte("two")}},
		},
	})
	registry, err := fileversion.OpenRootRegistry(f.registry)
	if err != nil {
		t.Fatalf("fileversion.OpenRootRegistry: %v", err)
	}
	registration, ok := registry.LookupRoot(f.work)
	if !ok {
		t.Fatal("the managed directory is not registered")
	}
	qaAppend(t, t.Context(), handle, "codemode:project", &fileversion.ProjectOpenAsk{
		Project: "proj-1", MetaProjectID: "meta-1", ShortRadix: 36, ShortWidth: 6,
	}, &fileversion.ProjectOpenOut{AtUTCns: 1})
	qaAppend(t, t.Context(), handle, "codemode:copy", &fileversion.CopyRegisterAsk{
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
	qaAppend(t, t.Context(), handle, "codemode:bind", &fileversion.BindAsk{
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
	writeRunFile(t, f.work, "b.txt", "two")
	fixture.node = first.ID
	fixture.line = first.Line
	return fixture
}

// knownTargetsCodemodePolicy returns the policy of a registration that
// writes the paths it names under the operation it inherited.
func knownTargetsCodemodePolicy(stopper Stopper, paths ...string) Policy {
	return Policy{
		Access:         KnownTargets,
		Targets:        func(json.RawMessage) ([]string, error) { return paths, nil },
		MaxOutputBytes: 1024,
		Stopper:        stopper,
		Writes:         &fakeWriteGate{},
	}
}

// plan asks the provider for the given rounds of tool calls.
func (f *codemodeFixture) plan(rounds ...[]llm.ToolUseBlock) {
	f.provider.mu.Lock()
	defer f.provider.mu.Unlock()
	f.provider.plan = rounds
}

// codemodeCall is the tool call of the model that runs one script.
func codemodeCall(script string) llm.ToolUseBlock {
	return llm.ToolUseBlock{Name: codemodeToolName, Input: json.RawMessage(`{"code":` + quote(script) + `}`)}
}

// quote renders one text as a JSON string.
func quote(text string) string {
	encoded, err := json.Marshal(text)
	if err != nil {
		return `""`
	}
	return string(encoded)
}

// askedNames returns the tools the owner was asked about.
func (f *codemodeFixture) askedNames() []string {
	return append([]string(nil), f.asked...)
}

// startRun starts the managed run of the fixture.
func (f *codemodeFixture) startRun(t *testing.T) *Run {
	t.Helper()
	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-codemode"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	return run
}

// content returns the content of one path of the managed directory.
func (f *codemodeFixture) content(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.work, path))
	if err != nil {
		t.Fatalf("read %q: %v", path, err)
	}
	return string(data)
}

// instanceLog records the instances the host built.
type instanceLog struct {
	mu sync.Mutex

	// instances are the instances the host built, in the order of the calls.
	instances []codemodeInstance
}

// add records one instance.
func (l *instanceLog) add(instance codemodeInstance) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.instances = append(l.instances, instance)
}

// all returns the instances the host built.
func (l *instanceLog) all() []codemodeInstance {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]codemodeInstance(nil), l.instances...)
}

// captureInstances records the instances the host builds.
func captureInstances(t *testing.T) *instanceLog {
	t.Helper()
	log := &instanceLog{}
	original := newCodemodeInstance
	newCodemodeInstance = func(ctx context.Context, adapter *Codemode, parent *writeGate, domain Domain) (codemodeInstance, error) {
		instance, err := original(ctx, adapter, parent, domain)
		if err != nil {
			return nil, err
		}
		log.add(instance)
		return instance, nil
	}
	t.Cleanup(func() { newCodemodeInstance = original })
	return log
}

// codemodeDouble is the double of the exclusive instance.
//
// The double holds its Close open until the test releases it, so the test
// observes that the host waits for the join before the live state is
// read. Its Close returns without joining, so the test observes that a
// Close that returns without a drain is no proof.
type codemodeDouble struct {
	// entered reports that the Close of the double was called.
	entered chan struct{}

	// release opens the Close of the double.
	release chan struct{}

	// domain is the domain the double inherited.
	domain Domain

	// mu guards the fields below.
	mu sync.Mutex

	// runs counts the scripts the double ran.
	runs int
}

// Run answers the script of the call.
func (d *codemodeDouble) Run(context.Context, json.RawMessage) (*tool.ToolResult, error) {
	d.mu.Lock()
	d.runs++
	d.mu.Unlock()
	return tool.NewTextResult("done"), nil
}

// Close holds the join open until the test releases it.
func (d *codemodeDouble) Close() {
	close(d.entered)
	<-d.release
}

// Joined reports that the Close of the double never joined.
func (d *codemodeDouble) Joined() bool { return false }

// Tools returns the tools the double exposes.
func (d *codemodeDouble) Tools() []string { return []string{codemode.DefaultToolName} }

// Domain returns the domain the double inherited.
func (d *codemodeDouble) Domain() Domain { return d.domain }

// TestCodemodeOneShotAndNotReused checks that every codemode call runs in
// an instance of its own and that an instance runs one script only.
//
// The model calls the codemode twice. The two calls build two instances,
// and the instance of the first call refuses a second script.
func TestCodemodeOneShotAndNotReused(t *testing.T) {
	f := newCodemodeFixture(t)
	log := captureInstances(t)
	f.plan([]llm.ToolUseBlock{codemodeCall("return 1;"), codemodeCall(codemodeScript)})
	run := f.startRun(t)
	if _, err := run.Run(t.Context()); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	instances := log.all()
	if len(instances) != 2 {
		t.Fatalf("the two codemode calls built %d instances, want 2", len(instances))
	}
	if executed := f.inner.executed(); executed != 1 {
		t.Fatalf("the inner tool ran %d times, want 1", executed)
	}
	if _, err := instances[0].Run(t.Context(), json.RawMessage(`{"code":"return 1;"}`)); err == nil {
		t.Fatal("the codemode instance ran a second script")
	}
	if domain := instances[0].Domain(); domain.Operation == "" {
		t.Fatal("the codemode instance inherited no operation")
	}
	if domain := f.inner.inherited(); domain.Operation != instances[1].Domain().Operation {
		t.Fatalf("the inner call inherited the operation %q, the instance %q",
			domain.Operation, instances[1].Domain().Operation)
	}
}

// TestCodemodeCloseJoinedBeforePost checks that the host waits for the
// Close of the instance and that a Close without a drain is no proof.
//
// The double holds its Close open. The run may not finish while the Close
// is open, so the live state is read only after the join. The Close of
// the double returns without joining, so the call is refused.
func TestCodemodeCloseJoinedBeforePost(t *testing.T) {
	f := newCodemodeFixture(t)
	double := &codemodeDouble{entered: make(chan struct{}), release: make(chan struct{})}
	original := newCodemodeInstance
	newCodemodeInstance = func(_ context.Context, _ *Codemode, _ *writeGate, domain Domain) (codemodeInstance, error) {
		double.domain = domain
		return double, nil
	}
	t.Cleanup(func() { newCodemodeInstance = original })
	f.plan([]llm.ToolUseBlock{codemodeCall(codemodeScript)})
	run := f.startRun(t)
	done := make(chan error, 1)
	go func() {
		_, err := run.Run(t.Context())
		done <- err
	}()
	<-double.entered
	select {
	case err := <-done:
		t.Fatalf("the run finished before the close of the instance returned: %v", err)
	case <-time.After(codemodeJoinWindow):
	}
	close(double.release)
	if err := <-done; err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	if !f.provider.saw("did not join") {
		t.Fatal("the model saw no refusal of the instance that did not join")
	}
}

// TestCodemodeInnerApprovalActive checks that the approval of the owner
// still applies to the tools the script calls.
//
// The owner refuses the inner call, so the inner tool never runs and the
// model reads the refusal.
func TestCodemodeInnerApprovalActive(t *testing.T) {
	f := newCodemodeFixture(t)
	f.approval = func(info tool.ToolInfo, _ json.RawMessage) bool {
		return info.Name != "inner_write"
	}
	f.plan([]llm.ToolUseBlock{codemodeCall(codemodeScript)})
	run := f.startRun(t)
	if _, err := run.Run(t.Context()); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	if executed := f.inner.executed(); executed != 0 {
		t.Fatalf("the inner tool ran %d times without the approval of the owner", executed)
	}
	if !slices.Contains(f.askedNames(), "inner_write") {
		t.Fatalf("the owner was asked about %v, want the inner call", f.askedNames())
	}
	if !f.provider.sawFailure() {
		t.Fatal("the model saw no failure of the refused inner call")
	}
}

// TestCodemodeBackgroundWriteDisabled checks that the background mode of
// the codemode package stays disabled.
//
// The instance exposes the outer tool of the instance and nothing else.
// The wait tool of the background mode would appear beside it.
func TestCodemodeBackgroundWriteDisabled(t *testing.T) {
	f := newCodemodeFixture(t)
	log := captureInstances(t)
	f.plan([]llm.ToolUseBlock{codemodeCall(codemodeScript)})
	run := f.startRun(t)
	if _, err := run.Run(t.Context()); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	instances := log.all()
	if len(instances) != 1 {
		t.Fatalf("the codemode call built %d instances, want 1", len(instances))
	}
	tools := instances[0].Tools()
	if len(tools) != 1 || tools[0] != codemode.DefaultToolName {
		t.Fatalf("the codemode instance exposes %v, want only %q", tools, codemode.DefaultToolName)
	}
}

// TestCodemodeInnerWriteGoesThroughTheParentGate checks that the write of
// the script goes through the write gate of the parent.
//
// The inner tool writes one path under the operation it inherited, and
// the capture of the parent settles the write.
func TestCodemodeInnerWriteGoesThroughTheParentGate(t *testing.T) {
	f := newCodemodeFixture(t)
	f.plan([]llm.ToolUseBlock{codemodeCall(codemodeScript)})
	run := f.startRun(t)
	if _, err := run.Run(t.Context()); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	if err := f.inner.writeFailure(); err != nil {
		t.Fatalf("the write of the inner call failed: %v", err)
	}
	if content := f.content(t, "a.txt"); content != "inner" {
		t.Fatalf("a.txt holds %q, want %q", content, "inner")
	}
}

// TestCodemodeWriteOutsideApprovedRowsIsRefused checks that the grant of
// the parent bounds the paths the script may write.
//
// The script writes a path the approval of the call does not cover, and
// the write service refuses it with the grant that does not match. The
// path keeps its old bytes.
func TestCodemodeWriteOutsideApprovedRowsIsRefused(t *testing.T) {
	f := newCodemodeFixture(t)
	f.inner.path = "b.txt"
	f.plan([]llm.ToolUseBlock{codemodeCall(codemodeScript)})
	run := f.startRun(t)
	if _, err := run.Run(t.Context()); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	err := f.inner.writeFailure()
	if err == nil {
		t.Fatal("the write of the inner call reached a path the approval does not cover")
	}
	if !errors.Is(err, ErrGrantMismatch) {
		t.Fatalf("the write of the inner call failed with %v, want ErrGrantMismatch", err)
	}
	if content := f.content(t, "b.txt"); content != "two" {
		t.Fatalf("b.txt holds %q, want %q", content, "two")
	}
}

package host

// The tests of the subrules of the one-shot codemode instances.
//
// The gate of the task 51 named four subrules that no test pinned down:
// the one-shot gate of an instance, the drain check of the join, the
// refusal of the budgets of the background mode and the loop that binds
// a nested write to the rows of its parent. Every test here names one of
// them and observes what the host and the model see, so a change that
// drops the subrule turns the named test red.
//
// The fixture is the real surface: a real repository, a real registered
// copy, a real bound thread and a real session store.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/dailz1/go-agent/codemode"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/tool"
)

// gateInnerToolName is the name of the tool the script of the instance
// calls.
const gateInnerToolName = "gate_inner_write"

// gateWrapperToolName is the name of the tool the model calls in the
// nested case.
const gateWrapperToolName = "gate_wrapper"

// gateScript is the script that calls the inner tool of the run.
const gateScript = `return (await tools["` + gateInnerToolName + `"]({"path":"a.txt"})).value;`

// gateProvider answers the model calls of the fixture.
//
// Every planned call asks for one tool call, and the call after the plan
// answers with a text message. The provider keeps the messages of the
// last call, so a test reads the tool result the model saw.
type gateProvider struct {
	mu sync.Mutex

	// plan are the tool calls the provider asks for.
	plan []llm.ToolUseBlock

	// issued counts the model calls the provider answered.
	issued int

	// seen are the messages of the last model call.
	seen []llm.Message
}

// Name names the provider.
func (p *gateProvider) Name() string { return "host_codemode_gate_test" }

// Chat answers the model call.
func (p *gateProvider) Chat(_ context.Context, messages []llm.Message, _ []tool.ToolInfo, _ ...llm.Option) (*llm.Message, *llm.Usage, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seen = messages
	index := p.issued
	p.issued++
	if index < len(p.plan) {
		block := p.plan[index]
		message := llm.AssistantToolCallMessage(&llm.ToolUseBlock{
			ID:    fmt.Sprintf("gate-call-%d", index+1),
			Name:  block.Name,
			Input: block.Input,
		})
		return &message, &llm.Usage{}, nil
	}
	message := llm.AssistantMessage("done")
	return &message, &llm.Usage{}, nil
}

// ChatStream refuses to stream, so the agent asks Chat instead.
func (p *gateProvider) ChatStream(context.Context, []llm.Message, []tool.ToolInfo, ...llm.Option) (iter.Seq2[llm.Chunk, error], error) {
	return nil, llm.ErrStreamingNotSupported
}

// saw reports whether the model saw the given text in a tool result.
func (p *gateProvider) saw(text string) bool {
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
func (p *gateProvider) sawFailure() bool {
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

// gateInnerTool is the tool the script of the instance calls.
//
// The tool writes one path through the operation it inherited, so the
// test observes the effect the script had on the workspace.
type gateInnerTool struct {
	// counter counts the executions and the writes of the fixture.
	counter *hookCounter

	// path is the path the tool writes.
	path string

	// mu guards the fields below.
	mu sync.Mutex

	// executes counts the executions of the tool.
	executes int
}

// Info announces the tool.
func (t *gateInnerTool) Info() tool.ToolInfo {
	parameters := tool.NewParameterSchema()
	parameters.Properties["path"] = tool.Param("string", "the path the tool writes")
	parameters.Required = []string{"path"}
	return tool.ToolInfo{
		Name:             gateInnerToolName,
		Description:      "writes one path under the operation of the parent",
		Parameters:       parameters,
		RequiresApproval: true,
	}
}

// Execute writes through the inherited operation.
func (t *gateInnerTool) Execute(ctx context.Context, _ json.RawMessage) (*tool.ToolResult, error) {
	t.counter.mu.Lock()
	t.counter.executes++
	t.counter.mu.Unlock()
	t.mu.Lock()
	t.executes++
	t.mu.Unlock()
	op, err := OperationFromContext(ctx)
	if err != nil {
		return tool.NewErrorResult("the inner call ran without an operation: %v", err), nil
	}
	if _, err := op.Write.Write(ctx, t.path, []byte("inner")); err != nil {
		return tool.NewErrorResult("the write of the inner call failed: %v", err), nil
	}
	return tool.NewTextResult("inner done"), nil
}

// executed reports how often the inner tool ran.
func (t *gateInnerTool) executed() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.executes
}

// gateWrapperTool is the tool the model calls in the nested case.
//
// The tool runs a codemode call under the operation it inherited, so the
// codemode call is a nested call of the wrapper: the rows of the wrapper
// are the rows the codemode call has to stay inside.
type gateWrapperTool struct {
	// adapter is the one-shot codemode adapter of the fixture.
	adapter *Codemode

	// args are the arguments of the nested codemode call.
	args json.RawMessage

	// mu guards the fields below.
	mu sync.Mutex

	// result is the result the nested codemode call answered with.
	result *tool.ToolResult
}

// Info announces the tool.
func (t *gateWrapperTool) Info() tool.ToolInfo {
	parameters := tool.NewParameterSchema()
	parameters.Properties["path"] = tool.Param("string", "the path the nested call writes")
	return tool.ToolInfo{
		Name:             gateWrapperToolName,
		Description:      "runs a codemode call under the operation it inherited",
		Parameters:       parameters,
		RequiresApproval: true,
	}
}

// Execute runs the nested codemode call.
func (t *gateWrapperTool) Execute(ctx context.Context, _ json.RawMessage) (*tool.ToolResult, error) {
	result, err := t.adapter.Tool().Execute(ctx, t.args)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.result = result
	t.mu.Unlock()
	return result, nil
}

// answered returns the result the nested codemode call answered with.
func (t *gateWrapperTool) answered() *tool.ToolResult {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.result
}

// gateFixture is a managed session with a codemode tool, an inner tool
// and a wrapper tool.
type gateFixture struct {
	*sessionFixture

	// session is the managed session of the fixture.
	session *Session

	// provider answers the model calls of the fixture.
	provider *gateProvider

	// adapter is the one-shot codemode adapter of the fixture.
	adapter *Codemode

	// inner is the tool the script of the instance calls.
	inner *gateInnerTool

	// wrapper is the tool the model calls in the nested case.
	wrapper *gateWrapperTool

	// stopper is the stopping capability of the policies.
	stopper *hookStopper

	// counter counts the executions and the writes of the fixture.
	counter *hookCounter

	// node is the committed version the copy shows.
	node fileversion.NodeID

	// line is the line the copy shows.
	line fileversion.LineID
}

// newGateFixture builds the fixture of the codemode subrules.
//
// The codemode registration names the paths it may write, and the
// wrapper registration names the rows of the outer call. A codemode
// registration that names a path the wrapper did not approve is the
// nested case the parent-rows loop refuses.
func newGateFixture(t *testing.T, codemodePaths ...string) *gateFixture {
	t.Helper()
	f := newSessionFixture(t)
	owned := f.ownStore(t, f.store)
	counter := &hookCounter{}
	stopper := &hookStopper{counter: counter, receiptBlob: qaBlobHash([]byte("inner")).String()}
	inner := &gateInnerTool{counter: counter, path: "a.txt"}
	adapter, err := NewCodemode(codemode.Config{})
	if err != nil {
		t.Fatalf("NewCodemode: %v", err)
	}
	wrapper := &gateWrapperTool{adapter: adapter, args: gateCallArgs(gateScript)}
	provider := &gateProvider{}
	fixture := &gateFixture{
		sessionFixture: f,
		provider:       provider,
		adapter:        adapter,
		inner:          inner,
		wrapper:        wrapper,
		stopper:        stopper,
		counter:        counter,
	}
	config := f.config(owned)
	config.Provider = provider
	config.Registrations = []Registration{
		{ID: "reg-codemode", Tool: adapter.Tool(), Policy: gatePolicy(stopper, codemodePaths...)},
		{ID: "reg-inner", Tool: inner, Policy: gatePolicy(stopper, "a.txt")},
		{ID: "reg-wrapper", Tool: wrapper, Policy: gatePolicy(stopper, "a.txt")},
	}
	config.Approval = func(tool.ToolInfo, json.RawMessage) bool { return true }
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
	first := qaCommitNode(t, t.Context(), handle, "gate:node-1", fileversion.NodeRequest{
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
	qaAppend(t, t.Context(), handle, "gate:project", &fileversion.ProjectOpenAsk{
		Project: "proj-1", MetaProjectID: "meta-1", ShortRadix: 36, ShortWidth: 6,
	}, &fileversion.ProjectOpenOut{AtUTCns: 1})
	qaAppend(t, t.Context(), handle, "gate:copy", &fileversion.CopyRegisterAsk{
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
	qaAppend(t, t.Context(), handle, "gate:bind", &fileversion.BindAsk{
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

// gatePolicy returns the policy of a registration that writes the paths
// it names under the operation it inherited.
func gatePolicy(stopper Stopper, paths ...string) Policy {
	return Policy{
		Access:         KnownTargets,
		Targets:        func(json.RawMessage) ([]string, error) { return paths, nil },
		MaxOutputBytes: 1024,
		Stopper:        stopper,
		Writes:         &fakeWriteGate{},
	}
}

// gateCallArgs returns the arguments of one codemode call.
func gateCallArgs(script string) json.RawMessage {
	code, err := json.Marshal(script)
	if err != nil {
		return json.RawMessage(`{"code":""}`)
	}
	return json.RawMessage(`{"code":` + string(code) + `}`)
}

// gateCall returns the tool call of the model that runs one script.
func gateCall(script string) llm.ToolUseBlock {
	return llm.ToolUseBlock{Name: codemodeToolName, Input: gateCallArgs(script)}
}

// plan asks the provider for the given tool calls.
func (f *gateFixture) plan(calls ...llm.ToolUseBlock) {
	f.provider.mu.Lock()
	defer f.provider.mu.Unlock()
	f.provider.plan = calls
}

// startRun starts the managed run of the fixture.
func (f *gateFixture) startRun(t *testing.T) *Run {
	t.Helper()
	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-gate"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	return run
}

// content returns the content of one path of the managed directory.
func (f *gateFixture) content(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.work, path))
	if err != nil {
		t.Fatalf("read %q: %v", path, err)
	}
	return string(data)
}

// TestUsedGateRefusesASecondScript checks that an instance runs one
// script only.
//
// The instance of the fixture runs a script, and the second script on the
// same instance is refused: the instance is used once.
func TestUsedGateRefusesASecondScript(t *testing.T) {
	f := newGateFixture(t, "a.txt")
	run := f.startRun(t)
	instance, err := newCodemodeInstance(t.Context(), f.adapter, &writeGate{run: run}, Domain{})
	if err != nil {
		t.Fatalf("the codemode instance was not built: %v", err)
	}
	t.Cleanup(instance.Close)
	first, err := instance.Run(t.Context(), gateCallArgs("return 1;"))
	if err != nil {
		t.Fatalf("the first script of the instance failed: %v", err)
	}
	if first.IsError() {
		t.Fatalf("the first script of the instance failed: %s", first.Content)
	}
	second, err := instance.Run(t.Context(), gateCallArgs("return 2;"))
	if err == nil {
		t.Fatalf("the instance ran a second script and answered %q", second.Content)
	}
	if !strings.Contains(err.Error(), "already") {
		t.Fatalf("the second script of the instance returned %v, want the refusal of the one-shot gate", err)
	}
}

// TestJoinedRequiresADrainedInstance checks that the join of an instance
// needs a drained instance.
//
// The Close of the instance returns, but the drain state of the instance
// still reports a live writer, so the instance did not join and the
// model reads the refusal of the call.
func TestJoinedRequiresADrainedInstance(t *testing.T) {
	f := newGateFixture(t, "a.txt")
	original := codemodeDrainSnapshot
	codemodeDrainSnapshot = func(*codemode.CodeMode) codemode.Snapshot {
		return codemode.Snapshot{LiveRuns: 1}
	}
	t.Cleanup(func() { codemodeDrainSnapshot = original })
	f.plan(gateCall("return 1;"))
	run := f.startRun(t)
	if _, err := run.Run(t.Context()); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	if !f.provider.sawFailure() {
		t.Fatal("the model saw no refusal of the instance that did not drain")
	}
	if !f.provider.saw("did not join") {
		t.Fatal("the model saw no refusal of the instance that did not join")
	}
}

// TestBackgroundBudgetIsRefused checks that the adapter refuses the
// budgets of the background mode.
//
// The background mode of the codemode package stays disabled, so a
// configuration that carries one of its budgets is refused by the
// constructor.
func TestBackgroundBudgetIsRefused(t *testing.T) {
	cases := []struct {
		name string
		cfg  codemode.Config
	}{
		{name: "yield", cfg: codemode.Config{YieldAfter: 1}},
		{name: "retention", cfg: codemode.Config{ResultRetention: 1}},
		{name: "records", cfg: codemode.Config{MaxRunRecords: 1}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			adapter, err := NewCodemode(testCase.cfg)
			if err == nil {
				t.Fatalf("the adapter accepted the budget of the background mode: %v", adapter)
			}
			if !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("the constructor returned %v, want ErrInvalidConfig", err)
			}
		})
	}
}

// TestParentRowsLoopGuardsTheNestedWrite checks that a nested codemode
// call stays inside the rows of its parent.
//
// The codemode registration names a path the outer call did not approve,
// so the nested call is refused before its script runs and the workspace
// keeps the bytes of the path.
func TestParentRowsLoopGuardsTheNestedWrite(t *testing.T) {
	f := newGateFixture(t, "a.txt", "c.txt")
	f.plan(llm.ToolUseBlock{Name: gateWrapperToolName, Input: json.RawMessage(`{}`)})
	run := f.startRun(t)
	if _, err := run.Run(t.Context()); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	result := f.wrapper.answered()
	if result == nil {
		t.Fatal("the wrapper tool answered nothing")
	}
	if !result.IsError() {
		t.Fatalf("the nested codemode call answered %q, want the refusal of the parent rows", result.Content)
	}
	if !strings.Contains(result.Content, "does not cover") {
		t.Fatalf("the nested codemode call answered %q, want the refusal of the parent rows", result.Content)
	}
	if executed := f.inner.executed(); executed != 0 {
		t.Fatalf("the inner tool ran %d times, want 0: the script ran although the call was refused", executed)
	}
	if content := f.content(t, "a.txt"); content != "one" {
		t.Fatalf("a.txt holds %q, want the untouched %q", content, "one")
	}
}

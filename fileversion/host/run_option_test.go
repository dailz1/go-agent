package host

// The iteration cap of a managed run and the mandatory options of a
// managed session.
//
// The cap of a run reaches the kernel as the per-call option of that run:
// a run that declares a cap stops at that cap, a run that declares no cap
// keeps the kernel's own default, and the cap of one run never reaches
// another run.
//
// The mandatory options of a session are installed last. A caller that
// hands its own store, tool hook, approval callback, round context
// provider or exit callback to the session cannot replace them: the
// managed run keeps the store of the session, the hook of the session,
// the approval of the session, the overlay of the session and the exit
// callback of the session.

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/store"
	"github.com/dailz1/go-agent/tool"
)

// kernelDefaultMaxIter is the iteration budget the kernel uses when no run
// declares one (agent/agent.go).
const kernelDefaultMaxIter = 25

// capTool is one trivial tool of the fixture. It counts its own
// executions, so a test sees that the tool ran and how often.
type capTool struct {
	// name is the name the model calls.
	name string

	// requiresApproval asks the kernel for an approval before the call.
	requiresApproval bool

	// executions counts the executions of the tool.
	executions atomic.Int64
}

// Info describes the tool.
func (t *capTool) Info() tool.ToolInfo {
	return tool.ToolInfo{
		Name:             t.name,
		Description:      "a trivial tool of the fixture",
		Parameters:       tool.NewParameterSchema(),
		RequiresApproval: t.requiresApproval,
	}
}

// Execute runs the tool.
func (t *capTool) Execute(context.Context, json.RawMessage) (*tool.ToolResult, error) {
	t.executions.Add(1)
	return tool.NewTextResult("done"), nil
}

// capProvider answers the model calls of the fixture.
//
// It asks for the tool on the rounds it was given and answers with a text
// after them: a run that asks on every round only ends at the iteration
// limit, a run that asks once ends at the text.
type capProvider struct {
	// toolName is the tool the provider asks for.
	toolName string

	// toolRounds is the number of rounds that ask for the tool. A
	// negative number asks on every round.
	toolRounds int

	mu       sync.Mutex
	calls    int
	messages [][]llm.Message
}

// Name names the provider.
func (p *capProvider) Name() string { return "host_cap_test" }

// Chat answers the call with a tool call or with a text.
func (p *capProvider) Chat(_ context.Context, messages []llm.Message, _ []tool.ToolInfo, _ ...llm.Option) (*llm.Message, *llm.Usage, error) {
	p.mu.Lock()
	p.calls++
	round := p.calls
	p.messages = append(p.messages, slices.Clone(messages))
	p.mu.Unlock()
	if p.toolRounds < 0 || round <= p.toolRounds {
		call := &llm.ToolUseBlock{
			ID:    fmt.Sprintf("call-%d", round),
			Name:  p.toolName,
			Input: json.RawMessage(`{}`),
		}
		message := llm.AssistantToolCallMessage(call)
		return &message, &llm.Usage{}, nil
	}
	message := llm.AssistantMessage("done")
	return &message, &llm.Usage{}, nil
}

// ChatStream refuses to stream, so the agent asks Chat instead.
func (p *capProvider) ChatStream(context.Context, []llm.Message, []tool.ToolInfo, ...llm.Option) (iter.Seq2[llm.Chunk, error], error) {
	return nil, llm.ErrStreamingNotSupported
}

// callCount reports how many model calls arrived.
func (p *capProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// seenMessages returns the messages of every model call.
func (p *capProvider) seenMessages() [][]llm.Message {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([][]llm.Message, 0, len(p.messages))
	for _, messages := range p.messages {
		out = append(out, slices.Clone(messages))
	}
	return out
}

// capFixture is a managed session over a registered copy and a bound
// thread, with the registrations and the agent options the caller hands
// in.
type capFixture struct {
	*sessionFixture

	// session is the managed session of the fixture.
	session *Session

	// provider answers the model calls of the fixture.
	provider *capProvider

	// owned is the session store the session borrows.
	owned *OwnedStore
}

// newCapFixture builds the fixture of the cap and of the mandatory
// options.
//
// The registrations of the caller are frozen into the session and the
// options of the caller are the options of the session: the mandatory
// options of a managed session are installed after them.
func newCapFixture(t *testing.T, provider *capProvider, registrations []Registration, options ...agent.Option) *capFixture {
	t.Helper()
	f := newSessionFixture(t)
	owned := f.ownStore(t, f.store)
	config := f.config(owned)
	config.Provider = provider
	config.Approval = func(tool.ToolInfo, json.RawMessage) bool { return true }
	config.AgentOptions = options
	config.Registrations = registrations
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
	first := qaCommitNode(t, t.Context(), handle, "cap:node-1", fileversion.NodeRequest{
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
	qaAppend(t, t.Context(), handle, "cap:project", &fileversion.ProjectOpenAsk{
		Project: "proj-1", MetaProjectID: "meta-1", ShortRadix: 36, ShortWidth: 6,
	}, &fileversion.ProjectOpenOut{AtUTCns: 1})
	qaAppend(t, t.Context(), handle, "cap:copy", &fileversion.CopyRegisterAsk{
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
	qaAppend(t, t.Context(), handle, "cap:bind", &fileversion.BindAsk{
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
	return &capFixture{sessionFixture: f, session: session, provider: provider, owned: owned}
}

// TestRunRequestMaxIterationsIsApplied checks that the iteration cap of a
// managed run reaches the kernel.
//
// A run that declares a cap stops at that cap: the model is asked exactly
// that many times and the tool of the last round is not executed, because
// the kernel declares it and skips it. A run that declares no cap runs to
// the kernel's own default.
func TestRunRequestMaxIterationsIsApplied(t *testing.T) {
	cases := []struct {
		name           string
		cap            int
		wantCalls      int
		wantExecutions int64
	}{
		{
			name:           "a declared cap stops the run at the cap",
			cap:            3,
			wantCalls:      3,
			wantExecutions: 2,
		},
		{
			name:           "no declared cap keeps the kernel default",
			cap:            0,
			wantCalls:      kernelDefaultMaxIter,
			wantExecutions: kernelDefaultMaxIter - 1,
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			tracer := &capTool{name: "cap_ping"}
			provider := &capProvider{toolName: tracer.name, toolRounds: -1}
			f := newCapFixture(t, provider, []Registration{{ID: "reg-cap", Tool: tracer, Policy: noWorkspacePolicy()}})
			run, err := f.session.NewRun(RunRequest{
				ThreadID:      "th-1",
				Input:         "go",
				HostRequestID: "req-cap",
				MaxIterations: test.cap,
			})
			if err != nil {
				t.Fatalf("NewRun: %v", err)
			}
			result, err := run.Run(t.Context())
			if err != nil {
				t.Fatalf("the run failed: %v", err)
			}
			if !result.Truncated {
				t.Error("the run was not truncated at the iteration limit")
			}
			if got := provider.callCount(); got != test.wantCalls {
				t.Errorf("the model was asked %d times, want %d", got, test.wantCalls)
			}
			if got := tracer.executions.Load(); got != test.wantExecutions {
				t.Errorf("the tool ran %d times, want %d", got, test.wantExecutions)
			}
		})
	}
}

// TestMandatoryOptionsWinOverCallerOptions checks that the five mandatory
// options of a managed session win over the options the caller hands in.
//
// The tool of the fixture asks for an approval, so the approval seam is
// live: the tool runs only because the approval of the session answered
// it. The store of the caller stays empty, the hook of the caller is
// never asked, the approval of the caller is never asked, the exit
// callback of the caller is never asked, and the model sees the overlay
// of the session.
func TestMandatoryOptionsWinOverCallerOptions(t *testing.T) {
	foreign, err := store.NewJSONL(filepath.Join(t.TempDir(), "caller-threads"))
	if err != nil {
		t.Fatalf("store.NewJSONL: %v", err)
	}
	tracer := &capTool{name: "cap_approved", requiresApproval: true}
	provider := &capProvider{toolName: tracer.name, toolRounds: 1}
	var callerHooks, callerApprovals, callerExits atomic.Int64
	f := newCapFixture(t, provider, []Registration{{ID: "reg-cap", Tool: tracer, Policy: noWorkspacePolicy()}},
		agent.WithStore(foreign),
		agent.WithToolExecutionHook(func(context.Context, agent.ToolHookCall) (string, error) {
			callerHooks.Add(1)
			return "", nil
		}),
		agent.WithApprovalFn(func(tool.ToolInfo, json.RawMessage) bool {
			callerApprovals.Add(1)
			return false
		}),
		agent.WithRoundContextProvider(func(context.Context, agent.RoundContextRequest) (string, error) {
			return "caller-overlay", nil
		}),
		agent.WithRunExitFn(func(agent.SettlementToken) { callerExits.Add(1) }),
	)
	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "go", HostRequestID: "req-options"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	result, err := run.Run(t.Context())
	if err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	if result.Truncated {
		t.Error("the run was truncated, want a run that ends at the text of the model")
	}
	if got := tracer.executions.Load(); got != 1 {
		t.Errorf("the tool ran %d times, want 1", got)
	}
	if got := callerHooks.Load(); got != 0 {
		t.Errorf("the tool hook of the caller was asked %d times, want none", got)
	}
	if got := callerApprovals.Load(); got != 0 {
		t.Errorf("the approval of the caller was asked %d times, want none", got)
	}
	if got := callerExits.Load(); got != 0 {
		t.Errorf("the exit callback of the caller was asked %d times, want none", got)
	}
	records, err := foreign.History(t.Context(), "th-1", 0)
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if len(records) != 0 {
		t.Errorf("the store of the caller holds %d records of the run, want none", len(records))
	}
	seen := provider.seenMessages()
	// The environment of the session carries four short codes and no
	// name: the marker is the line the session published for the round.
	line, err := run.RoundContext(t.Context(), agent.RoundContextRequest{Round: 0, ThreadID: "th-1"})
	if err != nil {
		t.Fatalf("RoundContext: %v", err)
	}
	if !capOverlaySeen(seen, line) {
		t.Errorf("the model saw no round context of the session: %v", seen)
	}
	if capOverlaySeen(seen, "caller-overlay") {
		t.Error("the model saw the round context of the caller")
	}
	run.mu.Lock()
	token := run.token
	run.mu.Unlock()
	if token == nil {
		t.Error("the exit callback of the session never ran")
	}
}

// capOverlaySeen reports that the model saw the marker.
func capOverlaySeen(rounds [][]llm.Message, marker string) bool {
	for _, messages := range rounds {
		for _, message := range messages {
			for _, block := range message.Content {
				text, ok := block.(*llm.TextBlock)
				if !ok {
					continue
				}
				if strings.Contains(text.Text, marker) {
					return true
				}
			}
		}
	}
	return false
}

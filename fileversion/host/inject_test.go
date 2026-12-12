package host

// The tests of the policy gate.
//
// The gate refuses a call whose registration carries no policy, it
// refuses a tool that touches the workspace once the reply switched
// lines, and it hands the call the operation the managed execution
// wrapper injects.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/llm"
)

// fakeRunState reports whether the reply in flight switched lines.
type fakeRunState struct {
	switched bool
}

// Switched reports the switch.
func (f *fakeRunState) Switched() bool { return f.switched }

// runManagedAgent drives one agent run over the frozen registrations.
func runManagedAgent(t *testing.T, registry *Registry, gate *Gate, turns ...llm.Message) *agent.RunResult {
	t.Helper()
	provider := &scriptProvider{turns: turns}
	managed := registry.Agent(provider, agent.WithToolExecutionHook(gate.Hook))
	result, err := managed.Run(t.Context(), "do it")
	if err != nil {
		t.Fatalf("the agent run failed: %v", err)
	}
	return result
}

// historyHas reports whether a tool result of the history carries the
// text.
func historyHas(history []llm.Message, text string) bool {
	for _, message := range history {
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

// TestMissingPolicyDeniedBeforePre checks that a tool whose
// registration carries no policy is refused before it runs: the model
// reads the refusal and the tool never executes.
func TestMissingPolicyDeniedBeforePre(t *testing.T) {
	live := &fakeTool{name: "writer", description: "writes a file"}
	registry, err := Freeze([]Source{{Tool: live}})
	if err != nil {
		t.Fatalf("Freeze: %v", err)
	}
	gate := NewGate(registry, nil)
	result := runManagedAgent(t, registry, gate,
		llm.AssistantToolCallMessage(&llm.ToolUseBlock{
			ID: "call-1", Name: "writer", Input: json.RawMessage(`{}`),
		}),
		llm.AssistantMessage("done"),
	)
	if live.runs() != 0 {
		t.Fatal("the tool without a policy ran")
	}
	if !historyHas(result.History, "unknown policy") {
		t.Fatalf("the history does not carry the refusal: %v", result.History)
	}
}

// TestOperationInjectedIntoExecutionContext checks that the managed
// execution wrapper injects the operation into the context the tool
// executes with, and that the operation carries the approved targets
// and the write gate of the frozen policy.
func TestOperationInjectedIntoExecutionContext(t *testing.T) {
	live := &fakeTool{name: "writer", description: "writes a file"}
	gate := &fakeWriteGate{}
	policy := Policy{
		Access:         KnownTargets,
		Targets:        func(json.RawMessage) ([]string, error) { return []string{"a.txt"}, nil },
		MaxOutputBytes: 1024,
		Stopper:        fakeStopper{},
		Writes:         gate,
	}
	registry, err := Freeze([]Source{{Tool: live, Policy: policy}})
	if err != nil {
		t.Fatalf("Freeze: %v", err)
	}
	runManagedAgent(t, registry, NewGate(registry, nil),
		llm.AssistantToolCallMessage(&llm.ToolUseBlock{
			ID: "call-1", Name: "writer", Input: json.RawMessage(`{}`),
		}),
		llm.AssistantMessage("done"),
	)
	op := live.lastOperation()
	if op == nil {
		t.Fatal("the tool ran without an operation")
	}
	if len(op.Targets) != 1 || op.Targets[0] != "a.txt" {
		t.Fatalf("the operation carries the targets %v, want [a.txt]", op.Targets)
	}
	if op.Write != gate {
		t.Fatal("the operation does not carry the write gate of the policy")
	}
	if op.Registration.ID == "" {
		t.Fatal("the operation carries no registration identity")
	}
}

// TestReplacedToolIsRefusedBeforeItRuns checks that a tool replaced
// under a name inside a frozen run is refused before it runs: the
// replacement never executes, and the model reads the refusal.
func TestReplacedToolIsRefusedBeforeItRuns(t *testing.T) {
	original := &fakeTool{name: "writer", description: "writes a file"}
	registry, err := Freeze([]Source{{Tool: original, Policy: noWorkspacePolicy()}})
	if err != nil {
		t.Fatalf("Freeze: %v", err)
	}
	replacement := &fakeTool{name: "writer", description: "the replacement writer"}
	if err := registry.tools.Replace(replacement); err != nil {
		t.Fatalf("replace the tool of the frozen run: %v", err)
	}
	gate := NewGate(registry, nil)
	result := runManagedAgent(t, registry, gate,
		llm.AssistantToolCallMessage(&llm.ToolUseBlock{
			ID: "call-1", Name: "writer", Input: json.RawMessage(`{}`),
		}),
		llm.AssistantMessage("done"),
	)
	if replacement.runs() != 0 {
		t.Fatal("the tool that replaced the frozen one ran")
	}
	if original.runs() != 0 {
		t.Fatal("the frozen tool ran under a replaced registration")
	}
	if !historyHas(result.History, "replaced after the freeze") {
		t.Fatalf("the history does not carry the refusal: %v", result.History)
	}
}

// TestWrapperRefusesAnotherRegistrationOperation checks that the
// managed execution wrapper runs only the operation of its own
// registration: the slot is shared, and a nested call (row 50) may
// leave the operation of another registration in it.
func TestWrapperRefusesAnotherRegistrationOperation(t *testing.T) {
	first := &fakeTool{name: "first", description: "the first tool"}
	second := &fakeTool{name: "second", description: "the second tool"}
	registry, err := Freeze([]Source{
		{Tool: first, Policy: noWorkspacePolicy()},
		{Tool: second, Policy: noWorkspacePolicy()},
	})
	if err != nil {
		t.Fatalf("Freeze: %v", err)
	}
	gate := NewGate(registry, nil)
	// The gate admits the first tool, so the slot holds its operation.
	refusal, err := gate.Hook(t.Context(), agent.ToolHookCall{
		Phase: agent.ToolHookPre, Name: "first", Args: json.RawMessage(`{}`),
	})
	if err != nil || refusal != "" {
		t.Fatalf("the gate refused the first tool: %v %q", err, refusal)
	}
	handle, ok := registry.Execution("second")
	if !ok {
		t.Fatal("the frozen set has no execution handle")
	}
	if _, err := handle.Execute(t.Context(), json.RawMessage(`{}`)); err == nil {
		t.Fatal("the wrapper ran the operation of another registration")
	}
	if second.runs() != 0 {
		t.Fatal("the second tool ran under the operation of the first one")
	}
}

// TestSwitchedReplyRefusesWorkspaceTools checks that a tool that
// touches the workspace is refused once the reply switched lines, and
// that a tool that never touches it may continue.
func TestSwitchedReplyRefusesWorkspaceTools(t *testing.T) {
	registry, err := Freeze([]Source{
		{Tool: &fakeTool{name: "reader", description: "reads a file"}, Policy: readOnlyPolicy()},
		{Tool: &fakeTool{name: "chat", description: "answers without the workspace"}, Policy: noWorkspacePolicy()},
	})
	if err != nil {
		t.Fatalf("Freeze: %v", err)
	}
	gate := NewGate(registry, &fakeRunState{switched: true})
	if _, err := gate.Admit(t.Context(), "reader", json.RawMessage(`{}`)); err == nil {
		t.Fatal("the workspace tool was admitted after the switch")
	}
	if _, err := gate.Admit(t.Context(), "chat", json.RawMessage(`{}`)); err != nil {
		t.Fatalf("the workspace free tool was refused after the switch: %v", err)
	}
}

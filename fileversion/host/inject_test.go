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
	managed := agent.New(provider, registry.ToolRegistry(), agent.WithToolExecutionHook(gate.Hook))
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

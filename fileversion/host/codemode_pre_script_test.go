package host

// The tests of the failures that stop a codemode call before its script
// runs.
//
// The preparation of a codemode call can fail before the script starts:
// the arguments are no JSON object, the arguments name no script, or the
// exposed registry of the instance holds no outer tool. The outer tool
// tells the model whether the script ran, so on these paths the model has
// to read that the script never started and which precondition failed.

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/tool"
)

// TestCodemodeCallWithNonObjectArgumentsDidNotRunTheScript checks that a
// call whose arguments are no JSON object says that the script never
// started.
//
// The model calls the tool with a bare string, so the arguments of the
// call are no JSON object and the script never runs.
func TestCodemodeCallWithNonObjectArgumentsDidNotRunTheScript(t *testing.T) {
	f := newGateFixture(t, "a.txt")
	f.plan(llm.ToolUseBlock{Name: codemodeToolName, Input: json.RawMessage(`"return 1;"`)})
	run := f.startRun(t)
	if _, err := run.Run(t.Context()); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	assertScriptDidNotRun(t, f, "are no JSON object")
}

// TestCodemodeCallWithoutCodeDidNotRunTheScript checks that a call whose
// arguments name no script says that the script never started.
//
// The model calls the tool with another parameter name, so the call names
// no script and the script never runs.
func TestCodemodeCallWithoutCodeDidNotRunTheScript(t *testing.T) {
	f := newGateFixture(t, "a.txt")
	f.plan(llm.ToolUseBlock{Name: codemodeToolName, Input: json.RawMessage(`{"script":"return 1;"}`)})
	run := f.startRun(t)
	if _, err := run.Run(t.Context()); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	assertScriptDidNotRun(t, f, "names no script")
}

// TestCodemodeCallWithoutOuterToolDidNotRunTheScript checks that a call
// whose instance holds no outer tool says that the script never started.
//
// The exposed registry of the instance holds no outer tool, so the
// instance cannot run the script and the script never runs.
func TestCodemodeCallWithoutOuterToolDidNotRunTheScript(t *testing.T) {
	f := newGateFixture(t, "a.txt")
	original := newCodemodeInstance
	newCodemodeInstance = func(ctx context.Context, adapter *Codemode, parent *writeGate, domain Domain) (codemodeInstance, error) {
		instance, err := original(ctx, adapter, parent, domain)
		if err != nil {
			return nil, err
		}
		real, ok := instance.(*CodemodeInstance)
		if !ok {
			return nil, fmt.Errorf("fileversion/host: the instance is no codemode instance")
		}
		real.exposed = tool.NewRegistry()
		return real, nil
	}
	t.Cleanup(func() { newCodemodeInstance = original })
	f.plan(gateCall("return 1;"))
	run := f.startRun(t)
	if _, err := run.Run(t.Context()); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	assertScriptDidNotRun(t, f, "holds no outer tool")
}

// assertScriptDidNotRun fails when the model did not read that the
// script never started, or did not read which precondition failed.
func assertScriptDidNotRun(t *testing.T, f *gateFixture, precondition string) {
	t.Helper()
	if !f.provider.sawFailure() {
		t.Fatal("the model saw no failure of the call")
	}
	if f.provider.saw("the script of the call ran") {
		t.Fatal("the model read that the script ran although it never started")
	}
	if !f.provider.saw("the script of the call did not run") {
		t.Fatal("the model read no statement that the script never started")
	}
	if !f.provider.saw(precondition) {
		t.Fatalf("the model read no statement about %q", precondition)
	}
}

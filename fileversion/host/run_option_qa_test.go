package host

// The manual QA walk of the iteration cap and of the mandatory options.
//
// The walk runs the real surface: a real repository, a real registered
// copy, a real bound thread and a real session store. It prints what the
// model was asked, what the tool did and which callback answered, so the
// transcript shows the run stopping at the cap and the host's callbacks
// answering instead of the caller's.

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/store"
	"github.com/dailz1/go-agent/tool"
)

// TestQAManagedRunIterationCapAndMandatoryOptions is the manual QA walk.
//
// It runs three managed runs: one with a declared cap, one without a cap
// and one with the five caller options installed. The transcript names
// the numbers a reader checks.
func TestQAManagedRunIterationCapAndMandatoryOptions(t *testing.T) {
	t.Run("a declared cap stops the run", func(t *testing.T) {
		tracer := &capTool{name: "qa_ping"}
		provider := &capProvider{toolName: tracer.name, toolRounds: -1}
		f := newCapFixture(t, provider, []Registration{{ID: "reg-qa", Tool: tracer, Policy: noWorkspacePolicy()}})
		run, err := f.session.NewRun(RunRequest{
			ThreadID:      "th-1",
			Input:         "go",
			HostRequestID: "req-qa-cap",
			MaxIterations: 1,
		})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		result, err := run.Run(t.Context())
		if err != nil {
			t.Fatalf("the run failed: %v", err)
		}
		t.Logf("run with MaxIterations=1: model calls=%d, tool executions=%d, truncated=%t",
			provider.callCount(), tracer.executions.Load(), result.Truncated)
	})

	t.Run("no declared cap keeps the kernel default", func(t *testing.T) {
		tracer := &capTool{name: "qa_ping"}
		provider := &capProvider{toolName: tracer.name, toolRounds: -1}
		f := newCapFixture(t, provider, []Registration{{ID: "reg-qa", Tool: tracer, Policy: noWorkspacePolicy()}})
		run, err := f.session.NewRun(RunRequest{
			ThreadID:      "th-1",
			Input:         "go",
			HostRequestID: "req-qa-default",
		})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		result, err := run.Run(t.Context())
		if err != nil {
			t.Fatalf("the run failed: %v", err)
		}
		t.Logf("run with MaxIterations=0: model calls=%d, tool executions=%d, truncated=%t, kernel default=%d",
			provider.callCount(), tracer.executions.Load(), result.Truncated, kernelDefaultMaxIter)
	})

	t.Run("the host's callbacks answer, not the caller's", func(t *testing.T) {
		foreign, err := store.NewJSONL(filepath.Join(t.TempDir(), "caller-threads"))
		if err != nil {
			t.Fatalf("store.NewJSONL: %v", err)
		}
		tracer := &capTool{name: "qa_approved", requiresApproval: true}
		provider := &capProvider{toolName: tracer.name, toolRounds: 1}
		var callerHooks, callerApprovals, callerExits atomic.Int64
		f := newCapFixture(t, provider, []Registration{{ID: "reg-qa", Tool: tracer, Policy: noWorkspacePolicy()}},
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
		run, err := f.session.NewRun(RunRequest{
			ThreadID:      "th-1",
			Input:         "go",
			HostRequestID: "req-qa-options",
		})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		result, err := run.Run(t.Context())
		if err != nil {
			t.Fatalf("the run failed: %v", err)
		}
		records, err := foreign.History(t.Context(), "th-1", 0)
		if err != nil {
			t.Fatalf("History: %v", err)
		}
		seen := provider.seenMessages()
		t.Logf("run with the caller's options: tool executions=%d, caller tool hooks=%d, caller approvals=%d, caller exits=%d, foreign records=%d, host overlay seen=%t, caller overlay seen=%t, truncated=%t",
			tracer.executions.Load(), callerHooks.Load(), callerApprovals.Load(), callerExits.Load(),
			len(records), capOverlaySeen(seen, "copy=copy-1"), capOverlaySeen(seen, "caller-overlay"), result.Truncated)
	})
}

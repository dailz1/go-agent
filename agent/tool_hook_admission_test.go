package agent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/agenttest"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/tool"
)

func TestToolExecutionHook_SkipsUnknownRejectedAndTerminal(t *testing.T) {
	for _, tc := range []struct {
		name, call, content string
		approval            ApprovalFunc
		opts                []RunOption
	}{
		{"unknown", "unknown", "not found", nil, nil},
		{"rejected", "protected", "rejected by user", func(tool.ToolInfo, json.RawMessage) bool { return false }, nil},
		{"no_callback", "protected", "no approval callback", nil, nil},
		{"terminal", "allowed", "iteration limit", nil, []RunOption{RunWithMaxIter(1)}},
		{"allowed_control", "allowed", "allowed", nil, nil},
		{"approved_control", "protected", "protected", func(tool.ToolInfo, json.RawMessage) bool { return true }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			protected := &hookTestTool{name: "protected", info: tool.ToolInfo{RequiresApproval: true}}
			allowed := &hookTestTool{name: "allowed"}
			wantPre := !strings.HasSuffix(tc.name, "_control")
			var pre []string
			a := newHookRun(parallelToolCalls(tc.call), []tool.Tool{protected, allowed}, WithApprovalFn(tc.approval),
				WithToolExecutionHook(func(_ context.Context, call ToolHookCall) (string, error) {
					if call.Phase == ToolHookPre {
						pre = append(pre, call.Name)
					}
					return "", nil
				}))
			events, errs := runHookStream(t, context.Background(), a, tc.opts...)
			var results []*tool.ToolResult
			for _, event := range events {
				if event, ok := event.(ToolResultEvent); ok {
					results = append(results, event.Result)
				}
			}
			var want []string
			if !wantPre {
				want = []string{tc.call}
			}
			if len(errs) != 0 || len(results) != 1 || results[0].IsError() != wantPre ||
				!strings.Contains(results[0].Content, tc.content) || !slices.Equal(pre, want) ||
				len(protected.args)+len(allowed.args) != len(want) {
				t.Fatalf("Pre = %v (want %v), results = %+v, execution counts = %d/%d, errors = %v",
					pre, want, results, len(protected.args), len(allowed.args), errs)
			}
		})
	}
}

func TestToolExecutionHook_PreRefusalIsSoftResult(t *testing.T) {
	const refusal = "denied: %s"
	handle := &hookTestTool{name: "one"}
	var phases []ToolHookPhase
	a := newHookRun(parallelToolCalls("one"), []tool.Tool{handle}, WithToolExecutionHook(func(_ context.Context, call ToolHookCall) (string, error) {
		phases = append(phases, call.Phase)
		return refusal, nil
	}))
	events, errs := runHookStream(t, context.Background(), a)
	var result *tool.ToolResult
	var done bool
	for _, event := range events {
		switch event := event.(type) {
		case ToolResultEvent:
			result = event.Result
		case DoneEvent:
			done = messageText(&event.Message) == "done" && !event.Truncated
		}
	}
	if len(errs) != 0 || result == nil || !result.IsError() || result.Content != refusal || !done ||
		len(handle.args) != 0 || !slices.Equal(phases, []ToolHookPhase{ToolHookPre}) {
		t.Fatalf("result = %+v, done = %t, errors = %v, executes = %d, phases = %v", result, done, errs, len(handle.args), phases)
	}
}

func TestToolExecutionHook_PreErrorIsHardError(t *testing.T) {
	cause := errors.New("pre failure")
	for _, tc := range []struct {
		name string
		hook ToolExecutionHook
	}{
		{"error", func(context.Context, ToolHookCall) (string, error) { return "also refused", cause }},
		{"panic", func(context.Context, ToolHookCall) (string, error) { panic("pre failure") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handle := &hookTestTool{name: "one"}
			a := newHookRun(parallelToolCalls("one"), []tool.Tool{handle}, WithToolExecutionHook(tc.hook))
			events, errs := runHookStream(t, context.Background(), a)
			if len(handle.args) != 0 || len(events) != 1 || len(errs) != 1 ||
				!strings.Contains(errs[0].Error(), `iteration 0: tool "one" pre hook: `) ||
				!strings.Contains(errs[0].Error(), cause.Error()) ||
				(tc.name == "error" && !errors.Is(errs[0], cause)) {
				t.Fatalf("errors = %v, execute calls = %d, events = %v", errs, len(handle.args), events)
			}
		})
	}
}

func TestToolExecutionHook_CancelledAfterPreSkipsExecuteAndPost(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	handle := &hookTestTool{name: "one"}
	var phases []ToolHookPhase
	a := newHookRun(parallelToolCalls("one"), []tool.Tool{handle}, WithToolExecutionHook(func(_ context.Context, call ToolHookCall) (string, error) {
		phases = append(phases, call.Phase)
		cancel()
		return "", nil
	}))
	events, errs := runHookStream(t, ctx, a)
	if len(errs) != 1 || !errors.Is(errs[0], context.Canceled) || len(events) != 1 ||
		len(handle.args) != 0 || !slices.Equal(phases, []ToolHookPhase{ToolHookPre}) {
		t.Fatalf("errors = %v, execute calls = %d, phases = %v, events = %v", errs, len(handle.args), phases, events)
	}
}

func TestToolExecutionHook_OnlyDirectDispatch(t *testing.T) {
	scripted := func(handle *hookTestTool, opts ...Option) (*Agent, *agenttest.ScriptedProvider) {
		reg := tool.NewRegistry()
		reg.MustRegister(handle)
		calls := parallelToolCalls(handle.name)
		provider := agenttest.NewScriptedProvider(
			hookToolExchange([]llm.Message{llm.UserMessage("go")}, reg.List(), calls),
			hookDoneExchange(hookHistory(calls, tool.NewTextResult(handle.name)), reg.List()),
		)
		return New(provider, reg, append(opts, WithLogger(discardLogger()))...), provider
	}
	inner := &hookTestTool{name: "inner"}
	child, childProvider := scripted(inner)
	wrapper := &hookTestTool{name: "wrapper", execute: func(ctx context.Context, _ json.RawMessage) (*tool.ToolResult, error) {
		if _, err := child.Run(ctx, "go"); err != nil {
			return nil, err
		}
		return tool.NewTextResult("wrapper"), nil
	}}
	type observation struct {
		name  string
		phase ToolHookPhase
	}
	var seen []observation
	parent, parentProvider := scripted(wrapper, WithToolExecutionHook(func(_ context.Context, call ToolHookCall) (string, error) {
		seen = append(seen, observation{call.Name, call.Phase})
		return "", nil
	}))
	if _, err := parent.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(childProvider.Verify(), parentProvider.Verify()); err != nil {
		t.Fatal(err)
	}
	want := []observation{{"wrapper", ToolHookPre}, {"wrapper", ToolHookPost}}
	if !slices.Equal(seen, want) || len(inner.args) != 1 {
		t.Fatalf("observed hook calls = %v, inner executes = %d; want %v and one inner execution", seen, len(inner.args), want)
	}
}

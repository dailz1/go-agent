package agent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/dailz1/go-agent/agenttest"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/store"
	"github.com/dailz1/go-agent/tool"
)

type hookTestTool struct {
	name    string
	info    tool.ToolInfo
	execute func(context.Context, json.RawMessage) (*tool.ToolResult, error)
	mu      sync.Mutex
	args    []string
}

func (t *hookTestTool) Info() tool.ToolInfo {
	info := t.info
	info.Name = t.name
	return info
}

func (t *hookTestTool) Execute(ctx context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	t.mu.Lock()
	t.args = append(t.args, string(args))
	t.mu.Unlock()
	if t.execute == nil {
		return tool.NewTextResult(t.name), nil
	}
	return t.execute(ctx, args)
}

func hookToolExchange(history []llm.Message, tools []tool.ToolInfo, calls []*llm.ToolUseBlock) agenttest.Exchange {
	return agenttest.Exchange{
		Method: agenttest.MethodChatStream, Request: agenttest.Request{Messages: history, Tools: tools},
		StreamChunks: parallelToolRound(calls),
	}
}

func hookDoneExchange(history []llm.Message, tools []tool.ToolInfo) agenttest.Exchange {
	return agenttest.Exchange{
		Method: agenttest.MethodChatStream, Request: agenttest.Request{Messages: history, Tools: tools},
		StreamChunks: []llm.Chunk{&llm.TextDeltaChunk{Text: "done"}, &llm.DoneChunk{FinishReason: "stop"}},
	}
}

func hookHistory(calls []*llm.ToolUseBlock, results ...*tool.ToolResult) []llm.Message {
	history := []llm.Message{llm.UserMessage("go"), llm.AssistantToolCallMessage(calls...)}
	for i, result := range results {
		history = append(history, llm.ToolResultMessage(calls[i].ID, result))
	}
	return history
}

func newHookAgent(t *testing.T, concurrency int, hook ToolExecutionHook, tools ...tool.Tool) (*Agent, *agenttest.ScriptedProvider) {
	t.Helper()
	reg := tool.NewRegistry()
	for _, handle := range tools {
		reg.MustRegister(handle)
	}
	calls := parallelToolCalls("one", "two")
	provider := agenttest.NewScriptedProvider(
		hookToolExchange([]llm.Message{llm.UserMessage("go")}, reg.List(), calls),
		hookDoneExchange(hookHistory(calls, tool.NewTextResult("one"), tool.NewTextResult("two")), reg.List()),
	)
	return New(provider, reg, WithToolConcurrency(concurrency), WithToolExecutionHook(hook), WithLogger(discardLogger())), provider
}

func TestWithToolExecutionHook_NewStoresCallback(t *testing.T) {
	hook := func(context.Context, ToolHookCall) (string, error) { return "configured", nil }
	a := New(NewMockProvider(), tool.NewRegistry(), WithToolExecutionHook(hook))
	if a.toolExecutionHook == nil {
		t.Fatal("configured hook is nil")
	}
	if got, err := a.toolExecutionHook(context.Background(), ToolHookCall{}); got != "configured" || err != nil {
		t.Fatalf("stored callback returned %q, %v", got, err)
	}
	a = New(NewMockProvider(), tool.NewRegistry(), WithToolExecutionHook(hook), WithToolExecutionHook(nil))
	if a.toolExecutionHook != nil {
		t.Fatal("explicit nil did not clear the hook")
	}
}

func TestToolRoundIsSerial(t *testing.T) {
	hook := func(context.Context, ToolHookCall) (string, error) { return "", nil }
	for _, tc := range []struct {
		name string
		n    int
		hook ToolExecutionHook
		want bool
	}{
		{"one_absent", 1, nil, true},
		{"one_installed", 1, hook, true},
		{"two_absent", 2, nil, false},
		{"two_installed", 2, hook, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := New(NewMockProvider(), tool.NewRegistry(), WithToolConcurrency(tc.n), WithToolExecutionHook(tc.hook))
			if got := a.toolRoundIsSerial(); got != tc.want {
				t.Errorf("toolRoundIsSerial() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestToolExecutionHook_AbsentKeepsParallelPath(t *testing.T) {
	var baseline []string
	for _, tc := range []struct {
		name string
		opts []Option
	}{
		{"omitted", nil},
		{"explicit_nil", []Option{WithToolExecutionHook(nil)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			one, two := make(chan struct{}), make(chan struct{})
			reg := tool.NewRegistry()
			for name, signal := range map[string]chan struct{}{"one": one, "two": two} {
				reg.MustRegister(&parallelTestTool{info: tool.ToolInfo{Name: name}, execute: func(ctx context.Context, _ json.RawMessage) (*tool.ToolResult, error) {
					close(signal)
					select {
					case <-release:
						return tool.NewTextResult(name), nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}})
			}
			a := New(parallelProvider(parallelToolCalls("one", "two")), reg,
				append([]Option{WithToolConcurrency(2), WithLogger(discardLogger())}, tc.opts...)...)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			var history []llm.Message
			var kinds []string
			var runErr error
			go func() {
				defer close(done)
				seq, err := a.RunStream(ctx, "go")
				if err != nil {
					runErr = err
					return
				}
				for event, err := range seq {
					if err != nil {
						runErr = err
						return
					}
					kinds = append(kinds, event.eventType())
					if event, ok := event.(DoneEvent); ok {
						history = event.History
					}
				}
			}()
			defer func() { cancel(); unblock(); <-done }()
			waitParallelSignal(t, one)
			waitParallelSignal(t, two)
			unblock()
			waitParallelSignal(t, done)
			if runErr != nil {
				t.Fatal(runErr)
			}
			got := historyResultBlocks(history)
			if len(got) != 2 || got[0].ToolUseID != "c1" || got[0].Content != "one" || got[1].ToolUseID != "c2" || got[1].Content != "two" {
				t.Fatalf("history results = %+v; want c1/one then c2/two", got)
			}
			if tc.opts == nil {
				baseline = kinds
			} else if !slices.Equal(kinds, baseline) {
				t.Fatalf("events = %v, want %v", kinds, baseline)
			}
		})
	}
}

func runHookStream(t *testing.T, ctx context.Context, a *Agent, opts ...RunOption) ([]AgentEvent, []error) {
	t.Helper()
	seq, err := a.RunStream(ctx, "go", opts...)
	return collectEvents(t, seq, err)
}

func newHookRun(calls []*llm.ToolUseBlock, handles []tool.Tool, opts ...Option) *Agent {
	reg := tool.NewRegistry()
	for _, handle := range handles {
		reg.MustRegister(handle)
	}
	return New(parallelProvider(calls), reg, append([]Option{WithLogger(discardLogger())}, opts...)...)
}

func TestToolHookCall_ArgsAndResultAreIsolated(t *testing.T) {
	calls := parallelToolCalls("one")
	const input = `{"x":1}`
	calls[0].Input = json.RawMessage(input)
	handle := &hookTestTool{name: "one"}
	var pre int
	a := newHookRun(calls, []tool.Tool{handle}, WithToolExecutionHook(func(_ context.Context, call ToolHookCall) (string, error) {
		if call.Phase == ToolHookPre {
			pre++
			if string(call.Args) != input {
				t.Errorf("Pre Args = %s, want %s", call.Args, input)
			} else {
				call.Args[5] = '9'
			}
		}
		return "", nil
	}))
	_, errs := runHookStream(t, context.Background(), a)
	if len(errs) != 0 || pre != 1 || !slices.Equal(handle.args, []string{input}) {
		t.Fatalf("errors = %v, Pre count = %d, Execute args = %q; want success, one Pre, [%s]", errs, pre, handle.args, input)
	}
}

func TestToolExecutionHook_ForcesSerialOrdering(t *testing.T) {
	var order []string
	one := &hookTestTool{name: "one", execute: func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
		order = append(order, "execute one")
		return tool.NewTextResult("one"), nil
	}}
	two := &hookTestTool{name: "two", execute: func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
		order = append(order, "execute two")
		return tool.NewTextResult("two"), nil
	}}
	// Protect the recorder even if the route regresses to parallel workers.
	var mu sync.Mutex
	for _, handle := range []*hookTestTool{one, two} {
		execute := handle.execute
		handle.execute = func(ctx context.Context, args json.RawMessage) (*tool.ToolResult, error) {
			mu.Lock()
			defer mu.Unlock()
			return execute(ctx, args)
		}
	}
	a, provider := newHookAgent(t, 2, func(_ context.Context, call ToolHookCall) (string, error) {
		if call.Phase == ToolHookPre {
			order = append(order, "pre "+call.Name)
		}
		return "", nil
	}, one, two)
	_, errs := runHookStream(t, context.Background(), a)
	want := []string{"pre one", "execute one", "pre two", "execute two"}
	if len(errs) != 0 || !slices.Equal(order, want) {
		t.Fatalf("order = %v, errors = %v; want %v and success", order, errs, want)
	}
	if err := provider.Verify(); err != nil {
		t.Fatal(err)
	}
}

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

func TestToolExecutionHook_ResumedRoundNumber(t *testing.T) {
	ctx := context.Background()
	first, second := parallelToolCalls("one"), parallelToolCalls("one")
	first[0].Input = json.RawMessage(`{"round":0}`)
	second[0].ID, second[0].Input = "resumed", json.RawMessage(`{"round":1}`)
	handle := &hookTestTool{name: "one"}
	reg := tool.NewRegistry()
	reg.MustRegister(handle)
	provider := NewMockStreamingProvider([][]llm.Chunk{parallelToolRound(first), parallelToolRound(second), textChunks("done")})
	var rounds []int
	var ids []string
	a := New(provider, reg, WithStore(store.NewMemory()), WithLogger(discardLogger()),
		WithToolExecutionHook(func(_ context.Context, call ToolHookCall) (string, error) {
			if call.Phase == ToolHookPre {
				rounds = append(rounds, call.Round)
				ids = append(ids, call.CallID)
			}
			return "", nil
		}))
	seq, err := a.RunStream(ctx, "go", WithThread("t"))
	if err != nil {
		t.Fatal(err)
	}
	for event, err := range seq {
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := event.(ToolResultEvent); ok {
			break
		}
	}
	if got, err := a.ResumeThread(ctx, "t"); err != nil || messageText(&got.Message) != "done" {
		t.Fatalf("ResumeThread = %+v, %v", got, err)
	}
	if !slices.Equal(handle.args, []string{string(first[0].Input), string(second[0].Input)}) ||
		!slices.Equal(rounds, []int{0, 1}) || !slices.Equal(ids, []string{first[0].ID, second[0].ID}) {
		t.Fatalf("executes = %q, Pre rounds = %v, IDs = %v", handle.args, rounds, ids)
	}
}

func TestToolExecutionHook_ThreadIDEphemeralAndDurable(t *testing.T) {
	for _, thread := range []string{"", "test-thread"} {
		name := "ephemeral"
		var opts []RunOption
		if thread != "" {
			name, opts = "durable", []RunOption{WithThread(thread)}
		}
		t.Run(name, func(t *testing.T) {
			var threads []string
			a := newHookRun(parallelToolCalls("one"), []tool.Tool{&hookTestTool{name: "one"}}, WithStore(store.NewMemory()),
				WithToolExecutionHook(func(_ context.Context, call ToolHookCall) (string, error) {
					if call.Phase == ToolHookPre {
						threads = append(threads, call.ThreadID)
					}
					return "", nil
				}))
			if _, err := a.Run(context.Background(), "go", opts...); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(threads, []string{thread}) {
				t.Fatalf("Pre thread IDs = %q, want [%q]", threads, thread)
			}
		})
	}
}

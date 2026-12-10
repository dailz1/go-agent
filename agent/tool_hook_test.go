package agent

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"

	"github.com/dailz1/go-agent/agenttest"
	"github.com/dailz1/go-agent/llm"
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
			} else if baseline != nil && !slices.Equal(kinds, baseline) {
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
		} else if call.Phase == ToolHookPost {
			order = append(order, "post "+call.Name)
		}
		return "", nil
	}, one, two)
	_, errs := runHookStream(t, context.Background(), a)
	want := []string{"pre one", "execute one", "post one", "pre two", "execute two", "post two"}
	if len(errs) != 0 || !slices.Equal(order, want) {
		t.Fatalf("order = %v, errors = %v; want %v and success", order, errs, want)
	}
	if err := provider.Verify(); err != nil {
		t.Fatal(err)
	}
}

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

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

func TestToolHookCall_ArgsAndResultAreIsolated(t *testing.T) {
	calls := parallelToolCalls("one")
	const input = `{"x":1}`
	calls[0].Input = json.RawMessage(input)
	handle := &hookTestTool{name: "one"}
	var pre, post int
	a := newHookRun(calls, []tool.Tool{handle}, WithToolExecutionHook(func(_ context.Context, call ToolHookCall) (string, error) {
		if call.Phase == ToolHookPre {
			pre++
			if string(call.Args) != input {
				t.Errorf("Pre Args = %s, want %s", call.Args, input)
			} else {
				call.Args[5] = '9'
			}
		} else if call.Phase == ToolHookPost {
			post++
			if string(call.Args) != input || call.Result == nil || call.Err != nil {
				t.Errorf("unexpected Post call: %+v", call)
			} else {
				call.Args[5] = '8'
				call.Result.Content = "rewritten"
			}
		}
		return "", nil
	}))
	events, errs := runHookStream(t, context.Background(), a)
	if len(errs) != 0 || pre != 1 || post != 1 || !slices.Equal(handle.args, []string{input}) {
		t.Fatalf("errors = %v, Pre/Post counts = %d/%d, Execute args = %q; want success, one of each, [%s]", errs, pre, post, handle.args, input)
	}
	if result := onlyHookResult(t, events); result.Content != "one" {
		t.Fatalf("delivered result = %q, want one", result.Content)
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
	rounds := map[ToolHookPhase][]int{}
	ids := map[ToolHookPhase][]string{}
	a := New(provider, reg, WithStore(store.NewMemory()), WithLogger(discardLogger()),
		WithToolExecutionHook(func(_ context.Context, call ToolHookCall) (string, error) {
			rounds[call.Phase] = append(rounds[call.Phase], call.Round)
			ids[call.Phase] = append(ids[call.Phase], call.CallID)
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
	if !slices.Equal(handle.args, []string{string(first[0].Input), string(second[0].Input)}) {
		t.Fatalf("executes = %q, want exactly one per round", handle.args)
	}
	for _, phase := range []ToolHookPhase{ToolHookPre, ToolHookPost} {
		if !slices.Equal(rounds[phase], []int{0, 1}) || !slices.Equal(ids[phase], []string{first[0].ID, second[0].ID}) {
			t.Errorf("phase %v rounds = %v, IDs = %v", phase, rounds[phase], ids[phase])
		}
	}
}

func onlyHookResult(t *testing.T, events []AgentEvent) *tool.ToolResult {
	t.Helper()
	var results []*tool.ToolResult
	for _, event := range events {
		if event, ok := event.(ToolResultEvent); ok {
			results = append(results, event.Result)
		}
	}
	if len(results) != 1 || results[0] == nil {
		t.Fatalf("expected one non-nil ToolResultEvent, got %v", results)
	}
	return results[0]
}

func TestToolExecutionHook_ExecuteExactlyOnce(t *testing.T) {
	for _, panicPost := range []bool{false, true} {
		name := "success"
		if panicPost {
			name = "post_panics"
		}
		t.Run(name, func(t *testing.T) {
			handle := &hookTestTool{name: "one"}
			var seen []int
			a := newHookRun(parallelToolCalls("one"), []tool.Tool{handle},
				WithToolExecutionHook(func(_ context.Context, call ToolHookCall) (string, error) {
					seen = append(seen, len(handle.args))
					if panicPost && call.Phase == ToolHookPost {
						panic("post failed")
					}
					return "", nil
				}))
			_, errs := runHookStream(t, context.Background(), a)
			if len(handle.args) != 1 || !slices.Equal(seen, []int{0, 1}) || (len(errs) != 0) != panicPost {
				t.Fatalf("executes = %d, execute counts seen by hook = %v, errors = %v", len(handle.args), seen, errs)
			}
		})
	}
}

func TestToolExecutionHook_PostAfterToolPanic(t *testing.T) {
	var order []string
	handle := &hookTestTool{name: "one", execute: func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
		defer func() { order = append(order, "tool unwound") }()
		panic("tool failed")
	}}
	a := newHookRun(parallelToolCalls("one"), []tool.Tool{handle},
		WithToolExecutionHook(func(_ context.Context, call ToolHookCall) (string, error) {
			if call.Phase == ToolHookPost {
				order = append(order, "post")
			}
			return "", nil
		}))
	events, errs := runHookStream(t, context.Background(), a)
	if len(errs) != 0 || !slices.Equal(order, []string{"tool unwound", "post"}) || !onlyHookResult(t, events).IsError() {
		t.Fatalf("order = %v, run errors = %v; want unwound then Post and a soft result", order, errs)
	}
}

func TestToolExecutionHook_PostRunsWhenCtxCancelledDuringExecute(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	handle := &hookTestTool{name: "one"}
	var toolCtx, postCtx context.Context
	var postCount int
	var postCtxErr, postToolErr error
	handle.execute = func(ctx context.Context, _ json.RawMessage) (*tool.ToolResult, error) {
		toolCtx = ctx
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	a := newHookRun(parallelToolCalls("one"), []tool.Tool{handle},
		WithToolExecutionHook(func(ctx context.Context, call ToolHookCall) (string, error) {
			if call.Phase == ToolHookPost {
				postCount++
				postCtx, postCtxErr, postToolErr = ctx, ctx.Err(), call.Err
			}
			return "", nil
		}))
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		_, runErr = a.Run(ctx, "go")
	}()
	waitParallelSignal(t, started)
	cancel()
	waitParallelSignal(t, done)
	if postCount != 1 || toolCtx != ctx || !errors.Is(postToolErr, context.Canceled) || !errors.Is(runErr, context.Canceled) {
		t.Fatalf("Post count = %d, Execute got original ctx = %t, Post tool error = %v, run error = %v",
			postCount, toolCtx == ctx, postToolErr, runErr)
	}
	if postCtx != toolCtx || postCtxErr != context.Canceled {
		t.Fatalf("Post got same ctx = %t, ctx.Err() = %v; want same cancelled context", postCtx == toolCtx, postCtxErr)
	}
}

func TestToolExecutionHook_PostSeesPanicAndGoError(t *testing.T) {
	cause := errors.New("execute failed")
	for _, tc := range []struct {
		name, wantSoft string
		execute        func(context.Context, json.RawMessage) (*tool.ToolResult, error)
	}{
		{"panic", "panicked: tool panic", func(context.Context, json.RawMessage) (*tool.ToolResult, error) { panic("tool panic") }},
		{"empty_success", "returned nil result", func(context.Context, json.RawMessage) (*tool.ToolResult, error) { return nil, nil }},
		{"go_error", "", func(context.Context, json.RawMessage) (*tool.ToolResult, error) { return nil, cause }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts []ToolHookCall
			handle := &hookTestTool{name: "one", execute: tc.execute}
			a := newHookRun(parallelToolCalls("one"), []tool.Tool{handle},
				WithToolExecutionHook(func(_ context.Context, call ToolHookCall) (string, error) {
					if call.Phase == ToolHookPost {
						posts = append(posts, call)
					}
					return "", nil
				}))
			events, errs := runHookStream(t, context.Background(), a)
			if len(posts) != 1 {
				t.Fatalf("Post calls = %d, want 1", len(posts))
			}
			post := posts[0]
			if tc.wantSoft == "" {
				if post.Result != nil || !errors.Is(post.Err, cause) || len(errs) != 1 || !errors.Is(errs[0], cause) {
					t.Fatalf("Post result = %+v, Post error = %v, run errors = %v", post.Result, post.Err, errs)
				}
				return
			}
			if post.Err != nil || post.Result == nil || !post.Result.IsError() || !strings.Contains(post.Result.Content, tc.wantSoft) ||
				len(errs) != 0 || onlyHookResult(t, events).Content != post.Result.Content {
				t.Fatalf("Post result = %+v, Post error = %v, run errors = %v", post.Result, post.Err, errs)
			}
		})
	}
}

func TestToolExecutionHook_PostCannotRewriteResult(t *testing.T) {
	original := &tool.ToolResult{Content: "original", Data: json.RawMessage(`{"x":1}`),
		Images: []tool.Image{{MIMEType: "image/png", Data: []byte{1, 2}}}}
	handle := &hookTestTool{name: "one", execute: func(context.Context, json.RawMessage) (*tool.ToolResult, error) { return original, nil }}
	var post bool
	a := newHookRun(parallelToolCalls("one"), []tool.Tool{handle}, WithToolExecutionHook(func(_ context.Context, call ToolHookCall) (string, error) {
		if call.Phase == ToolHookPost {
			post = true
			call.Result.Content = "tampered"
			call.Result.Data[5] = '9'
			call.Result.Images[0].Data[0] = 9
			call.Result.Images[0].MIMEType = "image/jpeg"
			call.Result.Status = tool.ResultError
		}
		return "", nil
	}))
	events, errs := runHookStream(t, context.Background(), a)
	if !post || len(errs) != 0 {
		t.Fatalf("Post ran = %t, errors = %v", post, errs)
	}
	for _, result := range []*tool.ToolResult{original, onlyHookResult(t, events)} {
		if result.Content != "original" || string(result.Data) != `{"x":1}` || result.IsError() ||
			result.Images[0].MIMEType != "image/png" || !slices.Equal(result.Images[0].Data, []byte{1, 2}) {
			t.Errorf("Post changed result: %+v", result)
		}
	}
	done, ok := events[len(events)-1].(DoneEvent)
	if !ok {
		t.Fatalf("final event = %T, want DoneEvent", events[len(events)-1])
	}
	results := historyResultBlocks(done.History)
	if len(results) != 1 || results[0].Content != "original" || results[0].IsError ||
		results[0].Images[0].MIMEType != "image/png" || !slices.Equal(results[0].Images[0].Data, []byte{1, 2}) {
		t.Fatalf("Post changed history: %+v", results)
	}
}

func TestToolExecutionHook_PostFailureIsHardError(t *testing.T) {
	cause := errors.New("post failure")
	for _, tc := range []struct {
		name string
		hook func() (string, error)
	}{
		{"refusal", func() (string, error) { return cause.Error(), nil }},
		{"error", func() (string, error) { return "", cause }},
		{"panic", func() (string, error) { panic(cause.Error()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			one, two := &hookTestTool{name: "one"}, &hookTestTool{name: "two"}
			a := newHookRun(parallelToolCalls("one", "two"), []tool.Tool{one, two},
				WithToolConcurrency(2), WithToolExecutionHook(func(_ context.Context, call ToolHookCall) (string, error) {
					if call.Phase == ToolHookPost {
						return tc.hook()
					}
					return "", nil
				}))
			events, errs := runHookStream(t, context.Background(), a)
			if len(errs) != 1 || !strings.Contains(errs[0].Error(), `iteration 0: tool "one" post hook: `) ||
				!strings.Contains(errs[0].Error(), cause.Error()) || (tc.name == "error" && !errors.Is(errs[0], cause)) ||
				len(events) != 2 || len(one.args) != 1 || len(two.args) != 0 {
				t.Fatalf("errors = %v, events = %v, execution counts = %d/%d", errs, events, len(one.args), len(two.args))
			}
		})
	}
}

func TestToolExecutionHook_ToolAndPostErrorsJoined(t *testing.T) {
	toolErr, postErr, laterErr := errors.New("tool failed"), errors.New("post failed"), errors.New("later failed")
	one := &hookTestTool{name: "one", execute: func(context.Context, json.RawMessage) (*tool.ToolResult, error) { return nil, toolErr }}
	two := &hookTestTool{name: "two", execute: func(context.Context, json.RawMessage) (*tool.ToolResult, error) { return nil, laterErr }}
	a := newHookRun(parallelToolCalls("one", "two"), []tool.Tool{one, two}, WithToolConcurrency(2),
		WithToolExecutionHook(func(_ context.Context, call ToolHookCall) (string, error) {
			if call.Phase == ToolHookPost {
				return "", postErr
			}
			return "", nil
		}))
	events, errs := runHookStream(t, context.Background(), a)
	if len(errs) != 1 || !errors.Is(errs[0], toolErr) || !errors.Is(errs[0], postErr) || errors.Is(errs[0], laterErr) ||
		len(events) != 2 || len(one.args) != 1 || len(two.args) != 0 {
		t.Fatalf("errors = %v, events = %v, executes = %d/%d; want joined first tool and first Post errors only",
			errs, events, len(one.args), len(two.args))
	}
}

func TestToolExecutionHook_ResultRecordedBeforeEvent(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	const thread = "t"
	hasResult := func() bool {
		state, err := st.Latest(ctx, thread)
		if err != nil {
			t.Fatal(err)
		}
		for _, record := range state.Tail {
			if record.Kind == store.KindRoundResult {
				return true
			}
		}
		return false
	}
	var order []string
	a := newHookRun(parallelToolCalls("one"), []tool.Tool{&hookTestTool{name: "one"}}, WithStore(st),
		WithToolExecutionHook(func(_ context.Context, call ToolHookCall) (string, error) {
			if call.Phase == ToolHookPost {
				if hasResult() {
					t.Error("round_result already exists during Post")
				}
				order = append(order, "post")
			}
			return "", nil
		}))
	seq, err := a.RunStream(ctx, "go", WithThread(thread))
	if err != nil {
		t.Fatal(err)
	}
	for event, err := range seq {
		if err != nil {
			t.Fatal(err)
		}
		if result, ok := event.(ToolResultEvent); ok {
			if !hasResult() {
				t.Error("round_result missing during ToolResultEvent")
			}
			assertRecordedBeforeDelivery(t, st, thread, result.ID, "one")
			order = append(order, "event")
		}
	}
	if !slices.Equal(order, []string{"post", "event"}) {
		t.Fatalf("order = %v, want [post event]", order)
	}
}

func TestToolExecutionHook_BreakAtResultStopsLaterCalls(t *testing.T) {
	one, two := &hookTestTool{name: "one"}, &hookTestTool{name: "two"}
	var seen []string
	a := newHookRun(parallelToolCalls("one", "two"), []tool.Tool{one, two}, WithToolConcurrency(2),
		WithToolExecutionHook(func(_ context.Context, call ToolHookCall) (string, error) {
			if call.Phase == ToolHookPre {
				seen = append(seen, "pre "+call.Name)
			} else {
				seen = append(seen, "post "+call.Name)
			}
			return "", nil
		}))
	ctx := context.Background()
	seq, err := a.RunStream(ctx, "go")
	if err != nil {
		t.Fatal(err)
	}
	for event, err := range seq {
		if err != nil {
			t.Fatal(err)
		}
		if event, ok := event.(ToolResultEvent); ok {
			seen = append(seen, "result "+event.Name)
			break
		}
	}
	if !slices.Equal(seen, []string{"pre one", "post one", "result one"}) || len(one.args) != 1 || len(two.args) != 0 {
		t.Fatalf("order = %v, executes = %d/%d", seen, len(one.args), len(two.args))
	}
}

func TestToolExecutionHook_NoNewEventsOrRecords(t *testing.T) {
	ctx := context.Background()
	const thread = "t"
	handle := &hookTestTool{name: "one"}
	run := func(opts ...Option) ([]string, []string) {
		st := store.NewMemory()
		a := newHookRun(parallelToolCalls("one"), []tool.Tool{handle}, append(opts, WithStore(st))...)
		events, errs := runHookStream(t, ctx, a, WithThread(thread))
		if len(errs) != 0 {
			t.Fatalf("run errors = %v", errs)
		}
		var eventKinds, recordKinds []string
		for _, event := range events {
			switch event.(type) {
			case TextDeltaEvent, ThinkingDeltaEvent, ToolCallEvent, ToolResultEvent, RetryEvent, DoneEvent, CompactionEvent:
				eventKinds = append(eventKinds, event.eventType())
			default:
				t.Fatalf("unexpected event type %T", event)
			}
		}
		for _, record := range logRecords(t, st, thread) {
			recordKinds = append(recordKinds, record.Kind)
		}
		return eventKinds, recordKinds
	}
	wantEvents, wantRecords := run()
	var phases []ToolHookPhase
	gotEvents, gotRecords := run(WithToolExecutionHook(func(_ context.Context, call ToolHookCall) (string, error) {
		phases = append(phases, call.Phase)
		return "", nil
	}))
	if !slices.Equal(gotEvents, wantEvents) {
		t.Errorf("event kinds = %v, want %v", gotEvents, wantEvents)
	}
	if !slices.Equal(gotRecords, wantRecords) {
		t.Errorf("record kinds = %v, want %v", gotRecords, wantRecords)
	}
	if !slices.Equal(phases, []ToolHookPhase{ToolHookPre, ToolHookPost}) {
		t.Errorf("hook phases = %v, want Pre and Post", phases)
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

func TestToolExecutionHook_PostSeesUnlimitedResult(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	content := strings.Repeat("界", 10_000)
	handle := &hookTestTool{name: "one", execute: func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
		return tool.NewTextResult(content), nil
	}}
	var postContent string
	a := newHookRun(parallelToolCalls("one"), []tool.Tool{handle}, WithStore(st), WithContextWindowTokens(1_000),
		WithToolExecutionHook(func(_ context.Context, call ToolHookCall) (string, error) {
			if call.Phase == ToolHookPost && call.Result != nil {
				postContent = call.Result.Content
			}
			return "", nil
		}))
	events, errs := runHookStream(t, ctx, a, WithThread("t"))
	if len(errs) != 0 || postContent != content {
		t.Fatalf("Post saw %d runes, want 10000; errors = %v", utf8.RuneCountInString(postContent), errs)
	}
	delivered := onlyHookResult(t, events).Content
	if utf8.RuneCountInString(delivered) != 300 || !strings.Contains(delivered, "tool result truncated") {
		t.Fatalf("result was not limited to 300 runes: %q", delivered)
	}
	var recorded []string
	for _, record := range logRecords(t, st, "t") {
		if record.Kind == store.KindRoundResult {
			var payload roundResultPayload
			if err := strictDecode(record.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			for _, block := range toolResultBlocks(payload.Result) {
				recorded = append(recorded, block.Content)
			}
		}
	}
	if !slices.Equal(recorded, []string{delivered}) {
		t.Fatalf("recorded result = %q, want the delivered result %q", recorded, delivered)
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

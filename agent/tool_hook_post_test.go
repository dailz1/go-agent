package agent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/tool"
)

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

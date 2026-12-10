package agent

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/store"
	"github.com/dailz1/go-agent/tool"
)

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
	done, ok := events[len(events)-1].(DoneEvent)
	if !ok {
		t.Fatalf("last event = %T, want DoneEvent", events[len(events)-1])
	}
	var historyArgs []string
	for _, msg := range done.History {
		if msg.Role != llm.RoleAssistant {
			continue
		}
		for _, block := range msg.Content {
			if call, ok := block.(*llm.ToolUseBlock); ok && call.ID == calls[0].ID {
				historyArgs = append(historyArgs, string(call.Input))
			}
		}
	}
	if !slices.Equal(historyArgs, []string{input}) {
		t.Errorf("assistant tool call args in history = %q, want [%s]", historyArgs, input)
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
			threads := map[ToolHookPhase][]string{}
			a := newHookRun(parallelToolCalls("one"), []tool.Tool{&hookTestTool{name: "one"}}, WithStore(store.NewMemory()),
				WithToolExecutionHook(func(_ context.Context, call ToolHookCall) (string, error) {
					threads[call.Phase] = append(threads[call.Phase], call.ThreadID)
					return "", nil
				}))
			if _, err := a.Run(context.Background(), "go", opts...); err != nil {
				t.Fatal(err)
			}
			for _, phase := range []ToolHookPhase{ToolHookPre, ToolHookPost} {
				if !slices.Equal(threads[phase], []string{thread}) {
					t.Errorf("phase %v thread IDs = %q, want [%q]", phase, threads[phase], thread)
				}
			}
		})
	}
}

package agent

import (
	"context"
	"slices"
	"testing"

	"github.com/dailz1/go-agent/store"
	"github.com/dailz1/go-agent/tool"
)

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

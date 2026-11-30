package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"sync/atomic"
	"testing"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/agenttest"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/store"
	"github.com/dailz1/go-agent/tool"
)

func TestBackgroundHardFaultAgentSettlement(t *testing.T) {
	hard := errors.New("agent test fault")
	var trigger <-chan struct{}
	ex := backgroundExecutor{NewGojaExecutor(), func(_ context.Context, req RunRequest) (RunOutcome, error) {
		<-trigger
		req.Control.ExecutorFailed(hard)
		return RunOutcome{}, nil
	}}
	f := connectBackgroundTest(t, nil, Config{}, WithExecutor(ex))
	var fail func()
	trigger, fail = testGate(t)
	initial := f.submit(t.Context(), "fake")
	id := f.trace.until(t, "observation_timer_created", "", 1)
	f.clock.Advance(DefaultYieldAfter)
	checkReply(t, receive(t, initial), "running", "")
	fail()
	f.trace.until(t, "terminal_published", id, 1)
	f.trace.until(t, "after_live_release", id, 1)

	model := f.mode.exposed
	registerBackgroundHost(t, model, "prefix", func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
		return tool.NewTextResult("prefix-result"), nil
	})
	var sideEffects atomic.Int32
	sideEffect := make(chan struct{})
	registerBackgroundHost(t, model, "sibling", func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
		sideEffects.Add(1)
		close(sideEffect)
		return tool.NewTextResult("sibling-result"), nil
	})
	waitArgs := backgroundWaitArgs(id, 0, false)
	chunks := agentToolCalls([]string{"prefix", DefaultWaitToolName, "sibling"}, []string{"prefix-id", "hard-id", "sibling-id"}, []json.RawMessage{[]byte(`{}`), waitArgs, []byte(`{}`)})
	st := store.NewMemory()
	provider := &backgroundAgentProvider{rounds: [][]llm.Chunk{chunks}}
	ag := agent.New(provider, model, agent.WithSystemPrompt("test"), agent.WithToolConcurrency(3), agent.WithStore(st))
	hold := f.trace.pause(t, "before_observation_commit")
	done := make(chan error, 1)
	go func() {
		_, err := ag.Run(t.Context(), "collect in parallel", agent.WithThread("issue35"))
		done <- err
	}()
	f.trace.until(t, "before_observation_commit", id, 2)
	receive(t, sideEffect)
	hold()
	if err := receive(t, done); !errors.Is(err, hard) {
		t.Fatalf("parallel Agent run did not end with the original fault: %v", err)
	}
	log, err := st.Latest(t.Context(), "issue35")
	if err != nil {
		t.Fatal(err)
	}
	var resultRecords int
	for _, rec := range log.Tail {
		if rec.Kind != store.KindRoundResult {
			continue
		}
		resultRecords++
		var payload struct {
			Message llm.Message `json:"result"`
		}
		if err := json.Unmarshal(rec.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.Message.Content) != 1 {
			t.Fatalf("unexpected persisted result: %s", rec.Payload)
		}
		if b, ok := payload.Message.Content[0].(*llm.ToolResultBlock); !ok || b.ToolUseID != "prefix-id" {
			t.Fatalf("persisted a result other than prefix: %s", rec.Payload)
		}
	}
	if resultRecords != 1 || sideEffects.Load() != 1 {
		t.Fatalf("persisted results = %d, sibling side effects = %d", resultRecords, sideEffects.Load())
	}

	recovery := &backgroundAgentProvider{rounds: [][]llm.Chunk{
		agentToolCalls([]string{DefaultWaitToolName}, []string{"soft-id"}, []json.RawMessage{waitArgs}),
		{&llm.TextDeltaChunk{Text: "recovered"}, &llm.DoneChunk{}},
	}}
	ag = agent.New(recovery, model, agent.WithSystemPrompt("test"))
	rr, err := ag.Run(t.Context(), "query the same handle again")
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, msg := range rr.History {
		for _, block := range msg.Content {
			b, ok := block.(*llm.ToolResultBlock)
			if !ok || b.ToolUseID != "soft-id" {
				continue
			}
			found = true
			v := checkReply(t, toolReply{result: &tool.ToolResult{Content: b.Content}}, "failed", "internal")
			if !b.IsError || !v.HardFault || !v.HardErrorDelivered {
				t.Fatalf("missing soft failure in history: %+v", b)
			}
		}
	}
	if !found || sideEffects.Load() != 1 {
		t.Fatal("recovery did not retain one soft failure without repeating sibling effects")
	}
}

type backgroundAgentProvider struct {
	*agenttest.ScriptedProvider
	rounds [][]llm.Chunk
}

func (p *backgroundAgentProvider) ChatStream(context.Context, []llm.Message, []tool.ToolInfo, ...llm.Option) (iter.Seq2[llm.Chunk, error], error) {
	if len(p.rounds) == 0 {
		return nil, agenttest.ErrScriptExhausted
	}
	chunks := p.rounds[0]
	p.rounds = p.rounds[1:]
	return func(yield func(llm.Chunk, error) bool) {
		for _, c := range chunks {
			if !yield(c, nil) {
				return
			}
		}
	}, nil
}

func agentToolCalls(names, ids []string, args []json.RawMessage) []llm.Chunk {
	var chunks []llm.Chunk
	for i := range names {
		chunks = append(chunks,
			&llm.ToolCallStartChunk{Index: i, ID: ids[i], Name: names[i]},
			&llm.ToolCallArgsChunk{Index: i, ID: ids[i], Delta: string(args[i])},
		)
	}
	return append(chunks, &llm.DoneChunk{})
}

//go:build linux

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/agenttest"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/store"
	"github.com/dailz1/go-agent/tool"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
	"github.com/dailz1/go-agent/writer/internal/threadlog"
)

func toolReply(name, id string, args any) ([]llm.Chunk, json.RawMessage) {
	raw, err := json.Marshal(args)
	if err != nil {
		panic(err)
	}
	return []llm.Chunk{
		&llm.ToolCallStartChunk{ID: id, Name: name},
		&llm.ToolCallArgsChunk{ID: id, Delta: string(raw)},
		&llm.DoneChunk{FinishReason: "tool_calls"},
	}, raw
}

func expectedRequest(messages []llm.Message, reg *tool.Registry, model string) agenttest.Request {
	return agenttest.Request{Messages: messages, Tools: reg.List(), Options: llm.ApplyOptions([]llm.Option{llm.WithModel(model)})}
}

func countKind(records []store.Record, kind string) int {
	var count int
	for _, rec := range records {
		if string(rec.Kind) == kind {
			count++
		}
	}
	return count
}

func TestKernelSourceClosesGateAndDrainsAfterApproval(t *testing.T) {
	t.Parallel()
	cfg := fixtureConfig(t)
	cfg.Fast.Provider, cfg.Strong.Provider = "agenttest_scripted", "agenttest_scripted"
	cfg.SystemPrompt = "Frozen neutral prompt."
	cfg.Providers = []llm.Provider{agenttest.NewScriptedProvider()}
	stop := errors.New("stop before model")
	cfg.Failure = failAt{step: StepJobRecorded, err: stop}
	e, slug := createArticle(t, cfg, WithInitialAudience("engineers"))
	if _, err := collect(e.Run(t.Context(), slug)); !errors.Is(err, stop) {
		t.Fatalf("freeze research job: %v", err)
	}
	dir := manuscript.ArticleDir(cfg.Root, slug)
	a, err := loadArticle(dir)
	if err != nil {
		t.Fatal(err)
	}
	reg := tool.NewRegistry()
	j := jobTools{engine: e.(*writerEngine), article: a, job: *a.state.ActiveJob, docs: &captureStore{dir: dir}}
	rt := jobRuntime{registry: reg}
	cleanup, err := j.research(t.Context(), &rt)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	chunks, _ := toolReply("submit_outline", "outline-call", outlineArgs{Markdown: demoOutline})
	script := agenttest.NewScriptedProvider(agenttest.Exchange{
		Method: agenttest.MethodChatStream, StreamChunks: chunks,
		Request: expectedRequest([]llm.Message{
			llm.SystemMessage(cfg.SystemPrompt), llm.UserMessage(a.state.ActiveJob.FrozenInput),
		}, reg, cfg.Fast.Model),
	})
	cfg.Providers, cfg.Failure = []llm.Provider{script}, nil
	e, err = New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	const text = "Please keep the opening short."
	var id string
	for ev, err := range e.Run(t.Context(), slug) {
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := ev.(ToolEvent); ok {
			id, err = e.Steer(t.Context(), slug, "one", text)
			if err != nil {
				t.Fatal(err)
			}
		}
		if _, ok := ev.(GateEvent); ok {
			// The exclusive run lock must be available while presenting the gate.
			release, err := threadlog.LockRun(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := release(); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := script.Verify(); err != nil {
		t.Fatal(err)
	}
	checkLog := func(consumed, closes, switches int) {
		t.Helper()
		records, err := a.log.History(t.Context(), a.state.ThreadID, 0)
		if err != nil {
			t.Fatal(err)
		}
		for kind, want := range map[string]int{
			"input_queued": 1, "input_consumed": consumed, "run_closed": closes,
			"run_cancelled": 0, "config_changed": switches,
		} {
			if got := countKind(records, kind); got != want {
				t.Errorf("%s count=%d want=%d", kind, got, want)
			}
		}
	}
	checkLog(0, 1, 1)
	retry, err := e.Steer(t.Context(), slug, "one", text)
	if err != nil || id == "" || retry != id {
		t.Fatalf("gate steering retry = %q %v; want %q", retry, err, id)
	}
	if _, err := e.Approve(t.Context(), slug); err != nil {
		t.Fatal(err)
	}
	cfg.SystemPrompt, cfg.Failure = "Replacement prompt must be ignored.", failAt{step: StepJobRecorded, err: stop}
	e, err = New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := collect(e.Run(t.Context(), slug)); !errors.Is(err, stop) {
		t.Fatalf("freeze drafting job: %v", err)
	}
	drafting, err := loadArticle(dir)
	if err != nil {
		t.Fatal(err)
	}
	sectionReg := tool.NewRegistry()
	if err := (jobTools{}).registerSection(sectionReg); err != nil {
		t.Fatal(err)
	}
	save, _ := toolReply("save_section", "section-call", sectionArgs{ID: "first", Markdown: "Full section."})
	script = agenttest.NewScriptedProvider(agenttest.Exchange{
		Method: agenttest.MethodChatStream, StreamChunks: save,
		Request: expectedRequest([]llm.Message{
			llm.SystemMessage("Frozen neutral prompt."),
			llm.UserMessage(drafting.state.ActiveJob.FrozenInput),
			llm.UserMessage(`writer steering: "` + text + `"`),
		}, sectionReg, cfg.Strong.Model),
	})
	cfg.Providers, cfg.Failure = []llm.Provider{script}, nil
	e, err = New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := collect(e.Run(t.Context(), slug)); err != nil {
		t.Fatal(err)
	}
	if err := script.Verify(); err != nil {
		t.Fatal(err)
	}
	checkLog(1, 2, 2)
}

func TestKernelSourceResumeKeepsInputAndRecordsUnknownOutcome(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	reg := tool.NewRegistry()
	var executions int
	item := appTool{
		info: tool.ToolInfo{Name: "test_tool", Description: "Tool used to test resume", Parameters: schema(map[string]tool.Property{})},
		run: func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
			executions++
			return tool.NewTextResult("executed"), nil
		},
	}
	if err := reg.Register(item); err != nil {
		t.Fatal(err)
	}
	req := JobRequest{ThreadID: "thread-resume", Input: "frozen original input", Role: manuscript.ModelRole{
		Provider: "agenttest_scripted", Model: "fixed-model",
	}}
	const system = "original neutral prompt"
	const unknown = "outcome unknown: the run was interrupted before this tool call's result could be recorded"
	chunks, raw := toolReply("test_tool", "interrupted", struct{}{})
	initial := []llm.Message{llm.SystemMessage(system), llm.UserMessage(req.Input)}
	steering := `writer steering: "a queued note"`
	recovered := append(slices.Clone(initial),
		llm.AssistantToolCallMessage(&llm.ToolUseBlock{ID: "interrupted", Name: "test_tool", Input: raw}),
		llm.ToolResultMessage("interrupted", tool.NewErrorResult(unknown)),
		llm.UserMessage(steering),
	)
	script := agenttest.NewScriptedProvider(
		agenttest.Exchange{Method: agenttest.MethodChatStream, Request: expectedRequest(initial, reg, req.Role.Model), StreamChunks: chunks},
		agenttest.Exchange{Method: agenttest.MethodChatStream, Request: expectedRequest(recovered, reg, req.Role.Model),
			StreamChunks: []llm.Chunk{&llm.TextDeltaChunk{Text: "resumed"}, &llm.DoneChunk{FinishReason: "stop"}}},
	)
	source := &kernelSource{providers: []llm.Provider{script}, prompt: system}
	log := threadlog.New(dir)
	ctx := context.WithValue(t.Context(), runtimeKey{}, jobRuntime{log: log, registry: reg})
	for ev, err := range source.RunJob(ctx, req) {
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := ev.(SourceToolEvent); ok {
			break
		}
	}
	if executions != 0 {
		t.Fatalf("tool executed before early break: %d", executions)
	}
	if _, err := source.controlAgent(req.Role, log).EnqueueInputWithID(ctx, req.ThreadID, "note", steering); err != nil {
		t.Fatal(err)
	}
	req.Resume, req.Input = true, "must never be resent"
	var events []string
	for ev, err := range source.RunJob(ctx, req) {
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, ev.sourceEventType())
	}
	if !slices.Equal(events, []string{"text", "closed"}) || executions != 0 {
		t.Fatalf("events=%v replayed executions=%d", events, executions)
	}
	if err := script.Verify(); err != nil {
		t.Fatal(err)
	}
	history, err := log.History(ctx, req.ThreadID, 0)
	if err != nil || countKind(history, "run_started") != 1 || countKind(history, "input_consumed") != 1 {
		t.Fatalf("resume history = %v, %v", history, err)
	}
}

func TestKernelSourceFinalRoundSkipsToolSideEffects(t *testing.T) {
	t.Parallel()
	reg := tool.NewRegistry()
	executed := false
	err := reg.Register(appTool{
		info: tool.ToolInfo{Name: "submit_outline", Description: "A submission tool", Parameters: schema(map[string]tool.Property{})},
		run: func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
			executed = true
			return tool.NewTextResult("saved"), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	role := manuscript.ModelRole{Provider: "agenttest_scripted", Model: "fixed-model"}
	chunks, _ := toolReply("submit_outline", "last-call", struct{}{})
	script := agenttest.NewScriptedProvider(agenttest.Exchange{
		Method: agenttest.MethodChatStream, StreamChunks: chunks,
		Request: expectedRequest([]llm.Message{llm.UserMessage("last round")}, reg, role.Model),
	})
	log := threadlog.New(t.TempDir())
	source := &kernelSource{providers: []llm.Provider{script}, maxIter: 1}
	ctx := context.WithValue(t.Context(), runtimeKey{}, jobRuntime{
		log: log, registry: reg,
		submitted: func() (bool, error) { t.Fatal("final round called the finish hook"); return false, nil },
	})
	req := JobRequest{ThreadID: "last-round", Input: "last round", Role: role}
	var truncated bool
	for ev, err := range source.RunJob(ctx, req) {
		if err != nil {
			t.Fatal(err)
		}
		if closeEvent, ok := ev.(SourceRunClosedEvent); ok {
			truncated = closeEvent.Truncated
		}
	}
	if executed || !truncated {
		t.Fatalf("executed=%v truncated=%v", executed, truncated)
	}
	if err := script.Verify(); err != nil {
		t.Fatal(err)
	}
}

func TestKernelSourceDoesNotSkipOversizedQueueHead(t *testing.T) {
	t.Parallel()
	reg := tool.NewRegistry()
	role := manuscript.ModelRole{Provider: "agenttest_scripted", Model: "budgeted"}
	input := strings.Repeat("x", 200)
	script := agenttest.NewScriptedProvider(agenttest.Exchange{
		Method:  agenttest.MethodChatStream,
		Request: expectedRequest([]llm.Message{llm.UserMessage(input)}, reg, role.Model),
		StreamChunks: []llm.Chunk{
			&llm.TextDeltaChunk{Text: "close"}, &llm.DoneChunk{FinishReason: "stop"},
		},
	})
	log := threadlog.New(t.TempDir())
	source := &kernelSource{providers: []llm.Provider{script}, window: 1500}
	ctx := context.WithValue(t.Context(), runtimeKey{}, jobRuntime{log: log, registry: reg})
	req := JobRequest{ThreadID: "fifo", Input: input, Role: role}
	control := source.controlAgent(role, log)
	for _, entry := range []struct{ key, text string }{
		{key: "head", text: steerPrefix + `"` + strings.Repeat("z", 1276) + `"`},
		{key: "later", text: steerPrefix + `"short"`},
	} {
		if _, err := control.EnqueueInputWithID(ctx, req.ThreadID, entry.key, entry.text); err != nil {
			t.Fatal(err)
		}
	}
	for _, err := range source.RunJob(ctx, req) {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := script.Verify(); err != nil {
		t.Fatal(err)
	}
	records, err := log.History(ctx, req.ThreadID, 0)
	if err != nil || countKind(records, "input_consumed") != 0 || countKind(records, "input_queued") != 2 {
		t.Fatalf("deferred queue was skipped: %+v, %v", records, err)
	}
}

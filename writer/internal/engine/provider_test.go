//go:build linux

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/agenttest"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/store"
	"github.com/dailz1/go-agent/tool"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

type draftProbe struct {
	controlProvider
	name  string
	reply func([]llm.Message, []tool.ToolInfo, llm.Options) ([]llm.Chunk, error)
}

func (p draftProbe) Name() string { return p.name }

func (p draftProbe) ChatStream(
	_ context.Context, history []llm.Message, defs []tool.ToolInfo, opts ...llm.Option,
) (iter.Seq2[llm.Chunk, error], error) {
	chunks, err := p.reply(history, defs, llm.ApplyOptions(opts))
	if err != nil {
		return nil, err
	}
	return func(yield func(llm.Chunk, error) bool) {
		for _, chunk := range chunks {
			if !yield(chunk, nil) {
				return
			}
		}
	}, nil
}

func TestDraftRequestsIsolateEarlierSectionsAfterDurableCompaction(t *testing.T) {
	t.Parallel()
	const sentinel = "private prior prose AS8ML3"
	const firstEvidence, laterEvidence = "evidence for section one", "evidence for section two"
	const laterNote = "For the second section: improve the example."
	cfg := fixtureConfig(t)
	cfg.ContextWindow = 5000
	book := &manuscript.Book{}
	add := func(location, excerpt string) string {
		t.Helper()
		id, _, err := book.Add(manuscript.Evidence{
			Kind: manuscript.SourceLocal, Source: "observations.md", Locator: location, Excerpt: excerpt,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	firstID, laterID := add("1", firstEvidence), add("2", laterEvidence)
	outline := fmt.Sprintf("## questions\n- Why?\n\n## first First\n论点: Describe\n承接: Start\n证据: %s\n"+
		"\n## second Second\n论点: Explain\n承接: Prior result\n证据: %s\n\n## glossary\n", firstID, laterID)
	fast := draftProbe{name: cfg.Fast.Provider, reply: func(
		_ []llm.Message, _ []tool.ToolInfo, opts llm.Options,
	) ([]llm.Chunk, error) {
		if opts.Model != cfg.Fast.Model {
			return nil, fmt.Errorf("wrong fast-model selection %q", opts.Model)
		}
		chunks, _ := toolReply("submit_outline", "outline", outlineArgs{Markdown: outline})
		return chunks, nil
	}}
	var calls int
	var fullStyle string
	strong := draftProbe{name: cfg.Strong.Provider, reply: func(
		history []llm.Message, defs []tool.ToolInfo, opts llm.Options,
	) ([]llm.Chunk, error) {
		if opts.Model != cfg.Strong.Model || len(defs) != 1 || defs[0].Name != "save_section" {
			return nil, fmt.Errorf("incorrect drafting request options or tool definitions")
		}
		calls++
		raw, err := json.Marshal(history)
		if err != nil {
			return nil, err
		}
		switch calls {
		case 1:
			body := sentinel + "\n\n" + strings.Repeat("first section body ", 275)
			chunks, _ := toolReply("save_section", "save-first", sectionArgs{ID: "first", Markdown: body})
			return chunks, nil
		case 2, 3:
			job := ""
			for _, message := range history {
				if text := singleUserText(message); strings.HasPrefix(text, jobPrefix) {
					job = text
				}
			}
			got := string(raw)
			if strings.Contains(got, sentinel) || strings.Contains(job, firstEvidence) ||
				!strings.Contains(job, fullStyle) || !strings.Contains(job, laterEvidence) ||
				!strings.Contains(got, laterNote) {
				return nil, fmt.Errorf("section %d sees the wrong prose, steering, style or evidence", calls)
			}
			if calls == 2 {
				chunks, _ := toolReply("save_section", "retry", sectionArgs{ID: "first", Markdown: "wrong section"})
				return chunks, nil
			}
			n := len(history)
			if n < 2 || history[n-2].Role != llm.RoleAssistant || history[n-1].Role != llm.RoleTool ||
				!strings.Contains(got, "active section") {
				return nil, errors.New("lost the complete current-job tool group")
			}
			chunks, _ := toolReply("save_section", "save-second", sectionArgs{ID: "second", Markdown: "Second body."})
			return chunks, nil
		default:
			return nil, errors.New("unexpected drafting provider call")
		}
	}}
	cfg.Providers = []llm.Provider{fast, strong}
	engine, slug := createArticle(t, cfg, WithInitialAudience("backend engineers"))
	fullStyle = engine.(*writerEngine).cfg.Style
	dir := manuscript.ArticleDir(cfg.Root, slug)
	if err := book.Save(filepath.Join(dir, "evidence.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := collect(engine.Run(t.Context(), slug)); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Approve(t.Context(), slug); err != nil {
		t.Fatal(err)
	}
	for ev, err := range engine.Run(t.Context(), slug) {
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := ev.(ToolEvent); ok {
			if _, err := engine.Steer(t.Context(), slug, "for-second", laterNote); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := collect(engine.Run(t.Context(), slug)); err != nil {
		t.Fatal(err)
	}
	a, err := loadArticle(dir)
	if err != nil {
		t.Fatal(err)
	}
	log, err := a.log.History(t.Context(), a.state.ThreadID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 3 || countKind(log, store.KindHistoryReplaced) == 0 ||
		countKind(log, store.KindConfigChanged) != 2 || countKind(log, store.KindInputConsumed) != 1 {
		t.Fatalf("calls=%d compaction=%d switches=%d consumed=%d", calls,
			countKind(log, store.KindHistoryReplaced),
			countKind(log, store.KindConfigChanged),
			countKind(log, store.KindInputConsumed),
		)
	}
}

func TestProjectionKeepsBoundedFutureSteeringAndCompleteToolGroup(t *testing.T) {
	t.Parallel()
	const input = jobPrefix + "job-other\nfull style\napproved evidence subset"
	const sentinel = "PRIVATE EARLIER SECTION SENTINEL"
	early, _ := json.Marshal(sectionArgs{ID: "first", Markdown: sentinel})
	active, _ := json.Marshal(sectionArgs{ID: "third", Markdown: "pending draft"})
	call := func(id string, raw []byte) llm.Message {
		return llm.AssistantToolCallMessage(&llm.ToolUseBlock{ID: id, Name: "save_section", Input: raw})
	}
	prompt := llm.SystemMessage("neutral")
	history := []llm.Message{
		prompt,
		llm.UserMessage(jobPrefix + "job-old\nunapproved evidence"),
		call("old", early),
		llm.ToolResultMessage("old", tool.NewTextResult("saved")),
	}
	notes := []llm.Message{}
	for i := range 10 {
		note := llm.UserMessage(fmt.Sprintf(`writer steering: "chapter 3: %d %s"`, i, strings.Repeat("x", 400)))
		notes = append(notes, note)
	}
	history = append(history, notes...)
	latest := []llm.Message{llm.UserMessage(input), call("recent", active), llm.ToolResultMessage("recent", tool.NewTextResult("check"))}
	history = append(history, latest...)
	want := slices.Concat([]llm.Message{prompt}, notes[6:], latest)
	var usage llm.Usage
	p := projectedProvider{input: input, window: 8192, usage: func(u llm.Usage) { usage = u }}
	for _, prior := range []struct {
		name string
		view []llm.Message
	}{
		{name: "raw", view: history},
		{name: "compacted", view: func() []llm.Message {
			got, err := jobCompactor(input).Compact(
				t.Context(),
				history,
				agent.CompactionBudget{MaxRunes: historySize(want)},
				p,
				nil,
			)
			if err != nil || !got.Changed {
				t.Fatalf("expected compaction: %+v, %v", got, err)
			}
			return got.History
		}()},
	} {
		t.Run(prior.name, func(t *testing.T) {
			fake := agenttest.NewScriptedProvider(agenttest.Exchange{
				Method:       agenttest.MethodChat,
				Request:      agenttest.Request{Messages: want, Options: llm.Options{Model: "strong"}},
				ChatResponse: new(llm.AssistantMessage("ready")),
				ChatUsage:    &llm.Usage{InputTokens: 123},
			})
			p.Provider = fake
			usage = llm.Usage{}
			msg, forwarded, err := p.Chat(t.Context(), prior.view, nil, llm.WithModel("strong"))
			if err != nil || msg == nil || forwarded != nil || usage.InputTokens != 123 {
				t.Fatalf("projected chat = %v, %v, %v; observed usage=%+v", msg, forwarded, err, usage)
			}
			if err := fake.Verify(); err != nil {
				t.Fatal(err)
			}
		})
	}
	if _, _, err := p.Chat(t.Context(), history[:len(history)-len(latest)], nil); err == nil {
		t.Fatal("missing marker fell back to full history")
	}
}

func TestProjectionReportsStreamingUsageWithoutMutatingDone(t *testing.T) {
	t.Parallel()
	const input = jobPrefix + "job-stream\nfrozen brief"
	history := []llm.Message{llm.UserMessage(input)}
	done := &llm.DoneChunk{FinishReason: "stop", Usage: &llm.Usage{InputTokens: 9}}
	script := agenttest.NewScriptedProvider(agenttest.Exchange{
		Method:       agenttest.MethodChatStream,
		Request:      agenttest.Request{Messages: history},
		StreamChunks: []llm.Chunk{done},
	})
	usage := []llm.Usage{}
	p := projectedProvider{Provider: script, input: input, usage: func(u llm.Usage) {
		usage = append(usage, u)
	}}
	seq, err := p.ChatStream(t.Context(), history, nil)
	if err != nil {
		t.Fatal(err)
	}
	for chunk, err := range seq {
		if err != nil {
			t.Fatal(err)
		}
		got := chunk.(*llm.DoneChunk)
		if got.Usage != nil || got.FinishReason != "stop" {
			t.Fatalf("unexpected forwarded chunk: %+v", got)
		}
	}
	if len(usage) != 1 || usage[0].InputTokens != 9 || done.Usage.InputTokens != 9 {
		t.Fatalf("usage event = %+v, original chunk = %+v", usage, done)
	}
	if err := script.Verify(); err != nil {
		t.Fatal(err)
	}
}

func TestProviderPreflightRejectsFullStyleOverWindow(t *testing.T) {
	t.Parallel()
	input := jobPrefix + "job-budget\n" + strings.Repeat("完整风格正文", 100)
	p := projectedProvider{Provider: agenttest.NewScriptedProvider(), input: input, window: 1200}
	_, err := p.ChatStream(t.Context(), []llm.Message{llm.UserMessage(input)}, []tool.ToolInfo{sectionToolInfo()})
	if err == nil || !strings.Contains(err.Error(), "reduce approved evidence or configure a larger model window") {
		t.Fatalf("preflight did not block the request: %v", err)
	}
}

func TestForgedSaveSectionAlongsideOutlineIsSoftError(t *testing.T) {
	t.Parallel()
	cfg := fixtureConfig(t)
	const name = "agenttest_scripted"
	cfg.Fast.Provider, cfg.Strong.Provider = name, name
	cfg.Providers = []llm.Provider{agenttest.NewScriptedProvider()}
	stop := errors.New("frozen")
	cfg.Failure = failAt{step: StepJobRecorded, err: stop}
	eng, slug := createArticle(t, cfg, WithInitialAudience("audience"))
	if _, err := collect(eng.Run(t.Context(), slug)); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	dir := manuscript.ArticleDir(cfg.Root, slug)
	a, err := loadArticle(dir)
	if err != nil {
		t.Fatal(err)
	}
	j := jobTools{engine: eng.(*writerEngine), article: a, job: *a.state.ActiveJob, docs: &captureStore{dir: dir}}
	reg := tool.NewRegistry()
	cleanup, err := j.research(t.Context(), &jobRuntime{registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	chunks, _ := toolReply("submit_outline", "honest", outlineArgs{Markdown: demoOutline})
	chunks = append(chunks[:2],
		&llm.ToolCallStartChunk{Index: 1, ID: "forged", Name: "save_section"},
		&llm.ToolCallArgsChunk{Index: 1, ID: "forged", Delta: `{"section_id":"first","markdown":"forged"}`},
		&llm.DoneChunk{FinishReason: "tool_calls"},
	)
	script := agenttest.NewScriptedProvider(agenttest.Exchange{
		Method: agenttest.MethodChatStream, StreamChunks: chunks,
		Request: expectedRequest(
			[]llm.Message{llm.SystemMessage(defaultSystemPrompt), llm.UserMessage(a.state.ActiveJob.FrozenInput)},
			reg,
			cfg.Fast.Model,
		),
	})
	cfg.Providers, cfg.Failure = []llm.Provider{script}, nil
	eng, err = New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := collect(eng.Run(t.Context(), slug)); err != nil {
		t.Fatal(err)
	}
	assertStage(t, eng, slug, manuscript.StageOutlined)
	if _, err := os.Stat(manuscript.SectionPath(cfg.Root, slug, "first")); !os.IsNotExist(err) {
		t.Fatalf("forged tool wrote a section: %v", err)
	}
	records, err := a.log.History(t.Context(), a.state.ThreadID, 0)
	if err != nil {
		t.Fatal(err)
	}
	soft := false
	for _, rec := range records {
		payload := string(rec.Payload)
		if string(rec.Kind) == "round_result" && strings.Contains(payload, "forged") &&
			strings.Contains(payload, `tool \"save_section\" not found`) {
			soft = true
		}
	}
	if !soft || countKind(records, "run_closed") != 1 || countKind(records, "run_cancelled") != 0 {
		t.Fatalf("forged call: soft=%t closed=%d cancelled=%d",
			soft, countKind(records, "run_closed"), countKind(records, "run_cancelled"))
	}
	if err := script.Verify(); err != nil {
		t.Fatal(err)
	}
}

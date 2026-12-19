package engine

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/tool"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

const passingReview = `{"评分":{"用词":3,"术语":3,"语法":3,"主线":3,"语气":3},"意见":[]}`

type reviewProvider struct {
	replies []string
	inputs  []string
	onCall  func() error
}

func (*reviewProvider) Name() string { return "review-test" }

func (*reviewProvider) Chat(
	context.Context, []llm.Message, []tool.ToolInfo, ...llm.Option,
) (*llm.Message, *llm.Usage, error) {
	return nil, nil, errors.New("unexpected non-streaming review")
}

func (p *reviewProvider) ChatStream(
	_ context.Context, messages []llm.Message, tools []tool.ToolInfo, opts ...llm.Option,
) (iter.Seq2[llm.Chunk, error], error) {
	cfg := llm.ApplyOptions(opts)
	if len(messages) != 2 || len(tools) != 0 || cfg.Model != "strong-model" || !cfg.JSONMode {
		return nil, fmt.Errorf("unexpected review request shape: %d messages, %d tools, %s",
			len(messages), len(tools), cfg.Model)
	}
	if len(p.replies) == 0 {
		return nil, errors.New("unexpected review request")
	}
	if p.onCall != nil {
		if err := p.onCall(); err != nil {
			return nil, err
		}
	}
	p.inputs = append(p.inputs, textOf(messages[1]))
	text := p.replies[0]
	p.replies = p.replies[1:]
	return func(yield func(llm.Chunk, error) bool) {
		if yield(&llm.TextDeltaChunk{Text: text}, nil) {
			yield(&llm.DoneChunk{FinishReason: "stop"}, nil)
		}
	}, nil
}

func (p *reviewProvider) Verify() error {
	if len(p.replies) != 0 {
		return fmt.Errorf("missing %d cold reads", len(p.replies))
	}
	return nil
}

func draftForReview(t *testing.T, models ...string) (*writerEngine, string, *reviewProvider) {
	t.Helper()
	cfg := fixtureConfig(t)
	model := &reviewProvider{replies: models}
	cfg.Providers = []llm.Provider{model}
	cfg.Strong.Provider = model.Name()
	cfg.Source = sourceFunc(func(ctx context.Context, req JobRequest) iter.Seq2[SourceEvent, error] {
		return func(yield func(SourceEvent, error) bool) {
			var err error
			if req.Role.Tier == "fast" {
				err = requireTool(ctx, "submit_outline", outlineArgs{Markdown: "## questions\n- Why?\n\n" +
					"## first Intro\n论点: Show the problem\n承接: Start\n证据:\n缺口: No measurements\n\n## glossary\n"})
			} else {
				err = requireTool(ctx, "save_section", sectionArgs{ID: "first", Markdown: "Example opening."})
			}
			if err != nil {
				yield(nil, err)
				return
			}
			yield(SourceRunClosedEvent{}, nil)
		}
	})
	eng, slug := createArticle(t, cfg, WithInitialAudience("Engineers"))
	e := eng.(*writerEngine)
	if _, err := collect(e.Run(t.Context(), slug, WithAutoApproval())); err != nil {
		t.Fatal(err)
	}
	return e, slug, model
}

func TestReviewHumanEditPreservedAndBothChangedConflicts(t *testing.T) {
	t.Parallel()
	e, slug, model := draftForReview(t, passingReview, passingReview)
	if _, err := collect(e.Run(t.Context(), slug)); err != nil {
		t.Fatal(err)
	}
	assertStage(t, e, slug, manuscript.StageDone)
	dir := manuscript.ArticleDir(e.cfg.Root, slug)
	path := filepath.Join(dir, "article.md")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "证据缺口：No measurements") {
		t.Fatalf("missing explicit evidence gap in %q", raw)
	}
	human := strings.ReplaceAll(string(raw), "Example opening.", "Human opening.")
	if err := os.WriteFile(path, []byte(human), 0o600); err != nil {
		t.Fatal(err)
	}
	assertStage(t, e, slug, manuscript.StageNeedsReview)
	if _, err := collect(e.Run(t.Context(), slug)); err != nil {
		t.Fatal(err)
	}
	assertStage(t, e, slug, manuscript.StageDone)
	raw, err = os.ReadFile(path)
	if err != nil || string(raw) != human {
		t.Fatalf("human article changed: %q %v", raw, err)
	}
	if len(model.inputs) != 2 || !strings.HasSuffix(model.inputs[1], human) {
		t.Fatal("re-review did not receive the exact human article")
	}
	if err := os.WriteFile(path, []byte(human+"\nHuman addition.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sections", "first.md"), []byte("Source edit."), 0o600); err != nil {
		t.Fatal(err)
	}
	assertStage(t, e, slug, manuscript.StageNeedsReview)
	if _, err := collect(e.Run(t.Context(), slug)); err == nil || !strings.Contains(err.Error(), "diverged") {
		t.Fatalf("expected two-sided edit conflict, got %v", err)
	}
	if err := model.Verify(); err != nil {
		t.Fatal(err)
	}
}

func TestReviewExhaustionKeepsThirdReport(t *testing.T) {
	t.Parallel()
	const rejected = `{"评分":{"用词":3,"术语":3,"语法":3,"主线":3,"语气":3},` +
		`"意见":[{"类别":"语法","严重程度":"严重","节ID":"first","可定位引文":"Example opening.","修法":"fixture"}]}`
	e, slug, model := draftForReview(t, rejected, rejected, rejected)
	if _, err := collect(e.Run(t.Context(), slug)); err != nil {
		t.Fatal(err)
	}
	if _, err := collect(e.Run(t.Context(), slug)); err != nil {
		t.Fatal(err)
	}
	s, err := e.Status(t.Context(), slug)
	if err != nil || s.Stage != manuscript.StageNeedsReview || s.Review.Rounds != 3 ||
		s.Sections[0].Revision != 2 || s.NeedsReviewReason != manuscript.ReasonRoundsExhausted {
		t.Fatalf("exhausted state = %+v; %v", s, err)
	}
	dir := manuscript.ArticleDir(e.cfg.Root, slug)
	record, err := loadReviewRecord(dir)
	if err != nil || record.Round != 3 || len(record.Report.Comments) != 1 {
		t.Fatalf("exhausted report = %+v; %v", record, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "article.md")); !os.IsNotExist(err) {
		t.Fatalf("failed review delivered draft: %v", err)
	}
	if err := model.Verify(); err != nil {
		t.Fatal(err)
	}
}

func TestReviewParksHandEditedRevisionTargets(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, quote, reason string
		restart             bool
	}{
		{
			name: "before cold review", quote: "Human replacement.", reason: "human_draft_needs_review",
		},
		{
			name: "after registering batch", quote: "Example opening.", reason: manuscript.ReasonFilesChanged,
			restart: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const edit = "Human replacement."
			report := fmt.Sprintf(`{"评分":{"用词":3,"术语":3,"语法":3,"主线":3,"语气":3},`+
				`"意见":[{"类别":"语法","严重程度":"严重","节ID":"first","可定位引文":%q,"修法":"fixture"}]}`,
				tc.quote)
			e, slug, model := draftForReview(t, report)
			var revisionCalls int
			e.cfg.Source = fakeSource(func(ctx context.Context, _ JobRequest) error {
				revisionCalls++
				return requireTool(ctx, "save_section", sectionArgs{ID: "first", Markdown: "Automatic replacement."})
			})
			e.source = e.cfg.Source
			var runner Engine = e
			if tc.restart {
				for event, err := range e.Run(t.Context(), slug) {
					if err != nil {
						t.Fatal(err)
					}
					if review, ok := event.(ReviewEvent); ok && !review.Pass {
						break
					}
				}
				assertStage(t, e, slug, manuscript.StageReviewing)
			}
			path := manuscript.SectionPath(e.cfg.Root, slug, "first")
			if err := os.WriteFile(path, []byte(edit), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.restart {
				var err error
				runner, err = New(e.cfg)
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := collect(runner.Run(t.Context(), slug)); err != nil {
				t.Fatal(err)
			}
			status, err := runner.Status(t.Context(), slug)
			if err != nil || status.Stage != manuscript.StageNeedsReview || status.NeedsReviewReason != tc.reason {
				t.Fatalf("status = %+v, %v; want needs_review (%s)", status, err, tc.reason)
			}
			raw, err := os.ReadFile(path)
			if err != nil || string(raw) != edit || revisionCalls != 0 {
				t.Fatalf("section = %q, %v, automatic revisions = %d", raw, err, revisionCalls)
			}
			if err := model.Verify(); err != nil {
				t.Fatal(err)
			}
			const repaired = "Repaired by the editor."
			if err := os.WriteFile(path, []byte(repaired), 0o600); err != nil {
				t.Fatal(err)
			}
			model.replies = append(model.replies, passingReview)
			if _, err := collect(runner.Run(t.Context(), slug)); err != nil {
				t.Fatal(err)
			}
			assertStage(t, runner, slug, manuscript.StageDone)
			status, err = runner.Status(t.Context(), slug)
			if err != nil || status.Review.Rounds != 2 || revisionCalls != 0 {
				t.Fatalf("repaired status = %+v, %v; revision calls = %d", status, err, revisionCalls)
			}
			if len(model.inputs) != 2 || !strings.Contains(model.inputs[1], repaired) {
				t.Fatalf("fresh cold review did not receive repaired text: %q", model.inputs)
			}
		})
	}
}

func TestReviewRejectsEditDuringColdRead(t *testing.T) {
	t.Parallel()
	e, slug, model := draftForReview(t, passingReview)
	dir := manuscript.ArticleDir(e.cfg.Root, slug)
	model.onCall = func() error {
		return os.WriteFile(filepath.Join(dir, "sections", "first.md"), []byte("Edited during review."), 0o600)
	}
	if _, err := collect(e.Run(t.Context(), slug)); !errors.Is(err, manuscript.ErrManualConflict) {
		t.Fatalf("review return error = %v", err)
	}
	assertStage(t, e, slug, manuscript.StageNeedsReview)
	if _, err := os.Stat(filepath.Join(dir, "article.md")); !os.IsNotExist(err) {
		t.Fatalf("stale review wrote delivery: %v", err)
	}
	record, err := loadReviewRecord(dir)
	if err != nil || record.Round != 0 || record.Raw != passingReview {
		t.Fatalf("stale report was reused or not preserved: %+v, %v", record, err)
	}
}

type renameEdit struct{ path string }

func (f renameEdit) Fail(step string) error {
	if step != "before_article_rename" {
		return nil
	}
	return os.WriteFile(f.path, []byte("human bytes appeared before rename"), 0o600)
}

func TestReviewRejectsEditBetweenPreflightAndRename(t *testing.T) {
	t.Parallel()
	e, slug, _ := draftForReview(t, passingReview)
	dir := manuscript.ArticleDir(e.cfg.Root, slug)
	path := filepath.Join(dir, "article.md")
	e.cfg.Failure = renameEdit{path: path}
	if _, err := collect(e.Run(t.Context(), slug)); !errors.Is(err, manuscript.ErrManualConflict) {
		t.Fatalf("delivery conflict = %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "human bytes appeared before rename" {
		t.Fatalf("concurrent article was replaced: %q, %v", raw, err)
	}
	assertStage(t, e, slug, manuscript.StageNeedsReview)
}

func TestUnresolvedMarkerBlocksDelivery(t *testing.T) {
	t.Parallel()
	e, slug, model := draftForReview(t)
	path := manuscript.SectionPath(e.cfg.Root, slug, "first")
	if err := os.WriteFile(path, []byte("[e:missing]"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := collect(e.Run(t.Context(), slug)); err == nil || !strings.Contains(err.Error(), "section first line 1") {
		t.Fatalf("unresolved marker diagnostic = %v", err)
	}
	assertStage(t, e, slug, manuscript.StageNeedsReview)
	if err := model.Verify(); err != nil {
		t.Fatal(err)
	}
}

func TestQualityFixturesBindExactCandidateWithoutJudgingProse(t *testing.T) {
	t.Parallel()
	cfg := fixtureConfig(t)
	if err := loadWritingSkills(&cfg); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"rare-word", "term-before-definition", "ungrammatical", "missing-arc", "late-style-drift"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join("..", "..", "testdata", "quality", name)
			get := func(file string) []byte {
				t.Helper()
				raw, err := os.ReadFile(filepath.Join(dir, file+".md"))
				if err != nil {
					t.Fatal(err)
				}
				return raw
			}
			notes := get("notes")
			var bindings [2]string
			for i, file := range []string{"bad", "corrected"} {
				raw := get(file)
				index := []manuscript.SectionSource{}
				var quote string
				for _, line := range strings.Split(string(raw), "\n") {
					if title, ok := strings.CutPrefix(line, "## "); ok {
						index = append(index, manuscript.SectionSource{ID: fmt.Sprintf("section-%d", len(index)+1), Title: title})
						continue
					}
					if len(index) == 1 && quote == "" && strings.TrimSpace(line) != "" {
						quote = line
					}
				}
				if len(index) == 0 || quote == "" {
					t.Fatalf("%s fixture has no indexed section and quote", file)
				}
				snap := reviewSnapshot{candidate: raw, reader: string(notes), rubric: cfg.Rubric, sections: index}
				if err := snap.bind(); err != nil {
					t.Fatal(err)
				}
				bindings[i] = snap.binding
				if !strings.HasSuffix(snap.input(), string(snap.candidate)) || !strings.Contains(snap.input(), cfg.Rubric) {
					t.Fatal("cold input does not carry the exact candidate and loaded rubric")
				}
				makeReport := func(id, excerpt string) string {
					return fmt.Sprintf(`{"评分":{"用词":3,"术语":3,"语法":3,"主线":3,"语气":3},`+
						`"意见":[{"类别":"术语","严重程度":"一般","节ID":%q,"可定位引文":%q,"修法":"fixture"}]}`,
						id, excerpt)
				}
				id := index[0].ID
				if _, err := parseReview(makeReport(id, quote), snap); err != nil {
					t.Fatalf("%s fixture rejected a locatable finding: %v", file, err)
				}
				if _, err := parseReview(makeReport(id, "not in the fixture"), snap); err == nil {
					t.Fatal("accepted an unlocatable quote")
				}
				if _, err := parseReview(makeReport("unknown", quote), snap); err == nil {
					t.Fatal("accepted an unknown section ID")
				}
			}
			if bindings[0] == bindings[1] {
				t.Fatal("edited fixture reused the original review digest")
			}
		})
	}
}

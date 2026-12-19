//go:build linux

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/dailz1/go-agent/tool"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

type fixedClock struct{ at time.Time }

func (c fixedClock) Now() time.Time { return c.at }

type dispatchedFixture struct{ appTool }

func (t dispatchedFixture) ExecuteSearch(ctx context.Context, args json.RawMessage) (*tool.ToolResult, bool, error) {
	result, err := t.Execute(ctx, args)
	return result, true, err
}

func TestResearchCapturesOnlySelectedEvidence(t *testing.T) {
	t.Parallel()
	cfg := fixtureConfig(t)
	cfg.Clock = fixedClock{at: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)}
	var closed bool
	cfg.Search = func(_ context.Context, cap Capture) ([]tool.Tool, func(), error) {
		return []tool.Tool{dispatchedFixture{appTool: appTool{
			info: tool.ToolInfo{Name: "fetch", Description: "Fetch a fixture", Parameters: schema(map[string]tool.Property{})},
			run: func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
				return tool.NewTextResult("doc-id"), cap.StoreCleaned("doc-id", "https://example.test/a", "before\nquoted\nafter")
			},
		}}}, func() { closed = true }, nil
	}
	cfg.Source = fakeSource(func(ctx context.Context, _ JobRequest) error {
		err := requireTool(ctx, "fetch", struct{}{})
		if err != nil {
			return err
		}
		args := evidenceArgs{Document: "doc-id", lineSpan: lineSpan{Start: 2, End: 2}}
		for range 2 {
			if err := requireTool(ctx, "evidence_add", args); err != nil {
				return err
			}
		}
		return requireTool(ctx, "submit_outline", outlineArgs{Markdown: demoOutline})
	})
	e, slug := createArticle(t, cfg, WithInitialAudience("engineers"))
	if _, err := collect(e.Run(t.Context(), slug)); err != nil {
		t.Fatal(err)
	}
	book, err := manuscript.LoadBook(manuscript.EvidencePath(cfg.Root, slug))
	if err != nil {
		t.Fatal(err)
	}
	records := book.Records()
	if len(records) != 1 || !closed {
		t.Fatalf("records=%+v teardown=%v", records, closed)
	}
	want := manuscript.EvidenceID("https://example.test/a", "2", "quoted")
	if got := records[0]; got.ID != want || got.Excerpt != "quoted" || !got.CollectedAt.Equal(cfg.Clock.Now()) {
		t.Fatalf("evidence=%+v want one captured line with id %q", got, want)
	}
}

func TestResearchSearchFailureDegradesToRecordedGap(t *testing.T) {
	t.Parallel()
	cfg := fixtureConfig(t)
	cfg.Search = func(context.Context, Capture) ([]tool.Tool, func(), error) {
		return nil, nil, errors.New("fixture server unavailable")
	}
	cfg.Source = fakeSource(func(ctx context.Context, _ JobRequest) error {
		return requireTool(ctx, "submit_outline", outlineArgs{Markdown: demoOutline})
	})
	e, slug := createArticle(t, cfg, WithInitialAudience("engineers"))
	if _, err := collect(e.Run(t.Context(), slug)); err != nil {
		t.Fatal(err)
	}
	raw, err := readOptional(filepath.Join(manuscript.ArticleDir(cfg.Root, slug), "material-attempt.json"))
	if err != nil {
		t.Fatal(err)
	}
	var attempt searchAttempt
	if err := json.Unmarshal(raw, &attempt); err != nil || attempt.Reason != "fixture server unavailable" || attempt.Count != 1 {
		t.Fatalf("unavailability record=%+v err=%v", attempt, err)
	}
}

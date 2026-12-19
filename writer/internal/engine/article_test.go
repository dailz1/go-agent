//go:build linux

package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

func TestNewArticleTitleSurvivesReopenAndDelivery(t *testing.T) {
	t.Parallel()
	const title = "中文技术文章"
	cfg := fixtureConfig(t)
	model := &reviewProvider{replies: []string{passingReview}}
	cfg.Providers = []llm.Provider{model}
	cfg.Strong.Provider = model.Name()
	cfg.Source = fakeSource(func(ctx context.Context, req JobRequest) error {
		if req.Role.Tier == "fast" {
			if !strings.Contains(req.Input, title) {
				t.Error("initial research request omitted the creation title")
			}
			return requireTool(ctx, "submit_outline", outlineArgs{Markdown: demoOutline})
		}
		return requireTool(ctx, "save_section", sectionArgs{ID: "first", Markdown: "Example opening."})
	})
	_, slug := createArticle(t, cfg, WithTitle(title), WithInitialAudience("Engineers"))
	reopened, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	status, err := reopened.Status(t.Context(), slug)
	if err != nil || status.Title != title {
		t.Fatalf("reopened title = %q, error = %v; want %q", status.Title, err, title)
	}
	items, err := reopened.List(t.Context())
	if err != nil || len(items) != 1 {
		t.Fatalf("list = %+v, error = %v; want one article", items, err)
	}
	if items[0].Slug != slug || items[0].Title != title {
		t.Fatalf("list entry = %+v; want %s with title %q", items[0], slug, title)
	}

	state, err := manuscript.LoadState(manuscript.StatePath(cfg.Root, slug))
	if err != nil {
		t.Fatal(err)
	}
	if err := state.SetTitle("Replacement"); !errors.Is(err, manuscript.ErrInvalidTransition) {
		t.Fatalf("replace title = %v; want ErrInvalidTransition", err)
	}
	if state.Title != title {
		t.Fatalf("rejected replacement changed title to %q", state.Title)
	}

	if _, err := collect(reopened.Run(t.Context(), slug, WithAutoApproval())); err != nil {
		t.Fatal(err)
	}
	if _, err := collect(reopened.Run(t.Context(), slug)); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(manuscript.ArticleDir(cfg.Root, slug), "article.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(raw), "---\ntitle: \""+title+"\"\n") {
		t.Fatalf("delivered frontmatter did not use the creation title:\n%s", raw)
	}
}

func TestNewArticleBriefReachesResearchAfterAudienceAndReopen(t *testing.T) {
	t.Parallel()
	const brief = "写一篇数据库锁等待的博客，先给排查步骤。\n再给一个对照案例。"
	cfg := fixtureConfig(t)
	cfg.Source = fakeSource(func(ctx context.Context, req JobRequest) error {
		if !strings.Contains(req.Input, brief) {
			t.Error("research job lost or changed the original brief")
		}
		return requireTool(ctx, "submit_outline", outlineArgs{Markdown: demoOutline})
	})
	e, slug := createArticle(t, cfg, WithTitle("数据库锁等待"), WithResearchBrief(brief))
	if _, err := collect(e.Run(t.Context(), slug)); !errors.Is(err, manuscript.ErrMissingAudience) {
		t.Fatalf("first run = %v; want ErrMissingAudience", err)
	}
	reopened, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := collect(reopened.Run(t.Context(), slug, WithAudience("Engineers"))); err != nil {
		t.Fatal(err)
	}
}

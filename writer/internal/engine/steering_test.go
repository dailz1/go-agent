//go:build linux

package engine

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/store"
	"github.com/dailz1/go-agent/tool"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
	"github.com/dailz1/go-agent/writer/internal/threadlog"
)

func TestRunDoesNotHideUnknownProviderBehindPartialConfig(t *testing.T) {
	t.Parallel()
	cfg := fixtureConfig(t)
	provider := draftProbe{name: cfg.Fast.Provider, reply: func(
		[]llm.Message, []tool.ToolInfo, llm.Options,
	) ([]llm.Chunk, error) {
		t.Error("partial config let the run fall back to the default provider")
		return nil, errors.New("unexpected provider call")
	}}
	cfg.Strong.Provider = cfg.Fast.Provider
	cfg.Providers = []llm.Provider{provider}
	e, slug := createArticle(t, cfg, WithInitialAudience("engineers"))
	a, err := loadArticle(manuscript.ArticleDir(cfg.Root, slug))
	if err != nil {
		t.Fatal(err)
	}
	unknown, original, model, thinking := "unknown", "original", "replacement", "high"
	for _, change := range []agent.ConfigChange{
		{Provider: &unknown, Model: &original},
		{Model: &model},
		{Thinking: &thinking},
	} {
		if err := agent.SetThreadConfig(t.Context(), a.log, a.state.ThreadID, change); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := collect(e.Run(t.Context(), slug)); !errors.Is(err, agent.ErrUnknownProvider) {
		t.Fatalf("Run() = %v, want unknown provider", err)
	}
	history, err := a.log.History(t.Context(), a.state.ThreadID, 0)
	if err != nil || countKind(history, store.KindConfigChanged) != 3 {
		t.Fatalf("writer changed durable configuration: %v, %v", history, err)
	}
}

func TestSteerAcrossProcessesWhileOneArticleIsBusy(t *testing.T) {
	t.Parallel()
	cfg := fixtureConfig(t)
	cfg.Source = fakeSource(func(ctx context.Context, _ JobRequest) error {
		return requireTool(ctx, "submit_outline", outlineArgs{Markdown: demoOutline})
	})
	e, slug := createArticle(t, cfg, WithInitialAudience("engineers"))
	other, err := e.NewArticle(t.Context(), WithInitialAudience("engineers"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWriterProcessHelper$")
	cmd.Env = append(os.Environ(), "WRITER_TEST_ROOT="+cfg.Root, "WRITER_TEST_SLUG="+slug)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		if !waited {
			cancel()
			_ = cmd.Wait()
		}
	})
	scan := bufio.NewScanner(stdout)
	if !scan.Scan() || scan.Text() != "model-entered" {
		t.Fatalf("child barrier: %q, %v", scan.Text(), scan.Err())
	}
	if _, err := collect(e.Run(ctx, slug)); !errors.Is(err, threadlog.ErrBusy) {
		t.Fatalf("same-article run = %v", err)
	}
	if _, err := e.Steer(ctx, slug, "concurrent", "next round"); err != nil {
		t.Fatal(err)
	}
	if _, err := collect(e.Run(ctx, other)); err != nil {
		t.Fatalf("independent article run: %v", err)
	}
	if _, err := fmt.Fprintln(in, "release"); err != nil {
		t.Fatal(err)
	}
	if err := in.Close(); err != nil {
		t.Fatal(err)
	}
	for scan.Scan() {
		t.Log(scan.Text())
	}
	err = cmd.Wait()
	waited = true
	if err != nil {
		t.Fatal(err)
	}
	for _, current := range []string{slug, other} {
		assertStage(t, e, current, manuscript.StageOutlined)
	}
	first, err := loadArticle(filepath.Join(cfg.Root, slug))
	if err != nil {
		t.Fatal(err)
	}
	records, err := first.log.History(ctx, first.state.ThreadID, 0)
	if err != nil || len(records) != 2 || records[0].Seq != 0 || records[1].Seq != 1 ||
		records[0].Kind != store.KindInputQueued || records[1].Kind != store.KindInputQueued {
		t.Fatalf("cross-process log = %+v, err=%v", records, err)
	}
}

func TestWriterProcessHelper(t *testing.T) {
	root, slug := os.Getenv("WRITER_TEST_ROOT"), os.Getenv("WRITER_TEST_SLUG")
	if root == "" {
		return
	}
	role := manuscript.ModelRole{Provider: "fake", Model: "fake"}
	scan := bufio.NewScanner(os.Stdin)
	var e Engine
	cfg := Config{Root: root, Fast: role, Strong: role}
	cfg.Source = fakeSource(func(ctx context.Context, _ JobRequest) error {
		fmt.Println("model-entered")
		if !scan.Scan() || scan.Text() != "release" {
			return errors.New("missing release from parent")
		}
		// This process has already read the log before entering the model.
		// It must reopen now and append against the parent's newer head.
		if _, err := e.Steer(ctx, slug, "child", "still queued"); err != nil {
			return err
		}
		return requireTool(ctx, "submit_outline", outlineArgs{Markdown: demoOutline})
	})
	var err error
	e, err = New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := collect(e.Run(t.Context(), slug)); err != nil {
		t.Fatal(err)
	}
}

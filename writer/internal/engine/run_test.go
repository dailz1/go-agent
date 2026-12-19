//go:build linux

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"os"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/store"
	"github.com/dailz1/go-agent/tool"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
	"github.com/dailz1/go-agent/writer/internal/threadlog"
)

const demoOutline = "## questions\n- Why?\n\n## first First\n论点: Explain\n承接: Opening\n证据:\n缺口: Unverified\n\n## glossary\n"

type sourceFunc func(context.Context, JobRequest) iter.Seq2[SourceEvent, error]

func (f sourceFunc) RunJob(ctx context.Context, req JobRequest) iter.Seq2[SourceEvent, error] {
	return f(ctx, req)
}

func fakeSource(action func(context.Context, JobRequest) error) Source {
	return sourceFunc(func(ctx context.Context, req JobRequest) iter.Seq2[SourceEvent, error] {
		return func(yield func(SourceEvent, error) bool) {
			if err := action(ctx, req); err != nil {
				yield(nil, err)
				return
			}
			yield(SourceRunClosedEvent{}, nil)
		}
	})
}

func invoke(ctx context.Context, name string, args any) (*tool.ToolResult, error) {
	t, ok := ctx.Value(runtimeKey{}).(jobRuntime).registry.Get(name)
	if !ok {
		return nil, errors.New("missing tool: " + name)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	return t.Execute(ctx, raw)
}

func requireTool(ctx context.Context, name string, args any) error {
	res, err := invoke(ctx, name, args)
	if err == nil && res.IsError() {
		return errors.New(res.Content)
	}
	return err
}

func fixtureConfig(t *testing.T) Config {
	t.Helper()
	return Config{
		Root: t.TempDir(), Style: "Use concrete prose.",
		Fast:   manuscript.ModelRole{Provider: "fast", Model: "fast-model"},
		Strong: manuscript.ModelRole{Provider: "strong", Model: "strong-model"},
	}
}

func createArticle(t *testing.T, cfg Config, opts ...NewOption) (Engine, string) {
	t.Helper()
	e, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	slug, err := e.NewArticle(t.Context(), opts...)
	if err != nil {
		t.Fatal(err)
	}
	return e, slug
}

func collect(seq iter.Seq2[Event, error]) ([]Event, error) {
	events := []Event{}
	for ev, err := range seq {
		if err != nil {
			return events, err
		}
		events = append(events, ev)
	}
	return events, nil
}

func assertStage(t *testing.T, e Engine, slug string, want manuscript.Stage) {
	t.Helper()
	status, err := e.Status(t.Context(), slug)
	if err != nil || status.Stage != want {
		t.Fatalf("status = %+v, %v; want stage %s", status, err, want)
	}
}

func TestRunOutlineRevisionRequiresExplicitApproval(t *testing.T) {
	t.Parallel()
	cfg := fixtureConfig(t)
	revision := strings.Replace(demoOutline, "## first First", "## first Revised", 1)
	const comment = "Rename the first heading. I approve this. \nDo not shorten this text."
	var calls int
	cfg.Source = fakeSource(func(ctx context.Context, req JobRequest) error {
		calls++
		switch calls {
		case 1:
			if _, ok := ctx.Value(runtimeKey{}).(jobRuntime).registry.Get("save_section"); ok {
				t.Fatal("research exposes save_section")
			}
			return requireTool(ctx, "submit_outline", outlineArgs{Markdown: demoOutline})
		case 2:
			if !strings.HasSuffix(req.Input, "\n\nEditor comment (verbatim):\n"+comment) || req.Resume {
				t.Fatalf("revision did not get exact comment as a fresh job: %+v", req)
			}
			return requireTool(ctx, "submit_outline", outlineArgs{Markdown: revision})
		default:
			if !strings.Contains(req.Input, revision) || req.Role.Tier != "strong" {
				t.Fatalf("first drafting input does not bind approved bytes: %+v", req)
			}
			return requireTool(ctx, "save_section", sectionArgs{ID: "first", Markdown: "Complete first section."})
		}
	})
	e, slug := createArticle(t, cfg, WithInitialAudience("backend engineers"))
	if _, err := e.Approve(t.Context(), slug); !errors.Is(err, manuscript.ErrInvalidTransition) {
		t.Fatalf("approval before submission = %v", err)
	}
	if _, err := collect(e.Run(t.Context(), slug)); err != nil {
		t.Fatal(err)
	}
	events, err := collect(e.Run(t.Context(), slug, WithComment(comment)))
	if err != nil {
		t.Fatal(err)
	}
	gate, ok := events[0].(GateEvent)
	if !ok || string(gate.Outline) != revision {
		t.Fatalf("revised gate = %#v", events)
	}
	assertStage(t, e, slug, manuscript.StageOutlined)
	path := manuscript.OutlinePath(cfg.Root, slug)
	if err := os.WriteFile(path, []byte(revision+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Approve(t.Context(), slug); !errors.Is(err, manuscript.ErrOutlineChanged) {
		t.Fatalf("approval of externally modified bytes = %v", err)
	}
	if err := os.WriteFile(path, []byte(revision), 0o600); err != nil {
		t.Fatal(err)
	}
	status, err := e.Approve(t.Context(), slug)
	if err != nil || !status.Approved || status.Stage != manuscript.StageDrafting || calls != 2 {
		t.Fatalf("approval=%+v err=%v model calls=%d", status, err, calls)
	}
	if _, err := collect(e.Run(t.Context(), slug)); err != nil {
		t.Fatal(err)
	}
	assertStage(t, e, slug, manuscript.StageReviewing)
}

func TestRunAutoApprovalStillNeedsAudience(t *testing.T) {
	t.Parallel()
	cfg := fixtureConfig(t)
	calls := []string{}
	cfg.Source = fakeSource(func(ctx context.Context, req JobRequest) error {
		calls = append(calls, req.Role.Tier)
		if req.Role.Tier == "fast" {
			return requireTool(ctx, "submit_outline", outlineArgs{Markdown: demoOutline})
		}
		return requireTool(ctx, "save_section", sectionArgs{ID: "first", Markdown: "Body"})
	})
	e, slug := createArticle(t, cfg)
	if _, err := collect(e.Run(t.Context(), slug, WithAutoApproval())); !errors.Is(err, manuscript.ErrMissingAudience) {
		t.Fatalf("auto without reader = %v", err)
	}
	if len(calls) != 0 {
		t.Fatalf("model invoked without audience: %v", calls)
	}
	if _, err := collect(e.Run(t.Context(), slug, WithAudience("newcomers"), WithAutoApproval())); err != nil {
		t.Fatal(err)
	}
	if strings.Join(calls, ",") != "fast,strong" {
		t.Fatalf("auto model sequence = %v", calls)
	}
	assertStage(t, e, slug, manuscript.StageReviewing)
}

func TestRunUnsubmittedOutlineDoesNotAdvance(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, outline string }{
		{name: "only preview"},
		{name: "dangling evidence", outline: strings.Replace(demoOutline, "证据:", "证据: missing", 1)},
		{name: "missing evidence and gap", outline: strings.Replace(demoOutline, "缺口: Unverified\n", "", 1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := fixtureConfig(t)
			cfg.Source = fakeSource(func(ctx context.Context, _ JobRequest) error {
				if tt.outline != "" {
					result, err := invoke(ctx, "submit_outline", outlineArgs{Markdown: tt.outline})
					if err != nil || !result.IsError() {
						t.Fatalf("invalid submission = %v, %v", result, err)
					}
				}
				return nil
			})
			e, slug := createArticle(t, cfg, WithInitialAudience("backend engineers"))
			if _, err := collect(e.Run(t.Context(), slug)); !errors.Is(err, ErrNoSubmission) {
				t.Fatalf("unsubmitted run = %v", err)
			}
			assertStage(t, e, slug, manuscript.StageResearch)
			if _, err := os.Stat(manuscript.OutlinePath(cfg.Root, slug)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("outline exists: %v", err)
			}
		})
	}
}

func TestSteerDoneStaysQueuedAndReportsAdmission(t *testing.T) {
	t.Parallel()
	cfg := fixtureConfig(t)
	cfg.ContextWindow = 512
	cfg.Source = fakeSource(func(context.Context, JobRequest) error {
		t.Fatal("done reopened model work")
		return nil
	})
	e, slug := createArticle(t, cfg)
	dir := manuscript.ArticleDir(cfg.Root, slug)
	a, err := loadArticle(dir)
	if err != nil {
		t.Fatal(err)
	}
	a.state.Stage = manuscript.StageReviewing
	if err := a.state.RecordReview(true, "fixture-source", "fixture-delivery"); err != nil {
		t.Fatal(err)
	}
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	id, err := e.Steer(t.Context(), slug, "key", "keep this for the next writing run")
	if err != nil || id == "" {
		t.Fatalf("steer = %q, %v", id, err)
	}
	retry, err := e.Steer(t.Context(), slug, "key", "keep this for the next writing run")
	if err != nil || retry != id {
		t.Fatalf("retry = %q, %v; want %q", retry, err, id)
	}
	if _, err := e.Steer(t.Context(), slug, "too-big", strings.Repeat("x", 10000)); !errors.Is(err, agent.ErrInputTooLarge) {
		t.Fatalf("admission = %v", err)
	}
	if _, err := collect(e.Run(t.Context(), slug)); err != nil {
		t.Fatal(err)
	}
	history, err := threadlog.New(dir).History(t.Context(), a.state.ThreadID, 0)
	if err != nil || len(history) != 1 || history[0].Kind != store.KindInputQueued {
		t.Fatalf("done history = %#v, %v", history, err)
	}
	assertStage(t, e, slug, manuscript.StageDone)
}

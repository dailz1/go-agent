//go:build linux

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dailz1/go-agent/agenttest"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/store"
	"github.com/dailz1/go-agent/tool"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

type failAt struct {
	step string
	err  error
}

func (f failAt) Fail(step string) error {
	if step == f.step {
		return f.err
	}
	return nil
}

func TestRunRecoversSectionIntentExactlyOnce(t *testing.T) {
	t.Parallel()
	for _, step := range []string{
		StepJobRecorded, manuscript.StepIntentRecorded, manuscript.StepTargetApplied, manuscript.StepCredentialRecorded,
	} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			cfg := fixtureConfig(t)
			var sectionCalls int
			cfg.Source = fakeSource(func(ctx context.Context, req JobRequest) error {
				if req.Role.Tier == "fast" {
					return requireTool(ctx, "submit_outline", outlineArgs{Markdown: demoOutline})
				}
				sectionCalls++
				return requireTool(ctx, "save_section", sectionArgs{ID: "first", Markdown: "complete body"})
			})
			e, slug := createArticle(t, cfg, WithInitialAudience("engineers"))
			if _, err := collect(e.Run(t.Context(), slug)); err != nil {
				t.Fatal(err)
			}
			if _, err := e.Approve(t.Context(), slug); err != nil {
				t.Fatal(err)
			}
			crash := errors.New("injected process exit")
			broken := cfg
			broken.Failure = failAt{step: step, err: crash}
			crashing, err := New(broken)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := collect(crashing.Run(t.Context(), slug)); !errors.Is(err, crash) {
				t.Fatalf("interrupted run error = %v", err)
			}
			path := manuscript.SectionPath(cfg.Root, slug, "first")
			if step == StepJobRecorded || step == manuscript.StepIntentRecorded {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("partial section before apply: %v", err)
				}
			}
			restarted, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := collect(restarted.Run(t.Context(), slug)); err != nil && !errors.Is(err, ErrReviewPending) {
				t.Fatal(err)
			}
			assertStage(t, restarted, slug, manuscript.StageReviewing)
			raw, err := os.ReadFile(path)
			if err != nil || string(raw) != "complete body" || sectionCalls != 1 {
				t.Fatalf("section=%q err=%v model invocations=%d", raw, err, sectionCalls)
			}
			dir := manuscript.ArticleDir(cfg.Root, slug)
			state, err := manuscript.LoadState(filepath.Join(dir, "state.json"))
			if err != nil || len(state.Sections) != 1 || len(state.Commits) != 2 {
				t.Fatalf("ledger=%+v err=%v", state, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "pending.json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("intent not cleared: %v", err)
			}
		})
	}
}

func TestRunPreservesUnexpectedPreImageDuringRecovery(t *testing.T) {
	t.Parallel()
	cfg := fixtureConfig(t)
	cfg.Source = fakeSource(func(ctx context.Context, _ JobRequest) error {
		return requireTool(ctx, "submit_outline", outlineArgs{Markdown: demoOutline})
	})
	crash := errors.New("injected process exit")
	cfg.Failure = failAt{step: manuscript.StepIntentRecorded, err: crash}
	e, slug := createArticle(t, cfg, WithInitialAudience("engineers"))
	if _, err := collect(e.Run(t.Context(), slug)); !errors.Is(err, crash) {
		t.Fatalf("interrupted run error = %v", err)
	}
	dir := manuscript.ArticleDir(cfg.Root, slug)
	path := manuscript.OutlinePath(cfg.Root, slug)
	if err := os.WriteFile(path, []byte("manual edits"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.Failure = nil
	restarted, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := collect(restarted.Run(t.Context(), slug)); !errors.Is(err, manuscript.ErrManualConflict) {
		t.Fatalf("conflicting recovery = %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "manual edits" {
		t.Fatalf("manual edits not retained: %q, %v", raw, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pending.json")); err != nil {
		t.Fatalf("intent was not retained: %v", err)
	}
}

func TestRunDoesNotReplayParkedRevisionAfterRestoringPreImage(t *testing.T) {
	t.Parallel()
	const pre = "Example opening."
	const replacement = "Discarded automatic revision."
	const edit = "Human edit after intent."
	const report = `{"评分":{"用词":3,"术语":3,"语法":3,"主线":3,"语气":3},` +
		`"意见":[{"类别":"语法","严重程度":"严重","节ID":"first","可定位引文":"Example opening.","修法":"fixture"}]}`
	e, slug, model := draftForReview(t, report, passingReview)
	path := manuscript.SectionPath(e.cfg.Root, slug, "first")
	cfg := e.cfg
	provider := &revisionRecoveryProvider{reviewProvider: model, replacement: replacement}
	cfg.Fast.Provider = provider.Name()
	cfg.Providers, cfg.Source = []llm.Provider{provider}, nil
	cfg.Failure = failureFunc(func(step string) error {
		if step == manuscript.StepIntentRecorded {
			return os.WriteFile(path, []byte(edit), 0o600)
		}
		return nil
	})
	runner, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := collect(runner.Run(t.Context(), slug)); err != nil {
		t.Fatal(err)
	}
	assertStage(t, e, slug, manuscript.StageNeedsReview)
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != edit {
		t.Fatalf("conflict edit = %q, %v", raw, err)
	}
	dir := manuscript.ArticleDir(e.cfg.Root, slug)
	if _, err := os.Stat(filepath.Join(dir, "pending.json")); err != nil {
		t.Fatalf("expected a pending intent after conflict: %v", err)
	}
	pending, err := os.ReadFile(filepath.Join(dir, "pending.json"))
	if err != nil {
		t.Fatalf("read pending intent: %v", err)
	}
	var parked manuscript.Intent
	if err := json.Unmarshal(pending, &parked); err != nil {
		t.Fatalf("decode pending intent: %v", err)
	}
	if parked.Target != filepath.Join("sections", "first.md") || string(parked.TargetBytes) != replacement {
		t.Fatalf("parked intent = target %q bytes %q; want target %q bytes %q",
			parked.Target, parked.TargetBytes, filepath.Join("sections", "first.md"), replacement)
	}
	if err := os.WriteFile(path, []byte(pre), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.Failure = nil
	restarted, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := collect(restarted.Run(t.Context(), slug)); err != nil {
		t.Fatal(err)
	}
	assertStage(t, restarted, slug, manuscript.StageDone)
	raw, err = os.ReadFile(path)
	if err != nil || string(raw) != pre || len(model.inputs) != 2 || !strings.Contains(model.inputs[1], pre) ||
		provider.writes != 1 {
		t.Fatalf("restored section = %q, %v; cold read inputs = %q; write requests = %d",
			raw, err, model.inputs, provider.writes)
	}
	if _, err := os.Stat(filepath.Join(dir, "pending.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retired intent is still pending: %v", err)
	}
	archived, err := os.ReadFile(filepath.Join(dir, "retired-intent-"+parked.JobID+".json"))
	if err != nil {
		t.Fatalf("retired intent was not archived under its job ID: %v", err)
	}
	var retired manuscript.Intent
	if err := json.Unmarshal(archived, &retired); err != nil {
		t.Fatalf("decode archived intent: %v", err)
	}
	if retired.JobID != parked.JobID || retired.Target != parked.Target ||
		!bytes.Equal(retired.TargetBytes, parked.TargetBytes) {
		t.Fatalf("archived intent = job %q target %q bytes %q; want job %q target %q bytes %q",
			retired.JobID, retired.Target, retired.TargetBytes,
			parked.JobID, parked.Target, replacement)
	}
	a, err := loadArticle(dir)
	if err != nil {
		t.Fatal(err)
	}
	history, err := a.log.History(t.Context(), a.state.ThreadID, 0)
	if err != nil || countKind(history, store.KindRunCancelled) != 1 {
		t.Fatalf("abandoned durable run was not settled exactly once: %v", err)
	}
}

type revisionRecoveryProvider struct {
	*reviewProvider
	replacement string
	writes      int
}

func (p *revisionRecoveryProvider) ChatStream(
	ctx context.Context, messages []llm.Message, defs []tool.ToolInfo, opts ...llm.Option,
) (iter.Seq2[llm.Chunk, error], error) {
	if llm.ApplyOptions(opts).JSONMode {
		return p.reviewProvider.ChatStream(ctx, messages, defs, opts...)
	}
	p.writes++
	if p.writes != 1 || len(defs) != 1 || defs[0].Name != "save_section" {
		return nil, errors.New("unexpected writing request")
	}
	chunks, _ := toolReply("save_section", "revision", sectionArgs{ID: "first", Markdown: p.replacement})
	return func(yield func(llm.Chunk, error) bool) {
		for _, chunk := range chunks {
			if !yield(chunk, nil) {
				return
			}
		}
	}, nil
}

type failureFunc func(string) error

func (f failureFunc) Fail(step string) error { return f(step) }

func TestRunRecoversAfterProcessDiesAtOutlineRename(t *testing.T) {
	t.Parallel()
	cfg := fixtureConfig(t)
	cfg.Source = fakeSource(func(context.Context, JobRequest) error {
		t.Fatal("recovery called the model despite a durable post-image")
		return nil
	})
	e, slug := createArticle(t, cfg, WithInitialAudience("engineers"))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWriterKillHelper$")
	cmd.Env = append(os.Environ(), "WRITER_KILL_ROOT="+cfg.Root, "WRITER_KILL_SLUG="+slug)
	out, err := cmd.CombinedOutput()
	var exited *exec.ExitError
	if !errors.As(err, &exited) || exited.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("child never reached the kill point: %v\n%s", err, out)
	}
	events, err := collect(e.Run(t.Context(), slug))
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 {
		t.Fatalf("recovered events = %#v", events)
	}
	gate, ok := events[1].(GateEvent)
	if !ok || string(gate.Outline) != demoOutline {
		t.Fatalf("recovered gate=%#v", events[1])
	}
	assertStage(t, e, slug, manuscript.StageOutlined)
}

type killAfterRename struct{}

func (killAfterRename) Fail(step string) error {
	if step == manuscript.StepTargetApplied {
		return syscall.Kill(os.Getpid(), syscall.SIGKILL)
	}
	return nil
}

func TestWriterKillHelper(t *testing.T) {
	root, slug := os.Getenv("WRITER_KILL_ROOT"), os.Getenv("WRITER_KILL_SLUG")
	if root == "" {
		return
	}
	role := manuscript.ModelRole{Provider: "fake", Model: "fake"}
	cfg := Config{Root: root, Fast: role, Strong: role, Failure: killAfterRename{}}
	cfg.Source = fakeSource(func(ctx context.Context, _ JobRequest) error {
		return requireTool(ctx, "submit_outline", outlineArgs{Markdown: demoOutline})
	})
	e, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = collect(e.Run(t.Context(), slug))
	t.Fatalf("kill point did not terminate the child: %v", err)
}

func TestRunSettlesCommittedJobWithoutConsumingSteering(t *testing.T) {
	t.Parallel()
	cfg := fixtureConfig(t)
	cfg.Fast.Provider, cfg.Strong.Provider = "agenttest_scripted", "agenttest_scripted"
	cfg.Providers = []llm.Provider{agenttest.NewScriptedProvider()}
	crash := errors.New("interrupted")
	cfg.Failure = failAt{step: StepJobRecorded, err: crash}
	e, slug := createArticle(t, cfg, WithInitialAudience("engineers"))
	if _, err := collect(e.Run(t.Context(), slug)); !errors.Is(err, crash) {
		t.Fatalf("freeze error = %v", err)
	}
	a, err := loadArticle(manuscript.ArticleDir(cfg.Root, slug))
	if err != nil {
		t.Fatal(err)
	}
	rt := jobRuntime{registry: tool.NewRegistry()}
	j := jobTools{engine: e.(*writerEngine), article: a, job: *a.state.ActiveJob, docs: &captureStore{dir: a.dir}}
	cleanup, err := j.research(t.Context(), &rt)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	chunks, _ := toolReply("submit_outline", "last-submit", outlineArgs{Markdown: demoOutline})
	script := agenttest.NewScriptedProvider(agenttest.Exchange{
		Method: agenttest.MethodChatStream, StreamChunks: chunks,
		Request: expectedRequest([]llm.Message{
			llm.SystemMessage(defaultSystemPrompt), llm.UserMessage(j.job.FrozenInput),
		}, rt.registry, cfg.Fast.Model),
	})
	cfg.Providers = []llm.Provider{script}
	cfg.Failure = failAt{step: manuscript.StepCredentialRecorded, err: crash}
	e, err = New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := collect(e.Run(t.Context(), slug)); !errors.Is(err, crash) {
		t.Fatalf("credential boundary error = %v", err)
	}
	if _, err := e.Steer(t.Context(), slug, "draft-note", "leave this for drafting"); err != nil {
		t.Fatal(err)
	}
	cfg.Failure = nil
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
	records, err := a.log.History(t.Context(), a.state.ThreadID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if countKind(records, "run_cancelled") != 1 || countKind(records, "input_queued") != 1 ||
		countKind(records, "input_consumed") != 0 || countKind(records, "run_started") != 1 {
		t.Fatalf("unwanted model work or queue consumption: %+v", records)
	}
}

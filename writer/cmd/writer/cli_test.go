//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

func TestWriterCLI(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "writer")
	build := exec.CommandContext(t.Context(), "go", "build", "-race", "-o", binary, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build writer: %v\n%s", err, out)
	}
	for _, tc := range []struct {
		name string
		run  func(*testing.T, string)
	}{
		{name: "seven_commands_approval_and_refresh", run: testCommands},
		{name: "auto_approval_after_failed_outline_revision", run: testAutoAfterFailedOutlineRevision},
		{name: "auto_delivery_citations_and_manual_rereview", run: testAutoDelivery},
		{name: "dual_process_steering_and_kill_restart", run: testRecover},
		{name: "key_login_round_trip", run: testKeyLoginRoundTrip},
		{name: "protected_material", run: testProtectedMaterial},
		{name: "codex_run_allows_control_commands", run: testCodexConcurrentControl},
		{name: "redacted_provider_diagnostics", run: testRedactedProviderDiagnostics},
		{name: "redacted_protocol_diagnostics", run: testRedactedProtocolDiagnostics},
		{name: "key_login_rejects_legacy_frame", run: testKeyLoginRejectsLegacyFrame},
		{name: "key_login_interrupt_restores_terminal", run: testKeyLoginInterruptRestoresTerminal},
		{name: "tui_runtime_login_hint", run: testTUIRuntimeLoginHint},
		{name: "tui_releases_active_codex_lock", run: testTUIReleasesActiveCodexLock},
		{name: "login_none_leaves_no_codex_lock", run: testLoginNoneLeavesNoCodexLock},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.run(t, binary)
		})
	}
}

type cliFixture struct {
	t                         *testing.T
	binary, dir, config, root string
}

func fixtureCLI(t *testing.T, binary string, cfg fileConfig) cliFixture {
	t.Helper()
	dir := t.TempDir()
	cfg.Root = filepath.Join(dir, "private")
	if cfg.Window == 0 {
		cfg.Window = 8192
	}
	cfg.Roles = roleConfig{
		Fast:   selection{Provider: "openai", Model: fastModel},
		Strong: selection{Provider: "openai", Model: strongModel},
	}
	path := filepath.Join(dir, "test.json")
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, path, string(raw))
	return cliFixture{t: t, binary: binary, dir: dir, config: path, root: cfg.Root}
}

func writeFixture(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f cliFixture) command(ctx context.Context, args ...string) *exec.Cmd {
	if len(args) > 0 {
		args = append([]string{args[0], "--config", f.config}, args[1:]...)
	}
	cmd := exec.CommandContext(ctx, f.binary, args...)
	cmd.Dir = f.dir
	cmd.Env = append(os.Environ(), "WRITER_TEST_MODEL_KEY=test-model-key", "GORACE=atexit_sleep_ms=0")
	cmd.WaitDelay = 3 * time.Second
	return cmd
}

func (f cliFixture) run(wantCode int, args ...string) (stdout, stderr string) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), 10*time.Second)
	defer cancel()
	cmd := f.command(ctx, args...)
	var out, diag bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &diag
	err := cmd.Run()
	if ctx.Err() != nil {
		f.t.Fatalf("child timed out: %q\n%s\n%s", args, &out, &diag)
	}
	var code int
	if err != nil {
		var failed *exec.ExitError
		if !errors.As(err, &failed) {
			f.t.Fatal(err)
		}
		code = failed.ExitCode()
	}
	if code != wantCode {
		f.t.Fatalf("writer %q = %d; want %d\nstdout:\n%s\nstderr:\n%s", args, code, wantCode, &out, &diag)
	}
	return out.String(), diag.String()
}

func (f cliFixture) newArticle(title string, flags ...string) string {
	f.t.Helper()
	out, diag := f.run(0, append([]string{"new", title}, flags...)...)
	slug := strings.TrimSpace(out)
	if err := manuscript.ValidSlug(slug); err != nil || diag != "" {
		f.t.Fatalf("new = %q, %q; want a slug alone", out, diag)
	}
	return slug
}

func (f cliFixture) requireFile(path string) string {
	f.t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(raw)
}

func requireContains(t *testing.T, text string, values ...string) {
	t.Helper()
	for _, v := range values {
		if !strings.Contains(text, v) {
			t.Errorf("missing %q in:\n%s", v, text)
		}
	}
}

func modelConfig(endpoint string) map[string]providerConfig {
	return map[string]providerConfig{"openai": {BaseURL: endpoint, APIKeyEnv: "WRITER_TEST_MODEL_KEY"}}
}

func testCommands(t *testing.T, binary string) {
	revised := strings.Replace(gapOutline, "First", "Revised", 1)
	const comment = "Rename the heading; I approve it. \nLeave this line verbatim. "
	endpoint := wireServer(t,
		outlineStep(gapOutline, func(req wireRequest) error {
			if !strings.Contains(req.content("user"), "CLI readers") {
				return errors.New("new --audience failed to override config")
			}
			return nil
		}),
		outlineStep(revised, func(req wireRequest) error {
			input := req.content("user")
			if !strings.HasSuffix(input, "\n\nEditor comment (verbatim):\n"+comment+"\n") {
				return errors.New("verbatim revision comment did not reach the model")
			}
			if !strings.Contains(input, "\n\nRegistered outline:\n"+gapOutline+"\n\nEditor comment") {
				return errors.New("exact registered outline did not reach the model")
			}
			if !strings.Contains(input, "Audience: CLI readers") ||
				!strings.Contains(input, "Use ## questions with bullet questions") ||
				!strings.Contains(input, "submit the complete replacement") {
				return errors.New("audience and outline revision contract did not reach the model")
			}
			return nil
		}),
		sectionStep("first", "Finished body.", nil),
		reviewStep("Finished body."),
	)
	f := fixtureCLI(t, binary, fileConfig{Providers: modelConfig(endpoint), Audience: "config readers"})
	out, diag := f.run(0)
	requireContains(t, out, "Usage:")
	if diag != "" {
		t.Fatalf("non-TTY help diagnostics: %q", diag)
	}
	out, diag = f.run(2, "run")
	if out != "" {
		t.Fatalf("usage printed stdout: %q", out)
	}
	requireContains(t, diag, "positional")
	slug := f.newArticle("命令测试", "--audience", "CLI readers")
	dir := manuscript.ArticleDir(f.root, slug)
	f.requireFile(manuscript.StatePath(f.root, slug))
	out, diag = f.run(0, "list")
	requireContains(t, out, slug, "research", "命令测试")
	if diag != "" {
		t.Fatalf("list emitted diagnostics: %q", diag)
	}
	out, _ = f.run(0, "resume")
	requireContains(t, out, slug)
	out, diag = f.run(1, "approve", slug)
	if out != "" || diag == "" {
		t.Fatalf("early approve output/dx = %q, %q", out, diag)
	}
	out, diag = f.run(0, "run", slug)
	requireContains(t, out, gapOutline, "\tgate")
	requireContains(t, diag, "tool requested:", "outline gate")
	if _, err := os.Stat(filepath.Join(dir, "sections")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sections before approval: %v", err)
	}
	out, _ = f.run(0, "run", slug, "--comment", comment)
	requireContains(t, out, revised, "\tgate")
	out, _ = f.run(0, "status", slug)
	requireContains(t, out, "stage: outlined", "approved: false")

	path := manuscript.OutlinePath(f.root, slug)
	edited := strings.Replace(revised, "Revised", "Saved by hand", 1)
	writeFixture(t, path, "invalid outline\n")
	_, diag = f.run(1, "run", slug)
	requireContains(t, diag, "line 1")
	writeFixture(t, path, edited)
	_, diag = f.run(1, "approve", slug)
	requireContains(t, diag, "outline changed")
	out, diag = f.run(0, "run", slug)
	requireContains(t, out, edited, "\tgate")
	requireContains(t, diag, "outline refreshed")
	out, _ = f.run(0, "approve", slug)
	requireContains(t, out, "\tdrafting")
	out, _ = f.run(0, "run", slug)
	requireContains(t, out, "\tdone")
	requireContains(t, f.requireFile(filepath.Join(dir, "article.md")), "draft: true", "## Saved by hand")
	f.requireFile(manuscript.SectionPath(f.root, slug, "first"))
	if info, err := os.Stat(filepath.Join(dir, "thread")); err != nil || !info.IsDir() {
		t.Fatalf("thread directory: %v, %v", info, err)
	}
	out, _ = f.run(0, "resume")
	if out != "" {
		t.Fatalf("resume listed a completed article: %q", out)
	}
}

func testAutoAfterFailedOutlineRevision(t *testing.T, binary string) {
	endpoint := wireServer(t,
		outlineStep(gapOutline, nil),
		wireStep{model: fastModel, reply: func(w http.ResponseWriter, _ *http.Request, req wireRequest) {
			reply(w, req, map[string]any{"content": "I did not resubmit."}, "stop")
		}},
		sectionStep("first", "Auto-approved section.", nil),
		reviewStep("Auto-approved section."),
	)
	f := fixtureCLI(t, binary, fileConfig{Providers: modelConfig(endpoint), Audience: "CLI readers"})
	slug := f.newArticle("Automatic approval")
	f.run(0, "run", slug)
	_, diag := f.run(1, "run", slug, "--comment", "Rename the heading")
	requireContains(t, diag, "closed without a durable submission")
	out, _ := f.run(0, "run", slug, "--auto")
	requireContains(t, out, "\tdone")
	if got := f.requireFile(manuscript.SectionPath(f.root, slug, "first")); got != "Auto-approved section." {
		t.Fatalf("section = %q", got)
	}
}

func testRecover(t *testing.T, binary string) {
	started, disconnected := make(chan struct{}), make(chan struct{})
	release := make(chan struct{})
	const aside = "Steering breadcrumb"
	var frozenInput string
	endpoint := wireServer(t,
		wireStep{model: fastModel, reply: func(_ http.ResponseWriter, r *http.Request, req wireRequest) {
			frozenInput = req.content("user")
			close(started)
			select {
			case <-r.Context().Done():
			case <-release:
			}
			close(disconnected)
		}},
		outlineStep(gapOutline, func(req wireRequest) error {
			user := req.content("user")
			if strings.Count(user, strings.TrimSpace(frozenInput)) != 1 || strings.Count(user, aside) != 1 {
				return fmt.Errorf("resume did not reuse the frozen input and consume steering once:\n%s", user)
			}
			return nil
		}),
	)
	defer close(release)
	f := fixtureCLI(t, binary, fileConfig{Providers: modelConfig(endpoint)})
	slug := f.newArticle("Recoverable", "--audience", "Engineers")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := f.command(ctx, "run", slug)
	var out, diag bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &diag
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	waitFor(t, ctx, started, "first provider request")
	_, diagText := f.run(1, "run", slug)
	requireContains(t, diagText, "active runner")
	first, diagText := f.run(0, "steer", slug, "--key", "retry-key", aside)
	second, _ := f.run(0, "steer", slug, "--key", "retry-key", aside)
	if !strings.HasPrefix(first, "q-") || strings.Count(first, "\n") != 1 || first != second {
		t.Fatalf("steer retry: %q, %q; stderr %q", first, second, diagText)
	}
	if diagText != "" {
		requireContains(t, diagText, "using constructor-level window")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	err := cmd.Wait()
	waited = true
	var killed *exec.ExitError
	if !errors.As(err, &killed) || killed.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("expected child SIGKILL, got %v\n%s\n%s", err, &out, &diag)
	}
	waitFor(t, ctx, disconnected, "interrupted request to disconnect")
	resumable, _ := f.run(0, "resume")
	requireContains(t, resumable, slug, "research")
	resumed, _ := f.run(0, "run", slug)
	requireContains(t, resumed, gapOutline, "\tgate")
}

func waitFor(t *testing.T, ctx context.Context, ready <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatalf("waiting for %s: %v", description, ctx.Err())
	}
}

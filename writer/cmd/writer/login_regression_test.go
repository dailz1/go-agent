//go:build linux

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dailz1/go-agent/codexauth"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/llm/codex/auth"
	"github.com/dailz1/go-agent/llm/openai"
	"github.com/dailz1/go-agent/llm/openairesponses"
)

func testProtectedMaterial(t *testing.T, binary string) {
	const key, token = "protected-fixture-key", "protected-fixture-codex-token"
	const codexStore = ".go-agent/codex/auth.json"
	stages := []struct {
		store, name, alias string
		live               bool
	}{
		{store: credentialPath, name: ".credentials-1001", alias: "alias-key-live", live: true},
		{store: credentialPath, name: ".credentials-1002", alias: "alias-key-orphan"},
		{store: codexStore, name: ".auth-1001", alias: "alias-codex-live", live: true},
		{store: codexStore, name: ".auth-1002", alias: "alias-codex-orphan"},
	}
	paths := []string{credentialPath, codexStore, "alias-key", "alias-codex"}
	for _, stage := range stages {
		paths = append(paths, filepath.Join(filepath.Dir(stage.store), stage.name), stage.alias, "hard-"+stage.alias)
	}
	steps := make([]wireStep, 0, len(paths)+1)
	check := func(req wireRequest) error {
		result := req.content("tool")
		if strings.Contains(result, key) || strings.Contains(result, token) || strings.Contains(result, "doc_id:") {
			return errors.New("protected content reached the model")
		}
		if !strings.Contains(result, "protected local material cannot be read") {
			return errors.New("expected a protected-material soft error")
		}
		for i := len(req.Messages) - 1; i >= 0; i-- {
			if req.Messages[i].Role == "tool" {
				if !strings.Contains(string(req.Messages[i].Content), "protected local material cannot be read") {
					return errors.New("latest read_excerpt call did not return the protected-material soft error")
				}
				break
			}
		}
		return nil
	}
	for i, path := range paths {
		step := toolStep(
			fastModel,
			"read_excerpt",
			map[string]any{"path": path, "start": 1, "end": 1},
			nil,
		)
		if i > 0 {
			prior := step.check
			step.check = func(req wireRequest) error { return errors.Join(prior(req), check(req)) }
		}
		steps = append(steps, step)
	}
	steps = append(steps, outlineStep(gapOutline, check))
	f := fixtureCLI(t, binary, fileConfig{
		Providers: modelConfig(wireServer(t, steps...)),
		Audience:  "readers",
		Window:    16384,
	})
	keyPath := filepath.Join(f.dir, credentialPath)
	if err := saveKey(keyPath, keyCredential{Provider: "openai", APIKey: key}); err != nil {
		t.Fatal(err)
	}
	codexPath := seedCLIHome(t, f.dir, token)
	for _, stage := range stages {
		store := filepath.Join(f.dir, stage.store)
		path := filepath.Join(filepath.Dir(store), stage.name)
		data, err := os.ReadFile(store)
		if err != nil {
			t.Fatal(err)
		}
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if stage.live {
			t.Cleanup(func() { file.Close() })
		}
		_, writeErr := file.Write(data)
		if !stage.live {
			writeErr = errors.Join(writeErr, file.Close())
		}
		if writeErr != nil {
			t.Fatal(writeErr)
		}
		if err := os.Symlink(filepath.Join(filepath.Dir(stage.store), stage.name),
			filepath.Join(f.dir, stage.alias)); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(path, filepath.Join(f.dir, "hard-"+stage.alias)); err != nil {
			t.Fatal(err)
		}
	}
	for _, alias := range []struct{ name, target string }{
		{name: "alias-key", target: keyPath},
		{name: "alias-codex", target: codexPath},
	} {
		relative, err := filepath.Rel(f.dir, alias.target)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(relative, filepath.Join(f.dir, alias.name)); err != nil {
			t.Fatal(err)
		}
	}
	slug := f.newArticle("Protected sources", "--source", f.dir)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := f.command(ctx, "run", slug)
	cmd.Env = append(cmd.Environ(), "HOME="+f.dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	requireContains(t, string(out), "\tgate")
	err = filepath.WalkDir(filepath.Join(f.root, slug), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if filepath.Base(filepath.Dir(path)) == "captured" {
			t.Error("protected document was captured")
		}
		data, err := os.ReadFile(path)
		if strings.Contains(string(data), key) || strings.Contains(string(data), token) {
			t.Errorf("credential persisted in %s", filepath.Base(path))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func testRedactedProtocolDiagnostics(t *testing.T, binary string) {
	const key = "test-model-key"
	escaped := strings.ReplaceAll(key, "-", `\u002d`)
	variants := []string{strconv.Quote(key), escaped, "wrapped[" + escaped + "]"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("fixture did not receive the expected credential")
		}
		code := "fixture_protocol_failure"
		if strings.HasPrefix(r.URL.Path, "/overflow/") {
			code = "context_length_exceeded"
		}
		payload, err := json.Marshal(map[string]string{"type": "error", "code": code, "message": strings.Join(variants, ", ")})
		if err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\n", payload)
	}))
	defer server.Close()
	f := fixtureCLI(t, binary, fileConfig{Audience: "readers"})
	cfg := fileConfig{
		Root: f.root, Audience: "readers",
		Providers: map[string]providerConfig{
			"openai_responses": {BaseURL: server.URL, APIKeyEnv: "WRITER_TEST_MODEL_KEY"},
		},
		Roles: roleConfig{
			Fast:   selection{Provider: "openai_responses", Model: fastModel},
			Strong: selection{Provider: "openai_responses", Model: strongModel},
		},
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, f.config, string(data))
	out, diag := f.run(1, "run", f.newArticle("Redacted protocol errors"))
	requireContains(t, diag, "provider request failed")
	assertClean := func(text string) {
		t.Helper()
		for _, marker := range append(variants, key, "fixture_protocol_failure", "wrapped[") {
			if strings.Contains(text, marker) {
				t.Error("untrusted protocol error text escaped redaction")
			}
		}
	}
	assertClean(out + diag)

	raw := openairesponses.NewProvider(key, fastModel, openairesponses.WithBaseURL(server.URL+"/overflow"))
	seq, err := (safeProvider{Provider: raw}).ChatStream(t.Context(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var protocolErr error
	for _, protocolErr = range seq {
	}
	classified, ok := errors.AsType[*llm.ContextOverflowError](protocolErr)
	if !ok || !errors.Is(protocolErr, llm.ErrContextOverflow) ||
		llm.IsRetryableError(protocolErr) || llm.IsNetworkError(protocolErr) {
		t.Fatal("redaction changed the stream error's overflow routing")
	}
	assertClean(protocolErr.Error())
	assertClean(classified.Error())
}

func seedCLIHome(t *testing.T, home, token string) string {
	t.Helper()
	path := filepath.Join(home, ".go-agent", "codex", "auth.json")
	err := codexauth.Save(t.Context(), path, auth.State{
		Token:        auth.Token{AccessToken: token, AccountID: "account", ExpiresAt: time.Now().Add(time.Hour)},
		RefreshToken: "fixture-refresh",
	})
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func codexFixture(t *testing.T, binary, endpoint string, stores ...string) cliFixture {
	t.Helper()
	f := fixtureCLI(t, binary, fileConfig{})
	cfg := fileConfig{
		Root: f.root, Audience: "readers",
		Providers: map[string]providerConfig{"codex": {BaseURL: endpoint}},
		Roles: roleConfig{
			Fast:   selection{Provider: "codex", Model: fastModel},
			Strong: selection{Provider: "codex", Model: strongModel},
		},
	}
	if len(stores) > 0 {
		cfg.CodexStore = stores[0]
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, f.config, string(data))
	return f
}

func testLoginNoneLeavesNoCodexLock(t *testing.T, binary string) {
	path := seedCLIHome(t, t.TempDir(), "login-none-fixture-token")
	f := codexFixture(t, binary, "", path)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := f.command(ctx, "login", "--mode", "none")
	cmd.Env = append(cmd.Environ(), "HOME="+f.dir)
	out, err := cmd.CombinedOutput()
	if err != nil || ctx.Err() != nil {
		t.Fatalf("writer login --mode none = %v (context %v)\n%s", err, ctx.Err(), out)
	}
	requireContains(t, string(out), `fast("codex")=codexauth`)
	if _, err := os.Stat(path + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock after login --mode none = %v; want not exist", err)
	}
}

func testCodexConcurrentControl(t *testing.T, binary string) {
	const token = "active-codex-fixture-token"
	started := make(chan struct{})
	release := make(chan struct{})
	var notify sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("active run did not use the fixture Codex credential")
			http.Error(w, "unexpected authorization", http.StatusBadRequest)
			return
		}
		notify.Do(func() { close(started) })
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)
	f := codexFixture(t, binary, server.URL)
	path := seedCLIHome(t, f.dir, token)
	slug := f.newArticle("Concurrent Codex control")
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	active := f.command(ctx, "run", slug)
	active.Env = append(active.Environ(), "HOME="+f.dir)
	if err := active.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		_ = active.Wait()
	}()
	waitFor(t, ctx, started, "active Codex request")
	if _, err := os.Stat(path + ".lock"); err != nil {
		t.Fatalf("active Codex lock: %v", err)
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "steer", args: []string{"steer", slug, "--key", "one", "change tack"}, want: "q-"},
		{name: "status", args: []string{"status", slug}, want: "stage: research"},
		{name: "list", args: []string{"list"}, want: slug},
		{name: "resume", args: []string{"resume"}, want: slug},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := f.command(ctx, tc.args...)
			cmd.Env = append(cmd.Environ(), "HOME="+f.dir)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("control command under active Codex lock: %v\n%s", err, out)
			}
			requireContains(t, string(out), tc.want)
		})
	}
}

func testRedactedProviderDiagnostics(t *testing.T, binary string) {
	const key = "test-model-key"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bearer := r.Header.Get("Authorization")
		if bearer != "Bearer "+key {
			t.Error("fixture did not receive the expected credential")
		}
		w.Header().Set("Retry-After", "2")
		status := http.StatusBadRequest
		if strings.HasPrefix(r.URL.Path, "/retry/") {
			status = http.StatusTooManyRequests
		}
		w.WriteHeader(status)
		fmt.Fprintf(w, "rejected %s (key: %s)", bearer, strings.TrimPrefix(bearer, "Bearer "))
	}))
	defer server.Close()
	f := fixtureCLI(t, binary, fileConfig{Providers: modelConfig(server.URL), Audience: "readers"})
	slug := f.newArticle("Redacted model errors")
	out, diag := f.run(1, "run", slug)
	if strings.Contains(out+diag, key) {
		t.Error("writer printed the fixture API key")
	}
	requireContains(t, diag, "status 400", "redacted")

	raw := openai.NewProvider(
		key,
		fastModel,
		openai.WithBaseURL(server.URL+"/retry"),
		openai.WithLogger(providerLogger("openai")),
	)
	p := safeProvider{Provider: raw}
	_, err := p.ChatStream(t.Context(), nil, nil)
	api, ok := errors.AsType[*llm.APIError](err)
	if !ok || api.StatusCode != 429 || !llm.IsRetryableError(err) || strings.Contains(api.Body, key) {
		t.Fatal("redaction did not preserve safe retryable HTTP classification")
	}
}

func testKeyLoginRejectsLegacyFrame(t *testing.T, binary string) {
	f := fixtureCLI(t, binary, fileConfig{})
	path := filepath.Join(f.dir, credentialPath)
	if err := saveKey(path, keyCredential{Provider: "openai", APIKey: "prior-key"}); err != nil {
		t.Fatal(err)
	}
	before := f.requireFile(path)
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "missing provider", args: []string{"login", "--mode", "key"}, want: "requires --provider"},
		{name: "extra line", args: []string{"login", "--mode", "key", "--provider", "openai"},
			want: "exactly one API key line"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			cmd := f.command(ctx, tc.args...)
			cmd.Stdin = strings.NewReader("openai\nnew-fixture-key\n")
			out, err := cmd.CombinedOutput()
			if err == nil || ctx.Err() != nil {
				t.Fatalf("malformed login: %v, context: %v", err, ctx.Err())
			}
			requireContains(t, string(out), tc.want)
			if f.requireFile(path) != before {
				t.Fatal("malformed input replaced the saved key")
			}
		})
	}
}

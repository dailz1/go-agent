//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func testKeyLoginRoundTrip(t *testing.T, binary string) {
	t.Helper()
	endpoint := wireServer(t, outlineStep(gapOutline, nil))
	cfg := fileConfig{
		Providers: map[string]providerConfig{
			"openai": {BaseURL: endpoint, APIKeyEnv: "WRITER_TEST_LOGIN_OVERRIDE"},
		},
		Audience: "CLI readers",
	}
	f := fixtureCLI(t, binary, cfg)
	path := filepath.Join(f.dir, ".omo", "writer", "credentials.json")
	for _, tc := range []struct {
		name string
		key  string
		run  bool
	}{
		{name: "initial login and run", key: "test-model-key", run: true},
		{name: "replace stored key", key: "second-fixture-key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := f.command(ctx, "login", "--mode", "key", "--provider", "openai")
			cmd.Env = append(cmd.Environ(), "WRITER_TEST_LOGIN_OVERRIDE=")
			cmd.Stdin = strings.NewReader(tc.key + "\n")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("key login: %v\n%s", err, out)
			}
			if bytes.Contains(out, []byte(tc.key)) || bytes.Count(out, []byte("\n")) != 1 {
				t.Fatal("login echoed the key or did not print exactly one status line")
			}
			requireContains(t, string(out), `fast("openai")=credentials.json`, `strong("openai")=credentials.json`)
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != 0o600 {
				t.Fatalf("credentials mode = %o, want 600", got)
			}
			var entries []keyCredential
			want := []keyCredential{{Provider: "openai", APIKey: tc.key}}
			if err := json.Unmarshal([]byte(f.requireFile(path)), &entries); err != nil || !slices.Equal(entries, want) {
				t.Fatalf("credentials do not contain exactly the current openai entry: %v", err)
			}
			if tc.run {
				slug := f.newArticle("Saved credentials")
				cmd := f.command(ctx, "run", slug)
				cmd.Env = append(cmd.Environ(), "WRITER_TEST_LOGIN_OVERRIDE=")
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("run using stored credentials: %v\n%s", err, out)
				}
				requireContains(t, string(out), gapOutline, "\tgate")
			}
		})
	}
}

func TestCodexLoginConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, tc := range []struct {
		name, mode string
		inTTY      bool
		manual     bool
	}{
		{name: "nonterminal implicit mode", manual: true},
		{name: "nonterminal browser falls back", mode: "browser", manual: true},
		{name: "nonterminal URL stays manual", mode: "url", manual: true},
		{name: "terminal explicit browser", mode: "browser", inTTY: true},
		{name: "terminal explicit URL", mode: "url", inTTY: true, manual: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var diag bytes.Buffer
			got, err := (fileConfig{}).codexLoginConfig(loginOptions{mode: tc.mode, streams: streams{err: &diag}}, tc.inTTY)
			if err != nil {
				t.Fatal(err)
			}
			if got.Headless != tc.manual || (got.OnAuthorize == nil) != tc.manual {
				t.Fatalf("headless=%v, browser hook present=%v, want manual=%v",
					got.Headless, got.OnAuthorize != nil, tc.manual)
			}
			if tc.manual {
				requireContains(t, diag.String(), "URL")
			}
		})
	}
}

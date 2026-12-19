package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dailz1/go-agent/codexauth"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/llm/codex/auth"
)

func TestCodexProviderCredentials(t *testing.T) {
	for _, tc := range []struct {
		name string
		seed bool
	}{
		{name: "missing store requires login"},
		{name: "seeded subscription authorizes inference", seed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			const token, account = "test-access-token", "test-account"
			if tc.seed {
				path, err := codexauth.DefaultPath()
				if err != nil {
					t.Fatal(err)
				}
				err = codexauth.Save(t.Context(), path, auth.State{
					Token:        auth.Token{AccessToken: token, AccountID: account, ExpiresAt: time.Now().Add(time.Hour)},
					RefreshToken: "test-refresh-token",
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			cfg := fileConfig{Roles: roleConfig{
				Fast:   selection{Provider: "codex", Model: "fixture-fast"},
				Strong: selection{Provider: "codex", Model: "fixture-strong"},
			}}
			source, err := cfg.codexSource()
			if !tc.seed {
				if !errors.Is(err, auth.ErrLoginRequired) || !strings.Contains(err.Error(), "run writer login") {
					t.Fatalf("missing Codex store error = %v, want LoginRequired with hint", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := source.Close(); err != nil {
					t.Error(err)
				}
			})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				valid := r.Method == http.MethodPost && r.URL.Path == "/responses" &&
					r.Header.Get("Authorization") == "Bearer "+token &&
					r.Header.Get("ChatGPT-Account-ID") == account
				if !valid {
					t.Error("Codex request did not use the seeded subscription credentials")
					http.Error(w, "wrong Codex request", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, `data: {"type":"response.completed","response":{"status":"completed","output":[]}}`+"\n\n")
			}))
			t.Cleanup(server.Close)
			p, err := (providerConfig{BaseURL: server.URL}).provider(providerSelection{
				name: "codex", model: cfg.Roles.Fast.Model, codexSource: source,
			})
			if err != nil {
				t.Fatal(err)
			}
			msg := llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{&llm.TextBlock{Text: "fixture"}}}
			if _, _, err := p.Chat(t.Context(), []llm.Message{msg}, nil); err != nil {
				t.Fatalf("Codex inference: %v", err)
			}
		})
	}
}

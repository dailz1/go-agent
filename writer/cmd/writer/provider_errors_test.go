package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/codexauth"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/llm/codex"
	"github.com/dailz1/go-agent/llm/codex/auth"
)

func TestSafeProviderPreservesCodexAuthDiagnostics(t *testing.T) {
	t.Parallel()
	const lockDiagnostic = "/writer-fixture/codex/auth.json.lock; " +
		"remove a stale lock only after confirming its owner has stopped"
	const loginDiagnostic = "codex auth token: missing subscription credentials; run writer login"
	for _, tc := range []struct {
		name       string
		sourceErr  error
		classifier error
		want       string
	}{
		{
			name:       "credential lock",
			sourceErr:  fmt.Errorf("%w: %s", codexauth.ErrBusy, lockDiagnostic),
			classifier: codexauth.ErrBusy,
			want:       "codex credentials are already in use: " + lockDiagnostic,
		},
		{
			name: "login required",
			sourceErr: fmt.Errorf("%w; run writer login",
				&auth.Error{Stage: "token", Message: "missing subscription credentials", LoginRequired: true}),
			classifier: auth.ErrLoginRequired,
			want:       loginDiagnostic,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			source := &lazyCodexSource{open: func() (*codexauth.FileSource, error) {
				return nil, tc.sourceErr
			}}
			t.Cleanup(func() {
				if err := source.Close(); err != nil {
					t.Error(err)
				}
			})
			provider := safeProvider{Provider: codex.NewProvider("fixture", codex.WithAuthSource(source))}
			messages := []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{&llm.TextBlock{Text: "test"}}}}
			_, err := provider.ChatStream(t.Context(), messages, nil)
			if !errors.Is(err, tc.classifier) || !strings.HasSuffix(err.Error(), tc.want) {
				t.Fatalf("ChatStream error = %v; want %v with complete diagnostic %q", err, tc.classifier, tc.want)
			}
		})
	}
}

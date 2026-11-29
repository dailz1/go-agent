package toolsearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/tool"
)

func businessCallChunks(id, name string) []llm.Chunk {
	return []llm.Chunk{
		&llm.ToolCallStartChunk{Index: 0, ID: id, Name: name},
		&llm.ToolCallArgsChunk{Index: 0, ID: id, Delta: `{}`},
		&llm.DoneChunk{},
	}
}

func TestRefreshDoesNotWaitForBusinessExecution(t *testing.T) {
	for _, remove := range []bool{false, true} {
		label := "update"
		if remove {
			label = "remove"
		}
		t.Run(label, func(t *testing.T) {
			s, exposed, st := connectTest(t, WithLogger(nil))
			started, release := make(chan struct{}), make(chan struct{})
			entry := newStub("x", "original x")
			entry.run = func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
				close(started)
				<-release
				return tool.NewTextResult("old call completed"), nil
			}
			s.source.MustRegister(entry)
			if result := callSearch(t, st, `{"query":"x"}`); result.IsError() {
				t.Fatal(result.Content)
			}
			oldWrapper := s.owned["x"]
			done := make(chan *tool.ToolResult, 1)
			callErr := make(chan error, 1)
			go func() {
				result, err := oldWrapper.Execute(context.Background(), json.RawMessage(`{}`))
				done <- result
				callErr <- err
			}()
			<-started
			if remove {
				s.source.Unregister("x")
			} else {
				replacement := newStub("x", "updated x")
				replacement.run = func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
					return tool.NewTextResult("new call completed"), nil
				}
				mustReplace(t, s.source, replacement)
			}
			// The old Execute is blocked on release. Refresh must return first.
			summary, err := s.Refresh(context.Background())
			close(release)
			oldResult, oldErr := <-done, <-callErr
			if err != nil || oldErr != nil || oldResult == nil ||
				oldResult.IsError() || oldResult.Content != "old call completed" {
				t.Fatalf("Refresh=%+v/%v old call=%+v/%v", summary, err, oldResult, oldErr)
			}
			if !remove {
				if !reflect.DeepEqual(summary, &RefreshSummary{Updated: []string{"x"}}) {
					t.Fatalf("summary = %+v", summary)
				}
				current, _ := exposed.Get("x")
				result, err := current.Execute(context.Background(), json.RawMessage(`{}`))
				if err != nil || result.IsError() || result.Content != "new call completed" ||
					current.Info().Description != "updated x" {
					t.Fatalf("new call = %+v/%v advertisement=%+v", result, err, current.Info())
				}
				return
			}
			if !reflect.DeepEqual(summary, &RefreshSummary{Removed: []string{"x"}}) {
				t.Fatalf("summary = %+v", summary)
			}
			if _, ok := exposed.Get("x"); ok {
				t.Fatal("removed x still advertised")
			}
			provider := &recordingProvider{chunks: [][]llm.Chunk{
				businessCallChunks("old-name", "x"), textChunks("done"),
			}}
			a := agent.New(provider, exposed, agent.WithDynamicTools())
			out, err := a.Run(context.Background(), "call the old name")
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, msg := range out.History {
				for _, block := range msg.Content {
					if result, ok := block.(*llm.ToolResultBlock); ok && result.ToolUseID == "old-name" {
						found = result.IsError && result.Content == `tool "x" not found`
					}
				}
			}
			if !found || !equalStrings(names(provider.calls[0].tools), []string{DefaultToolName}) {
				t.Fatal("real Agent did not receive the reconciled advertisement and not-found result")
			}
		})
	}
}

func TestFinishRoundRefreshRecipePreservesDefaultScheduling(t *testing.T) {
	for _, fail := range []bool{false, true} {
		label := "success"
		if fail {
			label = "logged apply failure"
		}
		t.Run(label, func(t *testing.T) {
			ctx := context.Background()
			s, exposed, _ := connectTest(t, WithLogger(nil))
			s.source.MustRegister(newStub("alpha", "catalog alpha"))
			beta := newStub("beta", "catalog beta")
			beta.run = func(context.Context, json.RawMessage) (*tool.ToolResult, error) {
				s.source.Unregister("alpha")
				mustReplace(t, s.source, newStub("beta", "latest beta"))
				return tool.NewTextResult("changed"), nil
			}
			s.source.MustRegister(beta)
			searchOnly := names(exposed.List())
			loaded := []string{"alpha", "beta", DefaultToolName}
			latest := []string{"beta", DefaultToolName}
			thirdRound := latest
			if fail {
				// The failed Apply leaves the second round's set advertised; the
				// next hook retries and lands the reconciliation.
				thirdRound = loaded
			}
			provider := &recordingProvider{chunks: [][]llm.Chunk{
				searchCallChunks("search", "catalog"),
				businessCallChunks("business", "beta"),
				textChunks("done"),
			}}
			sentinel := errors.New("recipe apply sentinel")
			oldApply := applyHook
			applies := 0
			applyHook = func(r *tool.Registry, removed []string, added []tool.Tool) error {
				applies++
				if fail && applies == 2 {
					return sentinel
				}
				return r.Apply(removed, added)
			}
			t.Cleanup(func() { applyHook = oldApply })
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			hooks := 0
			a := agent.New(provider, exposed, agent.WithDynamicTools(),
				agent.WithFinishRound(func(ctx context.Context, _ agent.FinishRoundContext) (agent.FinishRoundDecision, error) {
					hooks++
					if _, err := s.Refresh(ctx); err != nil {
						logger.ErrorContext(ctx, "toolsearch refresh failed", "error", err)
					}
					return agent.FinishRoundDecision{}, nil
				}))
			out, err := a.Run(ctx, "work")
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if hooks != 3 || out.ToolCalls != 2 || len(provider.calls) != 3 {
				t.Fatalf("hooks=%d tool calls=%d rounds=%d", hooks, out.ToolCalls, len(provider.calls))
			}
			for i, want := range [][]string{searchOnly, loaded, thirdRound} {
				if got := names(provider.calls[i].tools); !equalStrings(got, want) {
					t.Fatalf("round %d advertised %v, want %v", i, got, want)
				}
			}
			// The third round must carry the reconciled schema, not just the name:
			// the failed Apply leaves the previous beta definition advertised.
			wantBeta := "latest beta"
			if fail {
				wantBeta = "catalog beta"
			}
			var betaDesc string
			for _, info := range provider.calls[2].tools {
				if info.Name == "beta" {
					betaDesc = info.Description
				}
			}
			if betaDesc != wantBeta {
				t.Fatalf("round 2 beta description = %q, want %q", betaDesc, wantBeta)
			}
			if len(s.owned) != 1 || s.owned["beta"].Info().Description != "latest beta" {
				t.Fatalf("owned after run = %v", sortedOwnedNames(s.owned))
			}
			if fail {
				record := loadLog(t, &logs)
				if record["msg"] != "toolsearch refresh failed" ||
					!strings.Contains(record["error"].(string), sentinel.Error()) {
					t.Fatalf("error log = %+v", record)
				}
			} else if logs.Len() != 0 {
				t.Fatalf("successful recipe logged error: %s", &logs)
			}
		})
	}
}

//go:build linux

package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

const (
	fastModel   = "fixture-fast"
	strongModel = "fixture-strong"
	gapOutline  = "## questions\n- Why?\n\n## first First\n论点: Explain\n承接: Opening\n证据:\n缺口: Unverified\n\n## glossary\n"
	passReview  = `{"评分":{"用词":3,"术语":3,"语法":3,"主线":3,"语气":3},"意见":[]}`
)

type wireRequest struct {
	Model    string `json:"model"`
	Stream   bool   `json:"stream"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	Tools []wireTool `json:"tools"`
}

type wireTool struct {
	Function struct {
		Name string `json:"name"`
	} `json:"function"`
}

func (r wireRequest) content(role string) string {
	var text strings.Builder
	for _, msg := range r.Messages {
		if msg.Role == role {
			var line string
			if err := json.Unmarshal(msg.Content, &line); err != nil {
				line = string(msg.Content)
			}
			text.WriteString(line + "\n")
		}
	}
	return text.String()
}

type wireStep struct {
	model string
	check func(wireRequest) error
	reply func(http.ResponseWriter, *http.Request, wireRequest)
}

func wireServer(t *testing.T, steps ...wireStep) string {
	t.Helper()
	var mu sync.Mutex
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req wireRequest
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" ||
			r.Header.Get("Authorization") != "Bearer test-model-key" {
			t.Errorf("unexpected provider request: %s %s or wrong credentials", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		mu.Lock()
		i := calls
		calls++
		mu.Unlock()
		if i >= len(steps) {
			t.Errorf("unexpected model request #%d: %s", i+1, req.Model)
			http.Error(w, "unexpected call", http.StatusBadRequest)
			return
		}
		step := steps[i]
		if req.Model != step.model {
			t.Errorf("request #%d model = %s; want %s", i+1, req.Model, step.model)
			http.Error(w, "wrong model", http.StatusBadRequest)
			return
		}
		if step.check != nil {
			if err := step.check(req); err != nil {
				t.Errorf("request #%d: %v", i+1, err)
				http.Error(w, "wrong request", http.StatusBadRequest)
				return
			}
		}
		step.reply(w, r, req)
	}))
	t.Cleanup(func() {
		server.Close()
		mu.Lock()
		defer mu.Unlock()
		if calls != len(steps) {
			t.Errorf("provider calls = %d; want %d", calls, len(steps))
		}
	})
	return server.URL + "/v1"
}

func toolStep(model, name string, args any, check func(wireRequest) error) wireStep {
	return wireStep{
		model: model,
		check: func(req wireRequest) error {
			if !slices.ContainsFunc(req.Tools, func(t wireTool) bool { return t.Function.Name == name }) {
				return fmt.Errorf("request does not expose %q", name)
			}
			if check != nil {
				return check(req)
			}
			return nil
		},
		reply: func(w http.ResponseWriter, _ *http.Request, req wireRequest) {
			payload, _ := json.Marshal(args)
			hash := sha256.Sum256(payload)
			call := map[string]any{
				"index": 0, "id": fmt.Sprintf("call_%s_%x", name, hash[:6]), "type": "function",
				"function": map[string]string{"name": name, "arguments": string(payload)},
			}
			reply(w, req, map[string]any{"tool_calls": []any{call}}, "tool_calls")
		},
	}
}

func reply(w http.ResponseWriter, req wireRequest, content map[string]any, finish string) {
	var response []byte
	switch req.Stream {
	case true:
		w.Header().Set("Content-Type", "text/event-stream")
		response, _ = json.Marshal(map[string]any{"choices": []any{
			map[string]any{"index": 0, "delta": content, "finish_reason": finish},
		}})
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", response)
	case false:
		w.Header().Set("Content-Type", "application/json")
		content["role"] = "assistant"
		response, _ = json.Marshal(map[string]any{"choices": []any{
			map[string]any{"index": 0, "message": content, "finish_reason": finish},
		}})
		_, _ = w.Write(response)
	}
}

func outlineStep(text string, check func(wireRequest) error) wireStep {
	return toolStep(fastModel, "submit_outline", map[string]string{"markdown": text}, check)
}

func sectionStep(id, body string, check func(wireRequest) error) wireStep {
	return toolStep(strongModel, "save_section", map[string]string{"section_id": id, "markdown": body}, check)
}

func reviewStep(expectedText string) wireStep {
	return wireStep{
		model: strongModel,
		check: func(req wireRequest) error {
			if len(req.Tools) != 0 || len(req.Messages) != 2 {
				return fmt.Errorf("cold review received %d tools, %d messages", len(req.Tools), len(req.Messages))
			}
			if !strings.Contains(req.content("user"), expectedText) {
				return fmt.Errorf("cold review did not receive expected draft text %q", expectedText)
			}
			return nil
		},
		reply: func(w http.ResponseWriter, _ *http.Request, req wireRequest) {
			reply(w, req, map[string]any{"content": passReview}, "stop")
		},
	}
}

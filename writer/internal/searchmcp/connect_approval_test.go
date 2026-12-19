package searchmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/tool"
	"github.com/dailz1/go-agent/writer/internal/engine"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestConnectedSearchRequiresActualWebAttemptBeforeSubmit(t *testing.T) {
	t.Parallel()
	fake := newFakeSearch()
	tools := memoryTools(t, Config{}, nil, fake.server)
	model := &gapOnlyProvider{}
	role := manuscript.ModelRole{Provider: model.Name(), Model: "fixture"}
	e, err := engine.New(engine.Config{
		Root: t.TempDir(), Fast: role, Strong: role, Providers: []llm.Provider{model},
		Search: func(context.Context, engine.Capture) ([]tool.Tool, func(), error) {
			return tools, func() {}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	slug, err := e.NewArticle(t.Context(), engine.WithInitialAudience("engineers"))
	if err != nil {
		t.Fatal(err)
	}
	var runErr error
	for _, runErr = range e.Run(t.Context(), slug) {
		if runErr != nil {
			break
		}
	}
	if !errors.Is(runErr, engine.ErrNoSubmission) {
		t.Fatalf("gap-only run = %v, want no submission", runErr)
	}
	status, err := e.Status(t.Context(), slug)
	if err != nil || status.Stage != manuscript.StageResearch || fake.calls.Load() != 0 || model.step != 2 {
		t.Fatalf("status=%+v error=%v MCP calls=%d model calls=%d", status, err, fake.calls.Load(), model.step)
	}
}

func TestSearchSubmissionGateTracksEligibleDispatch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, call, args string
		http, deniedOnly bool
		wantRPC          int32
		wantSubmit       bool
	}{
		{name: "no eligible tools", call: "search__write", args: `{}`, deniedOnly: true, wantSubmit: true},
		{name: "malformed call rejected before dispatch", call: "search__web_search", args: `null`},
		{name: "HTTP malformed call rejected before dispatch", call: "search__web_search", args: `null`, http: true},
		{name: "dispatched server error counts", call: "search__web_search", args: `{"query":"unknown"}`, wantRPC: 1, wantSubmit: true},
		{
			name: "HTTP dispatched server error counts", call: "search__web_search", args: `{"query":"unknown"}`,
			http: true, wantRPC: 1, wantSubmit: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := newFakeSearch()
			if tc.deniedOnly {
				fake.server.RemoveTools("web_fetch", "web_search")
			}
			connect := func(context.Context, engine.Capture) ([]tool.Tool, func(), error) {
				return memoryTools(t, Config{}, nil, fake.server), func() {}, nil
			}
			if tc.http {
				handler := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return fake.server }, nil)
				server := httptest.NewServer(handler)
				t.Cleanup(server.Close)
				connect = func(ctx context.Context, cap engine.Capture) ([]tool.Tool, func(), error) {
					return Connect(ctx, Config{URL: server.URL}, cap)
				}
			}
			model := &gapOnlyProvider{call: tc.call, args: tc.args, wantValidation: tc.args == `null`}
			role := manuscript.ModelRole{Provider: model.Name(), Model: "fixture"}
			e, err := engine.New(engine.Config{
				Root: t.TempDir(), Fast: role, Strong: role, Providers: []llm.Provider{model}, Search: connect,
			})
			if err != nil {
				t.Fatal(err)
			}
			slug, err := e.NewArticle(t.Context(), engine.WithInitialAudience("engineers"))
			if err != nil {
				t.Fatal(err)
			}
			var runErr error
			for _, runErr = range e.Run(t.Context(), slug) {
				if runErr != nil {
					break
				}
			}
			wantStage := manuscript.StageResearch
			var wantErr error = engine.ErrNoSubmission
			if tc.wantSubmit {
				wantStage, wantErr = manuscript.StageOutlined, nil
			}
			status, err := e.Status(t.Context(), slug)
			if err != nil || status.Stage != wantStage || !errors.Is(runErr, wantErr) || fake.calls.Load() != tc.wantRPC {
				t.Fatalf("stage=%s status error=%v run error=%v MCP calls=%d; want stage=%s run error=%v MCP calls=%d",
					status.Stage, err, runErr, fake.calls.Load(), wantStage, wantErr, tc.wantRPC)
			}
		})
	}
}

type gapOnlyProvider struct {
	step           int
	call, args     string
	wantValidation bool
}

func (*gapOnlyProvider) Name() string { return "gap-only-fixture" }

func (*gapOnlyProvider) Chat(
	context.Context, []llm.Message, []tool.ToolInfo, ...llm.Option,
) (*llm.Message, *llm.Usage, error) {
	return nil, nil, errors.New("unexpected non-streaming request")
}

func (p *gapOnlyProvider) ChatStream(
	_ context.Context, history []llm.Message, defs []tool.ToolInfo, _ ...llm.Option,
) (iter.Seq2[llm.Chunk, error], error) {
	p.step++
	step := p.step
	if p.call != "" {
		if step == 1 {
			if !slices.ContainsFunc(defs, func(def tool.ToolInfo) bool { return def.Name == p.call }) {
				return nil, fmt.Errorf("connected MCP tool %q did not reach the model", p.call)
			}
			return searchToolReply(p.call, p.args), nil
		}
		step--
	}
	switch step {
	case 1:
		if p.call == "" && !slices.ContainsFunc(defs, func(def tool.ToolInfo) bool { return def.Name == "search__web_search" }) {
			return nil, errors.New("connected MCP search tool did not reach the model")
		}
		if p.wantValidation {
			raw, err := json.Marshal(history)
			if err != nil || !strings.Contains(string(raw), "MCP tool arguments must be a JSON object") {
				return nil, fmt.Errorf("expected bridge-local validation rejection, got history %s, error %v", raw, err)
			}
		}
		args, err := json.Marshal(map[string]string{
			"markdown": "## questions\n- Why?\n\n## first First\n论点: Explain\n承接: Opening\n" +
				"证据:\n缺口: Unverified\n\n## glossary\n",
		})
		if err != nil {
			return nil, err
		}
		return searchToolReply("submit_outline", string(args)), nil
	case 2:
		raw, err := json.Marshal(history)
		if err != nil {
			return nil, err
		}
		if !strings.Contains(string(raw), "call a web search tool before submitting") {
			return nil, fmt.Errorf("expected missing web attempt rejection, got history %s", raw)
		}
		return func(yield func(llm.Chunk, error) bool) {
			if yield(&llm.TextDeltaChunk{Text: "No outline submitted."}, nil) {
				yield(&llm.DoneChunk{FinishReason: "stop"}, nil)
			}
		}, nil
	default:
		return nil, errors.New("unexpected model request")
	}
}

func searchToolReply(name, args string) iter.Seq2[llm.Chunk, error] {
	return func(yield func(llm.Chunk, error) bool) {
		if yield(&llm.ToolCallStartChunk{ID: "call-" + name, Name: name}, nil) &&
			yield(&llm.ToolCallArgsChunk{ID: "call-" + name, Delta: args}, nil) {
			yield(&llm.DoneChunk{FinishReason: "tool_calls"}, nil)
		}
	}
}

type approvalProvider struct {
	name string
	step int
}

func (*approvalProvider) Name() string { return "approval-fixture" }

func (p *approvalProvider) Chat(
	_ context.Context,
	_ []llm.Message,
	_ []tool.ToolInfo,
	_ ...llm.Option,
) (*llm.Message, *llm.Usage, error) {
	p.step++
	reply := llm.AssistantMessage("done")
	if p.step == 1 {
		reply = llm.AssistantToolCallMessage(&llm.ToolUseBlock{
			ID: "call-1", Name: "search__" + p.name, Input: json.RawMessage(`{"query":"Go"}`),
		})
	}
	return &reply, nil, nil
}

func (*approvalProvider) ChatStream(
	context.Context,
	[]llm.Message,
	[]tool.ToolInfo,
	...llm.Option,
) (iter.Seq2[llm.Chunk, error], error) {
	return nil, llm.ErrStreamingNotSupported
}

func TestApprovalPostureThroughKernel(t *testing.T) {
	for _, tc := range []struct {
		name     string
		tool     string
		callback bool
		wantRPC  int32
	}{
		{name: "read only without callback", tool: "web_search", wantRPC: 1},
		{name: "unapproved write fails closed", tool: "write"},
		{name: "engine rejects write", tool: "write", callback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := newFakeSearch()
			tools := memoryTools(t, Config{}, nil, fake.server)
			registry := tool.NewRegistry()
			for _, candidate := range tools {
				if err := registry.Register(candidate); err != nil {
					t.Fatal(err)
				}
			}
			opts := []agent.Option{}
			if tc.callback {
				opts = append(opts, agent.WithApprovalFn(func(info tool.ToolInfo, _ json.RawMessage) bool {
					return !info.RequiresApproval
				}))
			}
			_, err := agent.New(&approvalProvider{name: tc.tool}, registry, opts...).Run(t.Context(), "research")
			if err != nil || fake.calls.Load() != tc.wantRPC {
				t.Fatalf("err=%v RPC calls=%d, want %d", err, fake.calls.Load(), tc.wantRPC)
			}
		})
	}
}

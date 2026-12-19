package searchmcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dailz1/go-agent/tool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const pageURL = "https://source.test/final"

type storedDocument struct{ id, source, text string }

type memoryCapture struct {
	docs []storedDocument
	err  error
}

func (c *memoryCapture) StoreCleaned(id, source, text string) error {
	if c.err != nil {
		return c.err
	}
	c.docs = append(c.docs, storedDocument{id: id, source: source, text: text})
	return nil
}

type fakeSearch struct {
	server *sdk.Server
	calls  atomic.Int32
}

func newFakeSearch() *fakeSearch {
	f := &fakeSearch{
		server: sdk.NewServer(
			&sdk.Implementation{Name: "fixed-search", Version: "1"},
			&sdk.ServerOptions{PageSize: 1},
		),
	}
	for _, name := range []string{"web_search", "web_fetch", "write"} {
		f.server.AddTool(&sdk.Tool{
			Name: name, Description: name,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{"type": "string"},
					"url":   map[string]any{"type": "string"},
				},
			},
			Annotations: &sdk.ToolAnnotations{ReadOnlyHint: name != "write"},
		}, func(_ context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			f.calls.Add(1)
			var args struct{ Query, URL string }
			if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
				return nil, err
			}
			switch {
			case name == "web_search" && args.Query == "Go":
				return textResponse(`{"results":[{"url":"https://source.test/final","summary":"search only"}]}`), nil
			case name == "web_fetch" && args.URL == pageURL:
				body, _ := json.Marshal(document{URL: pageURL, Text: "first\r\nsecond\nthird"})
				return textResponse(string(body)), nil
			case name == "web_fetch" && args.URL == "https://source.test/long":
				body, _ := json.Marshal(document{URL: pageURL, Text: strings.Repeat("资料"+strings.Repeat("x", 150)+"\n", 120)})
				return textResponse(string(body)), nil
			case name == "web_fetch" && args.URL == "https://source.test/invalid":
				return textResponse("unparsed page"), nil
			case name == "write":
				return textResponse("changed"), nil
			default:
				out := textResponse("unknown query or URL")
				out.IsError = true
				return out, nil
			}
		})
	}
	return f
}

func textResponse(text string) *sdk.CallToolResult {
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: text}}}
}

func memoryTools(t *testing.T, cfg Config, cap Capture, server *sdk.Server) []tool.Tool {
	t.Helper()
	st, ct := sdk.NewInMemoryTransports()
	session, err := server.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := session.Close(); err != nil {
			t.Error(err)
		}
	})
	tools, close, err := connectTransport(t.Context(), cfg, cap, ct)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(close)
	return tools
}

func named(t *testing.T, tools []tool.Tool, name string) tool.Tool {
	t.Helper()
	for _, candidate := range tools {
		if candidate.Info().Name == "search__"+name {
			return candidate
		}
	}
	t.Fatalf("missing tool %q", name)
	return nil
}

func TestConnectCapturesFullDocumentAndBoundsModelResult(t *testing.T) {
	for _, tc := range []struct {
		name string
		url  string
		text string
	}{
		{name: "short document", url: pageURL, text: "first\nsecond\nthird"},
		{
			name: "long document", url: "https://source.test/long",
			text: strings.Repeat("资料"+strings.Repeat("x", 150)+"\n", 120),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cap := &memoryCapture{}
			tools := memoryTools(t, Config{FetchTools: []string{"web_fetch"}}, cap, newFakeSearch().server)
			if len(tools) != 3 {
				t.Fatalf("tools=%d, want 3", len(tools))
			}
			result, err := named(t, tools, "web_fetch").Execute(t.Context(), json.RawMessage(`{"url":"`+tc.url+`"}`))
			if err != nil || result.IsError() {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if len(cap.docs) != 1 || cap.docs[0].source != pageURL || cap.docs[0].text != tc.text {
				t.Fatalf("capture=%+v", cap.docs)
			}
			if !strings.Contains(result.Content, "doc_id: "+cap.docs[0].id+"\n") ||
				!strings.Contains(result.Content, "1: "+strings.Split(tc.text, "\n")[0]+"\n") {
				t.Fatalf("missing document ID or numbered line: %s", result.Content)
			}
			if len(result.Content) > MaxExcerptBytes || len(result.Data) != 0 || len(result.Images) != 0 {
				t.Fatalf("unbounded response: content=%d data=%d", len(result.Content), len(result.Data))
			}
			if tc.name == "long document" && strings.Contains(result.Content, "120: ") {
				t.Fatal("model received the complete long document")
			}
		})
	}
}

func TestTeardownRemovesDecoratorsAndBridgeNames(t *testing.T) {
	tools := memoryTools(t, Config{}, nil, newFakeSearch().server)
	c := tools[0].(*capturingTool).owner
	if len(c.bridge.Names()) != 0 || len(c.registry.List()) != 3 {
		t.Fatal("bridge wrappers were not replaced")
	}
	c.close()
	c.close()
	if len(c.registry.List()) != 0 || len(c.bridge.Names()) != 0 {
		t.Fatal("teardown left registered names")
	}
	result, err := tools[0].Execute(t.Context(), json.RawMessage(`{}`))
	if err != nil || !result.IsError() {
		t.Fatalf("execution after close: result=%+v err=%v", result, err)
	}
}

func TestConnectUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config Config
		reason Reason
	}{
		{name: "unconfigured", reason: Unconfigured},
		{name: "missing executable", config: Config{Command: []string{"/no/such/search-mcp"}}, reason: ConnectionFailed},
		{name: "invalid URL", config: Config{URL: "file:///tmp/search"}, reason: InvalidConfig},
		{
			name:   "ambiguous transport",
			config: Config{Command: []string{"search-mcp"}, URL: "https://source.test/mcp"},
			reason: InvalidConfig,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			records := []Failure{}
			tc.config.RecordFailure = func(f Failure) error { records = append(records, f); return nil }
			tools, close, err := Connect(t.Context(), tc.config, nil)
			close()
			var unavailable *UnavailableError
			if len(tools) != 0 || !errors.Is(err, ErrUnavailable) || !errors.As(err, &unavailable) {
				t.Fatalf("tools=%v err=%v", tools, err)
			}
			if unavailable.Failure.Reason != tc.reason || len(records) != 1 || records[0].Reason != tc.reason {
				t.Fatalf("error=%+v records=%+v", unavailable, records)
			}
		})
	}
}

func TestConnectDiscoveryFailureIsUnavailable(t *testing.T) {
	fake := newFakeSearch()
	fake.server.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			if method == "tools/list" {
				return nil, errors.New("discovery connection lost")
			}
			return next(ctx, method, req)
		}
	})
	st, ct := sdk.NewInMemoryTransports()
	session, err := fake.server.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	cap := &memoryCapture{}
	tools, close, err := connectTransport(t.Context(), Config{}, cap, ct)
	close()
	var unavailable *UnavailableError
	if len(tools) != 0 || !errors.As(err, &unavailable) || unavailable.Failure.Reason != ConnectionFailed {
		t.Fatalf("tools=%v err=%v", tools, err)
	}
	if len(cap.docs) != 0 || fake.calls.Load() != 0 {
		t.Fatal("failed discovery manufactured successful records")
	}
}

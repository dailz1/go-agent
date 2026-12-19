package searchmcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestConnectStreamableHTTPWithAuthHeaders(t *testing.T) {
	fake := newFakeSearch()
	handler := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return fake.server }, nil)
	var rejected atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer test-only" || req.Header.Get("X-Search-Key") != "fixed" {
			rejected.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, req)
	}))
	defer server.Close()
	cap := &memoryCapture{}
	tools, close, err := Connect(t.Context(), Config{
		URL: server.URL, Headers: map[string]string{
			"Authorization": "Bearer test-only", "X-Search-Key": "fixed",
		},
		FetchTools: []string{"web_fetch"},
	}, cap)
	if err != nil {
		t.Fatal(err)
	}
	defer close()
	result, err := named(t, tools, "web_fetch").Execute(t.Context(), json.RawMessage(`{"url":"`+pageURL+`"}`))
	if err != nil || result.IsError() || len(cap.docs) != 1 || rejected.Load() != 0 {
		t.Fatalf("result=%+v err=%v docs=%v unauthorized=%d", result, err, cap.docs, rejected.Load())
	}
}

func TestConnectCommandTransportForwardsExplicitEnvironment(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cap := &memoryCapture{}
	tools, close, err := Connect(t.Context(), Config{
		Command: []string{executable, "-test.run=^TestSearchMCPCommandHelper$"},
		Env: []string{
			"WRITER_SEARCH_HELPER=1",
			"WRITER_FORWARD=forwarded",
		},
		FetchTools: []string{"web_fetch"},
	}, cap)
	if err != nil {
		t.Fatal(err)
	}
	defer close()
	item := named(t, tools, "web_fetch").(*capturingTool)
	result, dispatched, err := item.ExecuteSearch(t.Context(), json.RawMessage(`{"url":"`+pageURL+`"}`))
	if err != nil || result.IsError() || len(cap.docs) != 1 || cap.docs[0].text != "first\nsecond\nthird" {
		t.Fatalf("result=%+v err=%v docs=%v", result, err, cap.docs)
	}
	if !dispatched {
		t.Fatal("stdio tool reached the server without reporting dispatch")
	}
}

func TestSearchMCPCommandHelper(t *testing.T) {
	if os.Getenv("WRITER_SEARCH_HELPER") != "1" {
		return
	}
	if os.Getenv("WRITER_FORWARD") != "forwarded" {
		os.Exit(2)
	}
	if err := newFakeSearch().server.Run(context.Background(), &sdk.StdioTransport{}); err != nil {
		os.Exit(3)
	}
	// Suppress the Go test runner's PASS line on the protocol stdout.
	os.Exit(0)
}

func TestConnectCancellationAndBookkeepingErrorAreHard(t *testing.T) {
	t.Run("canceled connection", func(t *testing.T) {
		st, ct := sdk.NewInMemoryTransports()
		session, err := newFakeSearch().server.Connect(t.Context(), st, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		tools, close, err := connectTransport(ctx, Config{}, nil, ct)
		close()
		if len(tools) != 0 || !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnavailable) {
			t.Fatalf("tools=%v err=%v", tools, err)
		}
	})
	t.Run("bookkeeping failed", func(t *testing.T) {
		diskErr := errors.New("disk full")
		_, close, err := Connect(t.Context(), Config{
			RecordFailure: func(Failure) error { return diskErr },
		}, nil)
		close()
		if !errors.Is(err, diskErr) || errors.Is(err, ErrUnavailable) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("capture required", func(t *testing.T) {
		_, close, err := Connect(t.Context(), Config{
			Command:    []string{filepath.Join(t.TempDir(), "unused")},
			FetchTools: []string{"web_fetch"},
		}, nil)
		close()
		if err == nil || errors.Is(err, ErrUnavailable) {
			t.Fatalf("err=%v", err)
		}
	})
}

package main

import (
	"net/http"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/llm/codex/auth"
)

type callbackTransport func(*http.Request) (*http.Response, error)

func (f callbackTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestSubmitCodexCallback(t *testing.T) {
	t.Parallel()
	const query = "state=fixture-state&code=fixture-code"
	for _, tc := range []struct {
		name, address string
		status        int
		ok            bool
	}{
		{name: "registered redirect relays only to loopback", address: auth.RedirectURI + "?" + query,
			status: http.StatusOK, ok: true},
		{name: "local handler can reject authorization", address: auth.RedirectURI + "?" + query,
			status: http.StatusBadRequest},
		{name: "foreign host is never contacted", address: "https://invalid.example/auth/callback?" + query},
		{name: "wrong path is never contacted", address: auth.RedirectURI + "/other?" + query},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls int
			client := &http.Client{Transport: callbackTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != http.MethodGet ||
					req.URL.String() != "http://127.0.0.1:1455/auth/callback?"+query {
					t.Error("callback was not relayed to the fixed loopback endpoint")
				}
				return &http.Response{StatusCode: tc.status, Body: http.NoBody}, nil
			})}
			err := submitCodexCallback(t.Context(), client, tc.address)
			if (err == nil) != tc.ok {
				t.Fatalf("callback result = %v, want success = %v", err, tc.ok)
			}
			if (calls == 1) != (tc.status != 0) {
				t.Errorf("callback request count = %d, handler status fixture = %d", calls, tc.status)
			}
			if err != nil && strings.Contains(err.Error(), "fixture-code") {
				t.Error("callback error exposed the authorization code")
			}
		})
	}
}

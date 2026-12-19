package searchmcp

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Disconnect the actual in-memory wire, without graceful session draining.
type disconnectTransport struct {
	sdk.Transport
	connection sdk.Connection
}

func (t *disconnectTransport) Connect(ctx context.Context) (sdk.Connection, error) {
	connection, err := t.Transport.Connect(ctx)
	t.connection = connection
	return connection, err
}

func TestTransportFailureIsSoftAndCancellationPropagates(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cancel bool
	}{
		{name: "transport failure"},
		{name: "user cancellation", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeSearch()
			entered := make(chan struct{})
			release := make(chan struct{})
			fake.server.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
				return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
					if method == "tools/call" {
						close(entered)
						select {
						case <-ctx.Done():
						case <-release:
						}
						return nil, errors.New("remote connection lost")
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
			wire := &disconnectTransport{Transport: ct}
			tools, closeTools, err := connectTransport(t.Context(), Config{}, nil, wire)
			if err != nil {
				t.Fatal(err)
			}
			defer closeTools()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			selected := named(t, tools, "web_search")
			done := make(chan error, 1)
			go func() {
				result, err := selected.Execute(ctx, json.RawMessage(`{"query":"Go"}`))
				if tc.cancel {
					done <- err
					return
				}
				if err == nil && result.IsError() {
					var failure Failure
					err = json.Unmarshal(result.Data, &failure)
					if failure.Reason != RemoteFailed {
						err = errors.New("missing transport failure classification")
					}
				} else {
					err = errors.New("transport failure was not soft")
				}
				done <- err
			}()
			<-entered
			if tc.cancel {
				cancel()
			} else if err := wire.connection.Close(); err != nil {
				t.Fatal(err)
			}
			close(release)
			err = <-done
			if tc.cancel && !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation=%v", err)
			}
			if !tc.cancel && err != nil {
				t.Fatal(err)
			}
		})
	}
}

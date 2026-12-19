package searchmcp

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type dispatchKey struct{}

const toolCallMethod = "tools/call"

type dispatchTransport struct{ sdk.Transport }

func (t dispatchTransport) Connect(ctx context.Context) (sdk.Connection, error) {
	conn, err := t.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return dispatchConnection{conn}, nil
}

type dispatchConnection struct{ sdk.Connection }

func (c dispatchConnection) Write(ctx context.Context, msg jsonrpc.Message) error {
	if req, ok := msg.(*jsonrpc.Request); ok && req.Method == toolCallMethod && req.IsCall() {
		noteDispatch(ctx)
	}
	return c.Connection.Write(ctx, msg)
}

// Streamable HTTP keeps its SDK connection intact for session negotiation.
// Observe the actual JSON-RPC request at its HTTP transport instead.
func isHTTPToolCall(req *http.Request) bool {
	if req.Method != http.MethodPost || req.GetBody == nil {
		return false
	}
	body, err := req.GetBody()
	if err != nil {
		return false
	}
	defer body.Close()
	var envelope struct{ Method string }
	err = json.NewDecoder(body).Decode(&envelope)
	return err == nil && envelope.Method == toolCallMethod
}

func noteDispatch(ctx context.Context) {
	if dispatched, ok := ctx.Value(dispatchKey{}).(*atomic.Bool); ok && ctx.Err() == nil {
		dispatched.Store(true)
	}
}

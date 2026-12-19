package searchmcp

import (
	"context"
	"fmt"
	"sync"

	mcpbridge "github.com/dailz1/go-agent/mcp"
	"github.com/dailz1/go-agent/tool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Connect owns a private registry and replaces bridge wrappers with capturing
// decorators. Teardown is idempotent, drains capture calls, unregisters the
// decorators, and closes the bridge. Cancel active calls before tearing down.
// Call teardown after removing returned tools from the engine's registry too.
func Connect(ctx context.Context, cfg Config, cap Capture) ([]tool.Tool, func(), error) {
	if len(cfg.Command) == 0 && cfg.URL == "" {
		return []tool.Tool{}, func() {}, unavailable(cfg, Unconfigured, nil)
	}
	tr, err := transport(cfg)
	if err != nil {
		return []tool.Tool{}, func() {}, unavailable(cfg, InvalidConfig, err)
	}
	return connectTransport(ctx, cfg, cap, tr)
}

type connection struct {
	mu       sync.RWMutex
	closed   bool
	registry *tool.Registry
	bridge   *mcpbridge.Bridge
	cfg      Config
	capture  Capture
}

func connectTransport(
	ctx context.Context,
	cfg Config,
	cap Capture,
	tr sdk.Transport,
) ([]tool.Tool, func(), error) {
	if len(cfg.FetchTools) != 0 && cap == nil {
		return []tool.Tool{}, func() {}, fmt.Errorf("search MCP document tools require capture")
	}
	c := &connection{registry: tool.NewRegistry(), cfg: cfg, capture: cap}
	if _, isHTTP := tr.(*sdk.StreamableClientTransport); !isHTTP {
		tr = dispatchTransport{Transport: tr}
	}
	bridge, err := mcpbridge.Connect(
		ctx,
		c.registry,
		tr,
		mcpbridge.Config{Namespace: "search"},
		mcpbridge.WithApprovalRequired(false),
	)
	if err != nil {
		if err := canceled(ctx, err); err != nil {
			return []tool.Tool{}, func() {}, err
		}
		return []tool.Tool{}, func() {}, unavailable(cfg, ConnectionFailed, err)
	}
	c.bridge = bridge
	names := bridge.Names()
	if len(names) == 0 {
		c.close()
		return []tool.Tool{}, func() {}, unavailable(cfg, NoTools, nil)
	}
	documents := make(map[string]bool, len(cfg.FetchTools))
	for _, name := range cfg.FetchTools {
		if _, ok := c.registry.Get("search__" + name); !ok {
			c.close()
			return []tool.Tool{}, func() {}, unavailable(
				cfg,
				InvalidConfig,
				fmt.Errorf("search MCP document tool %q was not discovered", name),
			)
		}
		documents["search__"+name] = true
	}
	tools := make([]tool.Tool, 0, len(names))
	for _, name := range names {
		inner, _ := c.registry.Get(name)
		decorated := &capturingTool{inner: inner, owner: c, document: documents[name]}
		if err := c.registry.Replace(decorated); err != nil {
			c.close()
			return []tool.Tool{}, func() {}, fmt.Errorf("decorate search MCP tool: %w", err)
		}
		tools = append(tools, decorated)
	}
	return tools, c.close, nil
}

func (c *connection) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	for _, info := range c.registry.List() {
		c.registry.Unregister(info.Name)
	}
	// The public teardown signature cannot return a close error. The SDK still
	// releases its session/process; no successful research record is produced.
	_ = c.bridge.Close()
}

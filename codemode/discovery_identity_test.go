package codemode

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/tool"
)

func TestDiscoveryToolNameIdentity(t *testing.T) {
	const malformed, legitimate = "x\xff", "x�"
	src := tool.NewRegistry()
	exposed := tool.NewRegistry()
	bad := &refreshTestTool{name: malformed, description: "needle", result: "bad"}
	good := &refreshTestTool{name: legitimate, description: "needle", result: "good", approval: true}
	src.MustRegister(bad)
	_, err := Connect(t.Context(), src, exposed, Config{})
	if err == nil || !strings.Contains(err.Error(), "not valid UTF-8") || len(exposed.List()) != 0 {
		t.Fatalf("single malformed name = %v", err)
	}
	src.MustRegister(good)
	_, err = Connect(t.Context(), src, exposed, Config{})
	if err == nil || !strings.Contains(err.Error(), "collide after JSON encoding") || len(exposed.List()) != 0 {
		t.Fatalf("colliding names = %v", err)
	}
	legacy := discoveryFixture(t, src, Config{}, WithExecutor(&discoveryStaticEmbed{Executor: NewGojaExecutor()}))
	if len(legacy.owned.gen.allowSet) != 2 || legacy.owned.gen.discovery != nil {
		t.Fatal("legacy name admission changed")
	}
	var approved []string
	filtered := discoveryFixture(t, src, Config{}, WithToolFilter(legitimate), WithApproval(func(info tool.ToolInfo, _ json.RawMessage) bool {
		approved = append(approved, info.Name)
		return true
	}))
	res := runScript(t, filtered.owned, `const n=searchTools("needle")[0].name; return (await tools[n]({})).value;`)
	if res.IsError() || res.Content != "good" || len(approved) != 1 || approved[0] != legitimate || good.calls.Load() != 1 || bad.calls.Load() != 0 {
		t.Fatalf("wrong handle: %s, approvals=%q", res.Content, approved)
	}
	if !src.Unregister(malformed) {
		t.Fatal("failed to remove malformed name")
	}
	m := discoveryFixture(t, src, Config{})
	old := m.owned
	src.MustRegister(&refreshTestTool{name: "other\xfe"})
	if err := m.Refresh(); err == nil || !strings.Contains(err.Error(), "not valid UTF-8") || m.owned != old {
		t.Fatalf("refresh must preserve old generation: %v", err)
	}
}

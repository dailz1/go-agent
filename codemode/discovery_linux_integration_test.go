//go:build linux && integration

package codemode

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/tool"
)

func TestSubprocessDiscoveryFrozenCatalogAndName(t *testing.T) {
	const name = "x�"
	src := tool.NewRegistry()
	oldTool := &refreshTestTool{name: name, description: "legacy " + strings.Repeat("长", 6000), result: "old", approval: true}
	newTool := &refreshTestTool{name: name, description: "modern", result: "live", approval: true}
	bad := &refreshTestTool{name: "x\xff", description: "legacy", result: "wrong"}
	src.MustRegister(oldTool)
	src.MustRegister(bad)
	ex, err := NewSubprocessExecutor(SubprocessConfig{BinaryPath: childBin, CgroupRoot: cgroupRoot(t)})
	if err != nil {
		t.Fatal(err)
	}
	gate, release := testGate(t)
	defer release()
	spawned := make(chan struct{}, 1)
	ex.hooks = &subprocessTestHooks{OnSpawn: func(int, string) {
		spawned <- struct{}{}
		<-gate
	}}
	var approved []string
	m := discoveryFixture(t, src, Config{DescriptionBudget: 3000}, WithExecutor(ex), WithToolFilter(name),
		WithApproval(func(info tool.ToolInfo, _ json.RawMessage) bool {
			approved = append(approved, info.Name)
			return true
		}))
	if !strings.Contains(m.ToolInfo().Description, "0 listed, 1 omitted") {
		t.Fatal("old generation must omit the tool")
	}
	old := m.owned
	reply := executeAsync(t.Context(), old, backgroundRunArgs(`
		const found = searchTools("legacy");
		return [found[0].name,searchTools("modern").length,(await tools[found[0].name]({})).value];`, old.gen.version))
	receive(t, spawned)
	if err := src.Replace(newTool); err != nil {
		t.Fatal(err)
	}
	if err := m.Refresh(); err != nil {
		t.Fatal(err)
	}
	release()
	refreshText(t, receive(t, reply), `["x�",0,"live"]`)
	if len(approved) != 1 || approved[0] != name || newTool.calls.Load() != 1 || oldTool.calls.Load() != 0 || bad.calls.Load() != 0 {
		t.Fatalf("wrong handle: approvals=%q old/live/bad calls=%d/%d/%d", approved, oldTool.calls.Load(), newTool.calls.Load(), bad.calls.Load())
	}
}

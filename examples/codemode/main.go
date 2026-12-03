// Command codemode demonstrates the codemode satellite end to end: a
// scripted provider drives one Agent whose model registry contains only the
// run_code tool; the script fans out two business tool calls, triggers the
// nested approval for one of them, and returns a tiny summary while the
// intermediate results stay inside the script.
//
// Run it with:
//
//	go run ./examples/codemode
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync/atomic"
	"time"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/agenttest"
	"github.com/dailz1/go-agent/codemode"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/tool"
)

type listIssuesTool struct{}

func (t *listIssuesTool) Info() tool.ToolInfo {
	ps := tool.NewParameterSchema()
	ps.Properties["projectId"] = tool.Property{Type: "string"}
	ps.Required = []string{"projectId"}
	return tool.ToolInfo{Name: "listIssues", Description: "List issues of one project", Parameters: ps}
}

func (t *listIssuesTool) Execute(_ context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	var in struct {
		ProjectID string `json:"projectId"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return tool.NewErrorResult("bad args: %v", err), nil
	}
	items := []map[string]string{{"status": "closed"}}
	if in.ProjectID == "P1" {
		items = append([]map[string]string{{"status": "open"}}, items...)
	}
	return tool.NewDataResult("found issues", map[string]any{"items": items})
}

type applyTagTool struct {
	approved map[string]bool
}

func (t *applyTagTool) Info() tool.ToolInfo {
	ps := tool.NewParameterSchema()
	ps.Properties["projectId"] = tool.Property{Type: "string"}
	ps.Properties["tag"] = tool.Property{Type: "string"}
	ps.Required = []string{"projectId", "tag"}
	return tool.ToolInfo{Name: "applyTag", Description: "Tag one project", Parameters: ps, RequiresApproval: true}
}

func (t *applyTagTool) Execute(_ context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	var in struct {
		ProjectID string `json:"projectId"`
		Tag       string `json:"tag"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return tool.NewErrorResult("bad args: %v", err), nil
	}
	t.approved[in.ProjectID+"/"+in.Tag] = true
	return tool.NewTextResult("tagged " + in.ProjectID), nil
}

func main() {
	source := tool.NewRegistry()
	apply := &applyTagTool{approved: map[string]bool{}}
	if err := source.Register(&listIssuesTool{}); err != nil {
		log.Fatalf("register listIssues: %v", err)
	}
	if err := source.Register(apply); err != nil {
		log.Fatalf("register applyTag: %v", err)
	}
	model := tool.NewRegistry()
	stale := make(chan struct{}, 1)

	mode, err := codemode.Connect(context.Background(), source, model, codemode.Config{},
		codemode.WithApproval(func(info tool.ToolInfo, _ json.RawMessage) bool {
			fmt.Printf("[approval] nested call approved: %s\n", info.Name)
			return true
		}),
		codemode.WithCallObserver(func(event codemode.CallEvent) {
			if event.State == codemode.CallCatalogStale {
				select {
				case stale <- struct{}{}:
				default:
				}
			}
		}),
	)
	if err != nil {
		log.Fatalf("connect: %v", err)
	}
	defer mode.Close()

	advertised := model.List()
	fmt.Printf("[wiring] model registry advertises %d tool(s):\n", len(advertised))
	for _, info := range advertised {
		fmt.Printf("  - %s (description %d runes)\n", info.Name, len([]rune(info.Description)))
	}
	wrapperInfo := mode.ToolInfo()
	catalogVersion := mode.CatalogVersion()
	callArgs, _ := json.Marshal(map[string]string{
		"code": `const summary = [];
for (const projectId of ["P1", "P2"]) {
  const result = await tools["listIssues"]({projectId});
  const open = result.value.items.filter(issue => issue.status === "open").length;
  if (open > 0) {
    await tools["applyTag"]({projectId, tag: "needs-triage"});
  }
  summary.push({projectId, open});
}
return summary;`,
		"catalog_version": catalogVersion,
	})

	step1 := agenttest.Exchange{
		Method: agenttest.MethodChatStream,
		Request: agenttest.Request{
			Messages: []llm.Message{llm.UserMessage("check P1 and P2 issues")},
			Tools:    []tool.ToolInfo{wrapperInfo},
			Options:  llm.ApplyOptions(nil),
		},
		StreamChunks: []llm.Chunk{
			&llm.ToolCallStartChunk{Index: 0, ID: "call-1", Name: mode.Name()},
			&llm.ToolCallArgsChunk{Index: 0, ID: "call-1", Delta: string(callArgs)},
			&llm.DoneChunk{},
		},
	}
	step2 := agenttest.Exchange{
		Method: agenttest.MethodChatStream,
		Request: agenttest.Request{
			Messages: []llm.Message{
				llm.UserMessage("check P1 and P2 issues"),
				llm.AssistantToolCallMessage(&llm.ToolUseBlock{Type: "tool_use", ID: "call-1", Name: mode.Name(), Input: callArgs}),
				llm.ToolResultMessage("call-1", &tool.ToolResult{Content: `[{"projectId":"P1","open":1},{"projectId":"P2","open":0}]`}),
			},
			Tools:   []tool.ToolInfo{wrapperInfo},
			Options: llm.ApplyOptions(nil),
		},
		StreamChunks: []llm.Chunk{
			&llm.TextDeltaChunk{Text: "P1 has 1 open issue and was tagged; P2 is clean."},
			&llm.DoneChunk{},
		},
	}
	a := agent.New(agenttest.NewScriptedProvider(step1, step2), model,
		agent.WithApprovalFn(func(info tool.ToolInfo, _ json.RawMessage) bool {
			fmt.Printf("[approval] outer code approved: %s\n", info.Name)
			return true
		}),
		agent.WithMaxIter(4),
	)
	runRes, err := a.Run(context.Background(), "check P1 and P2 issues")
	if err != nil {
		log.Fatalf("agent run: %v", err)
	}
	final := ""
	for _, block := range runRes.Message.Content {
		if text, ok := block.(*llm.TextBlock); ok {
			final += text.Text
		}
	}
	fmt.Printf("[history] final message: %s\n", final)
	fmt.Printf("[effects] applyTag side effects: %v\n", apply.approved)
	fmt.Println("[expected] P1/needs-triage present, P2/needs-triage absent (P2 has no open issues)")
	demoReconciliation(mode, source, model, stale)
}

type listIssuesByKey struct{ calls atomic.Int32 }

func (*listIssuesByKey) Info() tool.ToolInfo {
	info := (&listIssuesTool{}).Info()
	delete(info.Parameters.Properties, "projectId")
	info.Parameters.Properties["projectKey"] = tool.Property{Type: "string"}
	info.Parameters.Required = []string{"projectKey"}
	return info
}

func (t *listIssuesByKey) Execute(_ context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	t.calls.Add(1)
	var in struct {
		ProjectKey string `json:"projectKey"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.ProjectKey == "" {
		return tool.NewErrorResult("expected projectKey"), nil
	}
	return tool.NewDataResult("found issues", map[string]string{"projectKey": in.ProjectKey})
}

func demoReconciliation(mode *codemode.CodeMode, source, model *tool.Registry, stale <-chan struct{}) {
	lookup := func() tool.Tool {
		wrapper, ok := model.Get(mode.Name())
		if !ok {
			log.Fatalf("missing model tool %s", mode.Name())
		}
		return wrapper
	}
	args := func(code, version string) json.RawMessage {
		raw, _ := json.Marshal(map[string]string{"code": code, "catalog_version": version})
		return raw
	}
	execute := func(wrapper tool.Tool, raw json.RawMessage) *tool.ToolResult {
		result, err := wrapper.Execute(context.Background(), raw)
		if err != nil {
			log.Fatalf("execute run_code: %v", err)
		}
		return result
	}

	// 1. Save the old advertisement, then change the source schema.
	old := lookup()
	oldDescription, oldVersion := old.Info().Description, mode.CatalogVersion()
	if !strings.Contains(oldDescription, "projectId") {
		log.Fatal("old description did not advertise projectId")
	}
	updated := &listIssuesByKey{}
	if err := source.Replace(updated); err != nil {
		log.Fatalf("replace listIssues: %v", err)
	}
	fmt.Printf("[drift] listIssues changed from projectId to projectKey; advertised catalog is %s\n", oldVersion)

	// 2. Use the old wrapper directly; this demo does not exercise outer approval.
	oldArgs := args(`try { await tools["listIssues"]({projectId:"P1"}); return "ran"; }
catch (e) { return e.kind; }`, oldVersion)
	rejected := execute(old, oldArgs)
	if rejected.IsError() || rejected.Content != "catalog_stale" || updated.calls.Load() != 0 {
		log.Fatalf("unexpected stale result: %+v; calls=%d", rejected, updated.calls.Load())
	}
	fmt.Println("[reject] script caught catalog_stale; new tool did not execute")

	// 3. The observer only signals; the host owns the refresh and re-fetch.
	select {
	case <-stale:
	case <-time.After(5 * time.Second):
		log.Fatal("timed out waiting for CallCatalogStale")
	}
	if err := mode.Refresh(); err != nil {
		log.Fatalf("refresh catalog: %v", err)
	}
	current, version := lookup(), mode.CatalogVersion()
	if current == old || version == oldVersion || !strings.Contains(current.Info().Description, "projectKey") {
		log.Fatal("new advertisement did not publish projectKey")
	}
	fmt.Printf("[refresh] host re-fetched run_code: %s advertises projectKey\n", version)

	// 4. The new wrapper rejects the old submission; rewrite from its description.
	entry := execute(current, oldArgs)
	if !entry.IsError() || !strings.Contains(entry.Content, "re-read the run_code description") || updated.calls.Load() != 0 {
		log.Fatalf("unexpected entry result: %+v; calls=%d", entry, updated.calls.Load())
	}
	fmt.Printf("[entry-rejection] %s\n", entry.Content)
	healed := execute(current, args(`return (await tools["listIssues"]({projectKey:"P1"})).value.projectKey;`, version))
	if healed.IsError() || healed.Content != "P1" || updated.calls.Load() != 1 {
		log.Fatalf("unexpected healed result: %+v; calls=%d", healed, updated.calls.Load())
	}
	fmt.Printf("[heal] rewritten script returned %s; new tool executed exactly once\n", healed.Content)
}

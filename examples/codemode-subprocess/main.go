// Command codemode-subprocess demonstrates the hard-isolation backend of
// the codemode satellite: the same scripted two-step flow as
// examples/codemode, but every run_code execution is evaluated in a fresh
// child process confined to its own cgroup (memory.max, one CPU, no swap)
// and killed through cgroup.kill on stop. The host keeps the registry,
// approvals and tool execution; the child only evaluates.
//
// Build the guest binary from this source tree and run the example with
// a delegating cgroup v2 directory (memory, cpu and pids controllers
// enabled for its children):
//
//	go build -o /tmp/codemode-child ./codemode/cmd/codemode-child
//	go run ./examples/codemode-subprocess -child /tmp/codemode-child -cgroup-root /sys/fs/cgroup/codemode
//
// A missing or undeployable input fails at NewSubprocessExecutor; the
// in-process goja backend remains Connect's default and is never used as
// a silent fallback.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"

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
	child := flag.String("child", "", "absolute path to the codemode-child binary built from this source tree")
	cgroupRoot := flag.String("cgroup-root", "", "delegating cgroup v2 directory for per-execution leaves")
	memory := flag.Uint64("memory", 0, "per-execution guest memory limit in bytes (0 = the 256 MiB default)")
	flag.Parse()

	executor, err := codemode.NewSubprocessExecutor(codemode.SubprocessConfig{BinaryPath: *child, CgroupRoot: *cgroupRoot})
	if err != nil {
		log.Fatalf("subprocess executor: %v", err)
	}

	source := tool.NewRegistry()
	apply := &applyTagTool{approved: map[string]bool{}}
	if err := source.Register(&listIssuesTool{}); err != nil {
		log.Fatalf("register listIssues: %v", err)
	}
	if err := source.Register(apply); err != nil {
		log.Fatalf("register applyTag: %v", err)
	}
	model := tool.NewRegistry()

	mode, err := codemode.Connect(context.Background(), source, model, codemode.Config{GuestMemoryBytes: *memory},
		codemode.WithExecutor(executor),
		codemode.WithApproval(func(info tool.ToolInfo, _ json.RawMessage) bool {
			fmt.Printf("[approval] nested call approved: %s\n", info.Name)
			return true
		}),
	)
	if err != nil {
		log.Fatalf("connect: %v", err)
	}
	defer mode.Close()
	p := executor.Profile()
	fmt.Printf("[wiring] backend %s (%s): guest memory=%v force-stop=%v steps=%v\n", p.Backend, p.BackendVersion, p.GuestMemoryBytes, p.GuestForceStop, p.GuestStepLimit)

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
	snap := mode.Snapshot()
	fmt.Printf("[isolation] live runs=%d guests not exited=%d\n", snap.LiveRuns, snap.VMsNotExited)
	fmt.Println("[expected] P1/needs-triage present, P2/needs-triage absent; the guest process ran once and exited")
}

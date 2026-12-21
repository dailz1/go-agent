package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion/host"
	"github.com/dailz1/go-agent/llm"
)

// TestApprovalPlanEscapesTheCallPathAndSizesEmptyContent checks the plan
// text of an edit whose path holds a newline and whose content is empty
// — the path is escaped and the new size is zero — and the plan of a
// switch whose sealed row holds two spaces in its path, split at its
// actions only.
func TestApprovalPlanEscapesTheCallPathAndSizesEmptyContent(t *testing.T) {
	args := json.RawMessage(`{"path":"a\nb  c.txt","content":""}`)
	out := approvalPlan(t.Context(), host.Preview{Tool: editToolName}, args, nil)
	if !strings.Contains(out, "  a\\nb  c.txt: replace  old ? bytes  new 0 bytes\n") {
		t.Fatalf("the plan lacks the escaped call row with a zero new size:\n%s", out)
	}
	switchArgs := json.RawMessage(`{"node":"3","path":"q.txt"}`)
	out = approvalPlan(t.Context(), host.Preview{Tool: host.SwitchToolName, Targets: []string{`d  e.txt  create,replace`}}, switchArgs, nil)
	if !strings.Contains(out, "  d  e.txt: create,replace  old ? bytes  new ? bytes\n") {
		t.Fatalf("the sealed row with two spaces in its path was not split at its actions:\n%s", out)
	}
}

// newFixtureWithContent builds the fixture of newFixture with a.txt
// holding the given content instead of "one".
func newFixtureWithContent(t *testing.T, content string, answers ...llm.Message) *exampleFixture {
	t.Helper()
	root := t.TempDir()
	settings := runSettings{
		Workspace: filepath.Join(root, "work"), Repository: filepath.Join(root, "repository"),
		Registry: filepath.Join(root, "roots.json"), Store: filepath.Join(root, "store"),
		Project: "proj", Copy: "copy", Thread: "th", Quota: 0, MaxIterations: 8,
	}
	if err := settings.prepare(); err != nil {
		t.Fatalf("prepare the settings: %v", err)
	}
	if err := os.WriteFile(filepath.Join(settings.Workspace, "a.txt"), []byte(content), 0o644); err != nil {
		t.Fatalf("write the first file: %v", err)
	}
	if _, err := bootstrapProject(t.Context(), settings.project()); err != nil {
		t.Fatalf("bootstrapProject: %v", err)
	}
	return &exampleFixture{settings: settings, provider: newScriptedProvider(answers...)}
}

// TestWrapUpIgnoresSwitchTextInsideToolResults checks that a tool result
// carrying the replan text as data does not count as a switch: the
// wrap-up reads the switch from the run and the savepoint, never from the
// text of a tool result.
func TestWrapUpIgnoresSwitchTextInsideToolResults(t *testing.T) {
	f := newFixtureWithContent(t, host.ErrReplan.Error()+"\n",
		toolCall("c1", "read_version", `{"node":"1","path":"a.txt"}`),
		llm.AssistantMessage("read"),
	)
	code, out := f.serve(t, "read it\n/quit\n")
	if code != 0 {
		t.Fatalf("the example left with %d:\n%s", code, out)
	}
	if n := strings.Count(out, host.ErrReplan.Error()); n != 1 {
		t.Fatalf("the replan text appears %d times, want once as the data of the read:\n%s", n, out)
	}
	if n := strings.Count(out, "no line switch in this reply\n"); n != 1 {
		t.Fatalf("%d wrap-ups report no switch, want the one of the round:\n%s", n, out)
	}
}

// TestEnteredHistoryReadsTheLastUserMessage checks that the history fact
// holds only when the last user message of the final reply is the prompt.
func TestEnteredHistoryReadsTheLastUserMessage(t *testing.T) {
	reply := &agent.DoneEvent{History: []llm.Message{
		llm.UserMessage("same"), llm.AssistantMessage("first"), llm.UserMessage("other"),
	}}
	if enteredHistory(reply, "same") {
		t.Fatal("an earlier message with the same text counted as the prompt entering the history")
	}
	if !enteredHistory(reply, "other") {
		t.Fatal("the last user message is the prompt and did not count")
	}
}

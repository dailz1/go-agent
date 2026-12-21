package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/fileversion/host"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/tool"
)

// TestParsePlanCallFollowsTheTool checks that the arguments are read by
// the tool the preview names: an edit carries its content, an empty one
// included, and a switch or rollback carries a node and a path whatever
// stray fields its arguments hold.
func TestParsePlanCallFollowsTheTool(t *testing.T) {
	edit := parsePlanCall(json.RawMessage(`{"path":"a.txt","content":""}`), editToolName)
	if edit.path != "a.txt" || !edit.hasContent || edit.node != "" {
		t.Fatalf("the edit call was read as %+v", edit)
	}
	switchCall := parsePlanCall(json.RawMessage(`{"node":"3","path":"a.txt","content":""}`), host.SwitchToolName)
	if switchCall.node != "3" || switchCall.path != "a.txt" || switchCall.hasContent {
		t.Fatalf("the switch call was read as %+v", switchCall)
	}
}

// TestApprovalPlanKeepsPlainTargetsWhole checks that a preview of a
// known-target edit, whose targets are plain paths, is not split into a
// path and actions at the two spaces of a path.
func TestApprovalPlanKeepsPlainTargetsWhole(t *testing.T) {
	args := json.RawMessage(`{"path":"notes  draft","content":"five!"}`)
	out := approvalPlan(t.Context(), host.Preview{Tool: editToolName, Targets: []string{"notes  draft"}}, args, nil)
	if strings.Count(out, "notes  draft:") != 1 || strings.Contains(out, "  notes: ") {
		t.Fatalf("the plain target was split or listed twice:\n%s", out)
	}
}

// TestEnteredHistoryIgnoresTheNoticesAfterThePrompt checks that a notice
// the round consumed after the prompt does not hide the prompt.
func TestEnteredHistoryIgnoresTheNoticesAfterThePrompt(t *testing.T) {
	reply := &agent.DoneEvent{History: []llm.Message{
		llm.UserMessage("prompt"), llm.UserMessage("notice"), llm.AssistantMessage("reply"),
	}}
	if !enteredHistory(reply, "prompt") || enteredHistory(reply, "notice") {
		t.Fatal("the prompt is the first user message of the round, ahead of its notices")
	}
}

// TestReportPrintsAnUndeterminedSwitchWithoutASavepoint checks that a
// wrap-up whose run did not finish does not deny a switch it cannot rule
// out, while a settled savepoint with a later failure still states the
// fact.
func TestReportPrintsAnUndeterminedSwitchWithoutASavepoint(t *testing.T) {
	f := newFixture(t, 0)
	example, out := f.open(t, "")
	run, err := example.session.NewRun(host.RunRequest{ThreadID: "th", Input: "hello"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	example.handle.report(newConsole(strings.NewReader(""), out), run, nil, "hello",
		host.SavepointResult{}, errors.New("the copy is busy"), nil)
	if !strings.Contains(out.String(), "line switch not determined: the run did not finish: the copy is busy\n") {
		t.Fatalf("the wrap-up lacks the undetermined switch:\n%s", out.String())
	}
	example.handle.report(newConsole(strings.NewReader(""), out), run, nil, "hello",
		host.SavepointResult{Saved: true, Node: 2, Line: 1}, errors.New("the handoff failed"), nil)
	if strings.Count(out.String(), "no line switch in this reply\n") != 1 {
		t.Fatalf("the settled savepoint with a later failure did not state the fact:\n%s", out.String())
	}
}

// TestApprovalPlanReadsAnEscapedSealedRowBack checks that a sealed row
// whose path the host escaped is read back in its raw spelling, so its
// sizes come from the trusted read rather than from a miss.
func TestApprovalPlanReadsAnEscapedSealedRowBack(t *testing.T) {
	var out strings.Builder
	a := newApprover(newConsole(strings.NewReader("y\n"), &out))
	plan := &recordingPlan{
		reads: map[string]fileversion.UpdateRead{"we\nird.txt": presentRead(6)},
		manifests: map[fileversion.NodeID][]fileversion.ManifestEntry{
			1: {{Path: "we\nird.txt", Entry: fileversion.Entry{Size: 3, Mode: 0o644}}},
		},
	}
	a.bind(plan)
	args := json.RawMessage(`{"mode":"switch","node":"v1"}`)
	a.Preview(host.Preview{Tool: host.SwitchToolName, Registration: "switch", Copy: "copy", Generation: 1,
		Source: fileversion.VersionRef{LineID: 1, NodeID: 2}, Targets: []string{"we\\nird.txt  replace"}, Args: string(args)})
	if !a.Approval(tool.ToolInfo{Name: host.SwitchToolName}, args) {
		t.Fatalf("the owner's y did not approve:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "  we\\nird.txt: replace  old 6 bytes  new 3 bytes\n") {
		t.Fatalf("the escaped sealed row was not sized from the trusted read:\n%s", out.String())
	}
	if len(plan.asked) != 1 || plan.asked[0] != "we\nird.txt" {
		t.Fatalf("the plan read %v, want the raw path of the escaped row", plan.asked)
	}
}

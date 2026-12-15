package main

// The row's named scenarios over the real assembly: the edit through the
// write service, the frozen registrations, the shell refusal on a machine
// without a stage, the exit code of pending work, and the quota refusal
// that points the owner at the cleanup commands.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/fileversion/host"
	"github.com/dailz1/go-agent/llm"
)

// TestExampleEditGoesThroughWriteService runs one scripted round: the
// edit tool writes a file under the owner's approval, and list_versions
// lists the new node with the path attributed to the tool.
//
// The receipt of the write is what only the write service produces: a
// tool that wrote the live tree directly would answer with no ordinal,
// and the version would not name the path as the tool's.
func TestExampleEditGoesThroughWriteService(t *testing.T) {
	// The edit replaces an existing file: the landed write lane installs
	// a created file with the mode of its plan row, which is zero for an
	// absent path (reported to the gate as a defect of the host).
	f := newFixture(t, 0,
		toolCall("c1", "edit_file", `{"path":"a.txt","content":"two"}`),
		toolCall("c2", "list_versions", `{}`),
		llm.AssistantMessage("done"))
	before := versions(t, f.repository(t))
	code, out := f.serve(t, "write a.txt\ny\n/quit\n")
	if code != 0 {
		t.Fatalf("the exit code is %d:\n%s", code, out)
	}
	for _, want := range []string{
		"[tool result] ok: wrote a.txt: replace, ordinal 1",
		// The new version is listed above the first one while the round
		// runs: the capture of the call installed it, and the round still
		// holds it.
		"v2\n",
		"saved v2 on line 1\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("the output lacks %q:\n%s", want, out)
		}
	}
	if content, err := os.ReadFile(filepath.Join(f.settings.Workspace, "a.txt")); err != nil || string(content) != "two" {
		t.Fatalf("the live file holds %q, %v; want %q", content, err, "two")
	}
	// The timeline lists the newest version first: the new version stands
	// before the old ones.
	after := versions(t, f.repository(t))
	if len(after) != len(before)+1 || !slices.Equal(after[1:], before) {
		t.Fatalf("the versions went from %v to %v; want one new version before the old ones", before, after)
	}
}

// TestExampleRegistersCodemode checks that the frozen set the agent
// announces holds the one-shot codemode, the edit tool, the shell and
// the five version tools.
func TestExampleRegistersCodemode(t *testing.T) {
	f := newFixture(t, 0, llm.AssistantMessage("done"))
	code, out := f.serve(t, "hello\n/quit\n")
	if code != 0 {
		t.Fatalf("the exit code is %d:\n%s", code, out)
	}
	announced := f.provider.announcedTools()
	for _, want := range append([]string{"codemode", "edit_file", "shell"}, versionToolNames...) {
		if !slices.Contains(announced, want) {
			t.Fatalf("the frozen set announces no %q: %v", want, announced)
		}
	}
	if len(announced) != 3+len(versionToolNames) {
		t.Fatalf("the frozen set announces %v; want exactly the edit tool, the shell, the codemode and the five version tools", announced)
	}
}

// TestExampleRefusesShellWhenNeither runs the shell on a machine without
// a stage: the direct tool lane of the host refuses the unknown write
// set before the tool runs, and the tool itself, reached the way the
// nested lane reaches it, answers a refusal that names the mode and the
// reasons of the probe. Nothing is staged and the managed tree is
// unchanged.
func TestExampleRefusesShellWhenNeither(t *testing.T) {
	if _, err := probeReport(true); err != nil {
		t.Fatalf("probeReport: %v", err)
	} else if report, _ := probeReport(true); !strings.Contains(report, "Mode: "+string(fileversion.ModeNeither)) {
		t.Skip("this machine offers a writable stage; the refusal of a machine without one is not reachable here")
	}
	f := newFixture(t, 0, toolCall("c1", "shell", `{"command":"touch staged.txt"}`), llm.AssistantMessage("done"))
	code, out := f.serve(t, "run a command\ny\n/quit\n")
	if code != 0 {
		t.Fatalf("the exit code is %d:\n%s", code, out)
	}
	if !strings.Contains(out, "cannot confine it") {
		t.Fatalf("the direct lane did not refuse the unknown write set:\n%s", out)
	}
	// The kernel's JSONL store opens once per directory in a process, so
	// the tool is reached over a second fixture.
	second := newFixture(t, 0)
	example, _ := second.open(t, "")
	ctx := host.WithOperation(t.Context(), theOperation("shell", nil, refusingWriteGate{}))
	result, err := example.shell.Tool.Execute(ctx, json.RawMessage(`{"command":"touch staged.txt"}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result == nil || !result.IsError() {
		t.Fatalf("the shell answered no refusal on a machine without a stage: %+v", result)
	}
	for _, want := range []string{"probe answered Neither", "WritableNotEstablished"} {
		if !strings.Contains(result.Content, want) {
			t.Fatalf("the refusal lacks %q: %s", want, result.Content)
		}
	}
	if _, err := os.Stat(filepath.Join(second.settings.Workspace, "staged.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the shell staged or wrote a file on a machine without a stage: %v", err)
	}
}

// TestExampleCloseReportsPendingWork holds a run in flight and closes the
// example: the session refuses to close with the pending work, and the
// exit code says so.
func TestExampleCloseReportsPendingWork(t *testing.T) {
	f := newFixture(t, 0, llm.AssistantMessage("done"))
	release := f.provider.hold()
	example, out := f.open(t, "")
	run, err := example.session.NewRun(host.RunRequest{ThreadID: "th", Input: "hello"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	streamed := make(chan struct{})
	go func() {
		defer close(streamed)
		for range run.Stream(t.Context()) {
		}
	}()
	select {
	case <-f.provider.entered:
	case <-t.Context().Done():
		t.Fatal("the run never reached the model")
	}
	if code := example.close(t.Context(), newConsole(strings.NewReader(""), out)); code == 0 {
		t.Fatalf("the exit code is 0 while the session owns a run:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "still owns work") || !strings.Contains(out.String(), fileversion.ErrPendingWork.Error()) {
		t.Fatalf("the report does not name the pending work:\n%s", out.String())
	}
	release()
	<-streamed
}

// TestExampleQuotaRefusalPointsToUserCleanup fills the quota of the
// repository with one edit: the write is refused, the loop points the
// owner at the cleanup commands, and no version is deleted or swept by
// the example.
func TestExampleQuotaRefusalPointsToUserCleanup(t *testing.T) {
	f := newFixture(t, 4096,
		toolCall("c1", "edit_file", `{"path":"a.txt","content":"`+incompressible(16384)+`"}`),
		llm.AssistantMessage("done"))
	handle := f.repository(t)
	// An old version the protection rules let the owner delete stands on a
	// second line: an example that deleted anything on the refusal would
	// change the list.
	addDeletableVersion(t, handle)
	before := versions(t, handle)
	// The timeline of the second line walks back to the first version of
	// the main line, so the list names v1 twice.
	if strings.Join(before, " ") != "v1 v3 v2 v1" {
		t.Fatalf("the fixture holds %v; want v1 on main and v3, v2 above v1 on the second line", before)
	}
	usageBefore, err := handle.Usage(t.Context())
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	code, out := f.serve(t, "write big\ny\n/quit\n")
	if code != 0 {
		t.Fatalf("the exit code is %d:\n%s", code, out)
	}
	for _, want := range []string{"quota exceeded", "/usage, /estimate vN, /delete vN, /sweep"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the output lacks %q:\n%s", want, out)
		}
	}
	if after := versions(t, handle); !slices.Equal(after, before) {
		t.Fatalf("the versions went from %v to %v; the example deleted or added a version", before, after)
	}
	usageAfter, err := handle.Usage(t.Context())
	if err != nil {
		t.Fatalf("Usage after: %v", err)
	}
	if usageAfter.Reclaimable != usageBefore.Reclaimable || usageAfter.Total != usageBefore.Total {
		t.Fatalf("the usage went from %+v to %+v; the example swept or added bytes", usageBefore, usageAfter)
	}
	if content, err := os.ReadFile(filepath.Join(f.settings.Workspace, "a.txt")); err != nil || string(content) != "one" {
		t.Fatalf("the refused write reached the live tree: %q, %v", content, err)
	}
}

// TestExampleServesTheThreeFactsApart runs a plain round and checks the
// wrap-up: the reply switched no line, no queued input record was
// involved, and the prompt entered the history of the thread.
func TestExampleServesTheThreeFactsApart(t *testing.T) {
	f := newFixture(t, 0, llm.AssistantMessage("done"))
	code, out := f.serve(t, "hello\n/quit\n")
	if code != 0 {
		t.Fatalf("the exit code is %d:\n%s", code, out)
	}
	facts := []string{"no line switch in this reply", "no queued input record in this run", "已进入历史"}
	position := -1
	for _, fact := range facts {
		at := strings.Index(out, fact)
		if at < 0 || at < position {
			t.Fatalf("the fact %q is missing or out of order in:\n%s", fact, out)
		}
		position = at
	}
}

// TestExampleServesCommandsBetweenRuns checks the cleanup commands of
// the owner through the loop.
func TestExampleServesCommandsBetweenRuns(t *testing.T) {
	f := newFixture(t, 0, llm.AssistantMessage("done"))
	code, out := f.serve(t, "/help\n/usage\n/estimate v1\n/delete v1\n/nope\n/quit\n")
	if code != 0 {
		t.Fatalf("the exit code is %d:\n%s", code, out)
	}
	for _, want := range []string{"commands: /usage", "usage: ", "line 1 main:", "v1: refused", "unknown command"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the output lacks %q:\n%s", want, out)
		}
	}
}

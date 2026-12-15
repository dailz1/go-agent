package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/fileversion/host"
	"github.com/dailz1/go-agent/tool"
)

// recordingPlan is the plan source of a test: the trusted reads and the
// file lists the test hands the approval flow.
type recordingPlan struct {
	// reads are the trusted reads by path.
	reads map[string]fileversion.UpdateRead

	// manifests are the file lists by node.
	manifests map[fileversion.NodeID][]fileversion.ManifestEntry

	// asked records the paths that were read.
	asked []string
}

// readPath answers the trusted read of a path.
func (p *recordingPlan) readPath(_ context.Context, path string) (fileversion.UpdateRead, error) {
	p.asked = append(p.asked, path)
	read, ok := p.reads[path]
	if !ok {
		return fileversion.UpdateRead{}, errors.New("the path was not read")
	}
	return read, nil
}

// manifest answers the file list of a version.
func (p *recordingPlan) manifest(_ context.Context, node fileversion.NodeID) ([]fileversion.ManifestEntry, error) {
	return p.manifests[node], nil
}

// presentRead is the trusted read of a regular file of the given size.
func presentRead(size uint64) fileversion.UpdateRead {
	return fileversion.UpdateRead{Credential: fileversion.ReadCredential{
		State: fileversion.FileState{Type: "regular", Size: size, Mode: 0o644},
	}}
}

// TestApprovalPlanShowsTheExactPlan checks the plan the owner reads: the
// tool, the copy, the generation, the source version, the plan digest,
// every approved path with its action and the size of its old state from
// the trusted read and of its new state from the content, the escaped
// arguments, and the captured manual edits shown before the question.
// "y" approves.
func TestApprovalPlanShowsTheExactPlan(t *testing.T) {
	var out strings.Builder
	c := newConsole(strings.NewReader("y\n"), &out)
	a := newApprover(c)
	a.bind(&recordingPlan{reads: map[string]fileversion.UpdateRead{
		"b.txt": presentRead(3),
		"c.txt": {Absent: true},
	}})
	expires := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	a.Preview(host.Preview{
		Tool: "edit_file", Registration: "edit", Copy: "copy", Generation: 3,
		Source: fileversion.VersionRef{LineID: 1, NodeID: 7}, Plan: "digest-1", Expires: expires,
		Targets: []string{"b.txt", "c.txt"},
		Manual:  []string{"a.txt"},
		Unknown: []string{"d.txt"},
		Args:    `{"path":"b.txt","content":"two!"}`, ArgBytes: 32,
	})
	args := json.RawMessage(`{"path":"b.txt","content":"two!"}`)
	if !a.Approval(tool.ToolInfo{Name: "edit_file"}, args) {
		t.Fatalf("the owner's y did not approve:\n%s", out.String())
	}
	text := out.String()
	want := []string{
		"tool: edit_file  registration: edit\n",
		"copy: copy  generation: 3\n",
		"source: line 1 node 7\n",
		"plan digest: digest-1  expires: 2026-12-15T12:00:00Z\n",
		"  b.txt: replace  old 3 bytes  new 4 bytes\n",
		"  c.txt: create  old 0 bytes  new 0 bytes\n",
		"arguments (32 bytes): {\"path\":\"b.txt\",\"content\":\"two!\"}\n",
		"captured manual edits before this call",
		"  a.txt\n",
	}
	position := 0
	for _, line := range want {
		at := strings.Index(text[position:], line)
		if at < 0 {
			t.Fatalf("the plan lacks %q or it is out of order:\n%s", line, text)
		}
		position += at + len(line)
	}
	if at := strings.Index(text, "approve edit_file? [y/N]"); at < position {
		t.Fatalf("the question was asked before the manual edits were shown:\n%s", text)
	}
	if tools := a.askedTools(); len(tools) != 1 || tools[0] != "edit_file" {
		t.Fatalf("the asked tools are %v", tools)
	}
}

// TestApprovalPlanShowsASwitchTargetSizes is the reviewer's case: the
// owner changed a file by hand to six bytes and the model rolls the file
// back from a version that holds three. The plan reads the old state
// through the trusted read of the run and the new state from the file
// list of the target version: a replacement six to three, never a create
// of zero to zero.
func TestApprovalPlanShowsASwitchTargetSizes(t *testing.T) {
	// The host renders a sealed row of a switch as the path, two spaces
	// and the actions the row admits; a rollback names its path in the
	// arguments alone.
	for name, previewArgs := range map[string]struct {
		targets []string
		args    string
	}{
		"sealed row":    {targets: []string{"a.txt  replace"}, args: `{"mode":"switch","node":"v1"}`},
		"rollback path": {targets: nil, args: `{"mode":"rollback","node":"v1","path":"a.txt"}`},
	} {
		var out strings.Builder
		c := newConsole(strings.NewReader("y\n"), &out)
		a := newApprover(c)
		plan := &recordingPlan{reads: map[string]fileversion.UpdateRead{"a.txt": presentRead(6)}, manifests: map[fileversion.NodeID][]fileversion.ManifestEntry{
			1: {{Path: "a.txt", Entry: fileversion.Entry{Size: 3, Mode: 0o644}}},
		}}
		a.bind(plan)
		a.Preview(host.Preview{Tool: "switch_version", Registration: "switch", Copy: "copy", Generation: 1,
			Source: fileversion.VersionRef{LineID: 1, NodeID: 2}, Targets: previewArgs.targets, Args: previewArgs.args})
		if !a.Approval(tool.ToolInfo{Name: "switch_version"}, json.RawMessage(previewArgs.args)) {
			t.Fatalf("%s: the owner's y did not approve:\n%s", name, out.String())
		}
		if !strings.Contains(out.String(), "  a.txt: replace  old 6 bytes  new 3 bytes\n") {
			t.Fatalf("%s: the plan does not show the replacement six to three:\n%s", name, out.String())
		}
		if len(plan.asked) != 1 || plan.asked[0] != "a.txt" {
			t.Fatalf("%s: the plan did not read the old state of a.txt through the run: %v", name, plan.asked)
		}
	}
}

// TestApprovalPlanNamesWhatItCannotRead checks that a plan without a
// bound run, or with a read that fails, says so instead of inventing a
// size.
func TestApprovalPlanNamesWhatItCannotRead(t *testing.T) {
	var out strings.Builder
	a := newApprover(newConsole(strings.NewReader("n\n"), &out))
	a.Preview(host.Preview{Tool: "edit_file", Targets: []string{"b.txt"}, Args: `{"path":"b.txt","content":"two"}`})
	if a.Approval(tool.ToolInfo{Name: "edit_file"}, json.RawMessage(`{"path":"b.txt","content":"two"}`)) {
		t.Fatal("an answer of n approved the call")
	}
	if !strings.Contains(out.String(), "  b.txt: replace  old ? bytes  new 3 bytes\n") {
		t.Fatalf("a plan without a run does not say that the old state is unknown:\n%s", out.String())
	}
	var second strings.Builder
	failing := newApprover(newConsole(strings.NewReader("n\n"), &second))
	failing.bind(&recordingPlan{reads: map[string]fileversion.UpdateRead{}})
	failing.Preview(host.Preview{Tool: "edit_file", Targets: []string{"c.txt"}})
	failing.Approval(tool.ToolInfo{Name: "edit_file"}, json.RawMessage(`{"code":"return 1;"}`))
	if !strings.Contains(second.String(), "  c.txt: replace (unreadable: the path was not read)  old ? bytes  new ? bytes\n") {
		t.Fatalf("a failed read does not say so:\n%s", second.String())
	}
}

// TestApprovalRefusesWithoutAPreviewOrAnAnswer checks the refusals: a
// call whose preview never arrived and an input that ended refuse.
func TestApprovalRefusesWithoutAPreviewOrAnAnswer(t *testing.T) {
	var out strings.Builder
	a := newApprover(newConsole(strings.NewReader(""), &out))
	if a.Approval(tool.ToolInfo{Name: "edit_file"}, json.RawMessage(`{}`)) {
		t.Fatal("a call without a preview was approved")
	}
	a.Preview(host.Preview{Tool: "edit_file", Targets: []string{"b.txt"}})
	if a.Approval(tool.ToolInfo{Name: "edit_file"}, json.RawMessage(`{}`)) {
		t.Fatalf("an input that ended approved the call:\n%s", out.String())
	}
}

// TestWritebackPlanIsAskedOnTheHostsChannel checks the write-back
// decision: the plan is printed escaped and "y" approves it.
func TestWritebackPlanIsAskedOnTheHostsChannel(t *testing.T) {
	var out strings.Builder
	a := newApprover(newConsole(strings.NewReader("Y\n"), &out))
	plan := host.WritebackPlan{Paths: []string{"a\x1b.txt"}, Digest: "d", Copy: "copy", Generation: 1, Scope: "s"}
	if !a.Writeback(plan) {
		t.Fatalf("the owner's Y did not approve the write-back:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "write-back plan: d\n") || !strings.Contains(out.String(), "approve the write-back? [y/N] ") {
		t.Fatalf("the plan was not shown before the question:\n%s", out.String())
	}
	if a.writebacks != 1 {
		t.Fatalf("the write-back question was not counted: %d", a.writebacks)
	}
}

// TestRunPlanReadsThroughTheRunAndTheRepository checks the production
// plan source: the old state is the trusted read of the run, and the
// new state of a switch is read from the repository the loop opens.
func TestRunPlanReadsThroughTheRunAndTheRepository(t *testing.T) {
	f := newFixture(t, 0)
	example, _ := f.open(t, "")
	run, err := example.session.NewRun(host.RunRequest{ThreadID: "th", Input: "hello"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	plan := runPlan{run: run, repository: example.handle.repository}
	entries, err := plan.manifest(t.Context(), 1)
	if err != nil || len(entries) != 1 || entries[0].Path != "a.txt" || entries[0].Size != 3 {
		t.Fatalf("the manifest of v1 through the repository: %v, %v", entries, err)
	}
	// Before the round starts the run holds no seat: the trusted read
	// says so instead of answering a state.
	if _, err := plan.readPath(t.Context(), "a.txt"); err == nil {
		t.Fatal("the trusted read answered before the run held its seat")
	}
}

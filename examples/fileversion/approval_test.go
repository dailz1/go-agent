package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/fileversion/host"
	"github.com/dailz1/go-agent/tool"
)

// TestApprovalPlanShowsTheExactPlan checks the plan the owner reads: the
// tool, the copy, the generation, the source version, the plan digest,
// every approved path with its action and the size of the old and the
// new state, the escaped arguments, and the captured manual edits shown
// before the question. "y" approves.
func TestApprovalPlanShowsTheExactPlan(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "b.txt"), []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := newConsole(strings.NewReader("y\n"), nil)
	var out strings.Builder
	c.out = &out
	a := newApprover(c, root)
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

// TestApprovalRefusesWithoutAPreviewOrAnAnswer checks the refusals: a
// call whose preview never arrived, an answer that is not y and an input
// that ended all refuse.
func TestApprovalRefusesWithoutAPreviewOrAnAnswer(t *testing.T) {
	root := t.TempDir()
	var out strings.Builder
	c := newConsole(strings.NewReader("n\n"), &out)
	a := newApprover(c, root)
	if a.Approval(tool.ToolInfo{Name: "edit_file"}, json.RawMessage(`{}`)) {
		t.Fatal("a call without a preview was approved")
	}
	preview := host.Preview{Tool: "edit_file", Targets: []string{"b.txt"}}
	a.Preview(preview)
	if a.Approval(tool.ToolInfo{Name: "edit_file"}, json.RawMessage(`{}`)) {
		t.Fatalf("an answer of n approved the call:\n%s", out.String())
	}
	ended := newApprover(newConsole(strings.NewReader(""), &out), root)
	ended.Preview(preview)
	if ended.Approval(tool.ToolInfo{Name: "edit_file"}, json.RawMessage(`{}`)) {
		t.Fatal("an input that ended approved the call")
	}
}

// TestWritebackPlanIsAskedOnTheHostsChannel checks the write-back
// decision: the plan is printed escaped and "y" approves it.
func TestWritebackPlanIsAskedOnTheHostsChannel(t *testing.T) {
	var out strings.Builder
	a := newApprover(newConsole(strings.NewReader("Y\n"), &out), t.TempDir())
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

// TestNewSizeOfArgsReadsOnlyEditCalls checks the new state sizes.
func TestNewSizeOfArgsReadsOnlyEditCalls(t *testing.T) {
	if sizes := newSizeOfArgs(json.RawMessage(`{"path":"b.txt","content":"two"}`)); sizes["b.txt"] != 3 || len(sizes) != 1 {
		t.Fatalf("the new sizes of an edit call are %v", sizes)
	}
	if sizes := newSizeOfArgs(json.RawMessage(`{"code":"return 1;"}`)); len(sizes) != 0 {
		t.Fatalf("a call that is not an edit named sizes: %v", sizes)
	}
}

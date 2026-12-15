package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestProgramDemoPrintsTheScenario runs the demonstration and checks
// its lines: the project opened, one file changed in the resident
// directory, the export of the save, the verification that the exported
// bytes are the changed state, and the state of the program after it.
func TestProgramDemoPrintsTheScenario(t *testing.T) {
	var out bytes.Buffer
	dir := t.TempDir()
	if err := programDemo(t.Context(), dir, &out); err != nil {
		t.Fatalf("programDemo: %v", err)
	}
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if len(lines) != 5 {
		t.Fatalf("the demonstration printed %d lines, want 5:\n%s", len(lines), out.String())
	}
	for i, want := range []string{
		"opened project: target v1 at demo-hash",
		"changed model/part.txt in the resident directory",
	} {
		if lines[i] != want {
			t.Fatalf("line %d is %q, want %q", i, lines[i], want)
		}
	}
	if !strings.HasPrefix(lines[2], "saved: ") || !strings.Contains(lines[2], "files tree ") {
		t.Fatalf("the save line names no action or no file tree: %q", lines[2])
	}
	if lines[3] != "verified: the exported model/part.txt holds the changed state" {
		t.Fatalf("the verification line is %q", lines[3])
	}
	if !strings.HasPrefix(lines[4], "program demo-instance of demo-project is ") {
		t.Fatalf("the status line names no program state: %q", lines[4])
	}
	resident, err := os.ReadFile(filepath.Join(dir, "resident", "model", "part.txt"))
	if err != nil || string(resident) != "changed\n" {
		t.Fatalf("the resident file holds %q, %v", resident, err)
	}
	exported, err := os.ReadFile(filepath.Join(dir, "export", "model", "part.txt"))
	if err != nil || string(exported) != string(resident) {
		t.Fatalf("the export holds %q, %v; want the changed state %q", exported, err, resident)
	}
}

// TestProgramDemoIsDeterministic runs the demonstration twice and
// compares the lines.
func TestProgramDemoIsDeterministic(t *testing.T) {
	var first, second bytes.Buffer
	if err := programDemo(t.Context(), t.TempDir(), &first); err != nil {
		t.Fatal(err)
	}
	if err := programDemo(t.Context(), t.TempDir(), &second); err != nil {
		t.Fatal(err)
	}
	if first.String() != second.String() {
		t.Fatalf("the demonstration differs between runs:\n%s\n---\n%s", first.String(), second.String())
	}
}

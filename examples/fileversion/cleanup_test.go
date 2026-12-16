package main

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/fileversion"
)

// TestCleanupCommandsReadAndRefuse checks the commands of the owner over
// the repository of the fixture: /usage lists the usage and the versions,
// /estimate and /delete refuse a line head under the protection rules,
// a version that is no number is refused by the example, /help lists the
// commands, and an unknown line is not a command.
func TestCleanupCommandsReadAndRefuse(t *testing.T) {
	f := newFixture(t, 0)
	if _, err := bootstrapProject(t.Context(), f.settings.project()); err != nil {
		t.Fatalf("bootstrapProject: %v", err)
	}
	handle := f.repository(t)
	var out bytes.Buffer
	c := newConsole(strings.NewReader(""), &out)
	for _, line := range []string{"/usage", "/estimate v1", "/delete v1", "/estimate v9", "/delete bogus", "/estimate bogus", "/help"} {
		handled, err := runCleanupCommand(t.Context(), c, handle, line)
		if err != nil || !handled {
			t.Fatalf("%s: handled %v, err %v", line, handled, err)
		}
	}
	for _, want := range []string{
		"usage: ", "reclaimable; quota ", "line 1 main:\n  v1\n",
		"v1: refused", "v9: refused", "commands: /usage, /estimate vN, /delete vN, /sweep, /quit\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("the output lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Count(out.String(), "bogus\" is no version number") != 2 {
		t.Fatalf("/estimate and /delete did not refuse the word bogus:\n%s", out.String())
	}
	if handled, _ := runCleanupCommand(t.Context(), c, handle, "/unknown"); handled {
		t.Fatal("an unknown line was handled as a command")
	}
	// The protection rules refused the line head: nothing was deleted.
	if got := versions(t, handle); len(got) != 1 {
		t.Fatalf("the commands deleted a version: %v", got)
	}
}

// TestCleanupRefusesANamedNode checks the protection the owner reads: a
// named version that is not a line head is refused by /estimate and by
// /delete alike, and the example supplies no explicit selection that
// would override the rule.
func TestCleanupRefusesANamedNode(t *testing.T) {
	f := newFixture(t, 0)
	handle := f.repository(t)
	addDeletableVersion(t, handle)
	// v4 opens a line as a named point and v5 advances the line, so the
	// named version is no line head: only the named rule protects it.
	named, err := handle.CommitNode(t.Context(), "test:named", fileversion.NodeRequest{
		NewLine: "named", Parent: 1, Named: true,
		Changes: []fileversion.Change{inlineChange("e.txt", "five")},
	})
	if err != nil {
		t.Fatalf("CommitNode named: %v", err)
	}
	if _, err := handle.CommitNode(t.Context(), "test:named-child", fileversion.NodeRequest{
		Line: named.Line, Parent: named.ID,
		Changes: []fileversion.Change{inlineChange("f.txt", "six")},
	}); err != nil {
		t.Fatalf("CommitNode named child: %v", err)
	}
	namedID := named.ID
	before := versions(t, handle)
	var out bytes.Buffer
	c := newConsole(strings.NewReader(""), &out)
	for _, line := range []string{"/estimate " + namedID.String(), "/delete " + namedID.String()} {
		if handled, err := runCleanupCommand(t.Context(), c, handle, line); err != nil || !handled {
			t.Fatalf("%s: handled %v, err %v", line, handled, err)
		}
	}
	if !strings.Contains(out.String(), namedID.String()+": refused: fileversion: named node ") ||
		!strings.Contains(out.String(), namedID.String()+": refused: fileversion: delete refused") {
		t.Fatalf("the named version was not refused by both commands:\n%s", out.String())
	}
	if after := versions(t, handle); !slices.Equal(after, before) {
		t.Fatalf("the named version was deleted: %v -> %v", before, after)
	}
	if info, err := handle.Node(t.Context(), namedID); err != nil || !info.Named {
		t.Fatalf("the named version is gone or no longer named: %+v, %v", info, err)
	}
}

// TestCleanupWithoutARepositorySaysSo checks that a command that needs
// the repository says so when none is open, instead of guessing.
func TestCleanupWithoutARepositorySaysSo(t *testing.T) {
	var out bytes.Buffer
	c := newConsole(strings.NewReader(""), &out)
	for _, line := range []string{"/usage", "/estimate v1", "/delete v1", "/sweep"} {
		handled, err := runCleanupCommand(t.Context(), c, nil, line)
		if err != nil || !handled {
			t.Fatalf("%s: handled %v, err %v", line, handled, err)
		}
	}
	if strings.Count(out.String(), "the repository is not open between runs\n") != 4 {
		t.Fatalf("the commands did not say that no repository is open:\n%s", out.String())
	}
}

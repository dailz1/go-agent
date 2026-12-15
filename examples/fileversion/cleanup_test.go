package main

import (
	"bytes"
	"strings"
	"testing"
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

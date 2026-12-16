package fileversion

import (
	"errors"
	"testing"
)

func TestRenameLine_Unique(t *testing.T) {
	s := logRepo(t, osFS{})
	main := commitNode(t, s, "op:1", NodeRequest{NewLine: "main"})
	side := commitNode(t, s, "op:2", NodeRequest{NewLine: "side", Parent: main.ID})

	requireOK(t, s.RenameLine(t.Context(), "op:rename", main.Line, "trunk"))
	lines, err := s.Lines(t.Context())
	requireOK(t, err)
	if lines[0].Name != "trunk" || lines[1].Name != "side" {
		t.Fatalf("lines = %+v", lines)
	}

	err = s.RenameLine(t.Context(), "op:clash", side.Line, "trunk")
	requireError(t, err, ErrLineNameTaken)

	err = s.RenameLine(t.Context(), "op:missing", LineID(99), "other")
	requireError(t, err, ErrNotFound)

	err = s.RenameLine(t.Context(), "op:illegal", main.Line, "")
	requireError(t, err, ErrInvalid)

	lines, err = s.Lines(t.Context())
	requireOK(t, err)
	if lines[0].Name != "trunk" || lines[1].Name != "side" {
		t.Fatalf("a refused rename changed the lines: %+v", lines)
	}
}

func TestRenameLine_AppliedAfterReopen(t *testing.T) {
	s := logRepo(t, osFS{})
	main := commitNode(t, s, "op:1", NodeRequest{NewLine: "main"})
	side := commitNode(t, s, "op:2", NodeRequest{NewLine: "side", Parent: main.ID})
	requireOK(t, s.RenameLine(t.Context(), "op:rename", main.Line, "trunk"))

	reopened, err := reopenLog(t, s)
	requireOK(t, err)
	lines, err := reopened.Lines(t.Context())
	requireOK(t, err)
	if lines[0].ID != main.Line || lines[0].Name != "trunk" || lines[0].Head != main.ID {
		t.Fatalf("reopened lines = %+v", lines)
	}
	if lines[1].ID != side.Line || lines[1].Name != "side" {
		t.Fatalf("reopened lines = %+v", lines)
	}

	err = reopened.RenameLine(t.Context(), "op:clash", side.Line, "trunk")
	requireError(t, err, ErrLineNameTaken)
}

func TestRenameLine_IdempotentRetry(t *testing.T) {
	s := logRepo(t, osFS{})
	main := commitNode(t, s, "op:1", NodeRequest{NewLine: "main"})
	before := len(logBytes(t, s))
	requireOK(t, s.RenameLine(t.Context(), "op:rename", main.Line, "trunk"))
	after := len(logBytes(t, s))
	requireOK(t, s.RenameLine(t.Context(), "op:rename", main.Line, "trunk"))
	if len(logBytes(t, s)) != after {
		t.Fatalf("a retry appended a second record: %d -> %d -> %d", before, after, len(logBytes(t, s)))
	}
	err := s.RenameLine(t.Context(), "op:rename", main.Line, "other")
	if !errors.Is(err, ErrOperationMismatch) {
		t.Fatalf("same operation, different name: got %v", err)
	}
}

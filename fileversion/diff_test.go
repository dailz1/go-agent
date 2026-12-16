package fileversion

import (
	"errors"
	"strings"
	"testing"
)

// diffTestStore opens a repository the diff tests commit into.
func diffTestStore(t *testing.T) *Store {
	t.Helper()
	return logRepo(t, osFS{})
}

// diffTestPair commits two versions of one path and returns their node IDs.
func diffTestPair(t *testing.T, s *Store, old, new string) (NodeID, NodeID) {
	t.Helper()
	first, err := s.CommitNode(t.Context(), "op:diff-old", NodeRequest{
		NewLine: "main",
		Changes: []Change{blobChange("a.txt", old, 0o644)},
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.CommitNode(t.Context(), "op:diff-new", NodeRequest{
		Line:    first.Line,
		Parent:  first.ID,
		Changes: []Change{blobChange("a.txt", new, 0o644)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return first.ID, second.ID
}

func TestDiff_AbsentPath(t *testing.T) {
	s := diffTestStore(t)
	first, err := s.CommitNode(t.Context(), "op:only-old", NodeRequest{
		NewLine: "main",
		Changes: []Change{blobChange("a.txt", "one\ntwo\n", 0o644)},
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.CommitNode(t.Context(), "op:only-new", NodeRequest{
		Line:    first.Line,
		Parent:  first.ID,
		Changes: []Change{{Path: "a.txt", Delete: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.Diff(t.Context(), first.ID, second.ID, "a.txt")
	if err != nil {
		t.Fatalf("diff with an absent path: %v", err)
	}
	if !result.Changed || result.Deleted != 2 || result.Added != 0 {
		t.Fatalf("diff = %+v, want a change deleting two lines", result)
	}
	if len(result.Hunks) != 1 {
		t.Fatalf("hunks = %+v, want one changed hunk", result.Hunks)
	}
	hunk := result.Hunks[0]
	if hunk.Kind != DiffHunkChanged || hunk.OldStart != 1 || hunk.OldLines != 2 || hunk.NewLines != 0 {
		t.Fatalf("changed hunk = %+v", hunk)
	}
	missing, err := s.Diff(t.Context(), first.ID, second.ID, "b.txt")
	if err != nil {
		t.Fatalf("diff of a path neither version carries: %v", err)
	}
	if missing.Changed {
		t.Fatalf("diff of an absent path = %+v, want no change", missing)
	}
}

func TestDiff_Unchanged(t *testing.T) {
	s := diffTestStore(t)
	old, new := diffTestPair(t, s, "same\n", "same\n")
	result, err := s.Diff(t.Context(), old, new, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if result.Changed || result.Added != 0 || result.Deleted != 0 {
		t.Fatalf("diff = %+v, want no change", result)
	}
	if result.Binary || result.Truncated || len(result.Hunks) != 0 {
		t.Fatalf("diff = %+v, want no flags and no hunks", result)
	}
	if result.OldSize != 0 || result.NewSize != 0 {
		t.Fatalf("diff = %+v, want zero sizes", result)
	}
}

func TestDiff_BinaryOnlyReportsSizes(t *testing.T) {
	s := diffTestStore(t)
	old, new := diffTestPair(t, s, "a\x00b\n", "a\x00c\n")
	result, err := s.Diff(t.Context(), old, new, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !result.Changed || !result.Binary {
		t.Fatalf("diff = %+v, want a binary change", result)
	}
	if result.OldSize != 4 || result.NewSize != 4 {
		t.Fatalf("diff = %+v, want both sizes to be 4", result)
	}
	if result.Added != 0 || result.Deleted != 0 || len(result.Hunks) != 0 {
		t.Fatalf("diff = %+v, want no line counts and no hunks for binary content", result)
	}
}

func TestDiff_Limits(t *testing.T) {
	t.Run("over-byte-limit", func(t *testing.T) {
		s := diffTestStore(t)
		base := strings.Repeat("a\n", 2_100_000)
		old, new := diffTestPair(t, s, base, strings.Repeat("a\n", 2_099_999)+"b\n")
		result, err := s.Diff(t.Context(), old, new, "a.txt")
		if err != nil {
			t.Fatal(err)
		}
		if !result.Changed {
			t.Fatalf("diff = %+v, want a change: the tails differ", result)
		}
		if !result.Truncated {
			t.Fatalf("diff = %+v, want truncated", result)
		}
		if result.Binary {
			t.Fatalf("diff = %+v, want text content", result)
		}
		if result.Added != 2_100_000 || result.Deleted != 2_100_000 {
			t.Fatalf("diff = %+v, want whole-file line counts", result)
		}
		if len(result.Hunks) != 0 {
			t.Fatalf("hunks = %+v, want none for truncated content", result.Hunks)
		}
		if result.OldSize != 4_200_000 || result.NewSize != 4_200_000 {
			t.Fatalf("diff = %+v, want both sizes to be 4_200_000", result)
		}
	})
	t.Run("over-line-limit", func(t *testing.T) {
		s := diffTestStore(t)
		body := strings.Repeat("l\n", 200_001)
		old, new := diffTestPair(t, s, body, strings.Repeat("l\n", 200_000)+"m\n")
		result, err := s.Diff(t.Context(), old, new, "a.txt")
		if err != nil {
			t.Fatal(err)
		}
		if !result.Truncated || !result.Changed {
			t.Fatalf("diff = %+v, want a truncated change", result)
		}
		if result.Added != 200_001 || result.Deleted != 200_001 {
			t.Fatalf("diff = %+v, want whole-file line counts", result)
		}
		if len(result.Hunks) != 0 {
			t.Fatalf("hunks = %+v, want none for truncated content", result.Hunks)
		}
	})
}

func TestDiff_HunksAndCounts(t *testing.T) {
	s := diffTestStore(t)
	old, new := diffTestPair(t, s, "a\nb\nc\nd\n", "a\nB\nc\nD\n")
	result, err := s.Diff(t.Context(), old, new, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !result.Changed {
		t.Fatalf("diff = %+v, want a change", result)
	}
	if result.Added != 2 || result.Deleted != 2 {
		t.Fatalf("diff = %+v, want two added and two deleted lines", result)
	}
	want := []DiffHunk{
		{Kind: DiffHunkEqual, OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 1},
		{Kind: DiffHunkChanged, OldStart: 2, OldLines: 1, NewStart: 2, NewLines: 1},
		{Kind: DiffHunkEqual, OldStart: 3, OldLines: 1, NewStart: 3, NewLines: 1},
		{Kind: DiffHunkChanged, OldStart: 4, OldLines: 1, NewStart: 4, NewLines: 1},
	}
	if len(result.Hunks) != len(want) {
		t.Fatalf("hunks = %+v, want %d hunks", result.Hunks, len(want))
	}
	for i, hunk := range result.Hunks {
		if hunk != want[i] {
			t.Fatalf("hunk %d = %+v, want %+v", i, hunk, want[i])
		}
	}
	oldLines, newLines := 0, 0
	for _, hunk := range result.Hunks {
		oldLines += hunk.OldLines
		newLines += hunk.NewLines
	}
	if oldLines != 4 || newLines != 4 {
		t.Fatalf("hunks cover %d old and %d new lines, want 4 and 4", oldLines, newLines)
	}
}

func TestDiff_UnknownNode(t *testing.T) {
	s := diffTestStore(t)
	old, new := diffTestPair(t, s, "a\n", "b\n")
	_, err := s.Diff(t.Context(), old, 999, "a.txt")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("diff with an unknown version: %v, want ErrNotFound", err)
	}
	_, err = s.Diff(t.Context(), 999, new, "a.txt")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("diff with an unknown version: %v, want ErrNotFound", err)
	}
}

func TestDiff_AfterReopen(t *testing.T) {
	s := diffTestStore(t)
	old, new := diffTestPair(t, s, "a\nb\n", "a\nc\n")
	reopened, err := reopenLog(t, s)
	if err != nil {
		t.Fatal(err)
	}
	result, err := reopened.Diff(t.Context(), old, new, "a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !result.Changed || result.Added != 1 || result.Deleted != 1 {
		t.Fatalf("diff after reopen = %+v, want one added and one deleted line", result)
	}
}

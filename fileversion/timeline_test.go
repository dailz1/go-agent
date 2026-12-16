package fileversion

import (
	"reflect"
	"testing"
)

func TestTimeline_FoldsDeletedSpan(t *testing.T) {
	s := logRepo(t, osFS{})
	first := commitNode(t, s, "op:1", NodeRequest{
		NewLine: "main",
		Changes: []Change{blobChange("a.txt", "one", 0o644)},
	})
	second := commitNode(t, s, "op:2", NodeRequest{
		Line: first.Line, Parent: first.ID,
		Changes: []Change{blobChange("a.txt", "two", 0o644)},
	})
	third := commitNode(t, s, "op:3", NodeRequest{
		Line: first.Line, Parent: second.ID,
		Changes: []Change{blobChange("a.txt", "three", 0o644)},
	})
	fourth := commitNode(t, s, "op:4", NodeRequest{
		Line: first.Line, Parent: third.ID,
		Changes: []Change{blobChange("a.txt", "four", 0o644)},
	})

	entries, err := s.Timeline(t.Context(), first.Line)
	requireOK(t, err)
	want := []TimelineEntry{{Node: fourth.ID}, {Node: third.ID}, {Node: second.ID}, {Node: first.ID}}
	if !reflect.DeepEqual(entries, want) {
		t.Fatalf("timeline = %+v, want %+v", entries, want)
	}

	injectDelete(t, s, []NodeID{third.ID})
	entries, err = s.Timeline(t.Context(), first.Line)
	requireOK(t, err)
	want = []TimelineEntry{{Node: fourth.ID, Folded: 1}, {Node: second.ID}, {Node: first.ID}}
	if !reflect.DeepEqual(entries, want) {
		t.Fatalf("timeline after one deletion = %+v, want %+v", entries, want)
	}

	injectDelete(t, s, []NodeID{second.ID})
	entries, err = s.Timeline(t.Context(), first.Line)
	requireOK(t, err)
	want = []TimelineEntry{{Node: fourth.ID, Folded: 2}, {Node: first.ID}}
	if !reflect.DeepEqual(entries, want) {
		t.Fatalf("timeline after two deletions = %+v, want %+v", entries, want)
	}
}

func TestTimeline_NewestFirst(t *testing.T) {
	s := logRepo(t, osFS{})
	first := commitNode(t, s, "op:1", NodeRequest{NewLine: "main"})
	second := commitNode(t, s, "op:2", NodeRequest{
		Line: first.Line, Parent: first.ID,
		Changes: []Change{blobChange("b.txt", "two", 0o644)},
	})
	third := commitNode(t, s, "op:3", NodeRequest{
		Line: first.Line, Parent: second.ID,
		Changes: []Change{blobChange("c.txt", "three", 0o644)},
	})

	entries, err := s.Timeline(t.Context(), first.Line)
	requireOK(t, err)
	want := []TimelineEntry{{Node: third.ID}, {Node: second.ID}, {Node: first.ID}}
	if !reflect.DeepEqual(entries, want) {
		t.Fatalf("timeline = %+v, want %+v", entries, want)
	}

	_, err = s.Timeline(t.Context(), LineID(99))
	requireError(t, err, ErrNotFound)
}

func TestHistory_PathChangesAlongLine(t *testing.T) {
	s := logRepo(t, osFS{})
	first := commitNode(t, s, "op:1", NodeRequest{
		NewLine: "main",
		Changes: []Change{blobChange("a.txt", "one", 0o644)},
	})
	second := commitNode(t, s, "op:2", NodeRequest{
		Line: first.Line, Parent: first.ID,
		Changes: []Change{blobChange("a.txt", "two", 0o644)},
	})
	third := commitNode(t, s, "op:3", NodeRequest{
		Line: first.Line, Parent: second.ID,
		Changes: []Change{{Path: "a.txt", Delete: true}},
	})
	branch := commitNode(t, s, "op:4", NodeRequest{
		NewLine: "side", Parent: first.ID,
		Changes: []Change{blobChange("a.txt", "three", 0o644)},
	})

	versions, err := s.History(t.Context(), first.Line, "a.txt")
	requireOK(t, err)
	want := []PathVersion{
		{Node: first.ID, Entry: Entry{Hash: contentHash([]byte("one")), Size: 3, Mode: 0o644}, Change: Added},
		{Node: second.ID, Entry: Entry{Hash: contentHash([]byte("two")), Size: 3, Mode: 0o644}, Change: Modified},
		{Node: third.ID, Change: Removed},
	}
	if !reflect.DeepEqual(versions, want) {
		t.Fatalf("history = %+v, want %+v", versions, want)
	}

	versions, err = s.History(t.Context(), branch.Line, "a.txt")
	requireOK(t, err)
	want = []PathVersion{
		{Node: first.ID, Entry: Entry{Hash: contentHash([]byte("one")), Size: 3, Mode: 0o644}, Change: Added},
		{Node: branch.ID, Entry: Entry{Hash: contentHash([]byte("three")), Size: 5, Mode: 0o644}, Change: Modified},
	}
	if !reflect.DeepEqual(versions, want) {
		t.Fatalf("branch history = %+v, want %+v", versions, want)
	}

	_, err = s.History(t.Context(), LineID(99), "a.txt")
	requireError(t, err, ErrNotFound)
}

func TestHistory_EmitsOnlyChanges(t *testing.T) {
	s := logRepo(t, osFS{})
	first := commitNode(t, s, "op:1", NodeRequest{
		NewLine: "main",
		Changes: []Change{blobChange("a.txt", "one", 0o644)},
	})
	second := commitNode(t, s, "op:2", NodeRequest{
		Line: first.Line, Parent: first.ID,
		Changes: []Change{blobChange("b.txt", "other", 0o644)},
	})
	third := commitNode(t, s, "op:3", NodeRequest{
		Line: first.Line, Parent: second.ID,
		Changes: []Change{blobChange("a.txt", "two", 0o644)},
	})

	versions, err := s.History(t.Context(), first.Line, "a.txt")
	requireOK(t, err)
	want := []PathVersion{
		{Node: first.ID, Entry: Entry{Hash: contentHash([]byte("one")), Size: 3, Mode: 0o644}, Change: Added},
		{Node: third.ID, Entry: Entry{Hash: contentHash([]byte("two")), Size: 3, Mode: 0o644}, Change: Modified},
	}
	if !reflect.DeepEqual(versions, want) {
		t.Fatalf("history = %+v, want %+v", versions, want)
	}
}

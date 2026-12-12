package fileversion

import (
	"errors"
	"os"
	"testing"
)

// deleteWatchFS counts the writes a deletion could make: a published object
// is a hard link, a staged object is a created file.
type deleteWatchFS struct {
	fsys
	links   int
	creates int
}

func (f *deleteWatchFS) Link(oldname, newname string) error {
	f.links++
	return f.fsys.Link(oldname, newname)
}

func (f *deleteWatchFS) OpenFile(name string, flag int, perm os.FileMode) (file, error) {
	if flag&os.O_CREATE != 0 {
		f.creates++
	}
	return f.fsys.OpenFile(name, flag, perm)
}

// deleteFixture builds P ← M ← Q on the line "main" and R ← M on the line
// "side", every version with its own content.
func deleteFixture(t *testing.T, s *Store) (p, m, q, r NodeResult) {
	t.Helper()
	p = commitNode(t, s, "op:del-p", NodeRequest{
		NewLine: "main", Changes: []Change{blobChange("a.txt", "P", 0o644)},
	})
	m = commitNode(t, s, "op:del-m", NodeRequest{
		Line: p.Line, Parent: p.ID, Changes: []Change{blobChange("a.txt", "M", 0o644)},
	})
	q = commitNode(t, s, "op:del-q", NodeRequest{
		Line: p.Line, Parent: m.ID, Changes: []Change{blobChange("a.txt", "Q", 0o644)},
	})
	r = commitNode(t, s, "op:del-r", NodeRequest{
		NewLine: "side", Parent: m.ID, Changes: []Change{blobChange("a.txt", "R", 0o644)},
	})
	return p, m, q, r
}

// deleteRecordCount counts the frames in the log.
func deleteRecordCount(t *testing.T, s *Store) int {
	t.Helper()
	scan, err := scanLog(s.logFile)
	requireOK(t, err)
	return len(scan.records)
}

func TestDelete_ReconnectsAllSurvivors(t *testing.T) {
	s := logRepo(t, osFS{})
	p, m, q, r := deleteFixture(t, s)
	result, err := s.Delete(t.Context(), "op:drop-m", DeleteRequest{Nodes: []NodeID{m.ID}})
	requireOK(t, err)
	if len(result.Deleted) != 1 || result.Deleted[0] != m.ID {
		t.Fatalf("deleted = %+v, want %v", result.Deleted, m.ID)
	}
	for _, id := range []NodeID{q.ID, r.ID} {
		info, err := s.Node(t.Context(), id)
		requireOK(t, err)
		if info.Parent != p.ID {
			t.Fatalf("node %v parent = %v, want %v", id, info.Parent, p.ID)
		}
		if info.Gap != 1 {
			t.Fatalf("node %v gap = %d, want 1", id, info.Gap)
		}
	}
	if _, err := s.Node(t.Context(), m.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted node = %v, want ErrNotFound", err)
	}
	manifest, err := s.Manifest(t.Context(), q.ID)
	requireOK(t, err)
	if len(manifest) != 1 || manifest[0].Entry.Hash != contentHash([]byte("Q")) {
		t.Fatalf("manifest = %+v", manifest)
	}
	reopened, err := reopenLog(t, s)
	requireOK(t, err)
	info, err := reopened.Node(t.Context(), q.ID)
	requireOK(t, err)
	if info.Parent != p.ID || info.Gap != 1 {
		t.Fatalf("reopened survivor = %+v, want parent %v and gap 1", info, p.ID)
	}
	if _, err := reopened.Node(t.Context(), m.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("reopened deleted node = %v, want ErrNotFound", err)
	}
}

func TestDelete_GapAccumulates(t *testing.T) {
	s := logRepo(t, osFS{})
	first := commitNode(t, s, "op:g1", NodeRequest{
		NewLine: "main", Changes: []Change{blobChange("a.txt", "one", 0o644)},
	})
	second := commitNode(t, s, "op:g2", NodeRequest{
		Line: first.Line, Parent: first.ID, Changes: []Change{blobChange("a.txt", "two", 0o644)},
	})
	third := commitNode(t, s, "op:g3", NodeRequest{
		Line: first.Line, Parent: second.ID, Changes: []Change{blobChange("a.txt", "three", 0o644)},
	})
	fourth := commitNode(t, s, "op:g4", NodeRequest{
		Line: first.Line, Parent: third.ID, Changes: []Change{blobChange("a.txt", "four", 0o644)},
	})
	_, err := s.Delete(t.Context(), "op:drop-second", DeleteRequest{Nodes: []NodeID{second.ID}})
	requireOK(t, err)
	info, err := s.Node(t.Context(), third.ID)
	requireOK(t, err)
	if info.Parent != first.ID || info.Gap != 1 {
		t.Fatalf("third = %+v, want parent %v and gap 1", info, first.ID)
	}
	_, err = s.Delete(t.Context(), "op:drop-third", DeleteRequest{Nodes: []NodeID{third.ID}})
	requireOK(t, err)
	info, err = s.Node(t.Context(), fourth.ID)
	requireOK(t, err)
	if info.Parent != first.ID || info.Gap != 2 {
		t.Fatalf("fourth = %+v, want parent %v and gap 2", info, first.ID)
	}
}

func TestDelete_ChainInOneRequest(t *testing.T) {
	s := logRepo(t, osFS{})
	first := commitNode(t, s, "op:c1", NodeRequest{
		NewLine: "main", Changes: []Change{blobChange("a.txt", "one", 0o644)},
	})
	second := commitNode(t, s, "op:c2", NodeRequest{
		Line: first.Line, Parent: first.ID, Changes: []Change{blobChange("a.txt", "two", 0o644)},
	})
	third := commitNode(t, s, "op:c3", NodeRequest{
		Line: first.Line, Parent: second.ID, Changes: []Change{blobChange("a.txt", "three", 0o644)},
	})
	fourth := commitNode(t, s, "op:c4", NodeRequest{
		Line: first.Line, Parent: third.ID, Changes: []Change{blobChange("a.txt", "four", 0o644)},
	})
	result, err := s.Delete(t.Context(), "op:drop-chain", DeleteRequest{
		Nodes: []NodeID{second.ID, third.ID},
	})
	requireOK(t, err)
	if len(result.Deleted) != 2 || result.Deleted[0] != second.ID || result.Deleted[1] != third.ID {
		t.Fatalf("deleted = %+v", result.Deleted)
	}
	info, err := s.Node(t.Context(), fourth.ID)
	requireOK(t, err)
	if info.Parent != first.ID || info.Gap != 2 {
		t.Fatalf("fourth = %+v, want parent %v and gap 2", info, first.ID)
	}
}

func TestDelete_RefusesHeadAndUnselectedNamed(t *testing.T) {
	s := logRepo(t, osFS{})
	first := commitNode(t, s, "op:n1", NodeRequest{
		NewLine: "main", Named: true, Changes: []Change{blobChange("a.txt", "one", 0o644)},
	})
	second := commitNode(t, s, "op:n2", NodeRequest{
		Line: first.Line, Parent: first.ID, Changes: []Change{blobChange("a.txt", "two", 0o644)},
	})
	records := deleteRecordCount(t, s)
	_, err := s.Delete(t.Context(), "op:drop-head", DeleteRequest{Nodes: []NodeID{second.ID}})
	requireError(t, err, ErrProtected)
	_, err = s.Delete(t.Context(), "op:drop-named", DeleteRequest{Nodes: []NodeID{first.ID}})
	requireError(t, err, ErrProtected)
	if got := deleteRecordCount(t, s); got != records {
		t.Fatalf("refused deletions wrote %d records", got-records)
	}
	result, err := s.Delete(t.Context(), "op:drop-named-ok", DeleteRequest{
		Nodes: []NodeID{first.ID}, IncludeNamed: []NodeID{first.ID},
	})
	requireOK(t, err)
	if len(result.Deleted) != 1 || result.Deleted[0] != first.ID {
		t.Fatalf("deleted = %+v, want %v", result.Deleted, first.ID)
	}
}

func TestDelete_OriginTargetProtected(t *testing.T) {
	s := logRepo(t, osFS{})
	source := commitNode(t, s, "op:o1", NodeRequest{
		NewLine: "main", Changes: []Change{blobChange("a.txt", "source", 0o644)},
	})
	referrer := commitNode(t, s, "op:o2", NodeRequest{
		Line: source.Line, Parent: source.ID,
		Origin:  Origin{From: source.ID, Paths: []string{"a.txt"}},
		Changes: []Change{blobChange("a.txt", "copy", 0o644)},
	})
	commitNode(t, s, "op:o3", NodeRequest{
		Line: source.Line, Parent: referrer.ID, Changes: []Change{blobChange("a.txt", "head", 0o644)},
	})
	records := deleteRecordCount(t, s)
	_, err := s.Delete(t.Context(), "op:drop-origin", DeleteRequest{Nodes: []NodeID{source.ID}})
	requireError(t, err, ErrProtected)
	var refused *DeleteRefusedError
	if !errors.As(err, &refused) || len(refused.Refusals) != 1 || refused.Refusals[0].Node != source.ID {
		t.Fatalf("refusal = %v", err)
	}
	if got := deleteRecordCount(t, s); got != records {
		t.Fatalf("the refused deletion wrote %d records", got-records)
	}
}

func TestDelete_OriginTargetDeletedWithReferrer(t *testing.T) {
	s := logRepo(t, osFS{})
	source := commitNode(t, s, "op:d1", NodeRequest{
		NewLine: "main", Changes: []Change{blobChange("a.txt", "source", 0o644)},
	})
	referrer := commitNode(t, s, "op:d2", NodeRequest{
		Line: source.Line, Parent: source.ID,
		Origin:  Origin{From: source.ID, Paths: []string{"a.txt"}},
		Changes: []Change{blobChange("a.txt", "copy", 0o644)},
	})
	head := commitNode(t, s, "op:d3", NodeRequest{
		Line: source.Line, Parent: referrer.ID, Changes: []Change{blobChange("a.txt", "head", 0o644)},
	})
	result, err := s.Delete(t.Context(), "op:drop-both", DeleteRequest{
		Nodes: []NodeID{source.ID, referrer.ID},
	})
	requireOK(t, err)
	if len(result.Deleted) != 2 {
		t.Fatalf("deleted = %+v", result.Deleted)
	}
	info, err := s.Node(t.Context(), head.ID)
	requireOK(t, err)
	if info.Parent != 0 || info.Gap != 2 {
		t.Fatalf("head = %+v, want parent 0 and gap 2", info)
	}
}

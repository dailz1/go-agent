package fileversion

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"
)

// indexSnapshot is the projection a store holds in memory.
type indexSnapshot struct {
	nodes map[NodeID]NodeInfo
	lines map[LineID]LineInfo
	depth map[NodeID]int
}

// indexSnapshotOf reads the projection of one handle.

// indexSnapshotOf reads the projection of one handle.
func indexSnapshotOf(t *testing.T, s *Store) indexSnapshot {
	t.Helper()
	snapshot := indexSnapshot{
		nodes: map[NodeID]NodeInfo{},
		lines: map[LineID]LineInfo{},
		depth: map[NodeID]int{},
	}
	requireOK(t, s.withReadIndex(t.Context(), func(idx *index) error {
		for id, node := range idx.nodes {
			snapshot.nodes[id] = node.NodeInfo
			snapshot.depth[id] = len(node.revisions)
		}
		for id, line := range idx.lines {
			snapshot.lines[id] = line
		}
		return nil
	}))
	return snapshot
}

func TestNode_UnknownOrDeleted(t *testing.T) {
	s := logRepo(t, osFS{})
	first := commitNode(t, s, "op:1", NodeRequest{
		NewLine: "main",
		Changes: []Change{blobChange("a.txt", "one", 0o644)},
	})
	second := commitNode(t, s, "op:2", NodeRequest{
		Line:    first.Line,
		Parent:  first.ID,
		Changes: []Change{blobChange("b.txt", "two", 0o644)},
	})
	_, err := s.Node(t.Context(), 99)
	requireError(t, err, ErrNotFound)
	injectDelete(t, s, []NodeID{first.ID})
	_, err = s.Node(t.Context(), first.ID)
	requireError(t, err, ErrNotFound)
	info, err := s.Node(t.Context(), second.ID)
	requireOK(t, err)
	if info.ID != second.ID {
		t.Fatalf("surviving node = %+v", info)
	}
	_, err = s.Manifest(t.Context(), first.ID)
	requireError(t, err, ErrNotFound)
}

func TestLines_ListsHeads(t *testing.T) {
	s := logRepo(t, osFS{})
	first := commitNode(t, s, "op:1", NodeRequest{
		NewLine: "main",
		Changes: []Change{blobChange("a.txt", "one", 0o644)},
	})
	second := commitNode(t, s, "op:2", NodeRequest{
		Line:    first.Line,
		Parent:  first.ID,
		Changes: []Change{blobChange("b.txt", "two", 0o644)},
	})
	branch := commitNode(t, s, "op:3", NodeRequest{
		NewLine: "branch",
		Parent:  first.ID,
		Changes: []Change{blobChange("c.txt", "three", 0o644)},
	})
	lines, err := s.Lines(t.Context())
	requireOK(t, err)
	if len(lines) != 2 {
		t.Fatalf("lines = %+v", lines)
	}
	want := []LineInfo{
		{ID: first.Line, Name: "main", Head: second.ID},
		{ID: branch.Line, Name: "branch", Head: branch.ID},
	}
	if !reflect.DeepEqual(lines, want) {
		t.Fatalf("lines = %+v, want %+v", lines, want)
	}
	info, err := s.Node(t.Context(), branch.ID)
	requireOK(t, err)
	if info.Parent != first.ID || info.Line != branch.Line {
		t.Fatalf("branch node = %+v", info)
	}
}

// TestReopen_IndexEqualsCommitted drives a seeded run of commits and
// compares the projection in memory with the one rebuilt from the log.
func TestReopen_IndexEqualsCommitted(t *testing.T) {
	s := logRepo(t, osFS{})
	random := rand.New(rand.NewSource(41))
	type lineState struct {
		id   LineID
		head NodeID
	}
	var states []lineState
	var nodes []NodeID
	for step := range 60 {
		var request NodeRequest
		switch {
		case len(states) == 0:
			request = NodeRequest{NewLine: "line0"}
		case random.Intn(3) == 0:
			request = NodeRequest{NewLine: fmt.Sprintf("line%d", step), Parent: nodes[random.Intn(len(nodes))]}
		default:
			picked := states[random.Intn(len(states))]
			request = NodeRequest{Line: picked.id, Parent: picked.head}
		}
		request.Changes = []Change{blobChange(fmt.Sprintf("f%02d.txt", step), fmt.Sprintf("content %d", step), 0o644)}
		result := commitNode(t, s, fmt.Sprintf("op:%d", step), request)
		nodes = append(nodes, result.ID)
		if request.NewLine != "" {
			states = append(states, lineState{id: result.Line, head: result.ID})
			continue
		}
		for i := range states {
			if states[i].id == result.Line {
				states[i].head = result.ID
			}
		}
	}
	before := indexSnapshotOf(t, s)
	reopened, err := reopenLog(t, s)
	requireOK(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	after := indexSnapshotOf(t, reopened)
	if !reflect.DeepEqual(before.nodes, after.nodes) {
		t.Fatalf("node table changed over the reopen:\n before %v\n after %v", before.nodes, after.nodes)
	}
	if !reflect.DeepEqual(before.lines, after.lines) {
		t.Fatalf("line table changed over the reopen:\n before %v\n after %v", before.lines, after.lines)
	}
	if !reflect.DeepEqual(before.depth, after.depth) {
		t.Fatalf("description depth changed over the reopen:\n before %v\n after %v", before.depth, after.depth)
	}
}

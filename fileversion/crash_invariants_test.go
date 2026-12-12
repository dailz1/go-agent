package fileversion

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type repoState struct {
	initialized bool
	seq         uint64
	nodes       string
	lines       string
	receipts    string
}

func captureState(t *testing.T, s *Store) repoState {
	t.Helper()
	if s == nil {
		return repoState{}
	}
	idx := s.idx
	var nodes, lines, receipts strings.Builder
	for _, id := range slices.Sorted(maps.Keys(idx.nodes)) {
		n := idx.nodes[id]
		fmt.Fprintf(&nodes, "%d parent=%d line=%d root=%s deleted=%t named=%t gap=%d origin=%d desc=%d/%q\n",
			id, n.Parent, n.Line, n.root, n.deleted, n.Named, n.Gap, n.Origin.From, n.Desc.By, n.Desc.Text)
	}
	for _, id := range slices.Sorted(maps.Keys(idx.lines)) {
		line := idx.lines[id]
		fmt.Fprintf(&lines, "%d name=%q head=%d\n", line.ID, line.Name, line.Head)
	}
	keys := slices.Collect(maps.Keys(idx.receipts))
	slices.SortFunc(keys, func(a, b receiptKey) int {
		if a.op != b.op {
			return strings.Compare(a.op, b.op)
		}
		return strings.Compare(a.step, b.step)
	})
	for _, key := range keys {
		r := idx.receipts[key]
		fmt.Fprintf(&receipts, "%s/%s seq=%d kind=%s\n", key.op, key.step, r.seq, r.kind)
	}
	return repoState{initialized: true, seq: idx.seq, nodes: nodes.String(), lines: lines.String(), receipts: receipts.String()}
}

func reachableNodes(idx *index) []NodeID {
	var roots []NodeID
	for _, line := range idx.lines {
		roots = append(roots, line.Head)
	}
	for id, n := range idx.nodes {
		if n.deleted {
			continue
		}
		if n.Named || n.Origin.From != 0 {
			roots = append(roots, id)
		}
	}
	seen := make(map[NodeID]bool)
	var out []NodeID
	for _, root := range roots {
		for id := root; id != 0 && !seen[id]; id = idx.nodes[id].Parent {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// assertInvariants checks the six properties every reopened repository must
// have, whatever the cut did to it.
func assertInvariants(t *testing.T, s *Store) {
	t.Helper()
	if err := s.idx.checkInvariants(); err != nil {
		t.Fatalf("invariant 1 (the log folds into a valid projection): %v", err)
	}
	for id, line := range s.idx.lines {
		if head := s.idx.nodes[line.Head]; head == nil || head.deleted {
			t.Fatalf("invariant 5 (every line head is alive): line %d head %v", id, line.Head)
		}
	}
	for id, n := range s.idx.nodes {
		if n.deleted {
			continue
		}
		if n.Parent != 0 && !s.idx.alive(n.Parent) {
			t.Fatalf("invariant 6 (a live parent is alive): node %d parent %d", id, n.Parent)
		}
		if n.Origin.From != 0 && !s.idx.alive(n.Origin.From) {
			t.Fatalf("invariant 6 (an origin target is alive): node %d origin %d", id, n.Origin.From)
		}
	}
	marked, _, err := s.referenced(s.idx)
	if err != nil {
		t.Fatalf("invariant 4 (every object a record references is on disk): %v", err)
	}
	for _, id := range reachableNodes(s.idx) {
		if _, err := s.openObjectFile(s.idx.nodes[id].root, treeKind); err != nil {
			t.Fatalf("invariant 2 (every live node's directory object exists): node %d: %v", id, err)
		}
	}
	for h, kind := range marked {
		r, err := s.openObjectFile(h, kind)
		if err != nil {
			t.Fatalf("invariant 3 (every live object reads back): %s: %v", h, err)
		}
		_, err = io.Copy(io.Discard, r)
		if closeErr := r.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			t.Fatalf("invariant 3 (every live object hashes correctly): %s: %v", h, err)
		}
	}
}

func freshObjectBytes(t *testing.T, root string) int64 {
	t.Helper()
	objects := filepath.Join(root, objectsName)
	shards, err := os.ReadDir(objects)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0
		}
		t.Fatalf("traverse %s: %v", objects, err)
	}
	var total int64
	for _, shard := range shards {
		if !shard.IsDir() || !isLowerHex(shard.Name(), 2) {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(objects, shard.Name()))
		if err != nil {
			t.Fatalf("traverse shard %s: %v", shard.Name(), err)
		}
		for _, e := range entries {
			if !e.Type().IsRegular() || !isLowerHex(e.Name(), 62) {
				continue
			}
			info, err := e.Info()
			if err != nil {
				t.Fatalf("stat object %s/%s: %v", shard.Name(), e.Name(), err)
			}
			total += info.Size()
		}
	}
	return total
}

// assertUsageMatchesTraversal is the disk-usage class of assertion: after a
// cut the store's own total must equal what a fresh traversal of objects/
// counts right now, orphans included, so it is neither the old nor the new
// total.
func assertUsageMatchesTraversal(t *testing.T, s *Store) {
	t.Helper()
	usage, err := s.Usage(t.Context())
	if err != nil {
		t.Fatalf("usage after the cut: %v", err)
	}
	if got := freshObjectBytes(t, s.root); got != usage.Total {
		t.Fatalf("usage total %d, fresh traversal %d", usage.Total, got)
	}
}

// assertSweepConverges is the second half of the disk-usage class: one more
// sweep must leave nothing but live content.
func assertSweepConverges(t *testing.T, s *Store) {
	t.Helper()
	if _, err := s.Sweep(t.Context()); err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	usage, err := s.Usage(t.Context())
	if err != nil {
		t.Fatalf("usage after the second sweep: %v", err)
	}
	if usage.Total != usage.Live || usage.Reclaimable != 0 {
		t.Fatalf("usage after the second sweep = %+v, want total == live", usage)
	}
	assertUsageMatchesTraversal(t, s)
	assertInvariants(t, s)
}

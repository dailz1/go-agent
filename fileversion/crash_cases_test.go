package fileversion

import (
	"path/filepath"
	"strings"
	"testing"
)

func isShardDir(repo, path string) bool {
	rel, err := filepath.Rel(filepath.Join(repo, objectsName), path)
	if err != nil {
		return false
	}
	return !strings.Contains(rel, string(filepath.Separator)) && isLowerHex(rel, 2)
}

// TestCrashMatrix_PartialPublishUsageEqualsTraversal pins the partial
// publication case: the first object of a commit is published and its
// directory synced, the node record never lands, and after the cut the
// history is the complete old state while the usage is the fresh traversal
// including the orphan.
func TestCrashMatrix_PartialPublishUsageEqualsTraversal(t *testing.T) {
	if !platformSupported() {
		t.Skip("repository locking unavailable")
	}
	op := matrixOp{
		name: "CommitNode",
		setup: func(t *testing.T, env *matrixEnv) (*Store, repoState) {
			s := env.createRepo(t)
			env.initWorkspace(t)
			env.base = env.commit(t, s, "op:matrix-base", NodeRequest{
				NewLine: "main", Changes: []Change{blobChange("base.txt", "base", 0o644)},
			})
			env.beforeBytes = freshObjectBytes(t, env.repo)
			return s, captureState(t, s)
		},
		run: func(t *testing.T, env *matrixEnv, s *Store) *Store {
			env.commit(t, s, "op:matrix-commit", NodeRequest{
				Line: env.base.Line, Parent: env.base.ID,
				Changes: []Change{blobChange("new.txt", "published but never recorded", 0o644)},
			})
			return s
		},
	}
	ref := newMatrixEnv(t, false)
	handle, _ := op.setup(t, ref)
	ref.set.events.reset()
	live := op.run(t, ref, handle)
	k := ref.set.events.ordinalOf(func(kind, path string) bool {
		return kind == "dir" && path == filepath.Join(ref.repo, objectsName)
	})
	_ = live.Close()
	if k == 0 {
		t.Fatal("the commit never synced the objects directory")
	}

	env := newMatrixEnv(t, false)
	before := snapshotFDs(t, env.set)
	handle, old := op.setup(t, env)
	env.set.events.reset()
	if !runModelCut(t, env.set, before, k, func() { op.run(t, env, handle) }) {
		t.Fatalf("the cut at k=%d never fired", k)
	}
	reopened := reopenAfterCut(t, env)
	if reopened == nil {
		t.Fatal("the repository stopped being initialized")
	}
	defer func() { _ = reopened.Close() }()

	assertInvariants(t, reopened)
	if got := captureState(t, reopened); got != old {
		t.Fatalf("class 甲: the partial publication changed the history\n got %+v\nwant %+v", got, old)
	}
	assertUsageMatchesTraversal(t, reopened)
	if got := freshObjectBytes(t, env.repo); got <= env.beforeBytes {
		t.Fatalf("class 乙: traversal %d, want more than the old %d because of the orphan", got, env.beforeBytes)
	}
}

// TestCrashMatrix_PartialSweepConvergesAfterResweep pins the partial sweep
// case: the cut lands after the first shard directory was synced, so only
// part of the garbage is gone; the live content reads back and one more
// sweep reclaims the rest.
func TestCrashMatrix_PartialSweepConvergesAfterResweep(t *testing.T) {
	if !platformSupported() {
		t.Skip("repository locking unavailable")
	}
	op := matrixOp{
		name: "Sweep",
		setup: func(t *testing.T, env *matrixEnv) (*Store, repoState) {
			s := env.createRepo(t)
			env.buildDeleteGraph(t, s)
			if _, err := s.Delete(t.Context(), "op:matrix-delete", DeleteRequest{Nodes: []NodeID{env.nodes[1].ID}}); err != nil {
				t.Fatalf("delete: %v", err)
			}
			env.beforeBytes = freshObjectBytes(t, env.repo)
			return s, captureState(t, s)
		},
		run: func(t *testing.T, env *matrixEnv, s *Store) *Store {
			if _, err := s.Sweep(t.Context()); err != nil {
				t.Fatalf("sweep: %v", err)
			}
			return s
		},
	}
	ref := newMatrixEnv(t, false)
	handle, _ := op.setup(t, ref)
	ref.set.events.reset()
	live := op.run(t, ref, handle)
	k := ref.set.events.ordinalOf(func(kind, path string) bool {
		return kind == "dir" && isShardDir(ref.repo, path)
	})
	shards := 0
	for _, entry := range ref.set.events.trace {
		kind, path, _ := strings.Cut(entry, ":")
		if kind == "dir" && isShardDir(ref.repo, path) {
			shards++
		}
	}
	_ = live.Close()
	if k == 0 || shards < 2 {
		t.Fatalf("the sweep synced %d shard directories, want at least two to cut between", shards)
	}

	env := newMatrixEnv(t, false)
	before := snapshotFDs(t, env.set)
	handle, old := op.setup(t, env)
	env.set.events.reset()
	if !runModelCut(t, env.set, before, k, func() { op.run(t, env, handle) }) {
		t.Fatalf("the cut at k=%d never fired", k)
	}
	reopened := reopenAfterCut(t, env)
	if reopened == nil {
		t.Fatal("the repository stopped being initialized")
	}
	defer func() { _ = reopened.Close() }()

	assertInvariants(t, reopened)
	if got := captureState(t, reopened); got != old {
		t.Fatalf("class 甲: a sweep changed the history\n got %+v\nwant %+v", got, old)
	}
	assertUsageMatchesTraversal(t, reopened)
	partial := freshObjectBytes(t, env.repo)
	if partial >= env.beforeBytes || partial == 0 {
		t.Fatalf("class 乙: traversal %d after the partial sweep, want less than %d and more than nothing", partial, env.beforeBytes)
	}
	assertSweepConverges(t, reopened)
}

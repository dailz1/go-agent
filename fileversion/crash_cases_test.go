package fileversion

import (
	"bytes"
	"os"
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

// TestCrashMatrix_HardLinkAliasEqualLengthOverwrite pins the alias case: an
// unpromoted overwrite of the same length through one of two names of one
// inode is undone for both names, and a promoted one reaches both.
func TestCrashMatrix_HardLinkAliasEqualLengthOverwrite(t *testing.T) {
	for _, synced := range []bool{false, true} {
		t.Run(map[bool]string{false: "unsynced", true: "synced"}[synced], func(t *testing.T) {
			root, m := modelRoot(t)
			if err := m.Mkdir(root, 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			syncModelDir(t, m, filepath.Dir(root))
			syncModelDir(t, m, root)
			original := filepath.Join(root, "final")
			alias := filepath.Join(root, "alias")
			modelWrite(t, m, original, "aaaa", true)
			if err := m.Link(original, alias); err != nil {
				t.Fatalf("link: %v", err)
			}
			syncModelDir(t, m, root)

			f, err := m.OpenFile(alias, os.O_WRONLY, 0)
			if err != nil {
				t.Fatalf("open alias: %v", err)
			}
			if _, err := f.WriteAt([]byte("bbbb"), 0); err != nil {
				t.Fatalf("overwrite: %v", err)
			}
			if synced {
				if err := f.Sync(); err != nil {
					t.Fatalf("sync: %v", err)
				}
			}
			if err := f.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}
			m.crash()

			want := "aaaa"
			if synced {
				want = "bbbb"
			}
			for _, path := range []string{original, alias} {
				if got := modelRead(t, path); got != want {
					t.Fatalf("%s after the cut = %q, want %q", path, got, want)
				}
			}
		})
	}
}

// TestCrashMatrix_CrossDirectoryRenameWithNewAncestors pins the rename case:
// a file moved into a directory chain that was created but never synced is
// back at its durable name after the cut, and the chain is gone.
func TestCrashMatrix_CrossDirectoryRenameWithNewAncestors(t *testing.T) {
	root, m := modelRoot(t)
	if err := m.Mkdir(root, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	old := filepath.Join(root, "old")
	if err := m.Mkdir(old, 0o700); err != nil {
		t.Fatalf("mkdir old: %v", err)
	}
	syncModelDir(t, m, filepath.Dir(root))
	syncModelDir(t, m, root)
	syncModelDir(t, m, old)
	source := filepath.Join(old, "f")
	modelWrite(t, m, source, "payload", true)
	syncModelDir(t, m, old)

	deep := filepath.Join(root, "new", "deep")
	if err := m.Mkdir(filepath.Join(root, "new"), 0o700); err != nil {
		t.Fatalf("mkdir new: %v", err)
	}
	if err := m.Mkdir(deep, 0o700); err != nil {
		t.Fatalf("mkdir deep: %v", err)
	}
	if err := m.Rename(source, filepath.Join(deep, "f")); err != nil {
		t.Fatalf("rename: %v", err)
	}
	m.crash()

	if got := modelRead(t, source); got != "payload" {
		t.Fatalf("durable name after the cut = %q", got)
	}
	modelGone(t, filepath.Join(root, "new"))
}

// TestCrashMatrix_ForeignFrameSurvivesThenSecondCut pins the takeover case:
// a complete frame another holder wrote without syncing survives one cut,
// the next open must make it durable, and a second cut that loses every
// unpromoted byte must still find it.
func TestCrashMatrix_ForeignFrameSurvivesThenSecondCut(t *testing.T) {
	if !platformSupported() {
		t.Skip("repository locking unavailable")
	}
	env := newMatrixEnv(t, true)
	s := env.createRepo(t)
	frame := frames(t, firstNode(t, s))
	requireOK(t, s.withProject(t.Context(), func() error {
		n, err := s.logFile.WriteAt(frame, 0)
		if n != len(frame) {
			t.Fatalf("wrote %d of %d bytes", n, len(frame))
		}
		return err
	}))
	requireOK(t, s.Close())
	before := snapshotFDs(t, env.set)
	endIncarnation(t, env.set, before)

	after, err := Open(t.Context(), env.repo, withFS(env.set))
	requireOK(t, err)
	if _, err := after.Node(t.Context(), 1); err != nil {
		t.Fatalf("the surviving foreign frame was not adopted: %v", err)
	}
	requireOK(t, after.Close())

	for _, m := range env.set.models {
		m.survive = false
	}
	second := snapshotFDs(t, env.set)
	endIncarnation(t, env.set, second)

	reopened := reopenAfterCut(t, env)
	if reopened == nil {
		t.Fatal("the repository stopped being initialized")
	}
	defer func() { _ = reopened.Close() }()
	assertInvariants(t, reopened)
	if _, err := reopened.Node(t.Context(), 1); err != nil {
		t.Fatalf("the takeover did not make the foreign frame durable: %v", err)
	}
	if got := logBytes(t, reopened); !bytes.Equal(got, frame) {
		t.Fatalf("log after the second cut = %d bytes, want the %d-byte frame", len(got), len(frame))
	}
}

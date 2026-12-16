package fileversion

import (
	"encoding/json"
	"testing"
)

func (e *matrixEnv) buildDeleteGraph(t *testing.T, s *Store) {
	t.Helper()
	p := e.commit(t, s, "op:matrix-p", NodeRequest{
		NewLine: "main", Changes: []Change{blobChange("a.txt", "P", 0o644)},
	})
	m := e.commit(t, s, "op:matrix-m", NodeRequest{
		Line: p.Line, Parent: p.ID, Changes: []Change{blobChange("a.txt", "M", 0o644)},
	})
	q := e.commit(t, s, "op:matrix-q", NodeRequest{
		Line: p.Line, Parent: m.ID, Changes: []Change{blobChange("a.txt", "Q", 0o644)},
	})
	r := e.commit(t, s, "op:matrix-r", NodeRequest{
		NewLine: "branch", Parent: m.ID, Changes: []Change{blobChange("a.txt", "R", 0o644)},
		Origin: Origin{From: p.ID, Paths: []string{"a.txt"}},
	})
	e.nodes = []NodeResult{p, m, q, r}
}

func TestCrashMatrix_Describe(t *testing.T) {
	runCrashMatrix(t, matrixOp{
		name: "Describe",
		setup: func(t *testing.T, env *matrixEnv) (*Store, repoState) {
			s := env.createRepo(t)
			env.base = env.commit(t, s, "op:matrix-base", NodeRequest{
				NewLine: "main", Changes: []Change{blobChange("a.txt", "base", 0o644)},
			})
			return s, captureState(t, s)
		},
		run: func(t *testing.T, env *matrixEnv, s *Store) *Store {
			if err := s.Describe(t.Context(), "op:matrix-describe", env.base.ID, ByUser, "described"); err != nil {
				t.Fatalf("describe: %v", err)
			}
			return s
		},
	})
}

func TestCrashMatrix_RenameLine(t *testing.T) {
	runCrashMatrix(t, matrixOp{
		name: "RenameLine",
		setup: func(t *testing.T, env *matrixEnv) (*Store, repoState) {
			s := env.createRepo(t)
			env.base = env.commit(t, s, "op:matrix-base", NodeRequest{
				NewLine: "main", Changes: []Change{blobChange("a.txt", "base", 0o644)},
			})
			return s, captureState(t, s)
		},
		run: func(t *testing.T, env *matrixEnv, s *Store) *Store {
			if err := s.RenameLine(t.Context(), "op:matrix-rename", env.base.Line, "renamed"); err != nil {
				t.Fatalf("rename line: %v", err)
			}
			return s
		},
	})
}

func TestCrashMatrix_Delete(t *testing.T) {
	runCrashMatrix(t, matrixOp{
		name: "Delete then Sweep",
		setup: func(t *testing.T, env *matrixEnv) (*Store, repoState) {
			s := env.createRepo(t)
			env.buildDeleteGraph(t, s)
			env.beforeBytes = freshObjectBytes(t, env.repo)
			return s, captureState(t, s)
		},
		run: func(t *testing.T, env *matrixEnv, s *Store) *Store {
			if _, err := s.Delete(t.Context(), "op:matrix-delete", DeleteRequest{Nodes: []NodeID{env.nodes[1].ID}}); err != nil {
				t.Fatalf("delete: %v", err)
			}
			if _, err := s.Sweep(t.Context()); err != nil {
				t.Fatalf("sweep: %v", err)
			}
			return s
		},
	})
}

func TestCrashMatrix_Sweep(t *testing.T) {
	runCrashMatrix(t, matrixOp{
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
	})
}

func TestCrashMatrix_OpenRepair(t *testing.T) {
	runCrashMatrix(t, matrixOp{
		name: "open-time takeover",
		setup: func(t *testing.T, env *matrixEnv) (*Store, repoState) {
			s := env.createRepo(t)
			env.buildDeleteGraph(t, s)
			old := captureState(t, s)
			ask, err := encodeCanonical(describeAsk{Node: env.nodes[0].ID, By: "user", Text: "foreign revision"})
			requireOK(t, err)
			prepared, err := prepareRecord(record{
				Seq: s.idx.seq + 1, Fmt: logFormat, Op: "op:matrix-foreign", Step: stepCommit,
				Kind: kindDescribe, Ask: ask, Out: json.RawMessage("null"),
			})
			requireOK(t, err)
			requireOK(t, s.withProject(t.Context(), func() error {
				_, err := s.logFile.WriteAt(prepared.frame, s.logEnd)
				return err
			}))
			if err := s.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}
			return nil, old
		},
		run: func(t *testing.T, env *matrixEnv, _ *Store) *Store {
			s, err := Open(t.Context(), env.repo, withFS(env.set))
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			return s
		},
	})
}

// TestCrashMatrix_PartialPublishUsageEqualsTraversal pins the partial

// publication case: the first object of a commit is published and its

// directory synced, the node record never lands, and after the cut the

// history is the complete old state while the usage is the fresh traversal

// including the orphan.

// TestCrashMatrix_PartialSweepConvergesAfterResweep pins the partial sweep

// case: the cut lands after the first shard directory was synced, so only

// part of the garbage is gone; the live content reads back and one more

// sweep reclaims the rest.

// TestCrashMatrix_HardLinkAliasEqualLengthOverwrite pins the alias case: an

// unpromoted overwrite of the same length through one of two names of one

// inode is undone for both names, and a promoted one reaches both.

// TestCrashMatrix_CrossDirectoryRenameWithNewAncestors pins the rename case:

// a file moved into a directory chain that was created but never synced is

// back at its durable name after the cut, and the chain is gone.

// TestCrashMatrix_ForeignFrameSurvivesThenSecondCut pins the takeover case:

// a complete frame another holder wrote without syncing survives one cut,

// the next open must make it durable, and a second cut that loses every

// unpromoted byte must still find it.

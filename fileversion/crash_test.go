package fileversion

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
)

// The sync-point table. Each row is one durable step of the storage core
// that a power cut can lose, the mutation that removes it, and the named test
// that must turn red when it is removed.
//
//	| # | sync point                                        | mutation                                   | red test                                           |
//	|---|---------------------------------------------------|--------------------------------------------|----------------------------------------------------|
//	| 1 | shard directory Sync after publishing an object   | A: drop the shard from syncObjectShard     | TestCrashMatrix_CommitNode                         |
//	| 2 | parent chain Sync of a newly created shard        | drop objects/ and root from the chain      | TestCrashMatrix_CommitNode                         |
//	| 3 | takeover log Sync                                 | B: drop s.logFile.Sync in resync           | TestCrashMatrix_OpenRepair                         |
//	| 4 | takeover re-sync of objects and shard directories | drop the whole resync call in takeover     | TestCrashMatrix_ForeignFrameSurvivesThenSecondCut  |
//	| 5 | origin traversal of the reachability mark         | drop the Origin.From roots in referenced   | TestMark_NamedAndOriginAreRoots                    |
//	| 6 | tombstone skipping in the delete fold             | C: skip one successor's parent re-link     | TestCrashMatrix_Delete                             |
//	| 7 | shard Sync after publishing a directory object    | D: sync the shard only for blob objects    | TestCrashMatrix_CommitNode                         |
//
// A model that only truncated to the last synced length would keep rows 1, 2
// and 7 green: the object file would still be there, only its name would be
// gone.

type matrixEnv struct {
	t           *testing.T
	repo        string
	ws          string
	set         *modelFSSet
	base        NodeResult
	nodes       []NodeResult
	beforeBytes int64
}

func newMatrixEnv(t *testing.T, survive bool) *matrixEnv {
	t.Helper()
	base := t.TempDir()
	env := &matrixEnv{
		t:    t,
		repo: filepath.Join(base, "repofs", "repo"),
		ws:   filepath.Join(base, "wsfs", "ws"),
	}
	env.set = newModelFSSet(t, env.repo, env.ws)
	for _, m := range env.set.models {
		m.survive = survive
	}
	return env
}

func (e *matrixEnv) createRepo(t *testing.T) *Store {
	t.Helper()
	s, err := Create(t.Context(), e.repo, withFS(e.set))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return s
}

func (e *matrixEnv) initWorkspace(t *testing.T) {
	t.Helper()
	if err := e.set.Mkdir(e.ws, 0o700); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	syncModelDir(t, e.set.models[1], filepath.Dir(e.ws))
	syncModelDir(t, e.set.models[1], e.ws)
}

func (e *matrixEnv) writeSource(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(e.ws, name)
	modelWrite(t, e.set.models[1], path, content, true)
	syncModelDir(t, e.set.models[1], e.ws)
	return path
}

func (e *matrixEnv) commit(t *testing.T, s *Store, op string, r NodeRequest) NodeResult {
	t.Helper()
	result, err := s.CommitNode(t.Context(), op, r)
	if err != nil {
		t.Fatalf("commit %s: %v", op, err)
	}
	return result
}

func reopenAfterCut(t *testing.T, env *matrixEnv) *Store {
	t.Helper()
	set := newModelFSSet(t, env.repo, env.ws)
	s, err := Open(t.Context(), env.repo, withFS(set))
	if err != nil {
		if errors.Is(err, ErrNotInitialized) {
			return nil
		}
		t.Fatalf("reopen after the cut: %v", err)
	}
	return s
}

// matrixOp is one operation of the crash matrix: setup builds the state the
// cut starts from, run performs the operation under test.
type matrixOp struct {
	name  string
	setup func(t *testing.T, env *matrixEnv) (*Store, repoState)
	run   func(t *testing.T, env *matrixEnv, s *Store) *Store
}

// runCrashMatrix cuts one operation after every one of its durable actions,
// in both cut modes, and checks the six invariants plus the two assertion
// classes after each reopen.
func runCrashMatrix(t *testing.T, op matrixOp) {
	t.Helper()
	if !platformSupported() {
		t.Skip("repository locking unavailable")
	}
	ref := newMatrixEnv(t, false)
	handle, _ := op.setup(t, ref)
	ref.set.events.reset()
	live := op.run(t, ref, handle)
	total := ref.set.events.total()
	want := captureState(t, live)
	if total == 0 {
		t.Fatalf("%s performed no durable action", op.name)
	}
	if live != nil {
		_ = live.Close()
	}
	if handle != nil && handle != live {
		_ = handle.Close()
	}

	for k := 1; k <= total; k++ {
		for _, survive := range []bool{false, true} {
			t.Run(fmt.Sprintf("k=%d/survive=%t", k, survive), func(t *testing.T) {
				env := newMatrixEnv(t, survive)
				before := snapshotFDs(t, env.set)
				handle, old := op.setup(t, env)
				env.set.events.reset()
				if !runModelCut(t, env.set, before, k, func() { op.run(t, env, handle) }) {
					t.Fatalf("the cut after durable action %d of %d never fired", k, total)
				}
				reopened := reopenAfterCut(t, env)
				if reopened == nil {
					if old.initialized {
						t.Fatalf("an initialized repository stopped being one after the cut at k=%d", k)
					}
					return
				}
				defer func() { _ = reopened.Close() }()
				assertInvariants(t, reopened)
				if got := captureState(t, reopened); got != old && got != want {
					t.Fatalf("class 甲: state after the cut at k=%d is neither the old nor the new state\n got %+v\n old %+v\n new %+v", k, got, old, want)
				}
				assertNoStageTemps(t, reopened)
				assertUsageMatchesTraversal(t, reopened)
				assertSweepConverges(t, reopened)
			})
		}
	}

	t.Run("acknowledged", func(t *testing.T) {
		env := newMatrixEnv(t, false)
		before := snapshotFDs(t, env.set)
		handle, _ := op.setup(t, env)
		env.set.events.reset()
		op.run(t, env, handle)
		endIncarnation(t, env.set, before)
		reopened := reopenAfterCut(t, env)
		if reopened == nil {
			t.Fatalf("the acknowledged %s did not survive a power cut", op.name)
		}
		defer func() { _ = reopened.Close() }()
		assertInvariants(t, reopened)
		if got := captureState(t, reopened); got != want {
			t.Fatalf("class 甲: the acknowledged state changed\n got %+v\nwant %+v", got, want)
		}
		assertUsageMatchesTraversal(t, reopened)
	})
}

func TestCrashMatrix_Create(t *testing.T) {
	runCrashMatrix(t, matrixOp{
		name: "Create",
		setup: func(t *testing.T, env *matrixEnv) (*Store, repoState) {
			return nil, repoState{}
		},
		run: func(t *testing.T, env *matrixEnv, _ *Store) *Store {
			return env.createRepo(t)
		},
	})
}

func TestCrashMatrix_CommitNode(t *testing.T) {
	runCrashMatrix(t, matrixOp{
		name: "CommitNode",
		setup: func(t *testing.T, env *matrixEnv) (*Store, repoState) {
			s := env.createRepo(t)
			env.initWorkspace(t)
			base := env.commit(t, s, "op:matrix-base", NodeRequest{
				NewLine: "main", Changes: []Change{blobChange("base.txt", "base", 0o644)},
			})
			env.base = base
			env.writeSource(t, "one.txt", "first payload")
			env.writeSource(t, "two.txt", "second payload")
			return s, captureState(t, s)
		},
		run: func(t *testing.T, env *matrixEnv, s *Store) *Store {
			env.commit(t, s, "op:matrix-commit", NodeRequest{
				Line: env.base.Line, Parent: env.base.ID,
				Changes: []Change{
					{Path: "dir/one.txt", Src: Source{Path: filepath.Join(env.ws, "one.txt")}, Hash: contentHash([]byte("first payload")), Mode: 0o644},
					{Path: "two.txt", Src: Source{Path: filepath.Join(env.ws, "two.txt")}, Hash: contentHash([]byte("second payload")), Mode: 0o644},
				},
			})
			return s
		},
	})
}

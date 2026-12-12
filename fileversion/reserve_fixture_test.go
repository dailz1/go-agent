package fileversion

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The reservation tests: the capacity an operation needs is allocated
// before it writes, the budget of the project is not spent twice, and the
// space goes back only after a durable terminal state.

const reserveQuota = 64 << 10

// reserveEnv is a repository on its own filesystem and an arena for every
// class on a filesystem of its own.
type reserveEnv struct {
	store   *Store
	set     *modelFSSet
	plan    CapacityPlan
	manager *CapacityManager
	fixture *operationFixture
}

// newReserveEnv builds the repository, the arenas and the records of a
// capture that may ask for capacity.
func newReserveEnv(t *testing.T) *reserveEnv {
	t.Helper()
	base := t.TempDir()
	repo := filepath.Join(base, "repofs", "repo")
	workspace := filepath.Join(base, "wsfs", "ws")
	stage := filepath.Join(base, "stagefs", "stage")
	recovery := filepath.Join(base, "recfs", "recovery")
	repoArena := filepath.Join(base, "repofs", "arena")
	set := newModelFSSet(t, repo, workspace, stage, recovery)
	for _, dir := range []string{repo, workspace, stage, recovery, repoArena} {
		if err := set.Mkdir(dir, 0o700); err != nil {
			t.Fatalf("model: mkdir %s: %v", dir, err)
		}
	}
	store, err := Create(t.Context(), repo, withFS(set), WithQuota(reserveQuota))
	requireOK(t, err)
	t.Cleanup(func() { _ = store.Close() })
	env := &reserveEnv{store: store, set: set}
	env.plan = CapacityPlan{
		Repository: env.arena(t, repoArena, "arena-repo", 1<<20),
		Workspace:  env.arena(t, workspace, "arena-ws", 128<<10),
		Stage:      env.arena(t, stage, "arena-stage", 128<<10),
		Recovery:   env.arena(t, recovery, "arena-rec", 128<<10),
	}
	env.manager = NewCapacityManager(env.plan)
	f := &operationFixture{store: store, root: repo, copyID: "copy-1", obligation: "ob-1"}
	f.first = commitNode(t, store, "op:node-1", NodeRequest{
		NewLine: "main", Changes: []Change{blobChange("a.txt", "one", 0o644)},
	})
	f.second = commitNode(t, store, "op:node-2", NodeRequest{
		Line: f.first.Line, Parent: f.first.ID, Changes: []Change{blobChange("a.txt", "two", 0o644)},
	})
	f.treeFirst = nodeTreeHash(t, store, f.first.ID)
	f.treeSecond = nodeTreeHash(t, store, f.second.ID)
	f.openProject(t)
	f.registerCopy(t)
	f.bindCopy(t)
	f.openObligation(t)
	env.fixture = f
	return env
}

// arena declares an arena of the environment and names the filesystem it
// sits on the way the host names it.
func (e *reserveEnv) arena(t *testing.T, root, id string, capacity int64) CapacityArena {
	t.Helper()
	info, err := os.Stat(root)
	requireOK(t, err)
	identity, ok := devInoOf(info)
	if !ok {
		t.Fatalf("the arena %s has no identity", root)
	}
	return CapacityArena{
		FsID: fmt.Sprintf("dev:%d", identity.Dev), Root: root, ArenaID: id,
		Enforce: true, Protect: true, Capacity: capacity, MaxInodes: 256,
	}
}

// reserveAsk is the ask of a reservation of the workspace, the stage and
// the recovery space.
func (e *reserveEnv) reserveAsk() ReserveAsk {
	f := e.fixture
	return ReserveAsk{
		Project:    operationProject,
		OwnerOp:    "op:obligation",
		Obligation: &f.obligation,
		Copy:       f.copyState(),
		Limits: CaptureLimits{
			MaxPaths: 10, MaxWrites: 10, MaxFileBytes: 1024,
			MaxStageBytes: 4096, MaxPublishedBytes: 4096, MaxRecoveryBytes: 4096,
		},
		Allocations: []Allocation{
			{ReservationID: "res-ws", FsID: e.plan.Workspace.FsID, Class: "workspace",
				ArenaID: e.plan.Workspace.ArenaID, AllocatedBytes: 4096, AllocatedInodes: 4},
			{ReservationID: "res-stage", FsID: e.plan.Stage.FsID, Class: "stage",
				ArenaID: e.plan.Stage.ArenaID, AllocatedBytes: 4096, AllocatedInodes: 4},
			{ReservationID: "res-rec", FsID: e.plan.Recovery.FsID, Class: "recovery",
				ArenaID: e.plan.Recovery.ArenaID, AllocatedBytes: 4096, AllocatedInodes: 4},
		},
	}
}

// preparedAsk is the ask of a preparation that holds the given
// reservations.
func (e *reserveEnv) preparedAsk(ids []string) *PreparedAsk {
	ask := e.fixture.preparedAsk()
	ask.ReservationIDs = ids
	return ask
}

// placeholder returns the path of the placeholder of a reservation.
func (e *reserveEnv) placeholder(class, id string) string {
	arena, _ := e.plan.arenaOf(class)
	return filepath.Join(arena.Root, class, id+".reserve")
}

// modelOf returns the modeled filesystem that holds a path.
func (e *reserveEnv) modelOf(t *testing.T, path string) *modelFS {
	t.Helper()
	abs, err := filepath.Abs(path)
	requireOK(t, err)
	for _, m := range e.set.models {
		if strings.HasPrefix(abs, m.real+string(filepath.Separator)) {
			return m
		}
	}
	t.Fatalf("no modeled filesystem holds %s", path)
	return nil
}

// fill consumes the modeled capacity of a filesystem with one file.
func fillModel(t *testing.T, m *modelFS, dir string, bytes int64) {
	t.Helper()
	f, err := m.OpenFile(filepath.Join(dir, "fill"), os.O_CREATE|os.O_WRONLY, 0o600)
	requireOK(t, err)
	defer f.Close()
	requireOK(t, m.Fallocate(f, 0, bytes))
}

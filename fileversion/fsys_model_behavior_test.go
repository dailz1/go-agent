package fileversion

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func modelRoot(t *testing.T) (string, *modelFS) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "repo")
	return root, newModelFS(t, root)
}

func modelWrite(t *testing.T, m *modelFS, path, content string, sync bool) {
	t.Helper()
	f, err := m.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	if _, err := f.WriteAt([]byte(content), 0); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if sync {
		if err := f.Sync(); err != nil {
			t.Fatalf("sync %s: %v", path, err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close %s: %v", path, err)
	}
}

func modelRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func modelGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s survived the crash: %v", path, err)
	}
}

// TestModel_UnsyncedTailIsLost pins the byte rule: a write that never
// reached a file Sync is gone after a power cut, and the file is back at its
// durable content rather than merely at its durable length.
func TestModel_UnsyncedTailIsLost(t *testing.T) {
	root, m := modelRoot(t)
	if err := m.Mkdir(root, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	syncModelDir(t, m, filepath.Dir(root))
	syncModelDir(t, m, root)
	path := filepath.Join(root, "log")
	modelWrite(t, m, path, "durable", true)
	syncModelDir(t, m, root)

	modelWrite(t, m, filepath.Join(root, "other"), "x", true)
	f, err := m.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if _, err := f.WriteAt([]byte("durable-and-more"), 0); err != nil {
		t.Fatalf("overwrite: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	m.crash()

	if got := modelRead(t, path); got != "durable" {
		t.Fatalf("content after the cut = %q, want the durable %q", got, "durable")
	}
}

// TestModel_UnsyncedEntryVanishes pins the entry rule: a name that never
// reached a directory Sync is not on the disk after a power cut.
func TestModel_UnsyncedEntryVanishes(t *testing.T) {
	root, m := modelRoot(t)
	if err := m.Mkdir(root, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	syncModelDir(t, m, filepath.Dir(root))
	syncModelDir(t, m, root)
	modelWrite(t, m, filepath.Join(root, "kept"), "kept", true)
	syncModelDir(t, m, root)

	modelWrite(t, m, filepath.Join(root, "lost"), "lost", true)
	m.crash()

	if got := modelRead(t, filepath.Join(root, "kept")); got != "kept" {
		t.Fatalf("durable name content = %q", got)
	}
	modelGone(t, filepath.Join(root, "lost"))
}

// TestModel_SyncedStateSurvives is the control: what the model promoted is
// exactly what the disk holds after a cut, bytes and names alike.
func TestModel_SyncedStateSurvives(t *testing.T) {
	root, m := modelRoot(t)
	if err := m.Mkdir(root, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	dir := filepath.Join(root, "objects")
	if err := m.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir objects: %v", err)
	}
	syncModelDir(t, m, filepath.Dir(root))
	syncModelDir(t, m, root)
	syncModelDir(t, m, dir)
	modelWrite(t, m, filepath.Join(dir, "a"), "alpha", true)
	syncModelDir(t, m, dir)

	m.crash()

	if got := modelRead(t, filepath.Join(dir, "a")); got != "alpha" {
		t.Fatalf("synced content = %q, want %q", got, "alpha")
	}
}

// TestModel_RemovedNameComesBackWithoutDirSync pins the trash rule: an
// unpromoted removal is undone by the cut, a promoted one is not.
func TestModel_RemovedNameComesBackWithoutDirSync(t *testing.T) {
	for _, synced := range []bool{false, true} {
		t.Run(map[bool]string{false: "unsynced", true: "synced"}[synced], func(t *testing.T) {
			root, m := modelRoot(t)
			if err := m.Mkdir(root, 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			syncModelDir(t, m, filepath.Dir(root))
			syncModelDir(t, m, root)
			path := filepath.Join(root, "a")
			modelWrite(t, m, path, "kept", true)
			syncModelDir(t, m, root)

			if err := m.Remove(path); err != nil {
				t.Fatalf("remove: %v", err)
			}
			if synced {
				syncModelDir(t, m, root)
			}
			m.crash()

			if synced {
				modelGone(t, path)
				return
			}
			if got := modelRead(t, path); got != "kept" {
				t.Fatalf("restored content = %q, want %q", got, "kept")
			}
		})
	}
}

// TestModel_SurviveKeepsUnpromotedState pins the other half of the contract:
// a cut whose page cache had already reached the disk loses nothing, so the
// assertions above cannot rely on unacknowledged writes being gone.
func TestModel_SurviveKeepsUnpromotedState(t *testing.T) {
	root, m := modelRoot(t)
	m.survive = true
	if err := m.Mkdir(root, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	syncModelDir(t, m, filepath.Dir(root))
	syncModelDir(t, m, root)
	modelWrite(t, m, filepath.Join(root, "a"), "unpromoted", false)

	m.crash()

	if got := modelRead(t, filepath.Join(root, "a")); got != "unpromoted" {
		t.Fatalf("content after the surviving cut = %q", got)
	}
}

// TestModel_DistinctFilesystemsPromoteIndependently pins the separation: a
// sync on the workspace filesystem promotes nothing on the repository's.
func TestModel_DistinctFilesystemsPromoteIndependently(t *testing.T) {
	base := t.TempDir()
	repo, ws := filepath.Join(base, "repofs", "repo"), filepath.Join(base, "wsfs", "ws")
	set := newModelFSSet(t, repo, ws)
	for _, dir := range []string{repo, ws} {
		if err := set.Mkdir(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	syncModelDir(t, set.models[0], filepath.Dir(repo))
	syncModelDir(t, set.models[0], repo)
	syncModelDir(t, set.models[1], filepath.Dir(ws))
	syncModelDir(t, set.models[1], ws)

	modelWrite(t, set.models[0], filepath.Join(repo, "repo-only"), "r", true)
	modelWrite(t, set.models[1], filepath.Join(ws, "ws-only"), "w", true)
	syncModelDir(t, set.models[1], ws)
	set.crash()

	if got := modelRead(t, filepath.Join(ws, "ws-only")); got != "w" {
		t.Fatalf("workspace content = %q", got)
	}
	modelGone(t, filepath.Join(repo, "repo-only"))
}

// TestModel_CutDiscardsHandles pins the handle rule: after a cut nothing the
// dead incarnation still holds may reach the disk.
func TestModel_CutDiscardsHandles(t *testing.T) {
	root, m := modelRoot(t)
	if err := m.Mkdir(root, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	syncModelDir(t, m, filepath.Dir(root))
	syncModelDir(t, m, root)
	path := filepath.Join(root, "a")
	modelWrite(t, m, path, "durable", true)
	syncModelDir(t, m, root)

	f, err := m.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	m.crash()

	if _, err := f.WriteAt([]byte("zombie"), 0); !errors.Is(err, errModelDead) {
		t.Fatalf("write through a discarded handle = %v, want %v", err, errModelDead)
	}
	if err := f.Sync(); !errors.Is(err, errModelDead) {
		t.Fatalf("sync through a discarded handle = %v, want %v", err, errModelDead)
	}
	if got := modelRead(t, path); got != "durable" {
		t.Fatalf("content after the discarded write = %q", got)
	}
}

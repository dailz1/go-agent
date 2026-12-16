package fileversion

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// syncModelDir is the shared sync step of the crash scenarios: open one
// directory through the model and promote its durable entries.
func syncModelDir(t *testing.T, m *modelFS, dir string) {
	t.Helper()
	dh, err := m.OpenDir(dir)
	if err != nil {
		t.Fatalf("open %s: %v", dir, err)
	}
	if err := dh.Sync(); err != nil {
		t.Fatalf("sync %s: %v", dir, err)
	}
	if err := dh.Close(); err != nil {
		t.Fatalf("close %s: %v", dir, err)
	}
}

// writeModelFile creates one file through the model, writes its content,
// syncs and closes it.
func writeModelFile(t *testing.T, m *modelFS, path, content string) {
	t.Helper()
	f, err := m.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	if _, err := f.WriteAt([]byte(content), 0); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := f.Sync(); err != nil {
		t.Fatalf("sync %s: %v", path, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close %s: %v", path, err)
	}
}

// TestModelRootEntryRequiresParentSync pins the model's root rule: a
// repository root whose own parent entry was never synced is volatile and
// disappears in the crash, so the Create acknowledgment test can detect a
// missing parent-directory sync.
func TestModelRootEntryRequiresParentSync(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	m := newModelFS(t, repo)
	if err := m.Mkdir(repo, 0o700); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	syncModelDir(t, m, repo)

	m.crash()
	if _, err := os.Stat(repo); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unsynced root entry survived the crash: %v", err)
	}
}

// TestModelRootEntrySurvivesParentSync is the control for the root rule:
// syncing the parent entry makes the root itself durable.
func TestModelRootEntrySurvivesParentSync(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	m := newModelFS(t, repo)
	if err := m.Mkdir(repo, 0o700); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	syncModelDir(t, m, filepath.Dir(repo))
	syncModelDir(t, m, repo)

	m.crash()
	if _, err := os.Stat(repo); err != nil {
		t.Fatalf("synced root entry lost by the crash: %v", err)
	}
}

// TestModelSyncedDirectoryRenameKeepsChildren pins directory identity: a
// fully synced rename must carry the directory's durable state to the new
// name, so its children survive the crash under the new path.
func TestModelSyncedDirectoryRenameKeepsChildren(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	m := newModelFS(t, repo)
	if err := m.Mkdir(repo, 0o700); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	syncModelDir(t, m, filepath.Dir(repo))
	syncModelDir(t, m, repo)

	oldDir := filepath.Join(repo, "old")
	newDir := filepath.Join(repo, "new")
	if err := m.Mkdir(oldDir, 0o700); err != nil {
		t.Fatalf("mkdir old: %v", err)
	}
	syncModelDir(t, m, repo)

	writeModelFile(t, m, filepath.Join(oldDir, "a"), "hello")
	syncModelDir(t, m, oldDir)

	if err := m.Rename(oldDir, newDir); err != nil {
		t.Fatalf("rename: %v", err)
	}
	syncModelDir(t, m, repo)
	m.crash()

	data, err := os.ReadFile(filepath.Join(newDir, "a"))
	if err != nil {
		t.Fatalf("synced rename lost the durable child: %v", err)
	}
	if string(data) != "hello" {
		t.Fatalf("restored content: got %q, want %q", data, "hello")
	}
	if _, err := os.Stat(oldDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("old name survived the synced rename and crash: %v", err)
	}
}

// TestModelRenameOldNameReuseIndependentHandles pins handle identity: a
// directory handle stays bound to the directory it opened, so syncing it
// after a rename promotes the moved directory's state at its new name,
// while a new directory that reused the old name is an independent one
// whose unsynced contents are discarded.
func TestModelRenameOldNameReuseIndependentHandles(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	m := newModelFS(t, repo)
	if err := m.Mkdir(repo, 0o700); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	syncModelDir(t, m, filepath.Dir(repo))
	syncModelDir(t, m, repo)

	oldDir := filepath.Join(repo, "old")
	newDir := filepath.Join(repo, "new")
	if err := m.Mkdir(oldDir, 0o700); err != nil {
		t.Fatalf("mkdir old: %v", err)
	}
	syncModelDir(t, m, repo)

	writeModelFile(t, m, filepath.Join(oldDir, "a"), "a")
	syncModelDir(t, m, oldDir)

	hOld, err := m.OpenDir(oldDir)
	if err != nil {
		t.Fatalf("open old handle: %v", err)
	}

	if err := m.Rename(oldDir, newDir); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if err := m.Mkdir(oldDir, 0o700); err != nil {
		t.Fatalf("mkdir reused old name: %v", err)
	}
	syncModelDir(t, m, repo)

	writeModelFile(t, m, filepath.Join(newDir, "b"), "b")
	writeModelFile(t, m, filepath.Join(oldDir, "c"), "c")
	if err := hOld.Sync(); err != nil {
		t.Fatalf("sync original handle: %v", err)
	}
	if err := hOld.Close(); err != nil {
		t.Fatalf("close original handle: %v", err)
	}

	m.crash()

	for name, want := range map[string]string{"a": "a", "b": "b"} {
		data, err := os.ReadFile(filepath.Join(newDir, name))
		if err != nil {
			t.Fatalf("moved directory lost child %s: %v", name, err)
		}
		if string(data) != want {
			t.Fatalf("child %s content: got %q, want %q", name, data, want)
		}
	}
	if _, err := os.Stat(oldDir); err != nil {
		t.Fatalf("reused old-name directory lost: %v", err)
	}
	if _, err := os.Stat(filepath.Join(oldDir, "c")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unsynced content of the reused old name survived: %v", err)
	}
}

// TestCreate_AcknowledgedSurvivesCut pins the acknowledgment contract:
// once Create returns, a power cut before the next operation must still
// leave a repository that opens with the exact state Create acknowledged.
func TestCreate_AcknowledgedSurvivesCut(t *testing.T) {
	root := filepath.Join(t.TempDir(), "repo")
	m := newModelFS(t, root)
	s, err := Create(context.Background(), root, withFS(m))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	before := s.info
	m.crash()
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	after, err := Open(context.Background(), root, withFS(newModelFS(t, root)))
	if err != nil {
		t.Fatalf("open after acknowledged create and crash: %v", err)
	}
	defer after.Close()
	if after.info != before {
		t.Fatalf("repository state changed across the crash: before %+v, after %+v", before, after.info)
	}
}

// TestCreate_DirectoryCut pins the smallest directory-sync crash verdict:
// a cut after the directories exist but before their sync is allowed to
// leave either nothing (Open reports ErrNotInitialized) or a repository
// that is usable as-is; anything else is a bug in the sync ordering.
func TestCreate_DirectoryCut(t *testing.T) {
	root := filepath.Join(t.TempDir(), "repo")
	m := newModelFS(t, root)
	m.cutBeforeDirSync = true
	if _, err := Create(context.Background(), root, withFS(m)); err == nil {
		t.Fatal("create must fail when the first directory sync is cut")
	}

	s, err := Open(context.Background(), root, withFS(newModelFS(t, root)))
	if errors.Is(err, ErrNotInitialized) {
		return
	}
	if err != nil {
		t.Fatalf("open after directory cut: %v", err)
	}
	defer s.Close()
	if s.info.fmt != metaFormat || s.info.id == "" {
		t.Fatalf("recovered repository is not a valid initialized store: %+v", s.info)
	}
}

// TestRenameWithoutDirSyncKeepsDurableName pins the recovery rule for an
// unsynced rename: the durable directory entry keeps the old name with its
// durable bytes, and the unpromoted new name is discarded by the crash.
func TestRenameWithoutDirSyncKeepsDurableName(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	m := newModelFS(t, repo)
	if err := m.Mkdir(repo, 0o700); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	syncModelDir(t, m, filepath.Dir(repo))

	dir := filepath.Join(repo, "d")
	if err := m.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir d: %v", err)
	}
	syncModelDir(t, m, repo)

	aPath := filepath.Join(dir, "a")
	bPath := filepath.Join(dir, "b")
	writeModelFile(t, m, aPath, "hello")
	syncModelDir(t, m, dir)

	if err := m.Rename(aPath, bPath); err != nil {
		t.Fatalf("rename: %v", err)
	}
	m.crash()

	data, err := os.ReadFile(aPath)
	if err != nil {
		t.Fatalf("durable name a lost by the crash: %v", err)
	}
	if string(data) != "hello" {
		t.Fatalf("restored content: got %q, want %q", data, "hello")
	}
	if _, err := os.Stat(bPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unsynced name b survived the crash: %v", err)
	}
}

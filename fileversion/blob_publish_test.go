package fileversion

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

type objectProbeFS struct {
	fsys
	trace     []string
	syncError error
	readPath  string
	rename    func(string, string) error
}

type objectProbeFile struct {
	file
	probe     *objectProbeFS
	path      string
	readBytes int
}

func (f objectProbeFile) Sync() error {
	f.probe.trace = append(f.probe.trace, "sync:"+f.path)
	if f.probe.syncError != nil {
		return f.probe.syncError
	}
	return f.file.Sync()
}

func (f *objectProbeFile) Read(p []byte) (int, error) {
	if f.path == f.probe.readPath && f.readBytes >= 22 {
		return 0, syscall.EIO
	}
	n, err := f.file.Read(p)
	f.readBytes += n
	return n, err
}

func (f *objectProbeFS) OpenFile(path string, flags int, mode os.FileMode) (file, error) {
	fd, err := f.fsys.OpenFile(path, flags, mode)
	if err != nil {
		return nil, err
	}
	return &objectProbeFile{file: fd, probe: f, path: path}, nil
}

func (f *objectProbeFS) OpenDir(path string) (file, error) {
	fd, err := f.fsys.OpenDir(path)
	if err != nil {
		return nil, err
	}
	return &objectProbeFile{file: fd, probe: f, path: path}, nil
}

func (f *objectProbeFS) Link(src, dst string) error {
	f.trace = append(f.trace, "link:"+dst)
	return f.fsys.Link(src, dst)
}

func (f *objectProbeFS) Rename(src, dst string) error {
	f.trace = append(f.trace, "rename:"+dst)
	if f.rename != nil {
		return f.rename(src, dst)
	}
	return f.fsys.Rename(src, dst)
}

func requireTrace(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("operation order:\n got %q\nwant %q", got, want)
	}
}

func objectFixturePath(s *Store, h Hash) string {
	name := h.String()
	return filepath.Join(s.root, "objects", name[:2], name[2:])
}

func mustPublish(t *testing.T, s *Store, tmp string, h Hash) {
	t.Helper()
	if err := s.publishObject(tmp, h); err != nil {
		t.Fatal(err)
	}
}

func mustStatObject(t *testing.T, s *Store, path string) os.FileInfo {
	t.Helper()
	info, err := s.fs.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func TestPublish_NeverOverwritesExistingObject(t *testing.T) {
	s := objectTestStore(t, false, 4096)
	h, tmp := mustStage(t, s, "good")
	mustPublish(t, s, tmp, h)
	final := objectFixturePath(s, h)
	before := mustStatObject(t, s, final)
	_, next := mustStage(t, s, "good")
	probe := &objectProbeFS{fsys: s.fs}
	s.fs = probe
	mustPublish(t, s, next, h)
	if !os.SameFile(before, mustStatObject(t, s, final)) {
		t.Fatal("verified existing object inode was replaced")
	}
	requireTrace(t, probe.trace, "link:"+final, "sync:"+final, "sync:"+filepath.Dir(final), "sync:"+filepath.Join(s.root, "objects"), "sync:"+s.root)
	assertNoStageTemps(t, s)
}

func corruptObjectFixture(t *testing.T, s *Store, path string, off int64) {
	t.Helper()
	fd, err := s.fs.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fd.WriteAt([]byte{'!'}, off); err != nil {
		t.Fatal(err)
	}
	if err := fd.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := fd.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPublish_VerifiesExistingObjectOnReuse(t *testing.T) {
	s := objectTestStore(t, false, 4096)
	h, tmp := mustStage(t, s, "good")
	mustPublish(t, s, tmp, h)
	corruptObjectFixture(t, s, objectFixturePath(s, h), 0)
	_, next := mustStage(t, s, "good")
	mustPublish(t, s, next, h)
	assertObjectBytes(t, s, h, "good")
}

func TestPublish_RepairsCorruptExistingObject(t *testing.T) {
	s := objectTestStore(t, false, 4096)
	h, tmp := mustStage(t, s, "good")
	mustPublish(t, s, tmp, h)
	final := objectFixturePath(s, h)
	corruptObjectFixture(t, s, final, 22)
	_, next := mustStage(t, s, "good")
	mustPublish(t, s, next, h)
	assertObjectBytes(t, s, h, "good")
	entries, err := s.fs.ReadDir(filepath.Dir(final))
	if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(final) {
		t.Fatalf("repair left unexpected shard entries: %v, %v", entries, err)
	}
	assertNoStageTemps(t, s)
}

func TestPublish_RepairCutBeforeRename(t *testing.T) {
	s := objectTestStore(t, true, 4096)
	model := s.fs.(*modelFS)
	h, tmp := mustStage(t, s, "good")
	mustPublish(t, s, tmp, h)
	final := objectFixturePath(s, h)
	corruptObjectFixture(t, s, final, 22)
	_, next := mustStage(t, s, "good")
	cut := errors.New("power loss before rename")
	var repair string
	s.fs = &objectProbeFS{fsys: model, rename: func(src, dst string) error {
		if dst != final || !strings.HasPrefix(filepath.Base(src), "repair-"+h.String()+"-") {
			t.Fatalf("unexpected repair rename: %s -> %s", src, dst)
		}
		repair = src
		model.crash()
		return cut
	}}
	if err := s.publishObject(next, h); !errors.Is(err, ErrCorruptObject) || !errors.Is(err, cut) {
		t.Fatalf("interrupted repair: %v", err)
	}
	if got := readFixtureBytes(t, s, final); string(got[22:]) != "!ood" {
		t.Fatalf("original after cut: %q", got)
	}
	t.Log("cut before rename: original name still holds the original corrupt bytes")
	if got := readFixtureBytes(t, s, repair); string(got[22:]) != "good" || string(got[:4]) != "FVO1" {
		t.Fatalf("durable repair copy after cut: %x", got)
	}
	t.Log("cut before rename: synced repair name survived and holds the intended bytes")
	s.fs = model
	// Staging names are intentionally not synced. Re-stage via the same handle.
	_, retry := mustStage(t, s, "good")
	mustPublish(t, s, retry, h)
	model.crash()
	assertObjectBytes(t, s, h, "good")
	// Read the restored file directly: the model reader can see the new
	// inode's bytes even if the rename itself did not survive the crash.
	onDisk, err := os.ReadFile(final)
	if err != nil {
		t.Fatal(err)
	}
	if len(onDisk) < objectHeaderSize {
		t.Fatalf("final on-disk object after second cut lacks a full header: %x", onDisk)
	}
	if got := string(onDisk[objectHeaderSize:]); got != "good" {
		t.Fatalf("final on-disk payload after second cut = %q, want %q", got, "good")
	}
	t.Log("same-handle retry: verified model and on-disk bytes under the final name after another cut")
}

func TestPublish_InconclusiveReadKeepsName(t *testing.T) {
	s := objectTestStore(t, false, 4096)
	h, tmp := mustStage(t, s, "good")
	mustPublish(t, s, tmp, h)
	final := objectFixturePath(s, h)
	before := mustStatObject(t, s, final)
	_, next := mustStage(t, s, "good")
	probe := &objectProbeFS{fsys: s.fs, readPath: final}
	s.fs = probe
	if err := s.publishObject(next, h); !errors.Is(err, syscall.EIO) || errors.Is(err, ErrCorruptObject) {
		t.Fatalf("inconclusive read: %v, want EIO without corruption verdict", err)
	}
	if !os.SameFile(before, mustStatObject(t, s, final)) {
		t.Fatal("original object inode changed after inconclusive read")
	}
	requireTrace(t, probe.trace, "link:"+final)
	mustStatObject(t, s, next)
}

func TestPublish_OrderTempFsyncLinkDirFsync(t *testing.T) {
	s := objectTestStore(t, false, 4096)
	probe := &objectProbeFS{fsys: s.fs}
	s.fs = probe
	h, tmp := mustStage(t, s, "good")
	final := objectFixturePath(s, h)
	if err := s.fs.Mkdir(filepath.Dir(final), 0o700); err != nil {
		t.Fatal(err)
	}
	mustPublish(t, s, tmp, h)
	requireTrace(t, probe.trace, "sync:"+tmp, "link:"+final, "sync:"+filepath.Dir(final), "sync:"+filepath.Join(s.root, "objects"), "sync:"+s.root)
}

func TestPublish_SyncsNewDirectoryChain(t *testing.T) {
	s := objectTestStore(t, true, 4096)
	model := s.fs.(*modelFS)
	h, tmp := mustStage(t, s, "good")
	probe := &objectProbeFS{fsys: s.fs}
	s.fs = probe
	final := objectFixturePath(s, h)
	mustPublish(t, s, tmp, h)
	requireTrace(t, probe.trace, "link:"+final, "sync:"+filepath.Dir(final), "sync:"+filepath.Join(s.root, "objects"), "sync:"+s.root)
	model.crash()
	assertObjectBytes(t, s, h, "good")
}

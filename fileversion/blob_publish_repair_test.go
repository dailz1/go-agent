package fileversion

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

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

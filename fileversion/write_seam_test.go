package fileversion

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// writeEvents records what the seams of the write service did and holds
// the faults a test arms.
type writeEvents struct {
	mu     sync.Mutex
	events map[string]bool
	order  []string

	faultInstall bool
	faultDirSync bool
	faultRace    bool
	faultSwap    bool
	faultLog     bool

	barrier *barrierEvent
	watched chan string
}

// barrierEvent holds the prefix, the arrival and the release of a barrier.
type barrierEvent struct {
	prefix  string
	arrived chan<- struct{}
	release <-chan struct{}
}

// armInstall makes the next installation fail.
// takeInstall reports whether the installation fault is armed.
// armDirSync makes the next directory sync fail.
// takeDirSync reports whether the directory sync fault is armed.
// armRace makes the double create the target name right before the
// installation, so the installation meets a file that appeared after the
// comparison.
// takeRace reports whether the race fault is armed.
// armSwap makes the double replace the installed name with another file
// right after the installation.
// takeSwap reports whether the swap fault is armed.
// armLogWrite makes the next write of the log fail.
// takeLogWrite reports whether the log write fault is armed.
// has reports whether an event happened.
// count returns how often an event happened.
// hasPrefix reports whether an event whose name starts with the prefix
// happened.
// beforePrefix reports whether an event with the first prefix happened
// before an event with the second one.
// beforeLast reports whether an event happened before the last occurrence
// of the second one.
// installWriteRecorder replaces the seam of the write service with one
// that records the events of the managed tree.
func installWriteRecorder(t *testing.T, events *writeEvents) {
	t.Helper()
	previous := openWriteDir
	openWriteDir = func(path string) (writeDir, error) {
		dir, err := previous(path)
		if err != nil {
			return nil, err
		}
		return &recordingDir{writeDir: dir, events: events, path: path}, nil
	}
	t.Cleanup(func() { openWriteDir = previous })
}

// recordingDir records the events of one directory of the managed tree.
type recordingDir struct {
	writeDir
	events *writeEvents
	path   string
}

func (d *recordingDir) OpenFile(name string, flag int, perm os.FileMode) (writeHandle, error) {
	handle, err := d.writeDir.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &recordingHandle{writeHandle: handle, events: d.events, name: name}, nil
}

func (d *recordingDir) Link(oldname, newname string) error {
	d.events.record("link:" + newname)
	if d.events.takeInstall() {
		return fmt.Errorf("fileversion: the installation failed")
	}
	d.raceTarget(newname)
	if err := d.writeDir.Link(oldname, newname); err != nil {
		return err
	}
	d.swapInstalled(newname)
	return nil
}

func (d *recordingDir) Rename(oldname, newname string) error {
	d.events.record("rename:" + newname)
	if d.events.takeInstall() {
		return fmt.Errorf("fileversion: the installation failed")
	}
	d.raceTarget(newname)
	if err := d.writeDir.Rename(oldname, newname); err != nil {
		return err
	}
	d.swapInstalled(newname)
	return nil
}

func (d *recordingDir) Remove(name string) error {
	d.events.record("remove:" + name)
	return d.writeDir.Remove(name)
}

func (d *recordingDir) Mkdir(name string, perm os.FileMode) error {
	d.events.record("mkdir:" + name)
	return d.writeDir.Mkdir(name, perm)
}

// raceTarget creates the target name before the installation, so the
// installation meets a file that appeared after the comparison.
func (d *recordingDir) raceTarget(name string) {
	if !d.events.takeRace() {
		return
	}
	_ = os.WriteFile(filepath.Join(d.path, name), []byte("raced"), 0o644)
}

// swapInstalled replaces the installed name with another file, so a
// verification that reads the name instead of the descriptor sees other
// bytes.
func (d *recordingDir) swapInstalled(name string) {
	if !d.events.takeSwap() {
		return
	}
	other := filepath.Join(d.path, ".fv-swap-"+name)
	if err := os.WriteFile(other, []byte("other bytes"), 0o644); err != nil {
		return
	}
	_ = os.Rename(other, filepath.Join(d.path, name))
}

func (d *recordingDir) Sync() error {
	d.events.record("dirsync:" + d.path)
	if d.events.takeDirSync() {
		return fmt.Errorf("fileversion: the directory sync failed")
	}
	return d.writeDir.Sync()
}

// recordingHandle records the sync of one file of the managed tree.
type recordingHandle struct {
	writeHandle
	events *writeEvents
	name   string
}

func (h *recordingHandle) Sync() error {
	h.events.record("filesync:" + h.name)
	return h.writeHandle.Sync()
}

// recordingFS records the syncs of the repository filesystem.
type recordingFS struct {
	fsys
	events *writeEvents
}

func (f *recordingFS) OpenFile(name string, flag int, perm os.FileMode) (file, error) {
	handle, err := f.fsys.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &recordingFile{file: handle, events: f.events, name: filepath.Base(name)}, nil
}

func (f *recordingFS) OpenDir(name string) (file, error) {
	handle, err := f.fsys.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return &recordingFile{file: handle, events: f.events, name: "dir:" + filepath.Base(name)}, nil
}

// recordingFile records the sync of one file of the repository.
type recordingFile struct {
	file
	events *writeEvents
	name   string
}

func (f *recordingFile) Sync() error {
	f.events.record("reposync:" + f.name)
	return f.file.Sync()
}

func (f *recordingFile) WriteAt(p []byte, off int64) (int, error) {
	if f.name == logName {
		f.events.record("logwrite")
	}
	if f.events.takeLogWrite() {
		return 0, fmt.Errorf("fileversion: the log write failed")
	}
	return f.file.WriteAt(p, off)
}

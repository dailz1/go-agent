package fileversion

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// modelFSSet is a filesystem seam over several independent filesystems: the
// repository, the workspace, and later the stage slot and the session store.
// A sync on one of them never promotes another, and one crash cuts all of
// them at the same durable-action ordinal.
type modelFSSet struct {
	t      *testing.T
	models []*modelFS
	events *modelEvents
}

func newModelFSSet(t *testing.T, mounts ...string) *modelFSSet {
	t.Helper()
	set := &modelFSSet{t: t, events: newModelEvents()}
	for _, mount := range mounts {
		if err := os.MkdirAll(filepath.Dir(mount), 0o700); err != nil {
			t.Fatalf("model: universe for %s: %v", mount, err)
		}
		m := newModelFSWith(t, mount, set.events)
		for _, other := range set.models {
			if other.real == m.real || strings.HasPrefix(m.real, other.real+string(filepath.Separator)) ||
				strings.HasPrefix(other.real, m.real+string(filepath.Separator)) {
				t.Fatalf("model: %s and %s share one universe; they are not distinct filesystems", other.root, m.root)
			}
		}
		set.models = append(set.models, m)
	}
	return set
}

func (s *modelFSSet) route(p string) (*modelFS, string, error) {
	abs := filepath.Clean(p)
	best := -1
	for i, m := range s.models {
		if abs == m.real || strings.HasPrefix(abs, m.real+string(filepath.Separator)) {
			if best < 0 || len(m.real) > len(s.models[best].real) {
				best = i
			}
		}
	}
	if best < 0 {
		return nil, "", fmt.Errorf("fileversion: model: %s is outside every modeled filesystem", p)
	}
	return s.models[best], abs, nil
}

func (s *modelFSSet) OpenFile(name string, flag int, perm os.FileMode) (file, error) {
	m, p, err := s.route(name)
	if err != nil {
		return nil, err
	}
	return m.OpenFile(p, flag, perm)
}

func (s *modelFSSet) Mkdir(name string, perm os.FileMode) error {
	m, p, err := s.route(name)
	if err != nil {
		return err
	}
	return m.Mkdir(p, perm)
}

func (s *modelFSSet) Remove(name string) error {
	m, p, err := s.route(name)
	if err != nil {
		return err
	}
	return m.Remove(p)
}

func (s *modelFSSet) Link(oldname, newname string) error {
	a, pa, err := s.route(oldname)
	if err != nil {
		return err
	}
	b, pb, err := s.route(newname)
	if err != nil {
		return err
	}
	if a != b {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EXDEV}
	}
	return a.Link(pa, pb)
}

func (s *modelFSSet) Rename(oldname, newname string) error {
	a, pa, err := s.route(oldname)
	if err != nil {
		return err
	}
	b, pb, err := s.route(newname)
	if err != nil {
		return err
	}
	if a != b {
		return &os.LinkError{Op: "rename", Old: oldname, New: newname, Err: syscall.EXDEV}
	}
	return a.Rename(pa, pb)
}

func (s *modelFSSet) Stat(name string) (os.FileInfo, error) {
	m, p, err := s.route(name)
	if err != nil {
		return nil, err
	}
	return m.Stat(p)
}

func (s *modelFSSet) Lstat(name string) (os.FileInfo, error) {
	m, p, err := s.route(name)
	if err != nil {
		return nil, err
	}
	return m.Lstat(p)
}

func (s *modelFSSet) ReadDir(name string) ([]os.DirEntry, error) {
	m, p, err := s.route(name)
	if err != nil {
		return nil, err
	}
	return m.ReadDir(p)
}

func (s *modelFSSet) OpenDir(name string) (file, error) {
	m, p, err := s.route(name)
	if err != nil {
		return nil, err
	}
	return m.OpenDir(p)
}

func (s *modelFSSet) Fallocate(f file, off, length int64) error {
	mf, ok := f.(*modelFile)
	if !ok {
		return fmt.Errorf("fileversion: model: fallocate on %T", f)
	}
	m, _, err := s.route(mf.path)
	if err != nil {
		return err
	}
	return m.Fallocate(f, off, length)
}

func (s *modelFSSet) freeze() {
	for _, m := range s.models {
		m.frozen.Store(true)
	}
}

func (s *modelFSSet) crash() {
	for _, m := range s.models {
		m.crash()
	}
}

func (s *modelFSSet) discardHandles() {
	for _, m := range s.models {
		m.mu.Lock()
		m.discardHandles()
		m.mu.Unlock()
	}
}

func (s *modelFSSet) owns(path string) bool {
	for _, m := range s.models {
		if path == m.real || strings.HasPrefix(path, m.real+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

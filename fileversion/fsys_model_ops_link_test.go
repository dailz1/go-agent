package fileversion

import (
	"os"
	"path/filepath"
	"strings"
)

func (m *modelFS) Link(oldname, newname string) error {
	if m.frozen.Load() {
		return errModelDead
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	realOld, err := m.toReal(oldname)
	if err != nil {
		return err
	}
	realNew, err := m.toReal(newname)
	if err != nil {
		return err
	}
	if err := os.Link(realOld, realNew); err != nil {
		return err
	}
	info, err := os.Lstat(realNew)
	if err != nil {
		return err
	}
	ino := inodeOf(info)
	if _, ok := m.inodes[ino]; !ok {
		m.ingestFile(realNew)
	}
	m.volatileSet(m.parentIno(realNew), filepath.Base(realNew), modelEntry{ino: ino})
	return nil
}

func (m *modelFS) Rename(oldname, newname string) error {
	if m.frozen.Load() {
		return errModelDead
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	realOld, err := m.toReal(oldname)
	if err != nil {
		return err
	}
	realNew, err := m.toReal(newname)
	if err != nil {
		return err
	}
	info, err := os.Lstat(realOld)
	if err != nil {
		return err
	}
	oldParent, newParent := m.parentIno(realOld), m.parentIno(realNew)
	if err := os.Rename(realOld, realNew); err != nil {
		return err
	}
	entry := modelEntry{dir: info.IsDir(), ino: inodeOf(info)}
	m.volatileDelete(oldParent, filepath.Base(realOld))
	m.volatileSet(newParent, filepath.Base(realNew), entry)
	if entry.dir {
		m.relocate(realOld, realNew)
	}
	return nil
}

// relocate re-points the tracked directories at and below oldPrefix to
// newPrefix. Durable state itself stays keyed by inode.
func (m *modelFS) relocate(oldPrefix, newPrefix string) {
	prefix := oldPrefix + string(filepath.Separator)
	for tracked, path := range m.dirPaths {
		switch {
		case path == oldPrefix:
			m.dirPaths[tracked] = newPrefix
		case strings.HasPrefix(path, prefix):
			m.dirPaths[tracked] = newPrefix + strings.TrimPrefix(path, oldPrefix)
		}
	}
}

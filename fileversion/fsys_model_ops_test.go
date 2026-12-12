package fileversion

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

func (m *modelFS) toReal(p string) (string, error) {
	rel, err := filepath.Rel(m.real, filepath.Clean(p))
	if err != nil {
		return "", fmt.Errorf("fileversion: model: path %s: %w", p, err)
	}
	return filepath.Join(m.real, rel), nil
}

func (m *modelFS) tracked(realPath string) bool {
	return realPath == m.real || strings.HasPrefix(realPath, m.real+string(filepath.Separator))
}

func (m *modelFS) parentIno(realPath string) uint64 {
	info, err := os.Stat(filepath.Dir(realPath))
	if err != nil {
		return 0
	}
	return inodeOf(info)
}

func (m *modelFS) OpenFile(name string, flag int, perm os.FileMode) (file, error) {
	if m.frozen.Load() {
		return nil, errModelDead
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	realPath, err := m.toReal(name)
	if err != nil {
		return nil, err
	}
	_, statErr := os.Lstat(realPath)
	existed := statErr == nil
	f, err := os.OpenFile(realPath, flag, perm)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	var node *modelInode
	if m.tracked(realPath) {
		ino := inodeOf(info)
		switch node = m.inodes[ino]; {
		case node != nil:
		case existed:
			m.ingestFile(realPath)
			node = m.inodes[ino]
		default:
			node = &modelInode{}
			m.inodes[ino] = node
			m.volatileSet(m.parentIno(realPath), filepath.Base(realPath), modelEntry{ino: ino})
		}
	}
	h := &modelFile{m: m, node: node, real: f, path: realPath, ino: inodeOf(info)}
	m.handles[h] = struct{}{}
	return h, nil
}

func (m *modelFS) Mkdir(name string, perm os.FileMode) error {
	if m.frozen.Load() {
		return errModelDead
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	realPath, err := m.toReal(name)
	if err != nil {
		return err
	}
	if err := os.Mkdir(realPath, perm); err != nil {
		return err
	}
	info, err := os.Stat(realPath)
	if err != nil {
		return err
	}
	ino := inodeOf(info)
	m.dirs[ino] = &modelDir{volatile: map[string]modelEntry{}, durable: map[string]modelEntry{}}
	m.dirPaths[ino] = realPath
	m.volatileSet(m.parentIno(realPath), filepath.Base(realPath), modelEntry{dir: true, ino: ino})
	return nil
}

// Remove takes the name out of the volatile entry set and parks the real
// file in the model's trash, so a crash can put it back and only a directory
// Sync really deletes it.
func (m *modelFS) Remove(name string) error {
	if m.frozen.Load() {
		return errModelDead
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	realPath, err := m.toReal(name)
	if err != nil {
		return err
	}
	info, err := os.Lstat(realPath)
	if err != nil {
		return err
	}
	if info.IsDir() {
		entries, err := os.ReadDir(realPath)
		if err != nil {
			return err
		}
		if len(entries) > 0 {
			return &os.PathError{Op: "remove", Path: name, Err: syscall.ENOTEMPTY}
		}
	}
	parent, base := m.parentIno(realPath), filepath.Base(realPath)
	if err := m.moveToTrash(realPath, modelEntry{dir: info.IsDir(), ino: inodeOf(info)}); err != nil {
		return err
	}
	m.volatileDelete(parent, base)
	return nil
}

func (m *modelFS) moveToTrash(realPath string, entry modelEntry) error {
	if err := os.MkdirAll(m.trashDir, 0o700); err != nil {
		return err
	}
	m.trashSeq++
	trashPath := filepath.Join(m.trashDir, fmt.Sprintf("%d-%s", m.trashSeq, filepath.Base(realPath)))
	if err := os.Rename(realPath, trashPath); err != nil {
		return err
	}
	m.trash[trashPath] = &modelTrashItem{entry: entry, path: trashPath}
	if entry.dir {
		m.relocate(realPath, trashPath)
	}
	return nil
}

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

func (m *modelFS) Stat(name string) (os.FileInfo, error) {
	if m.frozen.Load() {
		return nil, errModelDead
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	realPath, err := m.toReal(name)
	if err != nil {
		return nil, err
	}
	return os.Stat(realPath)
}

func (m *modelFS) Lstat(name string) (os.FileInfo, error) {
	if m.frozen.Load() {
		return nil, errModelDead
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	path, err := m.toReal(name)
	if err != nil {
		return nil, err
	}
	return os.Lstat(path)
}

func (m *modelFS) ReadDir(name string) ([]os.DirEntry, error) {
	if m.frozen.Load() {
		return nil, errModelDead
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	realPath, err := m.toReal(name)
	if err != nil {
		return nil, err
	}
	return os.ReadDir(realPath)
}

func (m *modelFS) OpenDir(name string) (file, error) {
	if m.frozen.Load() {
		return nil, errModelDead
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	realPath, err := m.toReal(name)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(realPath)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.IsDir() {
		f.Close()
		return nil, fmt.Errorf("fileversion: model: %s is not a directory", name)
	}
	h := &modelDirHandle{m: m, real: f, ino: inodeOf(info), path: realPath}
	m.handles[h] = struct{}{}
	return h, nil
}

// Fallocate allocates the blocks of the range and holds them while the file
// lives. A modeled filesystem that is full refuses the allocation with
// ENOSPC.
func (m *modelFS) Fallocate(f file, off, length int64) error {
	if m.frozen.Load() {
		return errModelDead
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	mf, ok := f.(*modelFile)
	if !ok {
		return fmt.Errorf("fileversion: model: fallocate on %T", f)
	}
	if mf.node == nil {
		return fmt.Errorf("fileversion: model: fallocate on an untracked file")
	}
	if length < 0 {
		return fmt.Errorf("fileversion: model: negative allocation")
	}
	if !m.admits(mf.node, int64(len(mf.node.volatile)), mf.node.reserved+length) {
		return &os.PathError{Op: "fallocate", Path: mf.path, Err: syscall.ENOSPC}
	}
	// The blocks are real, and the model reports what the filesystem says,
	// so a filesystem without the call refuses the reservation the same way
	// the production seam does.
	if err := syscall.Fallocate(int(mf.real.Fd()), fallocateKeepSize, off, length); err != nil {
		return os.NewSyscallError("fallocate", err)
	}
	mf.node.reserved += length
	return nil
}

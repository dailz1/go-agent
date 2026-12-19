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
		switch {
		case !existed:
			// A fresh file may carry the inode number of one the directory let
			// go of earlier: ext4 hands a freed number out again at once, while
			// tmpfs and btrfs do not. The node under that number is the old
			// file's, so a fresh file always starts a new node.
			node = &modelInode{}
			m.inodes[ino] = node
			m.volatileSet(m.parentIno(realPath), filepath.Base(realPath), modelEntry{ino: ino})
		case m.inodes[ino] != nil:
			node = m.inodes[ino]
		default:
			m.ingestFile(realPath)
			node = m.inodes[ino]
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

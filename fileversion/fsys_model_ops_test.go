package fileversion

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

func (m *modelFS) OpenFile(name string, flag int, perm os.FileMode) (file, error) {
	m.mu.Lock()
	realPath, err := m.toReal(name)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	f, err := os.OpenFile(realPath, flag, perm)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		m.mu.Unlock()
		f.Close()
		return nil, err
	}
	var node *modelInode
	if m.tracked(realPath) {
		node = m.inodes[inodeOf(info)]
		if node == nil {
			m.ingestFile(realPath)
			node = m.inodes[inodeOf(info)]
		}
	}
	m.mu.Unlock()
	return &modelFile{m: m, node: node, real: f}, nil
}

func (m *modelFS) Mkdir(name string, perm os.FileMode) error {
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
	m.dirPaths[inodeOf(info)] = realPath
	return nil
}

func (m *modelFS) Remove(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	realPath, err := m.toReal(name)
	if err != nil {
		return err
	}
	info, err := os.Stat(realPath)
	if err != nil {
		return err
	}
	if err := os.Remove(realPath); err != nil {
		return err
	}
	if info.IsDir() {
		m.forgetPathUnder(realPath)
	}
	return nil
}

func (m *modelFS) Link(oldname, newname string) error {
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
	return os.Link(realOld, realNew)
}

func (m *modelFS) Rename(oldname, newname string) error {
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
	info, err := os.Stat(realOld)
	if err != nil {
		return err
	}
	if err := os.Rename(realOld, realNew); err != nil {
		return err
	}
	if info.IsDir() {
		m.movePathUnder(realOld, realNew)
	}
	return nil
}

// movePathUnder re-points the tracked directory and all directories below
// it to their paths after a rename; durable state itself stays keyed by
// inode.
func (m *modelFS) movePathUnder(realOld, realNew string) {
	prefix := realOld + string(filepath.Separator)
	for tracked, path := range m.dirPaths {
		switch {
		case path == realOld:
			m.dirPaths[tracked] = realNew
		case strings.HasPrefix(path, prefix):
			m.dirPaths[tracked] = realNew + strings.TrimPrefix(path, realOld)
		}
	}
}

// forgetPathUnder drops the path tracking of a removed directory and
// everything below it.
func (m *modelFS) forgetPathUnder(realPath string) {
	prefix := realPath + string(filepath.Separator)
	for tracked, path := range m.dirPaths {
		if path == realPath || strings.HasPrefix(path, prefix) {
			delete(m.dirPaths, tracked)
		}
	}
}

func (m *modelFS) Stat(name string) (os.FileInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	realPath, err := m.toReal(name)
	if err != nil {
		return nil, err
	}
	return os.Stat(realPath)
}

func (m *modelFS) Lstat(name string) (os.FileInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	path, err := m.toReal(name)
	if err != nil {
		return nil, err
	}
	return os.Lstat(path)
}

func (m *modelFS) ReadDir(name string) ([]os.DirEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	realPath, err := m.toReal(name)
	if err != nil {
		return nil, err
	}
	return os.ReadDir(realPath)
}

func (m *modelFS) OpenDir(name string) (file, error) {
	m.mu.Lock()
	realPath, err := m.toReal(name)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	f, err := os.Open(realPath)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		m.mu.Unlock()
		f.Close()
		return nil, err
	}
	if !info.IsDir() {
		m.mu.Unlock()
		f.Close()
		return nil, fmt.Errorf("fileversion: model: %s is not a directory", name)
	}
	m.mu.Unlock()
	return &modelDirHandle{m: m, real: f, ino: inodeOf(info)}, nil
}

func (m *modelFS) Fallocate(f file, off, length int64) error {
	return nil
}

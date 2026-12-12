package fileversion

import (
	"fmt"
	"os"
	"syscall"
)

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

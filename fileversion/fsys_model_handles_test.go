package fileversion

import (
	"errors"
	"io"
	"os"
	"sync/atomic"
	"syscall"
)

type modelFile struct {
	m    *modelFS
	node *modelInode
	real *os.File
	path string
	ino  uint64
	off  int64
	dead atomic.Bool
}

func (f *modelFile) discard() {
	if f.dead.Swap(true) {
		return
	}
	_ = f.real.Close()
}

func (f *modelFile) inode() uint64 { return f.ino }

func (f *modelFile) alive() bool { return !f.dead.Load() && !f.m.frozen.Load() }

func (f *modelFile) Read(p []byte) (int, error) {
	if !f.alive() {
		return 0, errModelDead
	}
	if f.node == nil {
		return f.real.Read(p)
	}
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	if f.off >= int64(len(f.node.volatile)) {
		return 0, io.EOF
	}
	n := copy(p, f.node.volatile[f.off:])
	f.off += int64(n)
	return n, nil
}

func (f *modelFile) ReadAt(p []byte, off int64) (int, error) {
	if !f.alive() {
		return 0, errModelDead
	}
	if f.node == nil {
		return f.real.ReadAt(p, off)
	}
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	if off >= int64(len(f.node.volatile)) {
		return 0, io.EOF
	}
	n := copy(p, f.node.volatile[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (f *modelFile) WriteAt(p []byte, off int64) (int, error) {
	if !f.alive() {
		return 0, errModelDead
	}
	if f.node != nil {
		f.m.mu.Lock()
		content := max(int64(len(f.node.volatile)), off+int64(len(p)))
		if !f.m.admits(f.node, content, f.node.reserved) {
			f.m.mu.Unlock()
			return 0, &os.PathError{Op: "write", Path: f.path, Err: syscall.ENOSPC}
		}
		f.m.mu.Unlock()
	}
	n, err := f.real.WriteAt(p, off)
	if n > 0 && f.node != nil {
		f.m.mu.Lock()
		f.node.setVolatile(off, p[:n])
		f.m.mu.Unlock()
		f.m.events.noteWrite(f.path)
		if f.m.afterWrite != nil {
			f.m.afterWrite(f.path)
		}
	}
	return n, err
}

func (f *modelFile) Sync() error {
	if !f.alive() {
		return errModelDead
	}
	if f.node == nil {
		return nil
	}
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	f.node.durable = append([]byte(nil), f.node.volatile...)
	f.m.events.record("file", f.path)
	return nil
}

func (f *modelFile) Stat() (os.FileInfo, error) {
	if !f.alive() {
		return nil, errModelDead
	}
	return f.real.Stat()
}

func (f *modelFile) Truncate(size int64) error {
	if !f.alive() {
		return errModelDead
	}
	if f.node != nil {
		f.m.mu.Lock()
		if !f.m.admits(f.node, size, f.node.reserved) {
			f.m.mu.Unlock()
			return &os.PathError{Op: "truncate", Path: f.path, Err: syscall.ENOSPC}
		}
		f.m.mu.Unlock()
	}
	if err := f.real.Truncate(size); err != nil {
		return err
	}
	if f.node == nil {
		return nil
	}
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	f.node.setVolatileSize(size)
	return nil
}

func (f *modelFile) Close() error {
	f.m.mu.Lock()
	delete(f.m.handles, f)
	f.m.mu.Unlock()
	if f.dead.Load() {
		return nil
	}
	return f.real.Close()
}

type modelDirHandle struct {
	m    *modelFS
	real *os.File
	ino  uint64
	path string
	dead atomic.Bool
}

func (h *modelDirHandle) discard() {
	if h.dead.Swap(true) {
		return
	}
	_ = h.real.Close()
}

func (h *modelDirHandle) inode() uint64 { return h.ino }

func (h *modelDirHandle) alive() bool { return !h.dead.Load() && !h.m.frozen.Load() }

func (h *modelDirHandle) Sync() error {
	if !h.alive() {
		return errModelDead
	}
	return h.m.syncDirByIno(h.ino)
}

func (h *modelDirHandle) Stat() (os.FileInfo, error) {
	if !h.alive() {
		return nil, errModelDead
	}
	return h.real.Stat()
}

func (h *modelDirHandle) Read([]byte) (int, error)           { return 0, errModelNotFile }
func (h *modelDirHandle) ReadAt([]byte, int64) (int, error)  { return 0, errModelNotFile }
func (h *modelDirHandle) WriteAt([]byte, int64) (int, error) { return 0, errModelNotFile }
func (h *modelDirHandle) Truncate(int64) error               { return errModelNotFile }

func (h *modelDirHandle) Close() error {
	h.m.mu.Lock()
	delete(h.m.handles, h)
	h.m.mu.Unlock()
	if h.dead.Load() {
		return nil
	}
	return h.real.Close()
}

var errModelNotFile = errors.New("fileversion: model: directory handle")

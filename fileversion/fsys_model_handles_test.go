package fileversion

import (
	"errors"
	"io"
	"os"
)

type modelFile struct {
	m    *modelFS
	node *modelInode
	real *os.File
	off  int64
}

func (f *modelFile) Read(p []byte) (int, error) {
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
	n, err := f.real.WriteAt(p, off)
	if n > 0 && f.node != nil {
		f.m.mu.Lock()
		f.node.setVolatile(off, p[:n])
		f.m.mu.Unlock()
	}
	return n, err
}

func (f *modelFile) Sync() error {
	if err := f.real.Sync(); err != nil {
		return err
	}
	if f.node == nil {
		return nil
	}
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	f.node.durable = append([]byte(nil), f.node.volatile...)
	return nil
}

func (f *modelFile) Stat() (os.FileInfo, error) {
	return f.real.Stat()
}

func (f *modelFile) Truncate(size int64) error {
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
	return f.real.Close()
}

type modelDirHandle struct {
	m    *modelFS
	real *os.File
	ino  uint64
}

func (h *modelDirHandle) Sync() error {
	if err := h.m.syncDirByIno(h.ino); err != nil {
		return err
	}
	return h.real.Sync()
}

func (h *modelDirHandle) Stat() (os.FileInfo, error) {
	return h.real.Stat()
}

func (h *modelDirHandle) Read([]byte) (int, error)           { return 0, errModelNotFile }
func (h *modelDirHandle) ReadAt([]byte, int64) (int, error)  { return 0, errModelNotFile }
func (h *modelDirHandle) WriteAt([]byte, int64) (int, error) { return 0, errModelNotFile }
func (h *modelDirHandle) Truncate(int64) error               { return errModelNotFile }
func (h *modelDirHandle) Close() error                       { return h.real.Close() }

var errModelNotFile = errors.New("fileversion: model: directory handle")

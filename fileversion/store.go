package fileversion

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

const (
	lockName    = "lock"
	readersName = "readers.lock"
	holdersName = "holders"
	objectsName = "objects"
	logName     = "log"
)

// Store is one open handle to a version repository. The project lock, the
// reader gate and the node and line operations hang off it in later tasks.
type Store struct {
	fs   fsys
	root string
	info storeInfo

	closeMu sync.Mutex
	closed  bool
}

// Create initializes root as a version repository. Root must not exist or
// must be an empty directory; anything else — including an existing
// repository — fails with an error wrapping ErrInvalid. The lock files,
// holders, objects and the empty log are created and synced one by one,
// then every created directory is synced bottom-up through root's parent,
// and only then is meta published, which is what makes the repository
// count as initialized. A failure leaves the unfinished directory in place.
func Create(ctx context.Context, root string, opts ...Option) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	o := newOptions(opts)
	if err := validateLimits(o.quota, o.maxBlob); err != nil {
		return nil, err
	}
	if !platformSupported() {
		return nil, fmt.Errorf("fileversion: create %s: %w", root, ErrUnsupported)
	}
	root = filepath.Clean(root)
	if err := prepareRoot(o.fs, root); err != nil {
		return nil, err
	}

	lockPath := filepath.Join(root, lockName)
	readersPath := filepath.Join(root, readersName)
	holdersPath := filepath.Join(root, holdersName)
	objectsPath := filepath.Join(root, objectsName)
	tmpPath := filepath.Join(objectsPath, "tmp")
	logPath := filepath.Join(root, logName)

	if err := createEmptyFile(o.fs, lockPath); err != nil {
		return nil, err
	}
	if err := createEmptyFile(o.fs, readersPath); err != nil {
		return nil, err
	}
	if err := makeDir(o.fs, holdersPath); err != nil {
		return nil, err
	}
	if err := makeDir(o.fs, objectsPath); err != nil {
		return nil, err
	}
	if err := makeDir(o.fs, tmpPath); err != nil {
		return nil, err
	}
	if err := createEmptyFile(o.fs, logPath); err != nil {
		return nil, err
	}
	for _, dir := range []string{tmpPath, objectsPath, holdersPath, root, filepath.Dir(root)} {
		if err := syncDir(o.fs, dir); err != nil {
			return nil, fmt.Errorf("fileversion: create %s: sync %s: %w", root, dir, err)
		}
	}

	lockSt, err := o.fs.Stat(lockPath)
	if err != nil {
		return nil, fmt.Errorf("fileversion: create %s: stat %s: %w", root, lockName, err)
	}
	readersSt, err := o.fs.Stat(readersPath)
	if err != nil {
		return nil, fmt.Errorf("fileversion: create %s: stat %s: %w", root, readersName, err)
	}
	lockDI, ok := devInoOf(lockSt)
	if !ok {
		return nil, fmt.Errorf("fileversion: create %s: %s has no stat identity", root, lockName)
	}
	readersDI, ok := devInoOf(readersSt)
	if !ok {
		return nil, fmt.Errorf("fileversion: create %s: %s has no stat identity", root, readersName)
	}
	id, err := randHex(16)
	if err != nil {
		return nil, err
	}

	info := storeInfo{
		id:      id,
		fmt:     metaFormat,
		quota:   o.quota,
		maxBlob: o.maxBlob,
		lock:    lockDI,
		readers: readersDI,
	}
	if err := writeMeta(o.fs, root, info); err != nil {
		return nil, err
	}
	return &Store{fs: o.fs, root: root, info: info}, nil
}

// Open opens the repository at root. It creates nothing and takes its
// limits from the persisted meta. A missing or invalid meta means the
// directory is not an initialized repository (ErrNotInitialized); a meta
// whose format is newer than this build understands is refused with
// ErrUnsupportedFormat; lock files whose device and inode no longer match
// meta are reported as ErrCorruptLog.
func Open(ctx context.Context, root string, opts ...Option) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	o := newOptions(opts)
	if !platformSupported() {
		return nil, fmt.Errorf("fileversion: open %s: %w", root, ErrUnsupported)
	}
	root = filepath.Clean(root)
	info, err := readMeta(o.fs, root)
	if err != nil {
		return nil, err
	}
	if err := checkPinned(o.fs, filepath.Join(root, lockName), info.lock); err != nil {
		return nil, err
	}
	if err := checkPinned(o.fs, filepath.Join(root, readersName), info.readers); err != nil {
		return nil, err
	}
	return &Store{fs: o.fs, root: root, info: info}, nil
}

// Close makes every later operation on this handle fail with ErrClosed
// before it releases the handle's descriptors. It is idempotent.
func (s *Store) Close() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	s.closed = true
	return nil
}

// checkClosed is the guard every later operation runs first: after Close,
// it returns ErrClosed.
func (s *Store) checkClosed() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.closed {
		return ErrClosed
	}
	return nil
}

func prepareRoot(f fsys, root string) error {
	info, err := f.Stat(root)
	if err == nil {
		if !info.IsDir() {
			return fmt.Errorf("fileversion: create %s: not a directory: %w", root, ErrInvalid)
		}
		entries, err := f.ReadDir(root)
		if err != nil {
			return fmt.Errorf("fileversion: create %s: read: %w", root, err)
		}
		if len(entries) > 0 {
			return fmt.Errorf("fileversion: create %s: not empty: %w", root, ErrInvalid)
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("fileversion: create %s: stat: %w", root, err)
	}
	if err := f.Mkdir(root, 0o700); err != nil {
		return fmt.Errorf("fileversion: create %s: mkdir: %w", root, err)
	}
	return nil
}

func createEmptyFile(f fsys, path string) error {
	file, err := f.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("fileversion: create %s: %w", path, err)
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return fmt.Errorf("fileversion: create %s: sync: %w", path, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("fileversion: create %s: close: %w", path, err)
	}
	return nil
}

func makeDir(f fsys, path string) error {
	if err := f.Mkdir(path, 0o700); err != nil {
		return fmt.Errorf("fileversion: create %s: %w", path, err)
	}
	if err := syncDir(f, path); err != nil {
		return fmt.Errorf("fileversion: create %s: sync: %w", path, err)
	}
	return nil
}

func syncDir(f fsys, dir string) error {
	d, err := f.OpenDir(dir)
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		d.Close()
		return err
	}
	return d.Close()
}

func writeMeta(f fsys, root string, info storeInfo) error {
	data := metaBytes(info)
	suffix, err := randHex(8)
	if err != nil {
		return err
	}
	tmp := filepath.Join(root, ".tmp-"+suffix)
	file, err := f.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("fileversion: create %s: write meta: %w", root, err)
	}
	if _, err := file.WriteAt(data, 0); err != nil {
		file.Close()
		return fmt.Errorf("fileversion: create %s: write meta: %w", root, err)
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return fmt.Errorf("fileversion: create %s: sync meta: %w", root, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("fileversion: create %s: close meta: %w", root, err)
	}
	if err := f.Rename(tmp, filepath.Join(root, metaName)); err != nil {
		return fmt.Errorf("fileversion: create %s: publish meta: %w", root, err)
	}
	if err := syncDir(f, root); err != nil {
		return fmt.Errorf("fileversion: create %s: sync after meta: %w", root, err)
	}
	return nil
}

func randHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("fileversion: random bytes: %w", err)
	}
	return hex.EncodeToString(b), nil
}

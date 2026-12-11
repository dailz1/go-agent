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

// Store is one open handle to a version repository.
type Store struct {
	fs   fsys
	root string
	info storeInfo

	closeMu sync.Mutex
	closed  bool

	token         [holderTokenSize]byte
	releaseHolder func()

	// projectMu orders access to Go memory after flock has serialized
	// project operations. It also keeps Close from releasing a live owner
	// during one of those operations.
	projectMu      sync.Mutex
	refresh        func() error
	tailConfirmed  bool
	tailFrameStart int64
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
	return newStore(ctx, o.fs, root, info)
}

// Open opens the repository at root. It creates only its holder file and
// takes its limits from the persisted meta. A missing or invalid meta means the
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
	return newStore(ctx, o.fs, root, info)
}

func newStore(ctx context.Context, f fsys, root string, info storeInfo) (*Store, error) {
	s := &Store{fs: f, root: root, info: info}
	if err := s.registerHolder(ctx); err != nil {
		return nil, err
	}
	s.refresh = func() error {
		if !s.confirmTail() {
			// Full log takeover is wired here once the scanner and index exist.
			s.invalidateTail()
		}
		return nil
	}
	return s, nil
}

// Close makes every later operation on this handle fail with ErrClosed
// before it releases the handle's descriptors. It is idempotent.
func (s *Store) Close() error {
	s.projectMu.Lock()
	defer s.projectMu.Unlock()
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	s.closed = true
	if s.releaseHolder != nil {
		s.releaseHolder()
		s.releaseHolder = nil
	}
	return nil
}

// checkClosed guards access to a handle's closed state.
func (s *Store) checkClosed() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.closed {
		return ErrClosed
	}
	return nil
}

func (s *Store) withProject(ctx context.Context, fn func() error) error {
	release, err := s.lockExclusive(ctx)
	if err != nil {
		return err
	}
	defer release()
	s.projectMu.Lock()
	defer s.projectMu.Unlock()
	if err := s.checkClosed(); err != nil {
		return err
	}
	if err := s.refresh(); err != nil {
		return err
	}
	return fn()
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

func randHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("fileversion: random bytes: %w", err)
	}
	return hex.EncodeToString(b), nil
}

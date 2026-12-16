//go:build linux

package fileversion

import (
	"context"
	"fmt"
	"path/filepath"
	"syscall"
	"time"
)

const lockOpenFlags = syscall.O_RDWR | syscall.O_NOFOLLOW | syscall.O_CLOEXEC | syscall.O_NONBLOCK

func (s *Store) lockExclusive(ctx context.Context) (func(), error) {
	return s.lockPinned(ctx, lockName, s.info.lock, syscall.LOCK_EX)
}

func (s *Store) lockSharedNB() (func(), error) {
	return s.lockPinned(nil, lockName, s.info.lock, syscall.LOCK_SH)
}

func (s *Store) lockExclusiveNB() (func(), error) {
	return s.lockPinned(nil, lockName, s.info.lock, syscall.LOCK_EX)
}

func (s *Store) gateShared() (func(), error) {
	// Readers take the gate under the project lock, as does the exclusive
	// gate owner. There is no reason for a reader to wait for an exclusive
	// owner while holding the project lock.
	return s.lockPinned(nil, readersName, s.info.readers, syscall.LOCK_SH)
}

func (s *Store) gateExclusiveNB() (func(), error) {
	return s.lockPinned(nil, readersName, s.info.readers, syscall.LOCK_EX)
}

func (s *Store) lockPinned(ctx context.Context, name string, want devInode, mode int) (func(), error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	path := filepath.Join(s.root, name)
	fd, err := syscall.Open(path, lockOpenFlags, 0)
	switch err {
	case nil:
	case syscall.ENOENT, syscall.ELOOP, syscall.EISDIR, syscall.ENOTDIR, syscall.ENXIO, syscall.ENODEV:
		return nil, fmt.Errorf("fileversion: open lock %s: %w: %w", path, ErrCorruptLog, err)
	default:
		return nil, fmt.Errorf("fileversion: open lock %s: %w", path, err)
	}

	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("fileversion: stat lock %s: %w", path, err)
	}
	if got := (devInode{Dev: uint64(st.Dev), Ino: st.Ino}); got != want || st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("fileversion: lock %s was replaced: %w", path, ErrCorruptLog)
	}
	if err := flock(ctx, fd, mode); err != nil {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("fileversion: flock %s: %w", path, err)
	}
	return func() { unlock(fd) }, nil
}

// A nil ctx requests a single nonblocking attempt, apart from EINTR retries.
func flock(ctx context.Context, fd, mode int) error {
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		switch err := syscall.Flock(fd, mode|syscall.LOCK_NB); err {
		case nil:
			return nil
		case syscall.EINTR:
			continue
		case syscall.EWOULDBLOCK:
			if ctx == nil {
				return ErrBusy
			}
			timer := time.NewTimer(5 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		default:
			return err
		}
	}
}

func unlock(fd int) {
	for syscall.Flock(fd, syscall.LOCK_UN) == syscall.EINTR {
	}
	_ = syscall.Close(fd)
}

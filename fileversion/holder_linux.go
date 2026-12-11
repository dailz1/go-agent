//go:build linux

package fileversion

import (
	"context"
	"crypto/rand"
	"fmt"
	"path/filepath"
	"syscall"
)

func (s *Store) registerHolder(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := rand.Read(s.token[:]); err != nil {
			return fmt.Errorf("fileversion: holder token: %w", err)
		}
		path := filepath.Join(s.root, holdersName, s.holderID())
		fd, err := syscall.Open(path, lockOpenFlags|syscall.O_CREAT|syscall.O_EXCL, 0o600)
		if err == syscall.EEXIST {
			continue
		}
		if err != nil {
			return fmt.Errorf("fileversion: create holder %s: %w", path, err)
		}
		if err := flock(nil, fd, syscall.LOCK_EX); err != nil {
			_ = syscall.Close(fd)
			return fmt.Errorf("fileversion: lock holder %s: %w", path, err)
		}
		s.releaseHolder = func() { unlock(fd) }
		return nil
	}
}

// holderExited requires a positive proof: an existing holder file whose
// exclusive lock is now available. Missing or unreadable files prove nothing.
func (s *Store) holderExited(id string) bool {
	if !isLowerHex(id, 2*len(s.token)) {
		return false
	}
	fd, err := syscall.Open(filepath.Join(s.root, holdersName, id), lockOpenFlags, 0)
	if err != nil {
		return false
	}
	var st syscall.Stat_t
	if syscall.Fstat(fd, &st) != nil || st.Mode&syscall.S_IFMT != syscall.S_IFREG ||
		flock(nil, fd, syscall.LOCK_EX) != nil {
		_ = syscall.Close(fd)
		return false
	}
	unlock(fd)
	return true
}

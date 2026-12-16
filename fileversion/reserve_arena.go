package fileversion

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// arenaUsage measures what an arena holds: the apparent size of every file
// below its root. The arena is budgeted exclusively, so the content that
// was installed there counts against the budget of the reservations.
func (s *Store) arenaUsage(arena CapacityArena) (int64, error) {
	var used int64
	var walk func(dir string) error
	walk = func(dir string) error {
		entries, err := s.fs.ReadDir(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		for _, entry := range entries {
			path := filepath.Join(dir, entry.Name())
			if entry.IsDir() {
				if err := walk(path); err != nil {
					return err
				}
				continue
			}
			info, err := s.fs.Stat(path)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return err
			}
			used += info.Size()
		}
		return nil
	}
	if err := walk(arena.Root); err != nil {
		return 0, err
	}
	return used, nil
}

// arenaPlaceholders lists the placeholder files of an arena.
func (s *Store) arenaPlaceholders(arena CapacityArena) ([]string, error) {
	var paths []string
	var walk func(dir string) error
	walk = func(dir string) error {
		entries, err := s.fs.ReadDir(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		for _, entry := range entries {
			path := filepath.Join(dir, entry.Name())
			if entry.IsDir() {
				if err := walk(path); err != nil {
					return err
				}
				continue
			}
			if !strings.HasSuffix(entry.Name(), placeholderSuffix) {
				continue
			}
			paths = append(paths, path)
		}
		return nil
	}
	if err := walk(arena.Root); err != nil {
		return nil, err
	}
	return paths, nil
}

// placeholderID reads the reservation ID out of the name of a placeholder.
func placeholderID(path string) string {
	name := filepath.Base(path)
	return strings.TrimSuffix(name, placeholderSuffix)
}

// reservationFailure classifies the failure of an allocation: a full
// filesystem is a missing capacity, a filesystem without the allocation
// call is a missing feature.
func reservationFailure(id string, err error) error {
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		return fmt.Errorf("fileversion: the reservation %s: %w", id,
			errors.Join(ErrReserveUnavailable, err))
	}
	if errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP) {
		return fmt.Errorf("fileversion: the reservation %s: %w", id,
			errors.Join(ErrUnsupported, err))
	}
	return fmt.Errorf("fileversion: the reservation %s: %w", id,
		errors.Join(ErrReserveUnavailable, err))
}

// validReservationID reports whether a reservation ID is usable as the
// name of a placeholder.
func validReservationID(id string) bool {
	if id == "" || len(id) > 64 || id == "." || id == ".." {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

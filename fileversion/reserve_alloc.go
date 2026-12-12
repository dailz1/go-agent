package fileversion

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// The physical layer of the reservations: the placeholder that holds the
// blocks, the identity of the arena and of the placeholder, and the two
// ways the space goes back.
//
// The placeholder is never removed while the reservation lives, so no
// ordinary writer can take the blocks it holds. A release removes it,
// which is what gives the blocks back.
//
// The host writes the bytes it needs into the placeholder: the blocks are
// allocated already, so the write does not race another writer for the
// space, and the file is moved to its destination afterwards. The arena
// measures what it holds, so a reservation is never admitted on an arena
// that is full.

// allocate reserves the bytes of one allocation on its arena. The
// placeholder holds the blocks while the reservation lives.
func (m *CapacityManager) allocate(s *Store, alloc Allocation, arena CapacityArena) (*capacityReservation, error) {
	if !validReservationID(alloc.ReservationID) {
		return nil, fmt.Errorf("fileversion: the reservation ID %q is not a usable name: %w",
			alloc.ReservationID, ErrInvalid)
	}
	rootID, err := arenaIdentity(s, alloc, arena)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(arena.Root, alloc.Class)
	if err := s.fs.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("fileversion: the arena %s: %w", dir, err)
	}
	path := filepath.Join(dir, alloc.ReservationID+placeholderSuffix)
	f, err := s.fs.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("fileversion: the placeholder of %s: %w", alloc.ReservationID, err)
	}
	defer f.Close()
	bytes := alloc.AllocatedBytes + reservationMetadataBytes
	if err := s.fs.Fallocate(f, 0, bytes); err != nil {
		return nil, reservationFailure(alloc.ReservationID, err)
	}
	if err := f.Truncate(bytes); err != nil {
		return nil, reservationFailure(alloc.ReservationID, err)
	}
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("fileversion: the placeholder of %s: %w", alloc.ReservationID, err)
	}
	fileID, ok := devInoOf(info)
	if !ok {
		return nil, fmt.Errorf("fileversion: the placeholder of %s has no identity: %w",
			alloc.ReservationID, ErrUnsupported)
	}
	return &capacityReservation{
		id: alloc.ReservationID, class: alloc.Class, bytes: alloc.AllocatedBytes, held: bytes,
		path: path, rootDev: rootID.Dev, rootIno: rootID.Ino, fileDev: fileID.Dev, fileIno: fileID.Ino,
	}, nil
}

// arenaIdentity verifies the arena of an allocation and returns the
// identity of its root. The repository arena must sit on the filesystem of
// the repository, because the publication of an object happens there.
func arenaIdentity(s *Store, alloc Allocation, arena CapacityArena) (devInode, error) {
	info, err := s.fs.Stat(arena.Root)
	if err != nil {
		return devInode{}, fmt.Errorf("fileversion: the arena %s of the %s class: %w",
			arena.Root, alloc.Class, ErrUnsupported)
	}
	if !info.IsDir() {
		return devInode{}, fmt.Errorf("fileversion: the arena %s is not a directory: %w", arena.Root, ErrInvalid)
	}
	rootID, ok := devInoOf(info)
	if !ok {
		return devInode{}, fmt.Errorf("fileversion: the arena %s has no identity: %w", arena.Root, ErrUnsupported)
	}
	if alloc.Class != "repository" {
		return rootID, nil
	}
	repoInfo, err := s.fs.Stat(s.root)
	if err != nil {
		return devInode{}, fmt.Errorf("fileversion: the repository %s: %w", s.root, err)
	}
	repoID, ok := devInoOf(repoInfo)
	if !ok || repoID.Dev != rootID.Dev {
		return devInode{}, fmt.Errorf("fileversion: the repository arena %s is not on the filesystem of the repository: %w",
			arena.Root, ErrUnsupported)
	}
	return rootID, nil
}

// hold verifies that the space of a reservation is still there.
func (m *CapacityManager) hold(s *Store, id string, state *reservationState) (*capacityReservation, error) {
	res, ok := m.live[id]
	if !ok {
		res = m.rebuild(s, id, state)
	}
	arena, _ := m.plan.arenaOf(state.Class)
	rootInfo, err := s.fs.Stat(arena.Root)
	if err != nil {
		return nil, fmt.Errorf("fileversion: the arena %s of the reservation %q is gone: %w",
			arena.Root, id, ErrReserveUnavailable)
	}
	rootID, ok := devInoOf(rootInfo)
	if !ok || rootID.Dev != res.rootDev || rootID.Ino != res.rootIno {
		return nil, fmt.Errorf("fileversion: the arena %s of the reservation %q changed its identity: %w",
			arena.Root, id, ErrReserveUnavailable)
	}
	info, err := s.fs.Stat(res.path)
	if err != nil {
		return nil, fmt.Errorf("fileversion: the placeholder of the reservation %q is gone: %w",
			id, ErrReserveUnavailable)
	}
	fileID, ok := devInoOf(info)
	if !ok || fileID.Dev != res.fileDev || fileID.Ino != res.fileIno {
		return nil, fmt.Errorf("fileversion: the placeholder of the reservation %q changed its identity: %w",
			id, ErrReserveUnavailable)
	}
	if info.Size() < res.held {
		return nil, fmt.Errorf("fileversion: the placeholder of the reservation %q holds %d bytes, not %d: %w",
			id, info.Size(), res.held, ErrReserveUnavailable)
	}
	return res, nil
}

// rebuild re-derives the physical state of a reservation the manager did
// not allocate itself, which is the case after the repository was opened
// again.
func (m *CapacityManager) rebuild(s *Store, id string, state *reservationState) *capacityReservation {
	arena, _ := m.plan.arenaOf(state.Class)
	res := &capacityReservation{
		id: id, class: state.Class, bytes: state.Bytes, held: state.Bytes + reservationMetadataBytes,
		path: filepath.Join(arena.Root, state.Class, id+placeholderSuffix),
	}
	if info, err := s.fs.Stat(arena.Root); err == nil {
		if rootID, ok := devInoOf(info); ok {
			res.rootDev, res.rootIno = rootID.Dev, rootID.Ino
		}
	}
	if info, err := s.fs.Stat(res.path); err == nil {
		if fileID, ok := devInoOf(info); ok {
			res.fileDev, res.fileIno = fileID.Dev, fileID.Ino
		}
	}
	m.live[id] = res
	return res
}

// free gives the space of a released reservation back. The placeholder is
// removed, so the blocks go back to the filesystem; a link that the
// destination made to the same inode keeps them alive. A reservation
// whose bytes were converted keeps its blocks in the same way: the
// destination holds them now.
func (m *CapacityManager) free(s *Store, id string) {
	res, ok := m.live[id]
	if !ok {
		return
	}
	delete(m.live, id)
	if res.transferred {
		// The destination holds the space now; the release does not take
		// it away.
		return
	}
	_ = s.fs.Remove(res.path)
	_ = syncDir(s.fs, filepath.Dir(res.path))
}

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

// discard removes the placeholders of a reservation that could not be
// made. Nothing was admitted, so the space goes back right away.
func (m *CapacityManager) discard(s *Store, created []*capacityReservation) {
	for _, res := range created {
		_ = s.fs.Remove(res.path)
		_ = syncDir(s.fs, filepath.Dir(res.path))
	}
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

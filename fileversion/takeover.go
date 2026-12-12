package fileversion

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func (s *Store) stop(err error) error { s.invalidateTail(); s.fault = err; return err }

// Called with the project lock. A holder stamp covers the log, not meta.
func (s *Store) refreshTail() error {
	if s.fault != nil {
		return s.fault
	}
	confirmed := s.confirmTail()
	info, err := readMeta(s.fs, s.root)
	if err != nil {
		return s.stop(err)
	}
	if info.id != s.info.id || info.lock != s.info.lock || info.readers != s.info.readers {
		return s.stop(fmt.Errorf("fileversion: meta identity changed: %w", ErrCorruptLog))
	}
	s.info.quota, s.info.maxBlob = info.quota, info.maxBlob
	if confirmed {
		return nil
	}
	return s.takeover(true)
}

// After an ambiguous append, install the disk projection but leave the proof
// invalid: the operation still returns its original error and must be retried.
func (s *Store) takeover(stamp bool) (err error) {
	s.invalidateTail()
	defer func() {
		if err != nil {
			s.stop(err)
		}
	}()

	// 0. Converge repair names before checking final names.
	shards, err := s.convergeRepairs()
	if err != nil {
		return err
	}

	// 1. Remove only an incomplete final frame.
	scan, err := scanLog(s.logFile)
	if err != nil {
		return err
	}
	if scan.torn {
		if err := repairTail(s.logFile, scan.end); err != nil {
			return err
		}
	}

	// 2. Replay without touching historical objects.
	idx, err := fold(scan.records)
	if err != nil {
		return err
	}

	// 3. Verify only the final projection.
	refs, live, err := s.referenced(idx)
	if err != nil {
		return err
	}
	if err := verifyReservations(s.idx, idx); err != nil {
		return err
	}

	// 4. Protect live holders staging outside the lock.
	if err := s.cleanTemps(); err != nil {
		return err
	}

	// 5. Make objects and their paths durable before the log.
	if err := s.resync(refs, shards); err != nil {
		return err
	}

	// 6. Build the inventory and install the confirmed projection.
	known, total, err := s.inventory()
	if err != nil {
		return err
	}
	for h := range refs {
		if _, ok := known[h]; !ok {
			return corruptObject(h, "not a canonical regular file")
		}
	}
	oldIndex := s.idx
	s.idx, s.known, s.total, s.live = idx, known, total, live
	s.logEnd, s.tailFrameStart = scan.end, scan.lastStart
	if stamp {
		if err := s.stampTail(scan.end); err != nil {
			s.idx = oldIndex // Only a previously confirmed index may serve faulted reads.
			return err
		}
	}
	return nil
}

// verifyReservations checks that the identity of a reserved resource did not
// change across a takeover.
func verifyReservations(old, next *index) error {
	if old == nil || old.ext == nil {
		return nil
	}
	for id, state := range next.ext.reservations {
		previous, ok := old.ext.reservations[id]
		if !ok {
			continue
		}
		if previous.Class != state.Class || previous.FsID != state.FsID ||
			previous.ArenaID != state.ArenaID {
			return fmt.Errorf("fileversion: reservation %q changed its identity: %w", id, ErrCorruptLog)
		}
	}
	return nil
}

func (s *Store) cleanTemps() error {
	dir := filepath.Join(s.root, objectsName, "tmp")
	entries, err := s.fs.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		id, _, ok := strings.Cut(e.Name(), "-")
		if ok && e.Type().IsRegular() && s.holderExited(id) {
			if err := s.fs.Remove(filepath.Join(dir, e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return syncDir(s.fs, dir)
}

func (s *Store) resync(refs map[Hash]byte, shards []string) error {
	for h := range refs {
		fd, err := s.fs.OpenFile(s.objectPath(h), os.O_RDONLY, 0)
		if err != nil {
			return objectOpenError(h, err)
		}
		if err := errors.Join(fd.Sync(), fd.Close()); err != nil {
			return fmt.Errorf("sync object %s: %w", h, err)
		}
	}
	for _, dir := range shards {
		if err := syncDir(s.fs, dir); err != nil {
			return err
		}
	}
	if err := syncDir(s.fs, filepath.Join(s.root, objectsName)); err != nil {
		return err
	}
	if err := s.logFile.Sync(); err != nil {
		return err
	}
	// Create requires an existing parent and syncs the repository entry there.
	for _, dir := range []string{s.root, filepath.Dir(s.root)} {
		if err := syncDir(s.fs, dir); err != nil {
			return err
		}
	}
	return nil
}

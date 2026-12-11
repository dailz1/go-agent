package fileversion

import (
	"errors"
	"fmt"
	"io"
	"os"
)

const logReserveChunk int64 = 1 << 20

func createLog(f fsys, path string) error {
	fd, err := f.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	// This is a best-effort reserve, including on filesystems that don't
	// implement KEEP_SIZE. Sync the new file before its directory entry.
	_ = f.Fallocate(fd, 0, logReserveChunk)
	return errors.Join(fd.Sync(), fd.Close())
}

// appendFrame runs with the project lock held, after refreshing the known
// end. Callers publish an index and holder stamp only after success.
func (s *Store) appendFrame(body []byte) (int64, error) {
	frame, err := encodeFrame(body)
	if err != nil {
		return 0, err
	}
	st, err := s.logFile.Stat()
	if err != nil {
		return 0, err
	}
	end := s.logEnd
	if st.Size() != end {
		s.invalidateTail()
		return 0, fmt.Errorf("fileversion: append at byte %d (file size %d): %w", end, st.Size(), ErrCorruptLog)
	}
	s.invalidateTail()
	s.reserveLogSpace(end)
	if n, err := s.logFile.WriteAt(frame, end); err != nil || n != len(frame) {
		if err == nil {
			err = io.ErrShortWrite
		}
		return 0, s.appendFailed("write", err)
	}
	if err := s.logFile.Sync(); err != nil {
		return 0, s.appendFailed("sync", err)
	}
	s.tailFrameStart = end
	s.logEnd = end + int64(len(frame))
	return s.logEnd, nil
}

func (s *Store) appendFailed(action string, cause error) error {
	err := fmt.Errorf("fileversion: %s log: %w", action, cause)
	if recovery := s.reconcile(); recovery != nil {
		return errors.Join(err, fmt.Errorf("fileversion: reconcile log: %w", recovery))
	}
	return err
}

func (s *Store) reserveLogSpace(end int64) {
	// On reopen, the used length can already span several chunks; never
	// spend a reservation re-covering chunks entirely behind the end.
	reserved := max(s.logReserved, logReserveChunk)
	if end <= reserved-reserved/4 {
		return
	}
	reserved = max(reserved, end/logReserveChunk*logReserveChunk)
	if err := s.fs.Fallocate(s.logFile, reserved, logReserveChunk); err == nil {
		s.logReserved = reserved + logReserveChunk
	}
}

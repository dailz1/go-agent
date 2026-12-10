package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
)

// SyncThreadRecord confirms that the existing record at want.Seq matches
// want and is durable. It does not append records or create a thread log.
func (s *JSONLStore) SyncThreadRecord(ctx context.Context, thread string, want Record) error {
	if err := s.checkOpen(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	th, err := s.lockThread(ctx, thread)
	if err != nil {
		return err
	}
	defer th.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	// A failed Delete can leave cached records after removing the file.
	records, err := readValidPrefix(th.path)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("store: thread %q: no record at seq %d: %w", thread, want.Seq, fs.ErrNotExist)
	}
	if err != nil {
		return err
	}
	if want.Seq < 0 || want.Seq >= int64(len(records)) {
		return fmt.Errorf("store: thread %q: no record at seq %d: %w", thread, want.Seq, fs.ErrNotExist)
	}
	applied := records[want.Seq]
	if !recordContentMatches(applied, want) {
		return fmt.Errorf("store: thread %q seq %d: %w", thread, want.Seq, ErrRecordMismatch)
	}
	if err := th.ensureFile(s.dir, s.syncDirFn, false); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("store: thread %q: log file missing: %w", thread, fs.ErrNotExist)
		}
		return err
	}
	if err := s.syncFile(th.file); err != nil {
		return fmt.Errorf("store: sync thread %q: %w", thread, err)
	}
	return syncDirChain(s.dir, s.syncDirFn)
}

func syncDirChain(dir string, syncDirFn func(string) error) error {
	for d := dir; ; d = filepath.Dir(d) {
		if err := syncDirFn(d); err != nil {
			return fmt.Errorf("store: sync dir %q: %w", d, err)
		}
		if filepath.Dir(d) == d {
			return nil
		}
	}
}

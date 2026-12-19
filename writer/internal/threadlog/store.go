// Package threadlog serializes short accesses to one article's kernel store.
package threadlog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/dailz1/go-agent/store"
)

const MaxLogBytes int64 = 32 << 20

var (
	ErrBusy        = errors.New("writer: article has an active runner or editor")
	ErrUnsupported = errors.New("writer: cross-process locks require a supported Linux local filesystem")
	ErrLogLimit    = errors.New("writer: thread log size limit reached; preserve the log and start a new article")
)

type Store struct {
	dir   string
	limit int64
}

var _ store.Store = (*Store)(nil)

func New(articleDir string) *Store {
	return &Store{dir: articleDir, limit: MaxLogBytes}
}

// LockRun excludes another runner or controlled edit without excluding steering.
func LockRun(ctx context.Context, articleDir string) (func() error, error) {
	return lock(ctx, filepath.Join(articleDir, "run.lock"), false)
}

func (s *Store) Append(ctx context.Context, thread string, expected int64, records ...store.Record) (int64, error) {
	return operate(ctx, s, func(db *store.JSONLStore) (int64, error) {
		if err := s.checkAppend(ctx, db, thread, records); err != nil {
			return 0, err
		}
		return db.Append(ctx, thread, expected, records...)
	})
}

func (s *Store) Latest(ctx context.Context, thread string) (store.ThreadState, error) {
	return operate(ctx, s, func(db *store.JSONLStore) (store.ThreadState, error) {
		if _, err := s.logSize(thread); err != nil {
			return store.ThreadState{}, err
		}
		return db.Latest(ctx, thread)
	})
}

func (s *Store) History(ctx context.Context, thread string, from int64) ([]store.Record, error) {
	return operate(ctx, s, func(db *store.JSONLStore) ([]store.Record, error) {
		if _, err := s.logSize(thread); err != nil {
			return nil, err
		}
		return db.History(ctx, thread, from)
	})
}

func (s *Store) Delete(ctx context.Context, thread string) error {
	_, err := operate(ctx, s, func(db *store.JSONLStore) (struct{}, error) {
		if _, err := s.logSize(thread); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, db.Delete(ctx, thread)
	})
	return err
}

func operate[T any](
	ctx context.Context,
	s *Store,
	fn func(*store.JSONLStore) (T, error),
) (out T, err error) {
	unlock, err := lock(ctx, filepath.Join(s.dir, "log.lock"), true)
	if err != nil {
		return out, err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	dir := filepath.Join(s.dir, "thread")
	if err := os.Mkdir(dir, 0o700); err == nil {
		parent, err := os.Open(s.dir)
		if err != nil {
			return out, err
		}
		if err := errors.Join(parent.Sync(), parent.Close()); err != nil {
			return out, err
		}
	} else if !errors.Is(err, os.ErrExist) {
		return out, fmt.Errorf("create writer log directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return out, err
	}
	if !info.IsDir() {
		return out, fmt.Errorf("writer log path %q is not a directory", dir)
	}
	db, err := store.NewJSONL(dir)
	if err != nil {
		return out, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	return fn(db)
}

func (s *Store) logSize(thread string) (int64, error) {
	path := filepath.Join(s.dir, "thread", url.PathEscape(thread)+".jsonl")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("stat writer log: %w", err)
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("writer log %q is not a regular file", path)
	}
	if info.Size() > s.limit {
		return 0, fmt.Errorf("%q exceeds %d bytes: %w", path, s.limit, ErrLogLimit)
	}
	return info.Size(), nil
}

func (s *Store) checkAppend(
	ctx context.Context,
	db *store.JSONLStore,
	thread string,
	records []store.Record,
) error {
	size, err := s.logSize(thread)
	if err != nil {
		return err
	}
	if size+appendBound(records) <= s.limit {
		return nil
	}
	// Near the cap, let the kernel decide idempotency, including conflicting
	// IDs. Only possibly new records count toward the additional bytes.
	history, err := db.History(ctx, thread, 0)
	if err != nil {
		return err
	}
	if size, err = s.logSize(thread); err != nil {
		return err
	}
	seen := make(map[string]bool, len(history))
	for _, record := range history {
		seen[record.ID] = true
	}
	for _, record := range records {
		if !seen[record.ID] {
			size += appendBound([]store.Record{record})
			if size > s.limit {
				return fmt.Errorf("append would exceed %d bytes: %w", s.limit, ErrLogLimit)
			}
		}
	}
	return nil
}

func appendBound(records []store.Record) int64 {
	var size int64
	for _, record := range records {
		record.Seq = 1<<63 - 1
		record.RecordedAt = time.Date(2000, 1, 1, 0, 0, 0, 999999999, time.FixedZone("", 3600))
		if data, err := json.Marshal(record); err == nil {
			size += int64(len(data)) + 16 // default schema and timestamp headroom
		}
	}
	return size
}

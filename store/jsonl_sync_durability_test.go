package store

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func setSyncSeams(s *JSONLStore, file func(*os.File) error, dir func(string) error) {
	s.syncFile, s.syncDirFn = file, dir
}

func TestSyncThreadRecord_SyncsFileEvenWhenLoaded(t *testing.T) {
	t.Parallel()
	s, dir := newTestJSONL(t)
	want := appendSyncFixture(t, s)
	confirm := func(t *testing.T, s *JSONLStore) {
		t.Helper()
		calls := 0
		setSyncSeams(s, func(f *os.File) error {
			calls++
			return f.Sync()
		}, syncDir)
		if err := s.SyncThreadRecord(t.Context(), "t", want); err != nil {
			t.Fatalf("SyncThreadRecord: %v", err)
		}
		if calls != 1 {
			t.Errorf("file sync calls = %d, want 1", calls)
		}
	}
	t.Run("AlreadyOpen", func(t *testing.T) { confirm(t, s) })
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	t.Run("Reopened", func(t *testing.T) { confirm(t, openSyncStore(t, dir)) })
}

func TestSyncThreadRecord_SyncsAncestorsToRoot(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		existing, reopen bool
	}{
		{"CreatedByStore", false, false},
		{"AlreadyExisted", true, false},
		{"ReopenedBeforeFirstConfirmation", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "a", "b", "c")
			if tc.existing {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatalf("pre-create store directories: %v", err)
				}
			}
			s := openSyncStore(t, dir)
			want := appendSyncFixture(t, s)
			if tc.reopen {
				if err := s.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				s = openSyncStore(t, dir)
			}
			var got []string
			setSyncSeams(s, func(f *os.File) error {
				got = append(got, "file "+f.Name())
				return f.Sync()
			}, func(d string) error {
				got = append(got, "dir "+d)
				return syncDir(d)
			})
			var trace []string
			if tc.reopen {
				trace = append(trace, "dir "+dir) // directory sync from opening the file
			}
			trace = append(trace, "file "+filepath.Join(dir, "t.jsonl"))
			for d := dir; ; d = filepath.Dir(d) {
				trace = append(trace, "dir "+d)
				if filepath.Dir(d) == d {
					break
				}
			}
			if err := s.SyncThreadRecord(t.Context(), "t", want); err != nil {
				t.Fatalf("SyncThreadRecord: %v", err)
			}
			if !slices.Equal(got, trace) {
				t.Errorf("sync trace = %q, want %q", got, trace)
			}
		})
	}
}

func TestSyncThreadRecord_SyncFailureReturnsError(t *testing.T) {
	t.Parallel()
	fault := errors.New("injected sync failure")
	for _, tc := range []struct {
		name string
		file func(*os.File) error
		dir  func(string) error
	}{
		{"File", func(*os.File) error { return fault }, syncDir},
		{"Dir", (*os.File).Sync, func(string) error { return fault }},
		{"Root", (*os.File).Sync, func(dir string) error {
			if filepath.Dir(dir) == dir {
				return fault
			}
			return syncDir(dir)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newTestJSONL(t)
			want := appendSyncFixture(t, s)
			setSyncSeams(s, tc.file, tc.dir)
			if err := s.SyncThreadRecord(t.Context(), "t", want); !errors.Is(err, fault) || err == fault {
				t.Errorf("SyncThreadRecord = %v, want wrapped injected failure", err)
			}
			setSyncSeams(s, (*os.File).Sync, syncDir)
			if err := s.SyncThreadRecord(t.Context(), "t", want); err != nil {
				t.Fatalf("SyncThreadRecord after restoring sync: %v", err)
			}
		})
	}
}

func TestSyncThreadRecord_ReopenDirSyncFailurePreservesCause(t *testing.T) {
	t.Parallel()
	s, dir := newTestJSONL(t)
	want := appendSyncFixture(t, s)
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	s = openSyncStore(t, dir)
	cause := &fs.PathError{Op: "sync", Path: dir, Err: fs.ErrNotExist}
	s.syncDirFn = func(string) error { return cause }
	err := s.SyncThreadRecord(t.Context(), "t", want)
	if !errors.Is(err, cause) || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("SyncThreadRecord = %v, want wrapped directory sync cause %v", err, cause)
	}
	if err == cause || strings.Contains(err.Error(), "log file missing") {
		t.Errorf("SyncThreadRecord = %v, want store context without a missing-log diagnosis", err)
	}
}

func TestSyncThreadRecord_AfterTornTailRepair(t *testing.T) {
	t.Parallel()
	s, dir := newTestJSONL(t)
	want := appendSyncFixture(t, s)
	path := filepath.Join(dir, "t.jsonl")
	before := readSyncLog(t, path)
	appendSyncLogBytes(t, path, `{"seq":1`)
	if err := s.SyncThreadRecord(t.Context(), "t", want); err != nil {
		t.Fatalf("SyncThreadRecord: %v", err)
	}
	if got := readSyncLog(t, path); !bytes.Equal(got, before) {
		t.Errorf("log after confirmation = %q, want bytes before torn tail %q", got, before)
	}
}

func TestSyncThreadRecord_InteriorCorruption(t *testing.T) {
	t.Parallel()
	s, dir := newTestJSONL(t)
	want := appendSyncFixture(t, s)
	appendSyncLogBytes(t, filepath.Join(dir, "t.jsonl"), "not-json\n")
	tail := rec("tail", KindAgentEvent)
	tail.Seq = 2
	if err := appendRawRecord(dir, "t", tail); err != nil {
		t.Fatalf("append complete record after corruption: %v", err)
	}
	if err := s.SyncThreadRecord(t.Context(), "t", want); !errors.Is(err, ErrCorruptLog) {
		t.Errorf("SyncThreadRecord = %v, want ErrCorruptLog", err)
	}
}

func TestSyncThreadRecord_AfterFailedDeleteDoesNotRecreateLog(t *testing.T) {
	t.Parallel()
	fault := errors.New("injected delete directory sync failure")
	for _, tc := range []struct {
		name          string
		changePayload bool
		staleAppend   bool
		wantErr       error
	}{
		{"MatchingRecord", false, false, fs.ErrNotExist},
		{"DifferentPayload", true, false, fs.ErrNotExist},
		{"AppendAtStaleHead", false, true, fs.ErrNotExist},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, dir := newTestJSONL(t)
			want := appendSyncFixture(t, s)
			path := filepath.Join(dir, "t.jsonl")
			setSyncSeams(s, (*os.File).Sync, func(string) error { return fault })
			if err := s.Delete(t.Context(), "t"); !errors.Is(err, fault) {
				t.Fatalf("Delete = %v, want injected directory sync failure", err)
			}
			if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("stat after failed Delete = %v, want fs.ErrNotExist", err)
			}
			setSyncSeams(s, (*os.File).Sync, syncDir)
			if tc.changePayload {
				want.Payload = []byte(`{"value":2}`)
			}
			if tc.staleAppend {
				if _, err := s.Append(t.Context(), "t", 1, rec("b", KindAgentEvent)); !errors.Is(err, ErrRevisionConflict) {
					t.Fatalf("append at stale head = %v, want ErrRevisionConflict", err)
				}
			}
			if err := s.SyncThreadRecord(t.Context(), "t", want); !errors.Is(err, tc.wantErr) {
				t.Errorf("SyncThreadRecord = %v, want %v", err, tc.wantErr)
			}
			if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("stat after confirmation = %v, want fs.ErrNotExist", err)
			}
		})
	}
}

func TestDelete_DirSyncFailureStillResetsThread(t *testing.T) {
	t.Parallel()
	s, dir := newTestJSONL(t)
	ctx := t.Context()
	path := filepath.Join(dir, "t.jsonl")
	if head, err := s.Append(ctx, "t", 0, rec("a", KindAgentEvent), rec("b", KindAgentEvent)); err != nil || head != 2 {
		t.Fatalf("Append: head=%d err=%v", head, err)
	}
	fault := errors.New("injected delete directory sync failure")
	setSyncSeams(s, (*os.File).Sync, func(string) error { return fault })
	if err := s.Delete(ctx, "t"); !errors.Is(err, fault) {
		t.Fatalf("Delete = %v, want injected directory sync failure", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stat after failed Delete = %v, want fs.ErrNotExist", err)
	}
	setSyncSeams(s, (*os.File).Sync, syncDir)
	if st, err := s.Latest(ctx, "t"); err != nil || st.Head != 0 || len(st.Tail) != 0 || st.Checkpoint != nil {
		t.Errorf("Latest after failed Delete = %+v, %v; want empty thread", st, err)
	}
	if _, err := s.Append(ctx, "t", 1, rec("b", KindAgentEvent)); !errors.Is(err, ErrRevisionConflict) {
		t.Errorf("Append at stale head = %v, want ErrRevisionConflict", err)
	}
	if err := s.Delete(ctx, "t"); err != nil {
		t.Errorf("repeated Delete = %v, want nil", err)
	}
	if head, err := s.Append(ctx, "t", 0, rec("c", KindAgentEvent)); err != nil || head != 1 {
		t.Fatalf("Append from 0 = %d, %v; want head 1", head, err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	s = openSyncStore(t, dir)
	st, err := s.Latest(ctx, "t")
	if err != nil || st.Head != 1 || len(st.Tail) != 1 || st.Tail[0].Seq != 0 || st.Tail[0].ID != "c" {
		t.Errorf("Latest after reopen = %+v, %v; want record c at seq 0", st, err)
	}
}

func appendSyncLogBytes(t *testing.T, path, data string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open log: %v", err)
	}
	_, writeErr := f.WriteString(data)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		t.Fatalf("append raw bytes: %v", err)
	}
}

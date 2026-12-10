package store

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestRecordContentMatches(t *testing.T) {
	t.Parallel()
	applied := Record{ID: "a", Kind: KindAgentEvent, Schema: SchemaV1, Payload: []byte(`{"value":1}`)}
	for _, tc := range []struct {
		name   string
		change func(*Record)
		match  bool
	}{
		{"Identical", func(*Record) {}, true},
		{"ID", func(r *Record) { r.ID = "b" }, false},
		{"Kind", func(r *Record) { r.Kind = KindRunStarted }, false},
		{"Schema", func(r *Record) { r.Schema++ }, false},
		{"Payload", func(r *Record) { r.Payload = []byte(`{"value":2}`) }, false},
		{"SeqAndRecordedAt", func(r *Record) { r.Seq++; r.RecordedAt = time.Unix(1, 0) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := applied
			tc.change(&want)
			if got := recordContentMatches(applied, want); got != tc.match {
				t.Errorf("recordContentMatches = %t, want %t", got, tc.match)
			}
		})
	}
}

func TestEnsureFileWithoutCreateDoesNotCreate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	th := &jsonlThread{path: filepath.Join(dir, "t.jsonl")}
	t.Cleanup(func() {
		if th.file != nil {
			th.file.Close()
		}
	})
	if err := th.ensureFile(dir, syncDir, false); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("ensureFile(create=false) = %v, want fs.ErrNotExist", err)
	}
	if _, err := os.Stat(th.path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stat after ensureFile(create=false) = %v, want fs.ErrNotExist", err)
	}
	if err := th.ensureFile(dir, syncDir, true); err != nil {
		t.Fatalf("ensureFile(create=true): %v", err)
	}
	if _, err := os.Stat(th.path); err != nil {
		t.Fatalf("stat after ensureFile(create=true): %v", err)
	}
}

func setSyncSeams(s *JSONLStore, file func(*os.File) error, dir func(string) error) {
	s.syncFile, s.syncDirFn = file, dir
}

func TestSyncThreadRecord_StoreInterfaceUnchanged(t *testing.T) {
	t.Parallel()
	s, _ := newTestJSONL(t)
	want := appendSyncFixture(t, s)
	if err := s.SyncThreadRecord(t.Context(), "t", want); err != nil {
		t.Fatalf("SyncThreadRecord on concrete store: %v", err)
	}
}

func TestSyncThreadRecord_AppendsNothing(t *testing.T) {
	t.Parallel()
	s, dir := newTestJSONL(t)
	want := appendSyncFixture(t, s)
	path := filepath.Join(dir, "t.jsonl")
	head, count, size := syncLogState(t, s, path)
	if err := s.SyncThreadRecord(t.Context(), "t", want); err != nil {
		t.Fatalf("SyncThreadRecord: %v", err)
	}
	gotHead, gotCount, gotSize := syncLogState(t, s, path)
	if gotHead != head || gotCount != count || gotSize != size {
		t.Errorf("after confirmation (head, history, bytes) = (%d, %d, %d), want (%d, %d, %d)",
			gotHead, gotCount, gotSize, head, count, size)
	}
}

func TestSyncThreadRecord_MatchesFullContent(t *testing.T) {
	t.Parallel()
	s, _ := newTestJSONL(t)
	first := appendSyncFixture(t, s)
	want := first
	want.ID = "second"
	want.Payload = []byte(`{"value":2}`)
	if _, err := s.Append(t.Context(), "t", 1, want); err != nil {
		t.Fatalf("append second record: %v", err)
	}
	want.Seq = 1
	want.RecordedAt = time.Unix(1, 0)
	if err := s.SyncThreadRecord(t.Context(), "t", want); err != nil {
		t.Fatalf("confirm matching content at seq 1: %v", err)
	}
	want.Seq = first.Seq
	if err := s.SyncThreadRecord(t.Context(), "t", want); !errors.Is(err, ErrRecordMismatch) {
		t.Errorf("confirm second record at seq 0 = %v, want ErrRecordMismatch", err)
	}
}

func TestSyncThreadRecord_MissingThreadOrRecordNotCreated(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, thread string
		seq          int64
	}{
		{"UnknownThread", "missing", 0},
		{"OutOfRange", "t", 1},
		{"LargeSeq", "t", 1 << 32},
		{"NegativeSeq", "t", -1},
		{"EmptyLog", "empty", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, dir := newTestJSONL(t)
			want := appendSyncFixture(t, s)
			path := filepath.Join(dir, tc.thread+".jsonl")
			if tc.name == "EmptyLog" {
				if err := os.WriteFile(path, nil, 0o644); err != nil {
					t.Fatalf("create empty log: %v", err)
				}
			}
			want.Seq = tc.seq
			if err := s.SyncThreadRecord(t.Context(), tc.thread, want); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("SyncThreadRecord = %v, want fs.ErrNotExist", err)
			}
			switch tc.thread {
			case "missing":
				if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("stat missing log after confirmation = %v, want fs.ErrNotExist", err)
				}
			case "empty":
				if data := readSyncLog(t, path); len(data) != 0 {
					t.Errorf("empty log gained %d bytes", len(data))
				}
			case "t":
				if h, err := s.History(t.Context(), "t", 0); err != nil || len(h) != 1 {
					t.Errorf("existing history = %v, %v; want one record", h, err)
				}
			}
		})
	}
}

func TestSyncThreadRecord_MismatchFields(t *testing.T) {
	t.Parallel()
	s, _ := newTestJSONL(t)
	applied := appendSyncFixture(t, s)
	for _, tc := range []struct {
		name   string
		change func(*Record)
	}{
		{"ID", func(r *Record) { r.ID = "other" }},
		{"Kind", func(r *Record) { r.Kind = KindRunStarted }},
		{"Schema", func(r *Record) { r.Schema++ }},
		{"Payload", func(r *Record) { r.Payload = []byte(`{"value":2}`) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := applied
			tc.change(&want)
			if err := s.SyncThreadRecord(t.Context(), "t", want); !errors.Is(err, ErrRecordMismatch) {
				t.Errorf("SyncThreadRecord = %v, want ErrRecordMismatch", err)
			}
		})
	}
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
			fileCalls := 0
			setSyncSeams(s, func(f *os.File) error {
				fileCalls++
				return f.Sync()
			}, func(d string) error {
				got = append(got, d)
				return syncDir(d)
			})
			var chain []string
			if tc.reopen {
				chain = append(chain, s.dir) // directory sync from opening the file
			}
			for d := s.dir; ; d = filepath.Dir(d) {
				chain = append(chain, d)
				if filepath.Dir(d) == d {
					break
				}
			}
			if err := s.SyncThreadRecord(t.Context(), "t", want); err != nil {
				t.Fatalf("SyncThreadRecord: %v", err)
			}
			if fileCalls != 1 || !slices.Equal(got, chain) {
				t.Errorf("synced file %d times and dirs %v, want file once and dirs %v", fileCalls, got, chain)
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

func TestSyncThreadRecord_ClosedAndCancelled(t *testing.T) {
	t.Parallel()
	t.Run("Closed", func(t *testing.T) {
		s, _ := newTestJSONL(t)
		want := appendSyncFixture(t, s)
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := s.SyncThreadRecord(t.Context(), "t", want); !errors.Is(err, ErrClosed) {
			t.Errorf("SyncThreadRecord = %v, want ErrClosed", err)
		}
	})
	t.Run("Cancelled", func(t *testing.T) {
		s, _ := newTestJSONL(t)
		want := appendSyncFixture(t, s)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := s.SyncThreadRecord(ctx, "t", want); !errors.Is(err, ctx.Err()) {
			t.Errorf("SyncThreadRecord = %v, want %v", err, ctx.Err())
		}
	})
}

func TestSyncThreadRecord_StaleCacheAfterFailedDeleteIsNotRecreated(t *testing.T) {
	t.Parallel()
	fault := errors.New("injected delete directory sync failure")
	for _, tc := range []struct {
		name          string
		changePayload bool
		reappend      bool
		wantErr       error
	}{
		{"MatchingCache", false, false, fs.ErrNotExist},
		{"DifferentPayload", true, false, fs.ErrNotExist},
		{"SequenceGapAfterAppend", false, true, ErrCorruptLog},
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
			if tc.reappend {
				if _, err := s.Append(t.Context(), "t", 1, rec("b", KindAgentEvent)); err != nil {
					t.Fatalf("append at cached head: %v", err)
				}
			}
			if err := s.SyncThreadRecord(t.Context(), "t", want); !errors.Is(err, tc.wantErr) {
				t.Errorf("SyncThreadRecord = %v, want %v", err, tc.wantErr)
			}
			if !tc.reappend {
				if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("stat after confirmation = %v, want fs.ErrNotExist", err)
				}
			}
		})
	}
}

func appendSyncFixture(t *testing.T, s *JSONLStore) Record {
	t.Helper()
	r := rec("a", KindAgentEvent)
	r.Payload = []byte(`{"value":1}`)
	if _, err := s.Append(t.Context(), "t", 0, r); err != nil {
		t.Fatalf("append fixture: %v", err)
	}
	return r
}

func openSyncStore(t *testing.T, dir string) *JSONLStore {
	t.Helper()
	s, err := NewJSONL(dir)
	if err != nil {
		t.Fatalf("NewJSONL: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func syncLogState(t *testing.T, s *JSONLStore, path string) (int64, int, int) {
	t.Helper()
	state, err := s.Latest(t.Context(), "t")
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	history, err := s.History(t.Context(), "t", 0)
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	return state.Head, len(history), len(readSyncLog(t, path))
}

func readSyncLog(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	return data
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

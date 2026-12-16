package store

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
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

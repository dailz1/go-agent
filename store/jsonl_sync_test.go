package store

import (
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

func setSyncSeams(s *JSONLStore, file func(*os.File) error, dir func(string) error) {
	s.syncFile, s.syncDirFn = file, dir
}

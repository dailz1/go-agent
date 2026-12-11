package fileversion

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func objectTestStore(t *testing.T, model bool, limit int64) *Store {
	t.Helper()
	root := filepath.Join(t.TempDir(), "repo")
	var disk fsys = osFS{}
	if model {
		disk = newModelFS(t, filepath.Dir(root))
	}
	s, err := Create(context.Background(), root, withFS(disk), WithMaxBlob(limit))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func mustStage(t *testing.T, s *Store, text string) (Hash, string) {
	t.Helper()
	h, _, _, tmp, err := s.stageObject(1, Source{Data: []byte(text)})
	if err != nil {
		t.Fatal(err)
	}
	return h, tmp
}

func TestStage_RoundTripRawAndFlate(t *testing.T) {
	noise := make([]byte, 2048)
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range noise {
		noise[i] = byte(rng.Uint32())
	}
	for _, tc := range []struct {
		name string
		data []byte
		enc  byte
		path bool
	}{
		{"small-inline", []byte("plain"), 0, false},
		{"empty-inline", []byte{}, 0, false},
		{"incompressible-inline", noise, 0, false},
		{"compressible-path-at-threshold", bytes.Repeat([]byte("data"), 256), 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := objectTestStore(t, false, 4096)
			src := Source{Data: tc.data}
			if tc.path {
				path := filepath.Join(t.TempDir(), "source")
				if err := os.WriteFile(path, tc.data, 0o600); err != nil {
					t.Fatal(err)
				}
				src = Source{Path: path}
			}
			h, raw, stored, tmp, err := s.stageObject(1, src)
			if err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(tmp)
			if err != nil {
				t.Fatal(err)
			}
			if len(b) < 22 {
				t.Fatalf("staged object lacks a full header: %x", b)
			}
			if raw != int64(len(tc.data)) || int64(len(b)) != 22+stored || h != sha256.Sum256(append([]byte{1}, tc.data...)) ||
				string(b[:4]) != "FVO1" || b[4] != 1 || b[5] != tc.enc ||
				binary.LittleEndian.Uint64(b[6:14]) != uint64(raw) || binary.LittleEndian.Uint64(b[14:22]) != uint64(stored) {
				t.Fatalf("unexpected stage metadata: hash=%s raw=%d stored=%d header=%x", h, raw, stored, b[:22])
			}
			if tc.enc == 1 && stored >= raw {
				t.Fatalf("compression kept %d bytes from %d", stored, raw)
			}
			mustPublish(t, s, tmp, h)
			assertObjectBytes(t, s, h, string(tc.data))
		})
	}
}

func TestStage_FsyncsKeptFile(t *testing.T) {
	for _, n := range []int{16, 2048} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			s := objectTestStore(t, false, 4096)
			probe := &objectProbeFS{fsys: s.fs}
			s.fs = probe
			_, tmp := mustStage(t, s, string(bytes.Repeat([]byte("a"), n)))
			if !strings.HasPrefix(filepath.Base(tmp), s.holderID()+"-") {
				t.Fatalf("staging name lacks holder prefix: %s", tmp)
			}
			requireTrace(t, probe.trace, "sync:"+tmp)
			entries, err := s.fs.ReadDir(filepath.Dir(tmp))
			if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(tmp) {
				t.Fatalf("kept temp: entries=%v err=%v", entries, err)
			}
		})
	}
}

func TestStage_MaxBytes(t *testing.T) {
	s := objectTestStore(t, false, 4)
	_, tmp := mustStage(t, s, "four")
	if err := s.fs.Remove(tmp); err != nil {
		t.Fatal(err)
	}
	_, _, _, _, err := s.stageObject(1, Source{Data: []byte("fives")})
	if !errors.Is(err, ErrBlobTooLarge) {
		t.Fatalf("oversize stage: %v, want ErrBlobTooLarge", err)
	}
	assertNoStageTemps(t, s)
}

func TestStage_SyncFailureLeavesNoTemp(t *testing.T) {
	s := objectTestStore(t, false, 4096)
	injected := errors.New("temp sync failed")
	s.fs = &objectProbeFS{fsys: s.fs, syncError: injected}
	_, _, _, _, err := s.stageObject(1, Source{Data: bytes.Repeat([]byte("a"), 2048)})
	if !errors.Is(err, injected) {
		t.Fatalf("stage: %v, want temp sync error", err)
	}
	assertNoStageTemps(t, s)
}

func assertNoStageTemps(t *testing.T, s *Store) {
	t.Helper()
	entries, err := s.fs.ReadDir(filepath.Join(s.root, "objects", "tmp"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("staging directory: %v, %v; want empty", entries, err)
	}
}

func TestObject_BlobAndManifestHashesDiffer(t *testing.T) {
	s := objectTestStore(t, false, 4096)
	src := Source{Data: []byte("same bytes")}
	a, _, _, _, err := s.stageObject(1, src)
	if err != nil {
		t.Fatal(err)
	}
	b, _, _, _, err := s.stageObject(2, src)
	if err != nil {
		t.Fatal(err)
	}
	if a == b || a != sha256.Sum256(append([]byte{1}, src.Data...)) || b != sha256.Sum256(append([]byte{2}, src.Data...)) {
		t.Fatalf("domain-separated hashes: blob=%s manifest=%s", a, b)
	}
}

package fileversion

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"testing"
)

func readFixtureBytes(t *testing.T, s *Store, path string) []byte {
	t.Helper()
	fd, err := s.fs.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(fd)
	if err = errors.Join(err, fd.Close()); err != nil {
		t.Fatal(err)
	}
	return b
}

func assertObjectBytes(t *testing.T, s *Store, h Hash, want string) {
	t.Helper()
	r, err := s.openObject(h, 1)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(r)
	if err = errors.Join(err, r.Close()); err != nil || string(b) != want {
		t.Fatalf("object: got %q, %v; want %q", b, err, want)
	}
}

func TestOpenBlob_VerifiesHashAtEOF(t *testing.T) {
	s := objectTestStore(t, false, 4096)
	h, tmp := mustStage(t, s, "good")
	if _, err := s.openObject(h, 1); !errors.Is(err, ErrObjectMissing) {
		t.Fatalf("missing object: %v", err)
	}
	mustPublish(t, s, tmp, h)
	corruptObjectFixture(t, s, objectFixturePath(s, h), 22)
	r, err := s.openObject(h, 1)
	if err != nil {
		t.Fatalf("valid header should open: %v", err)
	}
	first := make([]byte, 1)
	if _, err := io.ReadFull(r, first); err != nil || first[0] != '!' {
		t.Fatalf("first read: %q, %v", first, err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("early Close must not return a verdict: %v", err)
	}
	r, err = s.openObject(h, 1)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(r)
	if !errors.Is(err, ErrCorruptObject) {
		t.Errorf("EOF verification: %v, want ErrCorruptObject", err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestReadBlob_Bounded(t *testing.T) {
	var payload bytes.Buffer
	z, err := flate.NewWriter(&payload, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := z.Write(bytes.Repeat([]byte("a"), 2048)); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	packed := payload.Bytes()
	for _, tc := range []struct {
		name        string
		raw, stored uint64
		data        []byte
		maxRead     int
	}{
		{"above-absolute-cap", (4 << 30) + 1, uint64(len(packed)), packed, 0},
		{"small-declared-raw", 2, uint64(len(packed)), packed, 2},
		{"trailing-deflate-input", 2048, uint64(len(packed) + 1), append(bytes.Clone(packed), '!'), 2048},
		{"truncated-deflate-input", 2048, uint64(len(packed) - 1), packed[:len(packed)-1], 2048},
		{"bytes-outside-stored-length", 2048, uint64(len(packed)), append(bytes.Clone(packed), '!'), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := objectTestStore(t, false, 4096)
			h, tmp := mustStage(t, s, string(bytes.Repeat([]byte("a"), 2048)))
			mustPublish(t, s, tmp, h)
			header := []byte("FVO1\x01\x01")
			header = binary.LittleEndian.AppendUint64(header, tc.raw)
			header = binary.LittleEndian.AppendUint64(header, tc.stored)
			if err := os.WriteFile(objectFixturePath(s, h), append(header, tc.data...), 0o600); err != nil {
				t.Fatal(err)
			}
			r, err := s.openObject(h, 1)
			var got []byte
			if err == nil {
				got, err = io.ReadAll(r)
				if closeErr := r.Close(); closeErr != nil {
					t.Fatal(closeErr)
				}
			}
			if !errors.Is(err, ErrCorruptObject) || len(got) > tc.maxRead {
				t.Fatalf("read %d bytes, %v; want at most %d bytes and ErrCorruptObject", len(got), err, tc.maxRead)
			}
		})
	}
	s := objectTestStore(t, false, 4096)
	h, tmp := mustStage(t, s, "already admitted")
	mustPublish(t, s, tmp, h)
	// Read uses the absolute cap, independent of the current admission limit.
	if err := s.SetLimits(t.Context(), Limits{MaxBlob: 1, Quota: -1}); err != nil {
		t.Fatalf("lower admission limit: %v", err)
	}
	assertObjectBytes(t, s, h, "already admitted")
}

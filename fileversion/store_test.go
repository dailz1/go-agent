package fileversion

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestTamperedMetaNotInitialized pins the meta integrity verdict: trailing
// garbage after the meta object is not tolerated; Open must report the
// repository as not initialized instead of reading past the JSON value.
func TestTamperedMetaNotInitialized(t *testing.T) {
	root := filepath.Join(t.TempDir(), "repo")
	s, err := Create(context.Background(), root)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	want := s.info
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	metaPath := filepath.Join(root, metaName)
	valid, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatalf("read meta: %v", err)
	}
	if err := os.WriteFile(metaPath, append(valid, []byte("!!")...), 0o600); err != nil {
		t.Fatalf("tamper meta: %v", err)
	}
	if _, err := Open(context.Background(), root); !errors.Is(err, ErrNotInitialized) {
		t.Fatalf("open with tampered meta: got %v, want ErrNotInitialized", err)
	}
	if err := os.WriteFile(metaPath, valid, 0o600); err != nil {
		t.Fatalf("restore meta: %v", err)
	}
	s2, err := Open(context.Background(), root)
	if err != nil {
		t.Fatalf("open with restored meta: %v", err)
	}
	defer s2.Close()
	if s2.info != want {
		t.Fatalf("restored meta opened a different store: %+v vs %+v", s2.info, want)
	}
}

// TestNewerFormatIsUnsupportedFormat pins the format verdict: a well-formed
// meta claiming a newer format is ErrUnsupportedFormat even when it also
// carries fields this build does not know.
func TestNewerFormatIsUnsupportedFormat(t *testing.T) {
	root := filepath.Join(t.TempDir(), "repo")
	s, err := Create(context.Background(), root)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	newer := fmt.Sprintf(
		`{"extra":true,"fmt":2,"id":%q,"lock":{"dev":%d,"ino":%d},"maxBlob":%d,"quota":%d,"readers":{"dev":%d,"ino":%d}}`,
		s.info.id, s.info.lock.Dev, s.info.lock.Ino, s.info.maxBlob, s.info.quota, s.info.readers.Dev, s.info.readers.Ino,
	)
	if err := os.WriteFile(filepath.Join(root, metaName), []byte(newer), 0o600); err != nil {
		t.Fatalf("write newer meta: %v", err)
	}
	if _, err := Open(context.Background(), root); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("open with newer meta: got %v, want ErrUnsupportedFormat", err)
	}
}

// TestCreateLimitsValidation pins the shared Limits rule at the Create
// option boundary: the quota is positive or exactly -1, MaxBlob is
// positive and within the decode cap.
func TestCreateLimitsValidation(t *testing.T) {
	const gib = 1 << 30
	cases := []struct {
		name    string
		opts    []Option
		wantErr bool
	}{
		{"defaults", nil, false},
		{"quota unlimited", []Option{WithQuota(-1)}, false},
		{"quota one byte", []Option{WithQuota(1)}, false},
		{"quota zero", []Option{WithQuota(0)}, true},
		{"quota below -1", []Option{WithQuota(-2)}, true},
		{"maxBlob at cap", []Option{WithMaxBlob(4 * gib)}, false},
		{"maxBlob over cap", []Option{WithMaxBlob(4*gib + 1)}, true},
		{"maxBlob zero", []Option{WithMaxBlob(0)}, true},
		{"maxBlob negative", []Option{WithMaxBlob(-1)}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "repo")
			s, err := Create(context.Background(), root, tc.opts...)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("create: got %v, want ErrInvalid", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			if err := s.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}
		})
	}
}

// TestMetaLimitsNotInitialized pins the same rule at the persisted-meta
// boundary: a well-formed meta carrying out-of-domain limits is invalid,
// while -1 quota and the cap-exact MaxBlob round-trip.
func TestMetaLimitsNotInitialized(t *testing.T) {
	const gib = 1 << 30
	cases := []struct {
		name    string
		quota   int64
		maxBlob int64
		wantErr bool
	}{
		{"quota zero", 0, gib, true},
		{"quota below -1", -2, gib, true},
		{"quota unlimited", -1, gib, false},
		{"maxBlob zero", 10 * gib, 0, true},
		{"maxBlob over cap", 10 * gib, 4*gib + 1, true},
		{"maxBlob at cap", 10 * gib, 4 * gib, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "repo")
			s, err := Create(context.Background(), root)
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			if err := s.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}
			meta := fmt.Sprintf(
				`{"fmt":1,"id":%q,"lock":{"dev":%d,"ino":%d},"maxBlob":%d,"quota":%d,"readers":{"dev":%d,"ino":%d}}`,
				s.info.id, s.info.lock.Dev, s.info.lock.Ino, tc.maxBlob, tc.quota, s.info.readers.Dev, s.info.readers.Ino,
			)
			if err := os.WriteFile(filepath.Join(root, metaName), []byte(meta), 0o600); err != nil {
				t.Fatalf("write meta: %v", err)
			}
			_, err = Open(context.Background(), root)
			if tc.wantErr {
				if !errors.Is(err, ErrNotInitialized) {
					t.Fatalf("open with meta quota %d maxBlob %d: got %v, want ErrNotInitialized", tc.quota, tc.maxBlob, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("open with meta quota %d maxBlob %d: %v", tc.quota, tc.maxBlob, err)
			}
		})
	}
}

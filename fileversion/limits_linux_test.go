//go:build linux

package fileversion

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetLimits_RewritesMetaAtomically(t *testing.T) {
	s := createLockTestStore(t)
	path := filepath.Join(s.root, metaName)
	old, err := os.Open(path)
	requireOK(t, err)
	defer old.Close()
	before := s.info

	requireOK(t, s.SetLimits(t.Context(), testLimits))

	oldStat, err := old.Stat()
	requireOK(t, err)
	newStat, err := os.Stat(path)
	requireOK(t, err)
	if os.SameFile(oldStat, newStat) {
		t.Fatal("SetLimits overwrote the existing meta inode")
	}
	oldBytes := make([]byte, oldStat.Size())
	_, err = old.ReadAt(oldBytes, 0)
	requireOK(t, err)
	if !bytes.Equal(oldBytes, metaBytes(before)) {
		t.Fatalf("old descriptor no longer exposes the original meta: %s", oldBytes)
	}
	reopened := openLockTestStore(t, s.root)
	before.quota, before.maxBlob = testLimits.Quota, testLimits.MaxBlob
	if reopened.info != before {
		t.Fatalf("reopened meta: got %+v, want %+v", reopened.info, before)
	}
}

func TestSetLimits_LimitValidator(t *testing.T) {
	const cap = 4 << 30
	for _, tc := range []struct {
		name string
		l    Limits
		ok   bool
	}{
		{"at cap", Limits{Quota: -1, MaxBlob: cap}, true},
		{"over cap", Limits{Quota: 1, MaxBlob: cap + 1}, false},
		{"zero max blob", Limits{Quota: 1, MaxBlob: 0}, false},
		{"zero quota", Limits{Quota: 0, MaxBlob: 1}, false},
		{"negative quota", Limits{Quota: -2, MaxBlob: 1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := createLockTestStore(t)
			err := s.SetLimits(t.Context(), tc.l)
			if tc.ok {
				requireOK(t, err)
			} else {
				requireError(t, err, ErrInvalid)
			}
		})
	}
}

func TestSetLimits_SyncFailureKeepsOldMeta(t *testing.T) {
	f := &faultFS{target: kindMeta}
	s := createLockTestStore(t, withFS(f))
	before := s.info
	f.armed = true
	requireError(t, s.SetLimits(t.Context(), testLimits), errInjectedIO)
	after := openLockTestStore(t, s.root)
	if after.info != before {
		t.Fatalf("meta changed after failed file sync: got %+v, want %+v", after.info, before)
	}
}

type faultKind uint8

const (
	kindStamp faultKind = iota
	kindMeta
)

var errInjectedIO = errors.New("injected I/O failure")

type faultFS struct {
	osFS
	target faultKind
	armed  bool
}

func (f *faultFS) OpenFile(path string, flag int, perm os.FileMode) (file, error) {
	h, err := f.osFS.OpenFile(path, flag, perm)
	if err != nil || !f.armed || flag&(os.O_WRONLY|os.O_RDWR) == 0 {
		return h, err
	}
	name := filepath.Base(path)
	if f.target == kindStamp && name == lockName {
		return failStampWrite{h}, nil
	}
	if f.target == kindMeta && (name == metaName || strings.HasPrefix(name, ".tmp-")) {
		return failMetaSync{h}, nil
	}
	return h, nil
}

type failStampWrite struct{ file }

func (failStampWrite) WriteAt([]byte, int64) (int, error) { return 0, errInjectedIO }

type failMetaSync struct{ file }

func (failMetaSync) Sync() error { return errInjectedIO }

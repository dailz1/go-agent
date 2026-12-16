//go:build linux

package fileversion

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCommitNode_QuotaChargesCorruptKnownObject(t *testing.T) {
	for _, state := range []string{"one-byte header", "valid header wrong hash"} {
		t.Run(state, func(t *testing.T) {
			s := logRepo(t, osFS{})
			final := s.objectPath(emptyTreeHash)
			bad := []byte("!")
			if state == "valid header wrong hash" {
				_, _, _, tmp, err := s.stageObject(treeKind, Source{Data: []byte("!")})
				requireOK(t, err)
				bad = readFixtureBytes(t, s, tmp)
			}
			requireOK(t, os.MkdirAll(filepath.Dir(final), 0700))
			requireOK(t, os.WriteFile(final, bad, 0600))
			a, probe := openTraced(t, s)
			u, err := a.Usage(t.Context())
			requireOK(t, err)
			if u.Total != int64(len(bad)) || u.Live != 0 {
				t.Fatalf("corrupt garbage on open: %+v", u)
			}
			raw, err := encodeTree(nil)
			requireOK(t, err)
			h, r, n, tmp, err := a.stageObject(treeKind, Source{Data: raw})
			requireOK(t, err)
			size := n + objectHeaderSize
			good := readFixtureBytes(t, a, tmp)
			rec, err := prepareRecord(rooted(t, indexNode(t, 1, 1, 0, 1, "main", false, 0), h))
			requireOK(t, err)
			commit := func() error {
				return a.withProject(t.Context(), func() error {
					_, err := a.commitRecord(rec, nil, map[Hash]stagedObject{h: {tmp: tmp, raw: r, stored: size}})
					return err
				})
			}
			requireOK(t, a.SetLimits(t.Context(), Limits{Quota: u.Total, MaxBlob: 1024}))
			probe.trace = nil
			err = commit()
			if !errors.Is(err, ErrQuotaExceeded) {
				t.Fatalf("quota=%d, repair %d -> %d: got %v; log now %d bytes", u.Total, len(bad), size, err, len(logBytes(t, a)))
			}
			requireTrace(t, probe.trace)
			if !bytes.Equal(readFixtureBytes(t, a, final), bad) || len(logBytes(t, a)) != 0 || len(a.idx.receipts) != 0 {
				t.Fatal("quota rejection changed object, log, or receipts")
			}
			t.Logf("quota=%d: original %d bytes unchanged, no publication, log or receipt", u.Total, len(bad))
			requireOK(t, a.SetLimits(t.Context(), Limits{Quota: size, MaxBlob: 1024}))
			requireOK(t, commit())
			b, err := reopenLog(t, a)
			requireOK(t, err)
			after, err := b.Usage(t.Context())
			requireOK(t, err)
			if !bytes.Equal(readFixtureBytes(t, b, final), good) || after.Total != size || after.Live != size || b.idx.seq != 1 || !bytes.Equal(logBytes(t, b), rec.frame) {
				t.Fatalf("repair not committed: usage=%+v seq=%d", after, b.idx.seq)
			}
			t.Logf("quota=%d: repaired object verified on reopen; total=live=%d, committed frames=1", size, size)
		})
	}
}

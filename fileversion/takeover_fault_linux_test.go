//go:build linux

package fileversion

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func ambiguous(t *testing.T) (*Store, *objectProbeFS, record) {
	t.Helper()
	s := logRepo(t, osFS{})
	r := firstNode(t, s)
	a, p := openTraced(t, s)
	e := errors.New("injected ambiguous log sync")
	a.logFile = &logFaultFile{file: a.logFile, syncErr: e}
	prepared, err := prepareRecord(r)
	requireOK(t, err)
	err = a.withProject(t.Context(), func() error { _, err := a.commitRecord(prepared, nil, nil); return err })
	requireError(t, err, e)
	return a, p, r
}
func TestTakeover_AmbiguousAppendReloads(t *testing.T) {
	s, _, r := ambiguous(t)
	prior, err := s.idx.lookupReceipt(r.Op, r.Step, r.Kind, r.Ask)
	requireOK(t, err)
	if prior.seq != 1 || s.idx.lines[1].Head != 1 {
		t.Fatalf("after failed Sync: receipt %d, heads %v", prior.seq, s.idx.lines)
	}
}
func TestStamp_InvalidatedOnAmbiguousFailure(t *testing.T) {
	s, p, _ := ambiguous(t)
	if s.tailConfirmed {
		t.Fatal("ambiguous append left a trusted stamp")
	}
	p.trace = nil
	requireOK(t, refreshNow(t, s))
	syncOrder(t, s, p.trace, emptyTreeHash)
}
func TestTakeover_FaultedStoreRefusesWritesAndSweep(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		s := logRepo(t, osFS{})
		r := firstNode(t, s)
		injectLog(t, s, frames(t, r))
		requireOK(t, refreshNow(t, s))
		var want error = ErrObjectMissing
		if unknown {
			r.Kind = "future"
			injectLog(t, s, frames(t, r))
			want = ErrUnsupportedFormat
		} else {
			requireOK(t, os.Remove(s.objectPath(emptyTreeHash)))
			s.invalidateTail()
		}
		first := refreshNow(t, s)
		requireError(t, first, want)
		if !unknown {
			fixtureTree(t, s)
		}
		if err := s.withProject(t.Context(), func() error { t.Fatal("sweep/write entered after fault"); return nil }); err != first {
			t.Fatalf("lost original error: %v", err)
		}
		err := s.withReadIndex(t.Context(), func(idx *index) error {
			if unknown || idx.seq != 1 {
				t.Fatal("exposed wrong projection")
			}
			return nil
		})
		if unknown {
			requireError(t, err, want)
		} else {
			requireOK(t, err)
		}
	}
}
func TestTakeover_ConvergesRepairNames(t *testing.T) {
	for _, state := range []string{"missing", "corrupt", "good", "bad-repair"} {
		t.Run(state, func(t *testing.T) {
			s, m := modelLogRepo(t)
			h, tmp := mustStage(t, s, "kept")
			mustPublish(t, s, tmp, h)
			final := s.objectPath(h)
			_, tmp = mustStage(t, s, "kept")
			repair := filepath.Join(filepath.Dir(final), "repair-"+h.String()+"-"+strings.Repeat("a", 32))
			requireOK(t, s.fs.Link(tmp, repair))
			switch state {
			case "missing", "bad-repair":
				requireOK(t, s.fs.Remove(final))
			case "corrupt":
				corruptObjectFixture(t, s, final, 22)
			}
			if state == "bad-repair" {
				corruptObjectFixture(t, s, repair, 22)
			}
			requireOK(t, syncDir(s.fs, filepath.Dir(final)))
			requireOK(t, s.Close())
			m.crash()
			a, _ := openTraced(t, s)
			requireOK(t, a.Close())
			m.crash()
			if _, err := os.Stat(repair); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("repair retained: %v", err)
			}
			if state == "bad-repair" {
				if _, err := os.Stat(final); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("installed invalid repair")
				}
			} else {
				b, err := os.ReadFile(final)
				requireOK(t, err)
				if len(b) != 26 || string(b[22:]) != "kept" {
					t.Fatalf("after second cut: %x", b)
				}
			}
		})
	}
}

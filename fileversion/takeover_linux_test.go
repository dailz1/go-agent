//go:build linux

package fileversion

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func refreshNow(t *testing.T, s *Store) error {
	t.Helper()
	return s.withProject(t.Context(), func() error { return nil })
}
func openTraced(t *testing.T, s *Store) (*Store, *objectProbeFS) {
	t.Helper()
	probe := &objectProbeFS{fsys: s.fs}
	r, err := Open(t.Context(), s.root, withFS(probe))
	requireOK(t, err)
	t.Cleanup(func() { _ = r.Close() })
	return r, probe
}
func syncOrder(t *testing.T, s *Store, trace []string, root Hash) {
	t.Helper()
	p := s.objectPath(root)
	requireTrace(t, trace, "sync:"+filepath.Join(s.root, "objects", "tmp"), "sync:"+p, "sync:"+filepath.Dir(p), "sync:"+filepath.Join(s.root, "objects"), "sync:"+filepath.Join(s.root, "log"), "sync:"+s.root, "sync:"+filepath.Dir(s.root))
}
func TestTakeover_ForeignUnsyncedRecordIsResynced(t *testing.T) {
	s, m := modelLogRepo(t)
	a, probe := openTraced(t, s)
	frame := frames(t, firstNode(t, s))
	// Simulate the old process exiting after a complete WriteAt but before Sync.
	requireOK(t, s.withProject(t.Context(), func() error {
		n, err := s.logFile.WriteAt(frame, 0)
		if n != len(frame) {
			t.Fatalf("wrote %d/%d", n, len(frame))
		}
		return err
	}))
	requireOK(t, s.Close())
	probe.trace = nil
	requireOK(t, refreshNow(t, a))
	syncOrder(t, a, probe.trace, emptyTreeHash)
	t.Logf("takeover of %d unsynced bytes: %v", len(frame), probe.trace)
	requireOK(t, a.Close())
	m.crash()
	got, err := os.ReadFile(filepath.Join(a.root, "log"))
	requireOK(t, err)
	if !bytes.Equal(frame, got) {
		t.Fatal("power loss discarded acknowledged frame")
	}
	r, _ := openTraced(t, s)
	if r.logEnd != int64(len(frame)) {
		t.Fatalf("reopened offset %d", r.logEnd)
	}
	t.Logf("after power loss: %d exact bytes survived; fresh handle confirmed end %d", len(got), r.logEnd)
}
func TestTakeover_ForeignTailIsResynced(t *testing.T) {
	s := logRepo(t, osFS{})
	r := firstNode(t, s)
	injectLog(t, s, frames(t, r))
	a, p := openTraced(t, s)
	requireOK(t, s.withProject(t.Context(), func() error {
		b := frames(t, r)
		next := bytes.Replace(b, []byte("main"), []byte("side"), 1)
		body := next[frameHeader : len(next)-1]
		injectLog(t, s, logFrame(t, body))
		return s.stampTail(int64(len(b)))
	}))
	p.trace = nil
	requireOK(t, refreshNow(t, a))
	syncOrder(t, a, p.trace, emptyTreeHash)
}
func TestOpen_FreshHandleAlwaysTakesOver(t *testing.T) {
	s := logRepo(t, osFS{})
	injectLog(t, s, frames(t, firstNode(t, s)))
	a, _ := openTraced(t, s)
	b, p := openTraced(t, a)
	syncOrder(t, b, p.trace, emptyTreeHash)
}
func TestTakeover_FastPathWhenOwnStampMatches(t *testing.T) {
	s := logRepo(t, osFS{})
	a, p := openTraced(t, s)
	p.trace = nil
	requireOK(t, refreshNow(t, a))
	requireTrace(t, p.trace)
}
func TestTakeover_RefreshRereadsLimitsOnFastPath(t *testing.T) {
	b := logRepo(t, osFS{})
	a, p := openTraced(t, b)
	limits := Limits{Quota: 10, MaxBlob: 8}
	requireOK(t, b.SetLimits(t.Context(), limits))
	requireOK(t, refreshNow(t, a))
	if a.info.quota != 10 {
		t.Fatal("stale quota after foreign update")
	}
	// Isolate the meta-only change while A still owns the confirmed log tail.
	release := takeProject(t, b)
	info := b.info
	info.quota = 5
	requireOK(t, writeMeta(b.fs, b.root, info))
	release()
	p.trace = nil
	requireOK(t, refreshNow(t, a))
	requireTrace(t, p.trace)
	if a.info.quota != 5 {
		t.Fatal("stale quota on fast path")
	}
	requireOK(t, os.WriteFile(filepath.Join(a.root, "meta"), []byte("!"), 0600))
	requireError(t, refreshNow(t, a), ErrNotInitialized)
	requireOK(t, writeMeta(b.fs, b.root, info))
	requireError(t, a.SetLimits(t.Context(), limits), ErrNotInitialized)
}
func TestTakeover_MissingEffectiveObjectStopsWrites(t *testing.T) {
	s := logRepo(t, osFS{})
	rs, _, blobs := deletedMiddle(t, s)
	injectLog(t, s, frames(t, rs...))
	requireOK(t, os.Remove(s.objectPath(blobs[3])))
	requireError(t, s.SetLimits(t.Context(), Limits{Quota: -1, MaxBlob: 100}), ErrObjectMissing)
}
func TestTakeover_MissingUnreferencedObjectIsIgnored(t *testing.T) {
	s := logRepo(t, osFS{})
	rs, _, blobs := deletedMiddle(t, s)
	injectLog(t, s, frames(t, rs...))
	requireOK(t, os.Remove(s.objectPath(blobs[1])))
	_, err := reopenLog(t, s)
	requireOK(t, err)
}
func TestTakeover_FoldsBeforeVerifying(t *testing.T) {
	s := logRepo(t, osFS{})
	rs, roots, blobs := deletedMiddle(t, s)
	injectLog(t, s, frames(t, rs...))
	for _, h := range []Hash{roots[1], blobs[1]} {
		requireOK(t, os.Remove(s.objectPath(h)))
	}
	_, err := reopenLog(t, s)
	requireOK(t, err)
}
func checkHolderTemps(t *testing.T) {
	t.Helper()
	dead := logRepo(t, osFS{})
	live, _ := openTraced(t, dead)
	_, x := mustStage(t, dead, "x")
	_, y := mustStage(t, live, "y")
	requireOK(t, dead.Close())
	openTraced(t, live)
	if _, err := os.Stat(x); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dead holder temp: %v", err)
	}
	mustStatObject(t, live, y)
}
func TestTakeover_RemovesDeadHolderTemps(t *testing.T) { checkHolderTemps(t) }
func TestTakeover_LeavesLiveHolderTemps(t *testing.T)  { checkHolderTemps(t) }

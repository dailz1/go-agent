package fileversion

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// TestSweep_SyncsTouchedDirectories pins the durability: every shard
// directory the sweep changed is synced once, and the staging directory is
// synced too.
func TestSweep_SyncsTouchedDirectories(t *testing.T) {
	s := logRepo(t, osFS{})
	first, _ := sweepFixture(t, s)
	_, err := s.Delete(t.Context(), "op:sweep-sync-del", DeleteRequest{Nodes: []NodeID{first.ID}})
	requireOK(t, err)
	probe := &sweepProbeFS{fsys: s.fs, root: s.root}
	s.fs = probe
	_, err = s.Sweep(t.Context())
	requireOK(t, err)
	touched := map[string]bool{}
	for _, event := range probe.events {
		if strings.HasPrefix(event, "remove:") {
			touched[filepath.Dir(strings.TrimPrefix(event, "remove:"))] = true
		}
	}
	if len(touched) == 0 {
		t.Fatalf("the sweep removed nothing: %v", probe.events)
	}
	for dir := range touched {
		count := 0
		for _, event := range probe.events {
			if event == "sync:"+dir {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("shard %s synced %d times, want once: %v", dir, count, probe.events)
		}
	}
	tmp := filepath.Join(s.root, objectsName, "tmp")
	count := 0
	for _, event := range probe.events {
		if event == "sync:"+tmp {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("staging directory synced %d times, want once: %v", count, probe.events)
	}
}

// TestSweep_CrashMidwayIsRedone pins the crash behaviour: the objects
// removed before the failure stay removed, the error is reported, and the
// next sweep finishes the job with the live content intact.
func TestSweep_CrashMidwayIsRedone(t *testing.T) {
	s := logRepo(t, osFS{})
	first, second := sweepFixture(t, s)
	_, err := s.Delete(t.Context(), "op:sweep-crash-del", DeleteRequest{Nodes: []NodeID{first.ID}})
	requireOK(t, err)
	injected := errors.New("injected removal failure")
	probe := &sweepProbeFS{fsys: s.fs, root: s.root, failAt: 2, injected: injected}
	s.fs = probe
	result, err := s.Sweep(t.Context())
	if !errors.Is(err, injected) {
		t.Fatalf("sweep = %v, want the injected failure", err)
	}
	if result.Removed != 1 {
		t.Fatalf("removed %d objects before the failure, want one", result.Removed)
	}
	reopened, err := reopenLog(t, s)
	requireOK(t, err)
	after, err := reopened.Sweep(t.Context())
	requireOK(t, err)
	if after.Removed != 1 {
		t.Fatalf("the second sweep removed %d objects, want the remaining one", after.Removed)
	}
	usage, err := reopened.Usage(t.Context())
	requireOK(t, err)
	if usage.Total != usage.Live || usage.Reclaimable != 0 {
		t.Fatalf("usage %+v, want total == live and no reclaimable bytes", usage)
	}
	manifest, err := reopened.Manifest(t.Context(), second.ID)
	requireOK(t, err)
	if len(manifest) != 1 || manifest[0].Entry.Hash != contentHash([]byte("second")) {
		t.Fatalf("live manifest = %+v", manifest)
	}
}

// TestSweep_BusyWhileReaderHoldsGate pins the reader gate: a sweep gives up
// with ErrBusy while a reader holds the gate, and it removes nothing.
func TestSweep_BusyWhileReaderHoldsGate(t *testing.T) {
	s := logRepo(t, osFS{})
	first, _ := sweepFixture(t, s)
	_, err := s.Delete(t.Context(), "op:sweep-busy-del", DeleteRequest{Nodes: []NodeID{first.ID}})
	requireOK(t, err)
	other, err := Open(t.Context(), s.root)
	requireOK(t, err)
	t.Cleanup(func() { _ = other.Close() })
	release, err := other.gateShared()
	requireOK(t, err)
	defer release()
	count, _ := sweepCanonicalBytes(t, s)
	_, err = s.Sweep(t.Context())
	requireError(t, err, ErrBusy)
	after, _ := sweepCanonicalBytes(t, s)
	if after != count {
		t.Fatalf("the busy sweep removed objects: %d → %d", count, after)
	}
}

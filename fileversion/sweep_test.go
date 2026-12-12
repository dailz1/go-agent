package fileversion

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sweepProbeFS records the object reads, the object removals and the
// directory syncs of one sweep, and can fail the n-th object removal.
type sweepProbeFS struct {
	fsys
	root     string
	events   []string
	failAt   int
	removes  int
	fired    bool
	injected error
}

func (f *sweepProbeFS) OpenFile(name string, flag int, perm os.FileMode) (file, error) {
	fd, err := f.fsys.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	if isCanonicalObject(f.root, name) {
		f.events = append(f.events, "open:"+name)
	}
	return fd, nil
}

func (f *sweepProbeFS) Remove(name string) error {
	if !isCanonicalObject(f.root, name) {
		return f.fsys.Remove(name)
	}
	f.events = append(f.events, "remove:"+name)
	f.removes++
	if f.failAt > 0 && f.removes == f.failAt && !f.fired {
		f.fired = true
		return f.injected
	}
	return f.fsys.Remove(name)
}

func (f *sweepProbeFS) OpenDir(name string) (file, error) {
	fd, err := f.fsys.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return &sweepProbeFile{file: fd, probe: f, path: name}, nil
}

type sweepProbeFile struct {
	file
	probe *sweepProbeFS
	path  string
}

func (f *sweepProbeFile) Sync() error {
	f.probe.events = append(f.probe.events, "sync:"+f.path)
	return f.file.Sync()
}

// isCanonicalObject reports whether path is a canonical object file: two
// hex digits of shard directory and sixty-two hex digits of file name.
func isCanonicalObject(root, path string) bool {
	rel, err := filepath.Rel(filepath.Join(root, objectsName), path)
	if err != nil {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	return len(parts) == 2 && isLowerHex(parts[0], 2) && isLowerHex(parts[1], 62)
}

// sweepFixture commits two versions on one line and returns them.
func sweepFixture(t *testing.T, s *Store) (first, second NodeResult) {
	t.Helper()
	first = commitNode(t, s, "op:sweep-first", NodeRequest{
		NewLine: "main", Changes: []Change{blobChange("a.txt", "first", 0o644)},
	})
	second = commitNode(t, s, "op:sweep-second", NodeRequest{
		Line: first.Line, Parent: first.ID,
		Changes: []Change{blobChange("a.txt", "second", 0o644)},
	})
	return first, second
}

// sweepCanonicalBytes counts the canonical object files and their bytes.
func sweepCanonicalBytes(t *testing.T, s *Store) (count int, bytes int64) {
	t.Helper()
	requireOK(t, s.walkObjects(func(_ string, size int64) error {
		count++
		bytes += size
		return nil
	}))
	return count, bytes
}

// TestSweep_ReclaimsOnlyUnreferenced pins the byte accounting: the usage
// drops by exactly the bytes of the objects the sweep reclaimed, the live
// bytes stay the same, and the live objects survive.
func TestSweep_ReclaimsOnlyUnreferenced(t *testing.T) {
	s := logRepo(t, osFS{})
	first, second := sweepFixture(t, s)
	deleted, err := s.Delete(t.Context(), "op:sweep-del", DeleteRequest{Nodes: []NodeID{first.ID}})
	requireOK(t, err)
	if deleted.Reclaimable <= 0 {
		t.Fatalf("reclaimable = %d, want more than zero", deleted.Reclaimable)
	}
	before, err := s.Usage(t.Context())
	requireOK(t, err)
	if before.Reclaimable != deleted.Reclaimable {
		t.Fatalf("usage reclaimable %d, delete reported %d", before.Reclaimable, deleted.Reclaimable)
	}
	liveBefore := before.Live
	result, err := s.Sweep(t.Context())
	requireOK(t, err)
	if result.Bytes != deleted.Reclaimable {
		t.Fatalf("swept %d bytes, delete expected %d", result.Bytes, deleted.Reclaimable)
	}
	if result.Removed != 2 {
		t.Fatalf("removed %d objects, want the tree and the blob of the deleted version", result.Removed)
	}
	after, err := s.Usage(t.Context())
	requireOK(t, err)
	if after.Total != before.Total-result.Bytes {
		t.Fatalf("total %d, want %d", after.Total, before.Total-result.Bytes)
	}
	if after.Live != liveBefore {
		t.Fatalf("live %d, want %d", after.Live, liveBefore)
	}
	if after.Reclaimable != 0 {
		t.Fatalf("reclaimable %d after the sweep, want zero", after.Reclaimable)
	}
	count, _ := sweepCanonicalBytes(t, s)
	if count != 2 {
		t.Fatalf("canonical objects %d, want the tree and the blob of the live version", count)
	}
	manifest, err := s.Manifest(t.Context(), second.ID)
	requireOK(t, err)
	if len(manifest) != 1 || manifest[0].Entry.Hash != contentHash([]byte("second")) {
		t.Fatalf("live manifest = %+v", manifest)
	}
}

// TestSweep_MarksBeforeFirstUnlink pins the order: the sweep reads every
// reachable object before it unlinks the first file.
func TestSweep_MarksBeforeFirstUnlink(t *testing.T) {
	s := logRepo(t, osFS{})
	first, second := sweepFixture(t, s)
	_, err := s.Delete(t.Context(), "op:sweep-order-del", DeleteRequest{Nodes: []NodeID{first.ID}})
	requireOK(t, err)
	live := map[string]bool{
		s.objectPath(s.idx.nodes[second.ID].root):   true,
		s.objectPath(contentHash([]byte("second"))): true,
	}
	probe := &sweepProbeFS{fsys: s.fs, root: s.root}
	s.fs = probe
	_, err = s.Sweep(t.Context())
	opened := map[string]int{}
	firstRemove := -1
	for i, event := range probe.events {
		switch {
		case strings.HasPrefix(event, "open:"):
			opened[strings.TrimPrefix(event, "open:")] = i
		case strings.HasPrefix(event, "remove:"):
			if firstRemove < 0 {
				firstRemove = i
			}
		}
	}
	if firstRemove < 0 {
		t.Fatalf("the sweep removed nothing: %v", probe.events)
	}
	for path := range live {
		at, ok := opened[path]
		if !ok {
			t.Fatalf("the live object %s was never read: %v", path, probe.events)
		}
		if at > firstRemove {
			t.Fatalf("the live object %s was read after the first unlink: %v", path, probe.events)
		}
	}
	requireOK(t, err)
}

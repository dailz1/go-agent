package fileversion

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The scan tests.
//
// The double of the seam records what the scan did and puts the faults a
// test needs in the way. The clock is replaced too, so the attempt budget
// is spent without a sleep.

// fakeTree is the seam double of the scan: it wraps the real tree, records
// what the scan did and injects the faults a test needs.
type fakeTree struct {
	inner liveTree

	mu         sync.Mutex
	opens      []string
	stats      []string
	dirs       []string
	read       map[string]bool
	faults     map[string]error
	statFaults map[string]error
	onOpen     func(path string, count int)
	onStat     func(path string, count int)
	onDir      func(dir string, count int)
	afterRead  func(path string)
}

// newFakeTree wraps the tree of a managed root.
func newFakeTree(t *testing.T, root string) *fakeTree {
	t.Helper()
	inner, err := openOSTree(root)
	requireOK(t, err)
	t.Cleanup(func() { _ = inner.Close() })
	return &fakeTree{inner: inner, read: map[string]bool{}, faults: map[string]error{}, statFaults: map[string]error{}}
}

// Open opens a path and records the open.
func (f *fakeTree) Open(name string) (liveFile, error) {
	f.mu.Lock()
	f.opens = append(f.opens, name)
	fault := f.faults[name]
	hook := f.onOpen
	count := len(f.opens)
	f.mu.Unlock()
	if fault != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: fault}
	}
	if hook != nil {
		hook(name, count)
	}
	file, err := f.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &fakeFile{liveFile: file, tree: f, path: name}, nil
}

// Lstat stats a path and records the stat.
func (f *fakeTree) Lstat(name string) (os.FileInfo, error) {
	f.mu.Lock()
	f.stats = append(f.stats, name)
	count := 0
	for _, s := range f.stats {
		if s == name {
			count++
		}
	}
	hook := f.onStat
	fault := f.statFaults[name]
	f.mu.Unlock()
	if fault != nil {
		return nil, &os.PathError{Op: "lstat", Path: name, Err: fault}
	}
	info, err := f.inner.Lstat(name)
	if err != nil {
		return nil, err
	}
	if hook != nil {
		hook(name, count)
	}
	return info, nil
}

// ReadDir lists a directory and records the listing.
func (f *fakeTree) ReadDir(name string) ([]string, error) {
	f.mu.Lock()
	f.dirs = append(f.dirs, name)
	count := 0
	for _, d := range f.dirs {
		if d == name {
			count++
		}
	}
	hook := f.onDir
	f.mu.Unlock()
	if hook != nil {
		hook(name, count)
	}
	return f.inner.ReadDir(name)
}

// Stat stats the managed root.
func (f *fakeTree) Stat() (os.FileInfo, error) { return f.inner.Stat() }

// Close keeps the tree open: one test may scan more than once.
func (f *fakeTree) Close() error { return nil }

// openCount counts the opens of a path.
func (f *fakeTree) openCount(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, o := range f.opens {
		if o == name {
			count++
		}
	}
	return count
}

// statCount counts the stats of a path.
func (f *fakeTree) statCount(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, s := range f.stats {
		if s == name {
			count++
		}
	}
	return count
}

// dirCount counts the listings of a directory.
func (f *fakeTree) dirCount(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, d := range f.dirs {
		if d == name {
			count++
		}
	}
	return count
}

// touched reports whether the scan touched a path at all.
func (f *fakeTree) touched(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, o := range f.opens {
		if o == name {
			return true
		}
	}
	for _, s := range f.stats {
		if s == name {
			return true
		}
	}
	return false
}

// markRead reports the end of the read of a path and says whether it is
// the first one.
func (f *fakeTree) markRead(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.read[path] {
		return false
	}
	f.read[path] = true
	return true
}

// fakeFile is one open file of the double: it reports the end of the read
// so a test can change the file between the read and the last check.
type fakeFile struct {
	liveFile
	tree *fakeTree
	path string
}

// Read reads and reports the end of the read.
func (f *fakeFile) Read(p []byte) (int, error) {
	n, err := f.liveFile.Read(p)
	if errors.Is(err, io.EOF) && f.tree.markRead(f.path) && f.tree.afterRead != nil {
		f.tree.afterRead(f.path)
	}
	return n, err
}

// scanFixture is the fixture of the scan tests: a workspace with a managed
// root, a registered copy and a committed base.
type scanFixture struct {
	*workspaceFixture
	tree *fakeTree
	held *Seat
}

// newScanFixture builds the fixture and replaces the seam of the scan.
func newScanFixture(t *testing.T) *scanFixture {
	t.Helper()
	fixture := &scanFixture{workspaceFixture: newWorkspaceFixture(t)}
	fixture.tree = newFakeTree(t, fixture.root)
	openLiveTree = func(string) (liveTree, error) { return fixture.tree, nil }
	t.Cleanup(func() {
		openLiveTree = func(path string) (liveTree, error) { return openOSTree(path) }
	})
	return fixture
}

// seat takes the seat of the copy of the fixture. One copy has one seat,
// so the test keeps it for the whole run.
func (f *scanFixture) seat(t *testing.T) *Seat {
	t.Helper()
	if f.held != nil {
		return f.held
	}
	seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{
		CopyID: "copy-1",
		Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
	})
	requireOK(t, err)
	f.held = seat
	t.Cleanup(func() { _ = seat.Release(t.Context()) })
	return seat
}

// base is the committed version the fixture's copy stands at.
func (f *scanFixture) base() VersionRef {
	return VersionRef{LineID: f.line, NodeID: f.node}
}

// writeFile writes one file of the managed root.
func writeFile(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	requireOK(t, os.MkdirAll(filepath.Dir(path), 0o755))
	requireOK(t, os.WriteFile(path, []byte(content), 0o644))
}

// rewrite changes the content of a file and puts its modification time
// back where it was.
func rewrite(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	info, err := os.Stat(path)
	requireOK(t, err)
	requireOK(t, os.WriteFile(path, []byte(content), info.Mode().Perm()))
	requireOK(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
}

// TestFullScanStabilityAndThreeAttemptBudget holds the four properties of
// the stable scan: the bytes are read even when the length and the
// modification time match, the tree is read again at the end of an attempt,
// the attempts share one deadline and there are three of them at most.
func TestFullScanStabilityAndThreeAttemptBudget(t *testing.T) {
	t.Run("the bytes are read although the length and the time match", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "two")
		// The first attempt is thrown away: a file appears while it runs.
		f.tree.onDir = func(dir string, count int) {
			if dir == "" && count == 2 {
				writeFile(t, f.root, "b.txt", "new")
			}
		}
		// The second attempt reads a file whose length and modification
		// time are the ones of the first attempt and whose content is not.
		f.tree.onOpen = func(path string, count int) {
			if path == "a.txt" && count == 2 {
				rewrite(t, f.root, "a.txt", "six")
			}
		}
		result, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
			Occasion: ScanOpening,
			Base:     f.base(),
		})
		requireOK(t, err)
		if got := result.Files["a.txt"].Hash; got != contentHash([]byte("six")) {
			t.Fatalf("the scan reported the hash %s, want the hash of the bytes it read", got)
		}
		if len(result.Attempts) < 2 {
			t.Fatalf("the scan settled in %d attempts, want the first one to be thrown away", len(result.Attempts))
		}
		if result.Window.Attempt < 2 {
			t.Fatalf("the scan settled in attempt %d, want the first one to be thrown away", result.Window.Attempt)
		}
		if result.Window.ElapsedNS == 0 {
			t.Fatal("the scan recorded no window")
		}
	})

	t.Run("the tree is read again at the end of the attempt", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "two")
		f.tree.onDir = func(dir string, count int) {
			if dir == "" && count == 2 {
				writeFile(t, f.root, "b.txt", "new")
			}
		}
		result, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
			Occasion: ScanOpening,
			Base:     f.base(),
		})
		requireOK(t, err)
		if _, ok := result.Files["b.txt"]; !ok {
			t.Fatal("the file that appeared while the attempt ran was not scanned")
		}
	})

	t.Run("the entries are stat'ed again at the end of the attempt", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "two")
		// The file changes between the listing of the tree and the last
		// stat of the entry.
		f.tree.onStat = func(path string, count int) {
			if path == "a.txt" && count == 2 {
				rewrite(t, f.root, "a.txt", "six")
			}
		}
		result, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
			Occasion: ScanOpening,
			Base:     f.base(),
		})
		requireOK(t, err)
		if got := result.Files["a.txt"].Hash; got != contentHash([]byte("six")) {
			t.Fatalf("the scan reported the hash %s, want the hash of the bytes it read", got)
		}
	})

	t.Run("the attempts share one deadline", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "two")
		// Every attempt sees a file that was not there before, so the
		// first attempt is thrown away and the second one would start.
		counter := 0
		f.tree.onDir = func(dir string, count int) {
			if dir != "" {
				return
			}
			counter++
			writeFile(t, f.root, fmt.Sprintf("new-%d.txt", counter), "x")
		}
		// The clock runs a quarter of the budget with every call, so the
		// first attempt spends the whole of it.
		base := time.Now()
		calls := 0
		scanClock = func() time.Time {
			calls++
			return base.Add(time.Duration(calls-1) * 25 * time.Millisecond)
		}
		t.Cleanup(func() { scanClock = time.Now })
		_, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
			Occasion: ScanOpening,
			Base:     f.base(),
			Timeout:  100 * time.Millisecond,
		})
		if err == nil {
			t.Fatal("the scan settled although the budget was spent")
		}
		if got := f.tree.openCount("a.txt"); got != 1 {
			t.Fatalf("the scan made %d attempts, want the budget to stop the second one", got)
		}
	})

	t.Run("there are three attempts at most", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "two")
		// Every attempt sees a file that was not there before, so no
		// attempt settles.
		counter := 0
		f.tree.onDir = func(dir string, count int) {
			if dir != "" {
				return
			}
			counter++
			writeFile(t, f.root, fmt.Sprintf("new-%d.txt", counter), "x")
		}
		_, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
			Occasion: ScanOpening,
			Base:     f.base(),
			Timeout:  time.Minute,
		})
		if err == nil {
			t.Fatal("the scan settled although the tree kept moving")
		}
		if got := f.tree.openCount("a.txt"); got != 3 {
			t.Fatalf("the scan made %d attempts, want three at most", got)
		}
		if got := countRecords(t, f.store, "scan_result"); got != 0 {
			t.Fatalf("the exhausted scan wrote %d scan results, want none", got)
		}
	})
}

// TestEditOnEitherSideOfLastStat holds the two sides of the last check: an
// edit before it throws the attempt away, an edit after it belongs to the
// next scan and never to this one.
func TestEditOnEitherSideOfLastStat(t *testing.T) {
	t.Run("an edit before the last check throws the attempt away", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "two")
		// The file changes after its bytes were read and before the stat
		// that follows them.
		f.tree.afterRead = func(path string) {
			rewrite(t, f.root, "a.txt", "six")
		}
		result, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
			Occasion: ScanOpening,
			Base:     f.base(),
		})
		requireOK(t, err)
		if got := result.Files["a.txt"].Hash; got != contentHash([]byte("six")) {
			t.Fatalf("the scan reported the hash %s, want the hash of the bytes it read", got)
		}
		if len(result.Attempts) < 2 {
			t.Fatalf("the scan settled in %d attempts, want the first one to be thrown away", len(result.Attempts))
		}
	})

	t.Run("an edit after the last check belongs to the next scan", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "six")
		// The file changes after the last stat of the entry.
		f.tree.onStat = func(path string, count int) {
			if path == "a.txt" && count == 3 {
				rewrite(t, f.root, "a.txt", "nine")
			}
		}
		result, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
			Occasion: ScanOpening,
			Base:     f.base(),
		})
		requireOK(t, err)
		if got := result.Files["a.txt"].Hash; got != contentHash([]byte("six")) {
			t.Fatalf("the scan reported the hash %s, want the hash of the bytes it read", got)
		}
		// The commit of that result refuses the file: the bytes it read
		// are not the bytes on the disk any more.
		_, err = f.workspace.CommitScan(t.Context(), ScanCommitRequest{
			Seat:         f.seat(t),
			Occasion:     ScanOpening,
			ScanOp:       "op:scan-stale",
			NodeOp:       "op:scan-stale-node",
			Phase:        "manual",
			Copy:         CopyState{CopyID: "copy-1", RegistrationID: f.workspace.Registration().RegistrationID, Generation: 1},
			Base:         f.base(),
			ExpectedHead: f.node,
			Generation:   1,
			Scope:        result.Scope,
			Result:       result,
		})
		if err == nil {
			t.Fatal("the commit published a result whose bytes are not on the disk")
		}
		data, err := os.ReadFile(filepath.Join(f.root, "a.txt"))
		requireOK(t, err)
		if string(data) != "nine" {
			t.Fatalf("the commit overwrote the edit: the file holds %q", data)
		}
	})
}

// TestScanErrorsAreNotAbsence holds that an error is never read as a
// deletion: a permission error, an I/O error and a path that is no longer
// an ordinary file all block the commit.
func TestScanErrorsAreNotAbsence(t *testing.T) {
	t.Run("a permission error", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "two")
		f.tree.faults["a.txt"] = os.ErrPermission
		result, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
			Occasion: ScanOpening,
			Base:     f.base(),
		})
		if err == nil {
			t.Fatal("the scan read a file it may not read as an absence")
		}
		if len(result.Removed) != 0 {
			t.Fatalf("the scan reported %v as removed", result.Removed)
		}
	})

	t.Run("a path that may not be stat'ed", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "two")
		f.tree.statFaults["a.txt"] = os.ErrPermission
		result, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
			Occasion: ScanOpening,
			Base:     f.base(),
		})
		if err == nil {
			t.Fatal("the scan read a path it may not stat as an absence")
		}
		if len(result.Removed) != 0 {
			t.Fatalf("the scan reported %v as removed", result.Removed)
		}
	})

	t.Run("a path whose stat fails with an input error", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "two")
		f.tree.statFaults["a.txt"] = syscall.EIO
		result, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
			Occasion: ScanOpening,
			Base:     f.base(),
		})
		if err == nil {
			t.Fatal("the scan read a path whose stat failed as an absence")
		}
		if len(result.Removed) != 0 {
			t.Fatalf("the scan reported %v as removed", result.Removed)
		}
	})

	t.Run("an input error", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "two")
		f.tree.faults["a.txt"] = syscall.EIO
		result, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
			Occasion: ScanOpening,
			Base:     f.base(),
		})
		if err == nil {
			t.Fatal("the scan read a file that failed as an absence")
		}
		if len(result.Removed) != 0 {
			t.Fatalf("the scan reported %v as removed", result.Removed)
		}
	})

	t.Run("a path that is no longer an ordinary file", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "two")
		requireOK(t, os.Remove(filepath.Join(f.root, "a.txt")))
		requireOK(t, os.Symlink("elsewhere", filepath.Join(f.root, "a.txt")))
		result, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
			Occasion: ScanOpening,
			Base:     f.base(),
		})
		if err == nil {
			t.Fatal("the scan read a link as an absence")
		}
		if len(result.Removed) != 0 {
			t.Fatalf("the scan reported %v as removed", result.Removed)
		}
	})
}

// TestScanRecordsWindowEvenWhenReusingNode holds that a scan with no
// difference points at the old node and still writes its window.
func TestScanRecordsWindowEvenWhenReusingNode(t *testing.T) {
	f := newScanFixture(t)
	writeFile(t, f.root, "a.txt", "two")
	obligation := f.openObligation(t)
	result, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
		Occasion: ScanOpening,
		Base:     f.base(),
	})
	requireOK(t, err)
	if len(result.Added) != 0 || len(result.Modified) != 0 || len(result.Removed) != 0 {
		t.Fatalf("the scan found a difference: %v %v %v", result.Added, result.Modified, result.Removed)
	}
	if _, ok := result.Files[rootMarkerName]; ok {
		t.Fatal("the scan read the marker of the root")
	}
	out, err := f.workspace.CommitScan(t.Context(), ScanCommitRequest{
		Seat:         f.seat(t),
		Occasion:     ScanOpening,
		ScanOp:       "op:scan-window",
		Obligation:   &obligation,
		Phase:        "opening",
		Copy:         CopyState{CopyID: "copy-1", RegistrationID: f.workspace.Registration().RegistrationID, Generation: 1},
		Base:         f.base(),
		ExpectedHead: f.node,
		Generation:   1,
		Scope:        result.Scope,
		Result:       result,
	})
	requireOK(t, err)
	if out.Node != f.node {
		t.Fatalf("the scan result points at node %v, want the old node %v", out.Node, f.node)
	}
	ask, record := scanResultRecord(t, f.store, "op:scan-window")
	if ask.Observation == nil || ask.Observation.Window.ElapsedNS == 0 {
		t.Fatal("the scan result holds no window")
	}
	if len(ask.AttemptWindows) == 0 {
		t.Fatal("the scan result holds no attempt window")
	}
	if record.Window.ElapsedNS == 0 {
		t.Fatal("the scan result records no window")
	}
}

// openObligation opens the managed obligation of the fixture and
// establishes its run.
func (f *scanFixture) openObligation(t *testing.T) ObligationID {
	t.Helper()
	obligation := ObligationID("ob-scan-1")
	appendRecord(t, f.store, "op:obligation", &ObligationOpenAsk{
		Project:          operationProject,
		Obligation:       obligation,
		Thread:           ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
		Copy:             CopyState{CopyID: "copy-1", RegistrationID: f.workspace.Registration().RegistrationID, Generation: 1},
		Version:          f.base(),
		Owner:            Owner{HolderID: "holder-1", ClaimEpoch: 1},
		Mode:             "managed",
		ThreadHeadBefore: f.base(),
		PrepareOp:        "op:prepare",
		SaveOp:           "op:save",
		InputPrefix:      "hello",
	}, &ObligationOpenOut{AtUTCns: 1, NewRunNos: []uint64{1}, HostRunNo: 1, Node: f.node})
	appendRecord(t, f.store, "op:run-established", &RunEstablishedAsk{
		Project:     operationProject,
		Obligation:  obligation,
		StartRef:    holderRef(t, f.store, "op:obligation", "obligation_open"),
		Witness:     "directRequest",
		KernelRunID: "run-1",
	}, &RunEstablishedOut{AtUTCns: 2})
	return obligation
}

// countRecords counts the records of a kind in the log of a store.
func countRecords(t *testing.T, s *Store, kind string) int {
	t.Helper()
	fd, err := s.fs.OpenFile(filepath.Join(s.root, logName), os.O_RDONLY, 0)
	requireOK(t, err)
	defer fd.Close()
	scan, err := scanLog(fd)
	requireOK(t, err)
	count := 0
	for _, rec := range scan.records {
		if rec.Kind == kind {
			count++
		}
	}
	return count
}

// scanResultRecord reads the scan_result record of an operation back.
func scanResultRecord(t *testing.T, s *Store, op string) (ScanResultAsk, ScanResultOut) {
	t.Helper()
	fd, err := s.fs.OpenFile(filepath.Join(s.root, logName), os.O_RDONLY, 0)
	requireOK(t, err)
	defer fd.Close()
	scan, err := scanLog(fd)
	requireOK(t, err)
	for _, rec := range scan.records {
		if rec.Kind != "scan_result" || rec.Op != op {
			continue
		}
		var ask ScanResultAsk
		var out ScanResultOut
		requireOK(t, decodeAskInto(rec.Ask, &ask))
		requireOK(t, decodeOutInto(rec.Out, &out))
		return ask, out
	}
	t.Fatalf("the operation %q has no scan_result record", op)
	return ScanResultAsk{}, ScanResultOut{}
}

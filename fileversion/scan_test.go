package fileversion

import (
	"os"
	"sync"
	"testing"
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

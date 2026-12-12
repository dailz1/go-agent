package fileversion

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

var errModelDead = errors.New("fileversion: model: handle discarded by power loss")

const modelTrashPrefix = ".model-trash-"

var modelTrashSeq atomic.Int64

// modelFS is the power-loss model of one filesystem. The modeled universe is
// the directory that contains the mount point, so the mount's own entry takes
// part in durability.
//
// State is tracked per inode and per directory, and each has a volatile and a
// durable copy. An inode's volatile bytes change on every write and a file
// Sync promotes them; hard links share the inode, so a write through one name
// changes every name. A directory's volatile entries change on Mkdir, Link,
// Rename and Remove, and a directory Sync promotes them; a removal moves the
// real name into the model's trash and only the promotion really deletes it.
// An entry the model did not create itself joins the durable image on the
// next scan, because the model has no durability verdict for it.
//
// Writes reach the real directory immediately, so the running system always
// observes its own volatile state. crash() rewrites the real tree back to the
// durable image: every inode's bytes come from that inode's durable copy
// rather than from a truncation to the durable length, every unpromoted name
// is dropped or moved back out of the trash, unpersisted directories
// disappear, the trash is emptied and every open handle is discarded.
//
// A model with survive set keeps the volatile state instead: the cut then
// models a power loss whose page cache had already reached the disk, so
// unacknowledged writes may or may not be there.
type modelFS struct {
	t        *testing.T
	root     string // the mount point this model owns
	real     string // the universe directory that contains the mount
	trashDir string

	mu       sync.Mutex
	inodes   map[uint64]*modelInode
	dirs     map[uint64]*modelDir
	dirPaths map[uint64]string
	trash    map[string]*modelTrashItem
	trashSeq int
	handles  map[modelHandle]struct{}
	events   *modelEvents

	frozen           atomic.Bool
	survive          bool
	cutBeforeDirSync bool
	capacity         int64
}

type modelInode struct {
	volatile []byte
	durable  []byte
	reserved int64
}

type modelDir struct {
	volatile map[string]modelEntry
	durable  map[string]modelEntry
}

type modelEntry struct {
	dir bool
	ino uint64
}

// usage returns the bytes an inode holds: its content and the blocks the
// filesystem allocated beyond the apparent size.
func (i *modelInode) usage() int64 { return max(int64(len(i.volatile)), i.reserved) }

// setCapacity bounds the bytes the modeled filesystem holds. A write or an
// allocation beyond the bound fails with ENOSPC, like a full disk.
func (m *modelFS) setCapacity(bytes int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.capacity = bytes
}

// used returns the bytes the modeled filesystem holds.
func (m *modelFS) used() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.usedLocked()
}

// usedLocked returns the bytes the modeled filesystem holds: the content of
// the files plus the blocks allocated beyond their apparent size.
func (m *modelFS) usedLocked() int64 {
	var used int64
	for _, node := range m.inodes {
		used += node.usage()
	}
	return used
}

// admits reports whether the filesystem can hold the projected state of one
// inode: the content it would have and the blocks allocated for it.
func (m *modelFS) admits(node *modelInode, content, reserved int64) bool {
	if m.capacity <= 0 {
		return true
	}
	projected := m.usedLocked() - node.usage() + max(content, reserved)
	return projected <= m.capacity
}

// modelTrashItem is one unpromoted removal: the entry it used to name and
// where the model keeps it until a directory Sync or a crash decides.
type modelTrashItem struct {
	entry modelEntry
	path  string
}

type modelHandle interface {
	discard()
	inode() uint64
}

func newModelFS(t *testing.T, root string) *modelFS {
	t.Helper()
	return newModelFSWith(t, root, newModelEvents())
}

// newModelFSWith reports this model's durable actions to a shared event log,
// so several filesystems can be cut at the same ordinal.
func newModelFSWith(t *testing.T, root string, events *modelEvents) *modelFS {
	t.Helper()
	abs, err := filepath.Abs(root)
	if err != nil {
		t.Fatalf("model: resolve %s: %v", root, err)
	}
	abs = filepath.Clean(abs)
	real := filepath.Dir(abs)
	m := &modelFS{
		t:        t,
		root:     abs,
		real:     real,
		trashDir: filepath.Join(real, fmt.Sprintf("%s%s-%d", modelTrashPrefix, filepath.Base(abs), modelTrashSeq.Add(1))),
		inodes:   make(map[uint64]*modelInode),
		dirs:     make(map[uint64]*modelDir),
		dirPaths: make(map[uint64]string),
		trash:    make(map[string]*modelTrashItem),
		handles:  make(map[modelHandle]struct{}),
		events:   events,
	}
	m.boot()
	return m
}

func (m *modelFS) boot() {
	if _, err := os.Stat(m.real); err != nil {
		m.t.Fatalf("model: universe %s must exist: %v", m.real, err)
	}
	m.ingestDir(m.real)
}

func (m *modelFS) isTrashName(name string) bool {
	return strings.HasPrefix(name, modelTrashPrefix)
}

// ingestDir records one real directory and everything below it as durable:
// what a freshly booted model believes about a disk it never saw written.
func (m *modelFS) ingestDir(realDir string) {
	info, err := os.Stat(realDir)
	if err != nil {
		m.t.Fatalf("model: stat %s: %v", realDir, err)
	}
	entries, err := os.ReadDir(realDir)
	if err != nil {
		m.t.Fatalf("model: read %s: %v", realDir, err)
	}
	names := make(map[string]modelEntry, len(entries))
	for _, e := range entries {
		if m.isTrashName(e.Name()) {
			continue
		}
		ei, err := e.Info()
		if err != nil {
			m.t.Fatalf("model: ingest %s: entry %s: %v", realDir, e.Name(), err)
		}
		names[e.Name()] = modelEntry{dir: e.IsDir(), ino: inodeOf(ei)}
		p := filepath.Join(realDir, e.Name())
		if e.IsDir() {
			m.ingestDir(p)
			continue
		}
		m.ingestFile(p)
	}
	ino := inodeOf(info)
	m.dirs[ino] = &modelDir{volatile: cloneEntries(names), durable: cloneEntries(names)}
	m.dirPaths[ino] = realDir
}

func (m *modelFS) ingestFile(realPath string) {
	info, err := os.Stat(realPath)
	if err != nil {
		m.t.Fatalf("model: stat %s: %v", realPath, err)
	}
	data, err := os.ReadFile(realPath)
	if err != nil {
		m.t.Fatalf("model: read %s: %v", realPath, err)
	}
	b := append([]byte(nil), data...)
	m.inodes[inodeOf(info)] = &modelInode{volatile: append([]byte(nil), b...), durable: b}
}

func inodeOf(info os.FileInfo) uint64 {
	di, ok := devInoOf(info)
	if !ok {
		return 0
	}
	return di.Ino
}

func cloneEntries(in map[string]modelEntry) map[string]modelEntry {
	out := make(map[string]modelEntry, len(in))
	for name, entry := range in {
		out[name] = entry
	}
	return out
}

func (i *modelInode) setVolatile(off int64, p []byte) {
	end := off + int64(len(p))
	if end > int64(len(i.volatile)) {
		grown := make([]byte, end)
		copy(grown, i.volatile)
		i.volatile = grown
	}
	copy(i.volatile[off:end], p)
}

func (i *modelInode) setVolatileSize(size int64) {
	switch {
	case size == int64(len(i.volatile)):
	case size < int64(len(i.volatile)):
		i.volatile = i.volatile[:size]
	default:
		grown := make([]byte, size)
		copy(grown, i.volatile)
		i.volatile = grown
	}
}

func (m *modelFS) volatileSet(dirIno uint64, name string, entry modelEntry) {
	if dir := m.dirs[dirIno]; dir != nil {
		dir.volatile[name] = entry
	}
}

func (m *modelFS) volatileDelete(dirIno uint64, name string) {
	if dir := m.dirs[dirIno]; dir != nil {
		delete(dir.volatile, name)
	}
}

// reconcileForeign adopts every name the model did not create itself into
// both entry sets: a file another part of the process made outside the seam
// has no durability verdict here, so it belongs to the durable image.
func (m *modelFS) reconcileForeign(dirIno uint64) {
	dir, path := m.dirs[dirIno], m.dirPaths[dirIno]
	if dir == nil || path == "" {
		return
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return
	}
	seen := make(map[string]modelEntry, len(entries))
	for _, e := range entries {
		if m.isTrashName(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		entry := modelEntry{dir: e.IsDir(), ino: inodeOf(info)}
		seen[e.Name()] = entry
		if _, known := dir.volatile[e.Name()]; known {
			continue
		}
		dir.volatile[e.Name()] = entry
		dir.durable[e.Name()] = entry
		child := filepath.Join(path, e.Name())
		if entry.dir {
			if _, ok := m.dirs[entry.ino]; !ok {
				m.ingestDir(child)
			}
			continue
		}
		if _, ok := m.inodes[entry.ino]; !ok {
			m.ingestFile(child)
		}
	}
	for name := range dir.volatile {
		if _, ok := seen[name]; !ok {
			delete(dir.volatile, name)
		}
	}
}

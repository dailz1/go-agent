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

	// afterWrite, when set, runs after every tracked write with the path
	// written: the seam between a frame in the page cache and its sync.
	afterWrite func(path string)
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

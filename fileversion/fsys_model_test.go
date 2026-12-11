package fileversion

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// modelFS is the minimal power-loss model of the filesystem holding one
// version repository; the later crash-matrix task extends it. The modeled
// universe is root's parent directory, so the repository root's own entry
// takes part in durability: a crash discards a root whose parent entry was
// never synced. Every inode's byte content and every directory's durable
// entry set are keyed by inode number, so a synced rename carries a
// directory's durable state to its new name. The model sits on a real
// directory: writes go to the real files immediately, so the running
// system always observes its own volatile state, while the durable state
// is tracked in memory. A file's Sync promotes that inode's volatile bytes
// to durable; a directory handle's Sync promotes that directory's volatile
// entries to durable. crash() discards every unpromoted part by rewriting
// the real tree back to durable state; a freshly constructed modelFS then
// boots from exactly that state. Tests must hand over a root whose parent
// is private to the test (a t.TempDir child works).
type modelFS struct {
	t        *testing.T
	repo     string
	real     string
	repoName string

	mu       sync.Mutex
	inodes   map[uint64]*modelInode
	dirs     map[uint64]*modelDir
	dirPaths map[uint64]string

	cutBeforeDirSync bool
}

type modelInode struct {
	volatile []byte
	durable  []byte
}

type modelDir struct {
	durable map[string]modelEntry
}

type modelEntry struct {
	dir bool
	ino uint64
}

func newModelFS(t *testing.T, root string) *modelFS {
	t.Helper()
	abs, err := filepath.Abs(root)
	if err != nil {
		t.Fatalf("model: resolve %s: %v", root, err)
	}
	abs = filepath.Clean(abs)
	m := &modelFS{
		t:        t,
		repo:     abs,
		real:     filepath.Dir(abs),
		repoName: filepath.Base(abs),
		inodes:   make(map[uint64]*modelInode),
		dirs:     make(map[uint64]*modelDir),
		dirPaths: make(map[uint64]string),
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

func (m *modelFS) ingestDir(realDir string) {
	info, err := os.Stat(realDir)
	if err != nil {
		m.t.Fatalf("model: stat %s: %v", realDir, err)
	}
	entries, err := os.ReadDir(realDir)
	if err != nil {
		m.t.Fatalf("model: read %s: %v", realDir, err)
	}
	dir := &modelDir{durable: make(map[string]modelEntry, len(entries))}
	m.dirPaths[inodeOf(info)] = realDir
	for _, e := range entries {
		ei, err := e.Info()
		if err != nil {
			m.t.Fatalf("model: ingest %s: entry %s: %v", realDir, e.Name(), err)
		}
		dir.durable[e.Name()] = modelEntry{dir: e.IsDir(), ino: inodeOf(ei)}
		p := filepath.Join(realDir, e.Name())
		if e.IsDir() {
			m.ingestDir(p)
			continue
		}
		m.ingestFile(p)
	}
	m.dirs[inodeOf(info)] = dir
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

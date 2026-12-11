package fileversion

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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

func (m *modelFS) toReal(p string) (string, error) {
	rel, err := filepath.Rel(m.real, filepath.Clean(p))
	if err != nil {
		return "", fmt.Errorf("fileversion: model: path %s: %w", p, err)
	}
	return filepath.Join(m.real, rel), nil
}

func (m *modelFS) tracked(realPath string) bool {
	return realPath == m.real || strings.HasPrefix(realPath, m.real+string(filepath.Separator))
}

func (m *modelFS) OpenFile(name string, flag int, perm os.FileMode) (file, error) {
	m.mu.Lock()
	realPath, err := m.toReal(name)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	f, err := os.OpenFile(realPath, flag, perm)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		m.mu.Unlock()
		f.Close()
		return nil, err
	}
	var node *modelInode
	if m.tracked(realPath) {
		node = m.inodes[inodeOf(info)]
		if node == nil {
			m.ingestFile(realPath)
			node = m.inodes[inodeOf(info)]
		}
	}
	m.mu.Unlock()
	return &modelFile{m: m, node: node, real: f}, nil
}

func (m *modelFS) Mkdir(name string, perm os.FileMode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	realPath, err := m.toReal(name)
	if err != nil {
		return err
	}
	if err := os.Mkdir(realPath, perm); err != nil {
		return err
	}
	info, err := os.Stat(realPath)
	if err != nil {
		return err
	}
	m.dirPaths[inodeOf(info)] = realPath
	return nil
}

func (m *modelFS) Remove(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	realPath, err := m.toReal(name)
	if err != nil {
		return err
	}
	info, err := os.Stat(realPath)
	if err != nil {
		return err
	}
	if err := os.Remove(realPath); err != nil {
		return err
	}
	if info.IsDir() {
		m.forgetPathUnder(realPath)
	}
	return nil
}

func (m *modelFS) Link(oldname, newname string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	realOld, err := m.toReal(oldname)
	if err != nil {
		return err
	}
	realNew, err := m.toReal(newname)
	if err != nil {
		return err
	}
	return os.Link(realOld, realNew)
}

func (m *modelFS) Rename(oldname, newname string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	realOld, err := m.toReal(oldname)
	if err != nil {
		return err
	}
	realNew, err := m.toReal(newname)
	if err != nil {
		return err
	}
	info, err := os.Stat(realOld)
	if err != nil {
		return err
	}
	if err := os.Rename(realOld, realNew); err != nil {
		return err
	}
	if info.IsDir() {
		m.movePathUnder(realOld, realNew)
	}
	return nil
}

// movePathUnder re-points the tracked directory and all directories below
// it to their paths after a rename; durable state itself stays keyed by
// inode.
func (m *modelFS) movePathUnder(realOld, realNew string) {
	prefix := realOld + string(filepath.Separator)
	for tracked, path := range m.dirPaths {
		switch {
		case path == realOld:
			m.dirPaths[tracked] = realNew
		case strings.HasPrefix(path, prefix):
			m.dirPaths[tracked] = realNew + strings.TrimPrefix(path, realOld)
		}
	}
}

// forgetPathUnder drops the path tracking of a removed directory and
// everything below it.
func (m *modelFS) forgetPathUnder(realPath string) {
	prefix := realPath + string(filepath.Separator)
	for tracked, path := range m.dirPaths {
		if path == realPath || strings.HasPrefix(path, prefix) {
			delete(m.dirPaths, tracked)
		}
	}
}

func (m *modelFS) Stat(name string) (os.FileInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	realPath, err := m.toReal(name)
	if err != nil {
		return nil, err
	}
	return os.Stat(realPath)
}

func (m *modelFS) ReadDir(name string) ([]os.DirEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	realPath, err := m.toReal(name)
	if err != nil {
		return nil, err
	}
	return os.ReadDir(realPath)
}

func (m *modelFS) OpenDir(name string) (file, error) {
	m.mu.Lock()
	realPath, err := m.toReal(name)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	f, err := os.Open(realPath)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		m.mu.Unlock()
		f.Close()
		return nil, err
	}
	if !info.IsDir() {
		m.mu.Unlock()
		f.Close()
		return nil, fmt.Errorf("fileversion: model: %s is not a directory", name)
	}
	m.mu.Unlock()
	return &modelDirHandle{m: m, real: f, ino: inodeOf(info)}, nil
}

func (m *modelFS) Fallocate(f file, off, length int64) error {
	return nil
}

// syncDirByIno promotes the durable entry set of one tracked directory,
// resolved through its current name: a handle stays bound to the directory
// it opened, so a sync after a rename promotes the moved directory's
// state, never a newer directory that reused the old name.
func (m *modelFS) syncDirByIno(ino uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cutBeforeDirSync {
		m.cutBeforeDirSync = false
		m.applyDurableLocked()
		return errors.New("fileversion: model: power cut before directory sync")
	}
	realPath, ok := m.dirPaths[ino]
	if !ok {
		return errors.New("fileversion: model: directory no longer exists")
	}
	info, err := os.Stat(realPath)
	if err != nil {
		return err
	}
	if inodeOf(info) != ino {
		return fmt.Errorf("fileversion: model: directory %s changed identity", realPath)
	}
	entries, err := os.ReadDir(realPath)
	if err != nil {
		return err
	}
	names := make(map[string]modelEntry, len(entries))
	for _, e := range entries {
		ei, err := e.Info()
		if err != nil {
			m.t.Fatalf("model: sync dir %d: entry %s: %v", ino, e.Name(), err)
		}
		names[e.Name()] = modelEntry{dir: e.IsDir(), ino: inodeOf(ei)}
	}
	m.dirs[ino] = &modelDir{durable: names}
	return nil
}

// crash discards every unpromoted part by rewriting the real tree back to
// the durable state tracked in memory.
func (m *modelFS) crash() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.applyDurableLocked()
}

func (m *modelFS) applyDurableLocked() {
	baseInfo, err := os.Stat(m.real)
	if err != nil {
		m.t.Fatalf("model: crash: stat %s: %v", m.real, err)
	}
	base := m.dirs[inodeOf(baseInfo)]
	rootEntryDurable := false
	if base != nil {
		_, rootEntryDurable = base.durable[m.repoName]
	}
	if !rootEntryDurable {
		if err := os.RemoveAll(m.repo); err != nil {
			m.t.Logf("model: crash: remove %s: %v", m.repo, err)
		}
	}
	_ = filepath.WalkDir(m.real, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if path == m.real {
			return nil
		}
		pInfo, err := os.Stat(filepath.Dir(path))
		if err != nil {
			return nil
		}
		if dir := m.dirs[inodeOf(pInfo)]; dir != nil {
			if _, ok := dir.durable[d.Name()]; ok {
				return nil
			}
		}
		if err := os.RemoveAll(path); err != nil {
			m.t.Logf("model: crash: remove %s: %v", path, err)
		}
		if d.IsDir() {
			return filepath.SkipDir
		}
		return nil
	})
	if rootEntryDurable && base != nil {
		m.restoreLocked(m.real, base)
	}
	for _, node := range m.inodes {
		node.volatile = append([]byte(nil), node.durable...)
	}
}

// restoreLocked materializes the durable entries of one directory. It
// reaches a subdirectory only through its parent's durable entry, and the
// lookup of a child directory's own durable state goes by that child's
// inode, so a synced rename cannot orphan durable state and an unsynced
// one cannot resurrect.
func (m *modelFS) restoreLocked(realDir string, dir *modelDir) {
	for name, entry := range dir.durable {
		realPath := filepath.Join(realDir, name)
		if entry.dir {
			if err := os.Mkdir(realPath, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
				m.t.Fatalf("model: crash: restore dir %s: %v", realPath, err)
			}
			if sub := m.dirs[entry.ino]; sub != nil {
				m.restoreLocked(realPath, sub)
			}
			continue
		}
		node := m.inodes[entry.ino]
		if node == nil {
			continue
		}
		f, err := os.OpenFile(realPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			m.t.Fatalf("model: crash: restore %s: %v", realPath, err)
		}
		if len(node.durable) > 0 {
			if _, err := f.WriteAt(node.durable, 0); err != nil {
				f.Close()
				m.t.Fatalf("model: crash: write %s: %v", realPath, err)
			}
		}
		if err := f.Close(); err != nil {
			m.t.Fatalf("model: crash: close %s: %v", realPath, err)
		}
	}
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

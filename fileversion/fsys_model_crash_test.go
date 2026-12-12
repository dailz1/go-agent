package fileversion

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// syncDirByIno promotes the durable entry set of one tracked directory,
// resolved through its current name: a handle stays bound to the directory
// it opened, so a sync after a rename promotes the moved directory's state,
// never a newer directory that reused the old name.
func (m *modelFS) syncDirByIno(ino uint64) error {
	if m.frozen.Load() {
		return errModelDead
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cutBeforeDirSync {
		m.cutBeforeDirSync = false
		m.materialize()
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
	m.reconcileForeign(ino)
	dir := m.dirs[ino]
	dir.durable = cloneEntries(dir.volatile)
	m.collectTrash()
	m.events.record("dir", realPath)
	return nil
}

// collectTrash really deletes the parked removals nothing points at any
// more: no volatile name, no durable name and no open handle.
func (m *modelFS) collectTrash() {
	refs := make(map[uint64]bool)
	for _, dir := range m.dirs {
		for _, entry := range dir.volatile {
			refs[entry.ino] = true
		}
		for _, entry := range dir.durable {
			refs[entry.ino] = true
		}
	}
	for h := range m.handles {
		if ino := h.inode(); ino != 0 {
			refs[ino] = true
		}
	}
	for path, item := range m.trash {
		if refs[item.entry.ino] {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			m.t.Logf("model: collect trash %s: %v", path, err)
		}
		// The file is gone, so the filesystem does not hold its blocks
		// any more.
		delete(m.inodes, item.entry.ino)
		delete(m.trash, path)
	}
}

func (m *modelFS) crash() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.survive {
		m.materialize()
	}
	m.discardHandles()
}

func (m *modelFS) discardHandles() {
	for h := range m.handles {
		h.discard()
		delete(m.handles, h)
	}
}

// materialize rewrites the real tree back to the durable image and then
// re-reads it, so the model's bookkeeping cannot drift from the disk.
func (m *modelFS) materialize() {
	baseInfo, err := os.Stat(m.real)
	if err != nil {
		m.t.Fatalf("model: crash: stat %s: %v", m.real, err)
	}
	base := inodeOf(baseInfo)
	m.reconcileForeign(base)
	m.dropUnpersisted(m.real, base)
	paths := m.scanInodePaths()
	files := make(map[uint64]string)
	m.materializeDir(m.real, base, paths, files, make(map[uint64]bool))
	m.restoreBytes(files)
	m.trash = make(map[string]*modelTrashItem)
	if err := os.RemoveAll(m.trashDir); err != nil {
		m.t.Logf("model: crash: empty trash: %v", err)
	}
	m.inodes = make(map[uint64]*modelInode)
	m.dirs = make(map[uint64]*modelDir)
	m.dirPaths = make(map[uint64]string)
	m.ingestDir(m.real)
}

func (m *modelFS) dropUnpersisted(realDir string, dirIno uint64) {
	m.reconcileForeign(dirIno)
	var durable map[string]modelEntry
	if dir := m.dirs[dirIno]; dir != nil {
		durable = dir.durable
	}
	entries, err := os.ReadDir(realDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if m.isTrashName(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		entry := modelEntry{dir: e.IsDir(), ino: inodeOf(info)}
		path := filepath.Join(realDir, e.Name())
		want, ok := durable[e.Name()]
		if !ok || want.ino != entry.ino || want.dir != entry.dir {
			if err := m.moveToTrash(path, entry); err != nil {
				m.t.Fatalf("model: crash: park %s: %v", path, err)
			}
			continue
		}
		if entry.dir {
			m.dropUnpersisted(path, entry.ino)
		}
	}
}

func (m *modelFS) scanInodePaths() map[uint64]string {
	paths := make(map[uint64]string)
	for path, item := range m.trash {
		paths[item.entry.ino] = path
	}
	record := func(path string, d fs.DirEntry) {
		info, err := d.Info()
		if err != nil {
			return
		}
		if _, seen := paths[inodeOf(info)]; !seen {
			paths[inodeOf(info)] = path
		}
	}
	_ = filepath.WalkDir(m.real, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == m.real {
			return nil
		}
		if m.isTrashName(filepath.Base(path)) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		record(path, d)
		return nil
	})
	_ = filepath.WalkDir(m.trashDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == m.trashDir {
			return nil
		}
		record(path, d)
		return nil
	})
	return paths
}

// materializeDir puts every durable name back where the durable image says
// it is, pulling the inode out of the trash or from another name when the
// name at that path is gone or holds a different inode.
func (m *modelFS) materializeDir(realDir string, dirIno uint64, paths, files map[uint64]string, done map[uint64]bool) {
	dir := m.dirs[dirIno]
	if dir == nil {
		return
	}
	m.dirPaths[dirIno] = realDir
	for name, entry := range dir.durable {
		target := filepath.Join(realDir, name)
		info, err := os.Lstat(target)
		if err != nil || inodeOf(info) != entry.ino || info.IsDir() != entry.dir {
			if err == nil {
				if err := m.moveToTrash(target, modelEntry{dir: info.IsDir(), ino: inodeOf(info)}); err != nil {
					m.t.Fatalf("model: crash: park %s: %v", target, err)
				}
			}
			src, ok := paths[entry.ino]
			switch {
			case !ok:
				m.t.Fatalf("model: crash: durable inode of %s is gone", target)
			case entry.dir:
				if err := os.Rename(src, target); err != nil {
					m.t.Fatalf("model: crash: restore dir %s: %v", target, err)
				}
				m.relocate(src, target)
				delete(paths, entry.ino)
			default:
				if err := os.Link(src, target); err != nil {
					m.t.Fatalf("model: crash: restore %s: %v", target, err)
				}
			}
		}
		if entry.dir {
			if done[entry.ino] {
				continue
			}
			done[entry.ino] = true
			m.materializeDir(target, entry.ino, paths, files, done)
			continue
		}
		files[entry.ino] = target
	}
}

// restoreBytes rewrites every durable file from its inode's durable copy, so
// an unpromoted overwrite of the same length is undone as surely as a longer
// one.
func (m *modelFS) restoreBytes(files map[uint64]string) {
	for ino, path := range files {
		node := m.inodes[ino]
		if node == nil {
			continue
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			m.t.Fatalf("model: crash: restore %s: %v", path, err)
		}
		if len(node.durable) > 0 {
			if _, err := f.WriteAt(node.durable, 0); err != nil {
				f.Close()
				m.t.Fatalf("model: crash: write %s: %v", path, err)
			}
		}
		if err := f.Close(); err != nil {
			m.t.Fatalf("model: crash: close %s: %v", path, err)
		}
	}
}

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

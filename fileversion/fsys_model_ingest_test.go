package fileversion

import (
	"os"
	"path/filepath"
)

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

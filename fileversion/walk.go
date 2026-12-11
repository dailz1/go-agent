package fileversion

import (
	"fmt"
	"path/filepath"
)

// walkObjects reports canonical regular files and their on-disk sizes,
// including the header. A canonical name says nothing about the contents.
func (s *Store) walkObjects(visit func(name string, size int64) error) error {
	root := filepath.Join(s.root, objectsName)
	shards, err := s.fs.ReadDir(root)
	if err != nil {
		return fmt.Errorf("list object shards: %w", err)
	}
	for _, shard := range shards {
		if !shard.IsDir() || !isLowerHex(shard.Name(), 2) {
			continue
		}
		dir := filepath.Join(root, shard.Name())
		entries, err := s.fs.ReadDir(dir)
		if err != nil {
			return fmt.Errorf("list object shard %s: %w", shard.Name(), err)
		}
		for _, entry := range entries {
			if !entry.Type().IsRegular() || !isLowerHex(entry.Name(), 62) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return fmt.Errorf("stat object %s%s: %w", shard.Name(), entry.Name(), err)
			}
			if !info.Mode().IsRegular() {
				continue
			}
			if err := visit(shard.Name()+entry.Name(), info.Size()); err != nil {
				return err
			}
		}
	}
	return nil
}

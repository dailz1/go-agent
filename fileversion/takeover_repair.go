package fileversion

import (
	"encoding/hex"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
)

// Return all shard directories, including empty ones left by interrupted work.
func (s *Store) convergeRepairs() ([]string, error) {
	root := filepath.Join(s.root, objectsName)
	entries, err := s.fs.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var shards []string
	for _, e := range entries {
		if !e.IsDir() || !isLowerHex(e.Name(), 2) {
			continue
		}
		dir := filepath.Join(root, e.Name())
		shards = append(shards, dir)
		names, err := s.fs.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, n := range names {
			tail, ok := strings.CutPrefix(n.Name(), "repair-")
			if !ok {
				continue
			}
			name, suffix, ok := strings.Cut(tail, "-")
			if !ok || !isLowerHex(name, 64) || !strings.HasPrefix(name, e.Name()) || !isLowerHex(suffix, 32) {
				continue
			}
			var h Hash
			_, _ = hex.Decode(h[:], []byte(name))
			if err := s.convergeRepair(h, filepath.Join(dir, n.Name())); err != nil {
				return nil, err
			}
		}
	}
	return shards, nil
}
func (s *Store) convergeRepair(h Hash, repair string) error {
	final := s.objectPath(h)
	bad, err := s.verifyReusableObject(final, h)
	switch {
	case err == nil && !bad:
		return s.fs.Remove(repair)
	case !bad && !errors.Is(err, fs.ErrNotExist):
		return err
	}
	bad, err = s.verifyReusableObject(repair, h)
	if bad {
		return s.fs.Remove(repair)
	}
	if err != nil {
		return err
	}
	if err := s.fs.Rename(repair, final); err != nil {
		return err
	}
	return syncDir(s.fs, filepath.Dir(final))
}

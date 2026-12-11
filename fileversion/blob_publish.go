package fileversion

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
)

// publishObject requires the caller to hold the project lock and supply a
// synced staged file. On error the caller still owns the staged file.
func (s *Store) publishObject(tmp string, h Hash) error {
	final := s.objectPath(h)
	shard := filepath.Dir(final)
	if err := s.fs.Mkdir(shard, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("create object shard: %w", err)
	}
	switch err := s.fs.Link(tmp, final); {
	case err == nil:
	case errors.Is(err, fs.ErrExist):
		corrupt, err := s.verifyReusableObject(final, h)
		if corrupt {
			if err := s.repairObject(tmp, final, h); err != nil {
				return fmt.Errorf("repair object %s: %w: %w", h, ErrCorruptObject, err)
			}
			return removeObjectTemp(s.fs, tmp)
		}
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("link object %s: %w", h, err)
	}
	if err := s.syncObjectShard(shard); err != nil {
		return err
	}
	return removeObjectTemp(s.fs, tmp)
}

func (s *Store) verifyReusableObject(path string, h Hash) (corrupt bool, err error) {
	// The fs seam's Stat follows symlinks. Consult the directory entry so a
	// symlink to otherwise valid content is not mistaken for an object file.
	entries, err := s.fs.ReadDir(filepath.Dir(path))
	if err != nil {
		return false, fmt.Errorf("inspect existing object %s: %w", h, err)
	}
	for _, entry := range entries {
		if entry.Name() == filepath.Base(path) && !entry.Type().IsRegular() {
			return true, nil
		}
	}
	r, err := s.openObjectFile(h, 0)
	if err != nil {
		return errors.Is(err, ErrCorruptObject), err
	}
	_, err = io.Copy(io.Discard, r)
	if err == nil {
		if syncErr := r.fd.Sync(); syncErr != nil {
			err = fmt.Errorf("sync existing object %s: %w", h, syncErr)
		}
	} else {
		corrupt = errors.Is(err, ErrCorruptObject)
	}
	if closeErr := r.Close(); closeErr != nil {
		return false, fmt.Errorf("close existing object %s: %w", h, closeErr)
	}
	return corrupt, err
}

func (s *Store) repairObject(tmp, final string, h Hash) error {
	shard := filepath.Dir(final)
	var repair string
	for {
		suffix, err := randHex(16)
		if err != nil {
			return err
		}
		repair = filepath.Join(shard, "repair-"+h.String()+"-"+suffix)
		err = s.fs.Link(tmp, repair)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("link repair name: %w", err)
		}
		break
	}
	if err := syncDir(s.fs, shard); err != nil {
		return fmt.Errorf("sync repair name: %w", err)
	}
	if err := s.fs.Rename(repair, final); err != nil {
		return fmt.Errorf("rename repaired object: %w", err)
	}
	return s.syncObjectShard(shard)
}

func (s *Store) syncObjectShard(shard string) error {
	// EEXIST on Mkdir can mean an earlier publication failed before syncing
	// the parent, so an already visible shard still needs the full chain.
	for _, dir := range []string{shard, filepath.Dir(shard), s.root} {
		if err := syncDir(s.fs, dir); err != nil {
			return fmt.Errorf("sync object directory %s: %w", dir, err)
		}
	}
	return nil
}

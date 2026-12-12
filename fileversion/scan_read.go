package fileversion

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"syscall"
)

func (s *scanSession) readFile(cand scanCandidate) (scannedFile, error) {
	f, err := s.tree.Open(cand.rel)
	if err != nil {
		return scannedFile{}, s.classify(err, cand.rel)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return scannedFile{}, s.classify(err, cand.rel)
	}
	if !info.Mode().IsRegular() {
		return scannedFile{}, fmt.Errorf("fileversion: %q is not an ordinary file: %w", cand.rel, ErrInvalid)
	}
	entry, okEntry := devInoOf(cand.info)
	opened, okOpened := devInoOf(info)
	if !okEntry || !okOpened {
		return scannedFile{}, fmt.Errorf("fileversion: the identity of %q is not available: %w", cand.rel, ErrUnsupported)
	}
	if entry != opened {
		return scannedFile{}, &unstableError{reason: cand.rel + " was replaced"}
	}
	before := stampOf(info)
	digest := newObjectDigest(blobKind)
	size, err := io.Copy(digest, f)
	if err != nil {
		return scannedFile{}, s.classify(err, cand.rel)
	}
	after, err := f.Stat()
	if err != nil {
		return scannedFile{}, s.classify(err, cand.rel)
	}
	if before != stampOf(after) {
		return scannedFile{}, &unstableError{reason: cand.rel + " changed while it was read"}
	}
	var hash Hash
	digest.Sum(hash[:0])
	change, _ := changeStamp(after)
	return scannedFile{
		rel:    cand.rel,
		mode:   uint32(after.Mode().Perm()),
		size:   uint64(size),
		hash:   hash,
		mtime:  after.ModTime().UnixNano(),
		change: change,
		stamp:  stampOf(after),
	}, nil
}

// verify reads the tree again and checks that nothing moved while the
// files were read.
func (s *scanSession) verify(files map[string]scannedFile) error {
	candidates, err := s.enumerate()
	if err != nil {
		return err
	}
	if len(candidates) != len(files) {
		return &unstableError{reason: "the tree changed"}
	}
	for _, cand := range candidates {
		file, ok := files[cand.rel]
		if !ok {
			return &unstableError{reason: cand.rel + " appeared"}
		}
		info, err := s.tree.Lstat(cand.rel)
		if err != nil {
			return s.classify(err, cand.rel)
		}
		before, okBefore := devInoOf(cand.info)
		now, okNow := devInoOf(info)
		if !okBefore || !okNow {
			return fmt.Errorf("fileversion: the identity of %q is not available: %w", cand.rel, ErrUnsupported)
		}
		if before != now {
			return &unstableError{reason: cand.rel + " was replaced"}
		}
		if stampOf(info) != file.stamp {
			return &unstableError{reason: cand.rel + " changed"}
		}
	}
	return nil
}

// classify turns a filesystem error into the right kind of failure. A
// disappearance throws the attempt away; a permission error and an I/O
// error end the scan, because neither is a deletion.
func (s *scanSession) classify(err error, path string) error {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return &unstableError{reason: path + " vanished"}
	case errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.ELOOP):
		return &unstableError{reason: path + " changed shape"}
	default:
		return fmt.Errorf("fileversion: the scan may not read %q: %w", path, err)
	}
}

// diffScan compares the observed files with the committed base.
func diffScan(base map[string]Entry, files map[string]scannedFile, scope ScanScope) (added, modified, removed []string) {
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	for _, path := range paths {
		file := files[path]
		entry, ok := base[path]
		if !ok {
			added = append(added, path)
			continue
		}
		if entry.Hash != file.hash || entry.Size != file.size || entry.Mode != file.mode {
			modified = append(modified, path)
		}
	}
	basePaths := make([]string, 0, len(base))
	for path := range base {
		basePaths = append(basePaths, path)
	}
	slices.Sort(basePaths)
	for _, path := range basePaths {
		if _, ok := files[path]; ok {
			continue
		}
		if !scope.InScope(path) {
			continue
		}
		removed = append(removed, path)
	}
	return added, modified, removed
}

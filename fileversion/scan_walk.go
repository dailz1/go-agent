package fileversion

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
)

func (s *scanSession) attempt(ctx context.Context) (map[string]scannedFile, error) {
	candidates, err := s.enumerate()
	if err != nil {
		return nil, err
	}
	files := make(map[string]scannedFile, len(candidates))
	for _, cand := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		file, err := s.readFile(cand)
		if err != nil {
			return nil, err
		}
		files[cand.rel] = file
	}
	if err := s.verify(files); err != nil {
		return nil, err
	}
	return files, nil
}

// scanCandidate is one ordinary file the tree holds.
type scanCandidate struct {
	rel  string
	info os.FileInfo
}

// enumerate lists the ordinary files of the tree in a deterministic order.
func (s *scanSession) enumerate() ([]scanCandidate, error) {
	var out []scanCandidate
	if err := s.walk("", 1, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// walk lists the ordinary files of one directory, depth first.
func (s *scanSession) walk(dir string, depth int, out *[]scanCandidate) error {
	if max := s.scope.Rules.MaxDepth; max > 0 && int64(depth) > max {
		return fmt.Errorf("fileversion: the scan reached the depth limit: %w", ErrInvalid)
	}
	names, err := s.tree.ReadDir(dir)
	if err != nil {
		return s.classify(err, dir)
	}
	slices.Sort(names)
	for _, name := range names {
		rel := name
		if dir != "" {
			rel = dir + "/" + name
		}
		if !s.scope.InScope(rel) {
			continue
		}
		info, err := s.tree.Lstat(rel)
		if err != nil {
			return s.classify(err, rel)
		}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			// A link is never followed: the content behind it is not
			// part of the copy.
			if err := s.blocked(rel, "it became a link"); err != nil {
				return err
			}
		case info.IsDir():
			if !s.sameDevice(info) {
				// A mount is not part of the managed tree.
				if err := s.blocked(rel, "it became a mount"); err != nil {
					return err
				}
				continue
			}
			if err := s.walk(rel, depth+1, out); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if max := s.scope.Rules.MaxFileBytes; max > 0 && info.Size() > max {
				if err := s.blocked(rel, "it grew past the file limit"); err != nil {
					return err
				}
				continue
			}
			*out = append(*out, scanCandidate{rel: rel, info: info})
			if max := s.scope.Rules.MaxFiles; max > 0 && int64(len(*out)) > max {
				return fmt.Errorf("fileversion: the scan reached the file limit: %w", ErrInvalid)
			}
		default:
			// A socket, a fifo or a device is not an ordinary file.
			if err := s.blocked(rel, "it is not an ordinary file"); err != nil {
				return err
			}
		}
	}
	return nil
}

// blocked reports that a path the base tracks is no longer an ordinary
// file. The commit is blocked and the path never becomes a tombstone.
func (s *scanSession) blocked(rel, reason string) error {
	if !s.baseTracks(rel) {
		return nil
	}
	return fmt.Errorf("fileversion: %q is no longer an ordinary file (%s): %w", rel, reason, ErrInvalid)
}

// baseTracks reports whether the base holds the path or a path under it.
func (s *scanSession) baseTracks(rel string) bool {
	if _, ok := s.base[rel]; ok {
		return true
	}
	prefix := rel + "/"
	for path := range s.base {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// sameDevice reports whether a file is on the same filesystem as the root.
func (s *scanSession) sameDevice(info os.FileInfo) bool {
	here, ok := devInoOf(info)
	if !ok {
		return true
	}
	if !s.hasDev {
		s.rootDev, s.hasDev = s.rootDevice()
	}
	if !s.hasDev {
		return true
	}
	return here.Dev == s.rootDev
}

// rootDevice is the device of the managed root.
func (s *scanSession) rootDevice() (uint64, bool) {
	info, err := s.tree.Stat()
	if err != nil {
		return 0, false
	}
	id, ok := devInoOf(info)
	if !ok {
		return 0, false
	}
	return id.Dev, true
}

// readFile reads one file and reports what the scan observed.

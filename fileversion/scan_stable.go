package fileversion

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"
)

// The stable scan.
//
// A scan makes at most three complete attempts and all of them share one
// deadline: the deadline is computed once, before the first attempt, and
// no attempt starts after it.
//
// Every attempt reads the tree, reads every file it finds and reads the
// tree again. A file that is replaced while it is read, a file whose
// metadata moves, a file that appears and a file that vanishes all throw
// the attempt away whole. An error that is not a disappearance ends the
// scan: it is never read as a deletion.

// scanMaxAttempts is the number of complete attempts one scan may make.
const scanMaxAttempts = 3

// scanDefaultTimeout is the default bound of one scan invocation.
const scanDefaultTimeout = 120 * time.Second

// scanClock is the clock seam of the scan: the deadline and the windows
// come from here.
var scanClock = time.Now

// scanSession is one scan of one managed root.
type scanSession struct {
	tree     liveTree
	scope    ScanScope
	base     map[string]Entry
	deadline time.Time
	windows  []ScanWindow
	rootDev  uint64
	hasDev   bool
}

// scannedFile is one file the scan read.
type scannedFile struct {
	rel    string
	mode   uint32
	size   uint64
	hash   Hash
	mtime  int64
	change int64
	stamp  fileStamp
}

// fileStamp is the metadata of one file: what the scan compares before and
// after it reads the bytes.
type fileStamp struct {
	size      int64
	mtime     int64
	change    int64
	hasChange bool
	mode      uint32
}

// stampOf reads the stamp of a file.
func stampOf(info os.FileInfo) fileStamp {
	stamp := fileStamp{
		size:  info.Size(),
		mtime: info.ModTime().UnixNano(),
		mode:  uint32(info.Mode().Perm()),
	}
	if change, ok := changeStamp(info); ok {
		stamp.change = change
		stamp.hasChange = true
	}
	return stamp
}

// unstableError marks an attempt that must be thrown away and tried again.
type unstableError struct {
	reason string
}

func (e *unstableError) Error() string {
	return "fileversion: the scan is unstable: " + e.reason
}

// run makes the attempts of one scan and returns the files of the attempt
// that settled.
func (s *scanSession) run(ctx context.Context) (map[string]scannedFile, error) {
	var last error
	for attempt := uint64(1); attempt <= scanMaxAttempts; attempt++ {
		if !scanClock().Before(s.deadline) {
			return nil, fmt.Errorf("fileversion: the scan ran out of time: %w", ErrBusy)
		}
		start := scanClock()
		files, err := s.attempt(ctx)
		end := scanClock()
		s.windows = append(s.windows, ScanWindow{
			Attempt:    attempt,
			StartUTCns: start.UnixNano(),
			EndUTCns:   end.UnixNano(),
			ElapsedNS:  end.Sub(start).Nanoseconds(),
		})
		if err == nil {
			return files, nil
		}
		var unstable *unstableError
		if !errors.As(err, &unstable) {
			return nil, err
		}
		last = err
	}
	return nil, fmt.Errorf("fileversion: the scan did not settle in %d attempts: %w", scanMaxAttempts, last)
}

// window is the window of the attempt that settled.
func (s *scanSession) window() ScanWindow {
	if len(s.windows) == 0 {
		return ScanWindow{}
	}
	return s.windows[len(s.windows)-1]
}

// attempt is one complete pass over the scope.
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

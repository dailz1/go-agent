package fileversion

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
)

// readTargets reads the approved targets of the frozen plan.
func (w *Workspace) readTargets(tree liveTree, plan *targetPlan) ([]TargetRead, error) {
	reads := make([]TargetRead, 0, len(plan.paths))
	for _, target := range plan.paths {
		read, err := w.readTarget(tree, plan, target)
		if err != nil {
			return nil, err
		}
		reads = append(reads, read)
	}
	return reads, nil
}

// readTarget reads one target and compares it with the committed base.
func (w *Workspace) readTarget(tree liveTree, plan *targetPlan, target string) (TargetRead, error) {
	read := TargetRead{Path: target}
	if base, ok := plan.base[target]; ok {
		read.Base = &base
	}
	absent, err := checkAncestors(tree, target)
	if err != nil {
		return read, err
	}
	if absent {
		read.Absent = true
		return read, nil
	}
	info, err := tree.Lstat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			read.Absent = true
			return read, nil
		}
		return read, fmt.Errorf("fileversion: the read may not stat %q: %w", target, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return read, fmt.Errorf("fileversion: %q is a link: %w", target, ErrInvalid)
	}
	if !info.Mode().IsRegular() {
		return read, fmt.Errorf("fileversion: %q is not an ordinary file: %w", target, ErrInvalid)
	}
	f, err := tree.Open(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			read.Absent = true
			return read, nil
		}
		return read, fmt.Errorf("fileversion: the read may not open %q: %w", target, err)
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return read, fmt.Errorf("fileversion: the read may not stat %q: %w", target, err)
	}
	entry, okEntry := devInoOf(info)
	live, okLive := devInoOf(opened)
	if !okEntry || !okLive {
		return read, fmt.Errorf("fileversion: the identity of %q is not available: %w", target, ErrUnsupported)
	}
	if entry != live {
		return read, fmt.Errorf("fileversion: %q was replaced: %w", target, ErrInvalid)
	}
	plan.ids[target] = live
	data, err := io.ReadAll(io.LimitReader(f, maxDecodeBytes+1))
	if err != nil {
		return read, fmt.Errorf("fileversion: the read may not read %q: %w", target, err)
	}
	if int64(len(data)) > maxDecodeBytes {
		return read, fmt.Errorf("fileversion: %q is larger than the decode cap: %w", target, ErrBlobTooLarge)
	}
	digest := newObjectDigest(blobKind)
	digest.Write(data)
	var hash Hash
	digest.Sum(hash[:0])
	read.Hash = hash
	read.Size = uint64(len(data))
	read.Mode = uint32(opened.Mode().Perm())
	if read.Base != nil {
		same, err := w.sameAsBase(data, *read.Base)
		if err != nil {
			return read, err
		}
		read.Differs = !same
	}
	return read, nil
}

// checkAncestors resolves the ancestors of a target without listing them.
// It reports whether the target is absent: an error that is not a
// disappearance is never read as an absence.
func checkAncestors(tree liveTree, target string) (bool, error) {
	parts := strings.Split(target, "/")
	for i := 1; i < len(parts); i++ {
		ancestor := strings.Join(parts[:i], "/")
		info, err := tree.Lstat(ancestor)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return true, nil
			}
			return false, fmt.Errorf("fileversion: the read may not stat %q: %w", ancestor, err)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return false, fmt.Errorf("fileversion: %q is a link: %w", ancestor, ErrInvalid)
		}
		if !info.IsDir() {
			return false, fmt.Errorf("fileversion: %q is not a directory: %w", ancestor, ErrInvalid)
		}
	}
	return false, nil
}

// sameAsBase compares the live bytes with the committed object of the
// base.
//
// The object is read under the absolute decode cap and never under the
// current admission limit, so an object that was committed under a higher
// limit is still readable.
func (w *Workspace) sameAsBase(data []byte, base FileState) (bool, error) {
	if base.Blob == nil || *base.Blob == "" {
		return false, fmt.Errorf("fileversion: the committed state has no content object: %w", ErrInvalid)
	}
	hash, err := parseHash(*base.Blob)
	if err != nil {
		return false, err
	}
	object, err := w.store.openObjectFile(hash, blobKind)
	if err != nil {
		return false, fmt.Errorf("fileversion: read the committed object: %w", err)
	}
	defer object.Close()
	buf := make([]byte, readChunk)
	for offset := 0; offset < len(data); {
		size := min(readChunk, len(data)-offset)
		n, err := object.Read(buf[:size])
		if err != nil && !errors.Is(err, io.EOF) {
			return false, fmt.Errorf("fileversion: read the committed object: %w", err)
		}
		if n == 0 {
			return false, nil
		}
		if !bytes.Equal(buf[:n], data[offset:offset+n]) {
			return false, nil
		}
		offset += n
	}
	var extra [1]byte
	if n, _ := object.Read(extra[:]); n > 0 {
		return false, nil
	}
	return true, nil
}

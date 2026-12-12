package fileversion

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
)

// The read-only target read.
//
// A target read answers one question about the approved targets of a copy:
// does the live file still hold the bytes the committed base recorded, or
// did somebody change it? It reads the approved targets and the ancestors
// it needs to reach them, and nothing else. The workspace is never
// enumerated, no sibling is read, and the base is consulted for the target
// paths alone.
//
// The read runs in two steps. The first step freezes the plan and reads
// outside the project lock while it holds the reader gate, so a sweep may
// not take the objects away while they are read. The second step rechecks
// the plan. The bytes of an old object are read under the absolute decode
// cap, never under the current admission limit: an object committed under
// a higher limit is still readable.

// readChunk is the size of one comparison chunk.
const readChunk = 32 * 1024

// TargetRequest is one request to read the approved targets of a copy.
type TargetRequest struct {
	// Targets are the approved relative paths.
	Targets []string

	// Base is the committed version the targets are compared against.
	Base VersionRef

	// Copy is the copy the targets belong to, when the caller knows it.
	Copy *CopyState
}

// TargetRead is one read target.
type TargetRead struct {
	// Path is the relative path of the target.
	Path string

	// Absent reports that the target does not exist. The absence was
	// witnessed, not assumed.
	Absent bool

	// Hash is the content hash of the live bytes.
	Hash Hash

	// Size is the length of the live bytes.
	Size uint64

	// Mode is the permission bits of the live file.
	Mode uint32

	// Base is the committed state of the target, when the base holds it.
	Base *FileState

	// Differs reports that the live bytes differ from the committed base.
	Differs bool
}

// TargetResult is the outcome of reading the approved targets.
type TargetResult struct {
	// Reads are the reads of the approved targets, in the order of the
	// request.
	Reads []TargetRead
}

// targetPlan is the frozen plan of one target read: the targets, the state
// the base holds for them and the identity the live files had.
type targetPlan struct {
	paths []string
	base  map[string]FileState
	ids   map[string]devInode
}

// ReadTargets reads the approved targets of a copy and compares them with
// the committed base.
//
// The workspace is never enumerated and no sibling is read: only the
// approved targets and the ancestors they need are touched.
func (w *Workspace) ReadTargets(ctx context.Context, req TargetRequest) (TargetResult, error) {
	paths, err := targetPaths(req.Targets)
	if err != nil {
		return TargetResult{}, err
	}
	plan, err := w.freezeTargetPlan(ctx, req, paths)
	if err != nil {
		return TargetResult{}, err
	}
	tree, err := w.liveTreeOf()
	if err != nil {
		return TargetResult{}, err
	}
	defer tree.Close()

	// The first step reads outside the project lock and holds the reader
	// gate: a sweep may not take the committed objects away while they
	// are read.
	release, err := w.store.gateShared()
	if err != nil {
		return TargetResult{}, fmt.Errorf("fileversion: take the reader gate: %w", err)
	}
	reads, err := w.readTargets(tree, plan)
	release()
	if err != nil {
		return TargetResult{}, err
	}

	// The second step rechecks the frozen plan.
	if err := w.recheckTargetPlan(ctx, req, plan); err != nil {
		return TargetResult{}, err
	}
	for _, path := range plan.paths {
		id, ok := plan.ids[path]
		if !ok {
			continue
		}
		info, err := tree.Lstat(path)
		if err != nil {
			return TargetResult{}, fmt.Errorf("fileversion: the read may not stat %q: %w", path, err)
		}
		now, ok := devInoOf(info)
		if !ok {
			return TargetResult{}, fmt.Errorf("fileversion: the identity of %q is not available: %w", path, ErrUnsupported)
		}
		if now != id {
			return TargetResult{}, fmt.Errorf("fileversion: %q was replaced during the read: %w", path, ErrInvalid)
		}
	}
	return TargetResult{Reads: reads}, nil
}

// targetPaths checks the approved paths: they are clean relative paths
// inside the managed root, and nothing else.
func targetPaths(targets []string) ([]string, error) {
	out := make([]string, 0, len(targets))
	seen := make(map[string]bool, len(targets))
	for _, target := range targets {
		if target == "" {
			return nil, fmt.Errorf("fileversion: the read has an empty target: %w", ErrInvalid)
		}
		if strings.HasPrefix(target, "/") {
			return nil, fmt.Errorf("fileversion: the target %q is not relative: %w", target, ErrInvalid)
		}
		if target != path.Clean(target) {
			return nil, fmt.Errorf("fileversion: the target %q is not a clean path: %w", target, ErrInvalid)
		}
		for _, part := range strings.Split(target, "/") {
			if part == "" || part == "." || part == ".." {
				return nil, fmt.Errorf("fileversion: the target %q has an unusable component: %w", target, ErrInvalid)
			}
		}
		if seen[target] {
			continue
		}
		seen[target] = true
		out = append(out, target)
	}
	return out, nil
}

// freezeTargetPlan reads the state the base holds for the approved paths.
// The tree of a committed version is read under the project lock, and only
// the approved paths are looked up.
func (w *Workspace) freezeTargetPlan(ctx context.Context, req TargetRequest, paths []string) (*targetPlan, error) {
	plan := &targetPlan{
		paths: paths,
		base:  make(map[string]FileState, len(paths)),
		ids:   make(map[string]devInode, len(paths)),
	}
	err := w.withProject(ctx, func(idx *index) error {
		if req.Base.NodeID == 0 {
			return nil
		}
		node := idx.nodes[req.Base.NodeID]
		if node == nil || node.deleted {
			return fmt.Errorf("fileversion: node %v: %w", req.Base.NodeID, ErrNotFound)
		}
		read := w.store.treeReader(nil)
		for _, target := range paths {
			entry, found, err := read.lookup(node.root, target)
			if err != nil {
				return err
			}
			if !found {
				continue
			}
			blob := entry.Hash.String()
			plan.base[target] = FileState{Type: "file", Blob: &blob, Size: entry.Size, Mode: entry.Mode}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return plan, nil
}

// recheckTargetPlan rechecks the frozen plan under the project lock: the
// base is still alive and the copy still stands where it did.
func (w *Workspace) recheckTargetPlan(ctx context.Context, req TargetRequest, plan *targetPlan) error {
	return w.withProject(ctx, func(idx *index) error {
		if req.Base.NodeID != 0 {
			node := idx.nodes[req.Base.NodeID]
			if node == nil || node.deleted {
				return fmt.Errorf("fileversion: node %v: %w", req.Base.NodeID, ErrNotFound)
			}
		}
		if req.Copy == nil {
			return nil
		}
		state := idx.ext.copies[req.Copy.CopyID]
		if state == nil {
			return fmt.Errorf("fileversion: copy %q is not registered: %w", req.Copy.CopyID, ErrInvalid)
		}
		if state.Generation != req.Copy.Generation {
			return fmt.Errorf("fileversion: the generation of copy %q changed: %w", req.Copy.CopyID, ErrGenerationChanged)
		}
		return nil
	})
}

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

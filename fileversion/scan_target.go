package fileversion

import (
	"context"
	"fmt"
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

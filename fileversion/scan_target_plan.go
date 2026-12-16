package fileversion

import (
	"context"
	"fmt"
	"path"
	"strings"
)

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

package fileversion

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

// The installation of a capture.
//
// The chain H → P → Twrite → visible is installed by the applied record
// alone: the record creates the nodes it needs, advances the selected
// line and moves the binding in one frame. Every image that is reused is
// left out: a pre-image that equals the head contributes no node, and a
// verified image that equals the pre-image contributes none either.
//
// The shared line head is compared with the head the capture prepared
// from inside that frame. A head that moved keeps the capture in the
// pending branch: the chain goes onto the reserved line, the pending
// record pins K and the observation, and the winning line stays
// untouched.

// captureInstall is what the chain of a capture produced.
type captureInstall struct {
	// PreTree is the tree digest of the pre-image.
	PreTree string

	// ToolTree is the tree digest of the tool node.
	ToolTree string

	// VisibleTree is the tree digest of the visible node.
	VisibleTree string

	// Classes are the leaves of the attribution tree.
	Classes map[string]any

	// Facts are the leaves of the tool facts tree.
	Facts map[string]any
}

// installCapture installs the chain of a capture and writes its record.
func (w *Workspace) installCapture(ctx context.Context, req CapturePostRequest, observed map[string]FileState,
	window ScanWindow, writes []captureWrite) (CaptureResult, error) {
	handle := req.Handle
	// A directory control step creates the approved ancestor and never
	// belongs to the file difference of a tool: the tool wrote no file
	// there, and the state of a directory names no content object. The
	// receipt of the control step stays durable and verifiable, and the
	// proof still covers its ordinal.
	difference := make([]captureWrite, 0, len(writes))
	for _, write := range writes {
		if write.control {
			continue
		}
		difference = append(difference, write)
	}
	paths := capturePaths(handle, observed, difference)
	pre, err := w.captureStates(handle.PreTree, paths)
	if err != nil {
		return CaptureResult{}, err
	}
	base, err := w.captureStates(handle.BaseTree, paths)
	if err != nil {
		return CaptureResult{}, err
	}
	verified := map[string]FileState{}
	facts := map[string]any{}
	for _, write := range difference {
		verified[write.Path] = write.New
		facts[write.Path] = captureFact{
			Path: write.Path, Ordinal: write.Ordinal, Old: write.Old, New: write.New,
		}
	}
	twrite := captureMerge(pre, verified)
	fseen := captureMerge(pre, observed)
	install := captureInstall{
		Classes: captureClasses(pre, base, twrite, fseen, difference),
		Facts:   facts,
		PreTree: handle.PreTree,
	}
	// The pre-image tree is published already: the preparation pinned it.
	// The verified image and the observed image are built on top of it,
	// and both are staged outside the project lock.
	toolRoot, staged, err := w.captureStageTree(handle.PreTree, pre, twrite, false)
	if err != nil {
		return CaptureResult{}, err
	}
	visibleRoot, visibleStaged, err := w.captureStageTree(handle.PreTree, pre, fseen, true)
	if err != nil {
		w.store.discardStaged(staged)
		return CaptureResult{}, err
	}
	install.ToolTree = toolRoot.String()
	install.VisibleTree = visibleRoot.String()
	w.captureMergeStaged(staged, visibleStaged)
	result, err := w.captureApplied(ctx, req, install, staged, window)
	if err == nil {
		return result, nil
	}
	if !errors.Is(err, ErrStartConflict) {
		return CaptureResult{}, err
	}
	// The shared line head moved: the capture waits in the pending
	// branch, the chain goes onto the reserved line, and the winning
	// line stays untouched.
	w.store.discardStaged(staged)
	return w.installPending(ctx, req, install, base, pre, twrite, fseen, window)
}

// captureStageTree builds the tree of one image of the chain.
//
// The parent tree is published already, so the new tree objects are the
// only ones this call stages.
func (w *Workspace) captureStageTree(parent string, from, to map[string]FileState, live bool) (Hash, map[Hash]stagedObject, error) {
	root, err := parseHash(parent)
	if err != nil {
		return Hash{}, nil, err
	}
	changes, err := w.captureDelta(from, to, live)
	if err != nil {
		return Hash{}, nil, err
	}
	staged, next, err := w.store.nodeStage(NodeRequest{Changes: changes}, nodeState{parentRoot: root})
	if err != nil {
		return Hash{}, nil, err
	}
	return next, staged, nil
}

// captureMergeStaged adds the staged objects of one image to the others.
//
// The same content may be staged twice: the first temporary file is kept
// and the second one is removed.
func (w *Workspace) captureMergeStaged(staged, more map[Hash]stagedObject) {
	for hash, object := range more {
		if _, done := staged[hash]; done {
			_ = removeObjectTemp(w.store.fs, object.tmp)
			continue
		}
		staged[hash] = object
	}
}

// capturePaths lists the paths a capture covers: the recorded targets, the
// observed paths and the paths a verified write touched.
func capturePaths(handle CaptureHandle, observed map[string]FileState, writes []captureWrite) []string {
	seen := map[string]bool{}
	paths := make([]string, 0, len(observed)+len(writes))
	add := func(path string) {
		if path == "" || seen[path] {
			return
		}
		seen[path] = true
		paths = append(paths, path)
	}
	for _, path := range handle.Targets {
		add(path)
	}
	for path := range observed {
		add(path)
	}
	for _, write := range writes {
		add(write.Path)
	}
	slices.Sort(paths)
	return paths
}

// captureClasses builds the leaves of the attribution tree.
//
// A path the tool wrote is the tool's. A path that changed afterwards
// without a receipt is a manual change, and a path that already differed
// in the pre-image is unknown: nobody proved who changed it.
func captureClasses(pre, base, twrite, fseen map[string]FileState, writes []captureWrite) map[string]any {
	tool := map[string]captureWrite{}
	for _, write := range writes {
		tool[write.Path] = write
	}
	classes := map[string]any{}
	for path := range twrite {
		switch {
		case tool[path].Path != "":
			classes[path] = Classification{
				Source:     "tool",
				EvidenceID: fmt.Sprintf("%s#%d", tool[path].Path, tool[path].Ordinal),
				Adds:       captureAdds(tool[path]),
				Deletes:    captureDeletes(tool[path]),
			}
		case !sameFileState(fseen[path], pre[path]):
			classes[path] = Classification{Source: "manual"}
		case !sameFileState(pre[path], base[path]):
			classes[path] = Classification{Source: "unknown"}
		}
	}
	return classes
}

// captureAdds lists the paths a write created.
func captureAdds(write captureWrite) []string {
	if write.Old.Type == fileTypeAbsent && write.New.Type != fileTypeAbsent {
		return []string{write.Path}
	}
	return nil
}

// captureDeletes lists the paths a write removed.
func captureDeletes(write captureWrite) []string {
	if write.New.Type == fileTypeAbsent && write.Old.Type != fileTypeAbsent {
		return []string{write.Path}
	}
	return nil
}

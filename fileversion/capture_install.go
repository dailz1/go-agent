package fileversion

import (
	"context"
	"fmt"
	"slices"
)

// The installation of a capture.
//
// The chain H → P → Twrite → visible is installed node by node, and every
// image that is reused is left out: a pre-image that equals the head
// contributes no node, and a verified image that equals the pre-image
// contributes none either.
//
// The shared line head is compared with the head the capture prepared
// from before the chain is installed. A head that moved keeps the capture
// in the pending branch: the chain goes onto the reserved line, the
// pending record pins K and the observation, and the winning line stays
// untouched.

// captureInstall is what the chain of a capture produced.
type captureInstall struct {
	// PreNode is the node of the pre-image P.
	PreNode NodeID

	// ToolNode is the node K of the verified image.
	ToolNode NodeID

	// VisibleNode is the node of the observed image.
	VisibleNode NodeID

	// Line is the line the chain is on.
	Line LineID

	// ToolTree is the tree digest of the tool node.
	ToolTree string

	// VisibleTree is the tree digest of the visible node.
	VisibleTree string

	// Classes are the leaves of the attribution tree.
	Classes map[string]any

	// Facts are the leaves of the tool facts tree.
	Facts map[string]any

	// VerifiedChanged reports that the verified net content changed.
	VerifiedChanged bool

	// ObservedChanged reports that the observed image differs from the
	// verified one.
	ObservedChanged bool
}

// installCapture installs the chain of a capture and writes its record.
func (w *Workspace) installCapture(ctx context.Context, req CapturePostRequest, observed map[string]FileState,
	window ScanWindow, writes []captureWrite) (CaptureResult, error) {
	handle := req.Handle
	paths := capturePaths(handle, observed, writes)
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
	for _, write := range writes {
		verified[write.Path] = write.New
		facts[write.Path] = captureFact{
			Path: write.Path, Ordinal: write.Ordinal, Old: write.Old, New: write.New,
		}
	}
	twrite := captureMerge(pre, verified)
	fseen := captureMerge(pre, observed)
	install := captureInstall{
		Classes:         captureClasses(pre, base, twrite, fseen, writes),
		Facts:           facts,
		VerifiedChanged: len(captureChanged(pre, twrite)) > 0,
		ObservedChanged: len(captureChanged(twrite, fseen)) > 0,
	}
	expected := handle.Head
	if handle.PreImage.Kind == "existing" && handle.PreImage.NodeID != 0 {
		expected = handle.PreImage.NodeID
	}
	moved, err := w.captureHeadMoved(ctx, handle.Line, expected)
	if err != nil {
		return CaptureResult{}, err
	}
	parent, line, newLine := expected, handle.Line, ""
	if moved {
		line, newLine = 0, captureSpareLineName(handle.Operation)
	}
	install.PreNode = parent
	if handle.PreImage.Kind != "existing" {
		changes, err := w.captureDelta(base, pre, false)
		if err != nil {
			return CaptureResult{}, err
		}
		if len(changes) > 0 {
			result, err := w.captureCommit(ctx, captureNodeOp(handle.Operation, "preimage"),
				line, newLine, parent, changes, handle)
			if err != nil {
				return CaptureResult{}, err
			}
			parent, line, newLine = result.ID, result.Line, ""
			install.PreNode = result.ID
		}
	}
	install.ToolNode = parent
	changes, err := w.captureDelta(pre, twrite, false)
	if err != nil {
		return CaptureResult{}, err
	}
	if len(changes) > 0 {
		result, err := w.captureCommit(ctx, captureNodeOp(handle.Operation, "twrite"),
			line, newLine, parent, changes, handle)
		if err != nil {
			return CaptureResult{}, err
		}
		parent, line, newLine = result.ID, result.Line, ""
		install.ToolNode = result.ID
	}
	install.VisibleNode = install.ToolNode
	changes, err = w.captureDelta(twrite, fseen, true)
	if err != nil {
		return CaptureResult{}, err
	}
	if len(changes) > 0 {
		result, err := w.captureCommit(ctx, captureNodeOp(handle.Operation, "visible"),
			line, newLine, parent, changes, handle)
		if err != nil {
			return CaptureResult{}, err
		}
		install.VisibleNode = result.ID
		install.Line = result.Line
	} else {
		install.Line = line
	}
	if install.Line == 0 {
		install.Line = handle.SpareLine
	}
	toolRoot, err := w.nodeRoot(ctx, install.ToolNode)
	if err != nil {
		return CaptureResult{}, err
	}
	visibleRoot, err := w.nodeRoot(ctx, install.VisibleNode)
	if err != nil {
		return CaptureResult{}, err
	}
	install.ToolTree = toolRoot.String()
	install.VisibleTree = visibleRoot.String()
	return w.captureFinish(ctx, req, install, window, moved)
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

// captureHeadMoved reports whether the line head left the node the
// capture prepared from.
func (w *Workspace) captureHeadMoved(ctx context.Context, line LineID, expected NodeID) (bool, error) {
	var head NodeID
	err := w.withProject(ctx, func(idx *index) error {
		state, ok := idx.lines[line]
		if !ok {
			return fmt.Errorf("fileversion: the line %v: %w", line, ErrNotFound)
		}
		head = state.Head
		return nil
	})
	if err != nil {
		return false, err
	}
	return head != expected, nil
}

// captureCommit commits one node of the chain of a capture.
func (w *Workspace) captureCommit(ctx context.Context, op OperationID, line LineID, newLine string,
	parent NodeID, changes []Change, handle CaptureHandle) (NodeResult, error) {
	return w.store.CommitNode(ctx, string(op), NodeRequest{
		Line: line, NewLine: newLine, Parent: parent, Changes: changes,
		Desc: Description{By: ByAuto, Text: handle.Description},
	})
}

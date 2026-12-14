package fileversion

import (
	"context"
	"fmt"
)

// The pending branch of a capture.
//
// A capture whose head moved keeps its own line: the chain goes onto the
// reserved line, the shared line stays untouched, and the pending record
// pins K and the observation. The seat stays with the capture and the
// winning line is left alone.
//
// The chain of the pending branch is a private fork. It holds no copy, no
// thread and no generation, so a cut in the middle of it leaves a fork
// behind and never a public head.

// installPending pins a capture whose head moved.
//
// The chain goes onto the reserved line: the shared line stays untouched,
// the pending record pins K and the observation, and the seat stays with
// the capture.
func (w *Workspace) installPending(ctx context.Context, req CapturePostRequest, install captureInstall,
	base, pre, twrite, fseen map[string]FileState, window ScanWindow) (CaptureResult, error) {
	handle := req.Handle
	// The chain of the pending branch is a private fork: its first node
	// opens the reserved line and the rest hangs on it. The shared line
	// keeps the head it has, and the chain never commits on it.
	parent, line, newLine := handle.Head, LineID(0), captureSpareLineName(handle.Operation)
	preNode, toolNode, visibleNode := parent, parent, parent
	if install.PreTree != handle.BaseTree {
		changes, err := w.captureDelta(base, pre, false)
		if err != nil {
			return CaptureResult{}, err
		}
		result, err := w.captureCommit(ctx, captureNodeOp(handle.Operation, "preimage"),
			0, newLine, parent, changes, handle)
		if err != nil {
			return CaptureResult{}, err
		}
		parent, line, newLine = result.ID, result.Line, ""
		preNode = result.ID
	}
	if install.ToolTree != install.PreTree {
		changes, err := w.captureDelta(pre, twrite, false)
		if err != nil {
			return CaptureResult{}, err
		}
		result, err := w.captureCommit(ctx, captureNodeOp(handle.Operation, "twrite"),
			line, newLine, parent, changes, handle)
		if err != nil {
			return CaptureResult{}, err
		}
		parent, line, newLine = result.ID, result.Line, ""
		toolNode = result.ID
	}
	visibleNode = toolNode
	changes, err := w.captureDelta(twrite, fseen, true)
	if err != nil {
		return CaptureResult{}, err
	}
	if len(changes) > 0 {
		result, err := w.captureCommit(ctx, captureNodeOp(handle.Operation, "visible"),
			line, newLine, parent, changes, handle)
		if err != nil {
			return CaptureResult{}, err
		}
		parent, line, newLine = result.ID, result.Line, ""
		visibleNode = result.ID
	}
	visibleRoot, err := w.nodeRoot(ctx, visibleNode)
	if err != nil {
		return CaptureResult{}, err
	}
	install.VisibleTree = visibleRoot.String()
	return w.capturePending(ctx, handle, install, preNode, toolNode, line, window)
}

// capturePending writes the record that pins a capture whose head moved.
//
// The record fixes K, the observation, the spare line and the save duty.
// No public line, copy, thread or generation changes.
func (w *Workspace) capturePending(ctx context.Context, handle CaptureHandle, install captureInstall,
	preNode, toolNode NodeID, line LineID, window ScanWindow) (CaptureResult, error) {
	classTree := install.VisibleTree
	factsTree := ""
	staged := map[Hash]stagedObject{}
	if len(install.Classes) > 0 {
		tree, objects, err := w.captureTree(install.Classes)
		if err != nil {
			return CaptureResult{}, err
		}
		classTree = tree
		for hash, object := range objects {
			staged[hash] = object
		}
	}
	if len(install.Facts) > 0 {
		tree, objects, err := w.captureTree(install.Facts)
		if err != nil {
			return CaptureResult{}, err
		}
		factsTree = tree
		for hash, object := range objects {
			staged[hash] = object
		}
	}
	observation := Observation{
		BaseTree: handle.PreTree, ResultTree: install.VisibleTree,
		ClassificationTree: classTree, Window: window,
	}
	var saveOp OperationID
	err := w.withProject(ctx, func(idx *index) error {
		obligation, ok := idx.ext.obligations[string(handle.Obligation)]
		if !ok {
			return fmt.Errorf("fileversion: the obligation %q is not open: %w", handle.Obligation, ErrNotFound)
		}
		saveOp = obligation.SaveOp
		return nil
	})
	if err != nil {
		return CaptureResult{}, err
	}
	ask := &BackupLinePendingAsk{
		Project:       w.project,
		Obligation:    handle.Obligation,
		CaptureOp:     handle.Operation,
		Copy:          handle.Copy,
		Head:          handle.Head,
		PreImage:      preNode,
		SpareLine:     line,
		K:             toolNode,
		Observed:      observation,
		ToolFactsTree: factsTree,
		SaveOp:        saveOp,
		PostWindow:    window,
		OwnerKind:     "capture",
	}
	out := &BackupLinePendingOut{AtUTCns: timeNow().UnixNano()}
	err = w.withProject(ctx, func(idx *index) error {
		return w.appendCaptureRecord(captureNodeOp(handle.Operation, "pending"),
			"backup_line_pending", ask, out, staged)
	})
	if err != nil {
		return CaptureResult{}, err
	}
	return CaptureResult{
		Operation: handle.Operation, Node: preNode, Line: line,
		ToolNode: toolNode, Pending: true,
	}, nil
}

// captureCommit commits one node of the chain of a capture.
func (w *Workspace) captureCommit(ctx context.Context, op OperationID, line LineID, newLine string,
	parent NodeID, changes []Change, handle CaptureHandle) (NodeResult, error) {
	return w.store.CommitNode(ctx, string(op), NodeRequest{
		Line: line, NewLine: newLine, Parent: parent, Changes: changes,
		Desc: Description{By: ByAuto, Text: handle.Description},
	})
}

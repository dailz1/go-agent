package fileversion

import (
	"context"
	"fmt"
)

// The applied record of a capture.
//
// A capture that landed advances the shared line and moves the copy to the
// visible image. The applied record is the whole install: it creates the
// nodes of the chain, compares the shared head with the head the capture
// prepared from, advances the line and moves the binding in one frame.
//
// A capture whose head moved keeps its own line and waits in the pending
// branch, and the seat stays with it.

// captureApplied writes the record of a capture that landed.
func (w *Workspace) captureApplied(ctx context.Context, req CapturePostRequest, install captureInstall,
	staged map[Hash]stagedObject, window ScanWindow) (CaptureResult, error) {
	handle := req.Handle
	classTree := install.VisibleTree
	factsTree := ""
	trees := map[Hash]stagedObject{}
	if len(install.Classes) > 0 {
		tree, objects, err := w.captureTree(install.Classes)
		if err != nil {
			return CaptureResult{}, err
		}
		classTree = tree
		for hash, object := range objects {
			trees[hash] = object
		}
	}
	if len(install.Facts) > 0 {
		tree, objects, err := w.captureTree(install.Facts)
		if err != nil {
			return CaptureResult{}, err
		}
		factsTree = tree
		for hash, object := range objects {
			trees[hash] = object
		}
	}
	w.captureMergeStaged(staged, trees)
	observation := Observation{
		BaseTree: handle.PreTree, ResultTree: install.VisibleTree,
		ClassificationTree: classTree, Window: window,
	}
	var result CaptureResult
	err := w.withProject(ctx, func(idx *index) error {
		return w.captureApplyRecord(idx, req, install, observation, factsTree, window, staged, &result)
	})
	if err != nil {
		return CaptureResult{}, err
	}
	return result, nil
}

// captureApplyRecord writes the applied record under the project lock.
//
// The nodes the chain needs are allocated here, in the order of the
// chain, and the record installs them together with the line advance and
// the binding move: the whole install is one frame.
func (w *Workspace) captureApplyRecord(idx *index, req CapturePostRequest, install captureInstall,
	observation Observation, factsTree string, window ScanWindow, staged map[Hash]stagedObject,
	result *CaptureResult) error {
	handle := req.Handle
	copyState, ok := idx.ext.copies[handle.Copy.CopyID]
	if !ok {
		return fmt.Errorf("fileversion: the copy %q is not registered: %w", handle.Copy.CopyID, ErrNotFound)
	}
	line, ok := idx.lines[handle.Line]
	if !ok {
		return fmt.Errorf("fileversion: the line %v: %w", handle.Line, ErrNotFound)
	}
	if line.Head != handle.Head {
		return fmt.Errorf("fileversion: the line head is %v, not %v: %w",
			line.Head, handle.Head, ErrStartConflict)
	}
	generation := copyState.Generation
	preNode, toolNode, visibleNode, newNodes := captureChainNodes(idx, handle, install)
	toolKind, visibleKind := "new", "new"
	if toolNode == preNode {
		toolKind = "existing"
	}
	if visibleNode == toolNode {
		visibleKind = "existing"
	}
	hostRun := handle.HostRunNo
	ask := &AppliedAsk{
		Project:    w.project,
		Obligation: handle.Obligation,
		CaptureOp:  handle.Operation,
		Copy:       handle.Copy,
		Head:       handle.Head,
		PreImage:   preNode,
		ToolImage: NodeImage{
			Kind: toolKind, NodeID: toolNode, Tree: install.ToolTree,
			DescriptionBy: captureAuthor, DescriptionText: handle.Description,
			Role: "tool", HostRunNo: &hostRun,
		},
		K:                toolNode,
		Observed:         observation,
		ToolFactsTree:    factsTree,
		PostWindow:       window,
		ExecutionOutcome: req.Outcome,
		Route:            "normal",
		VisibleImage: NodeImage{
			Kind: visibleKind, NodeID: visibleNode, Tree: install.VisibleTree,
			DescriptionBy: captureAuthor, DescriptionText: handle.Description,
			Role: "visible", HostRunNo: &hostRun, Window: &window,
		},
		BindingEffect: &BindEffect{
			Reason: "capture", CopyID: handle.Copy.CopyID, NewR: w.registration,
			NewGeneration: generation,
			NewV:          VersionRef{LineID: handle.Line, NodeID: visibleNode},
			Thread:        w.thread,
			ExpectedAfter: Expectation{
				CopyID: handle.Copy.CopyID, ExpectedLine: handle.Line,
				ExpectedGeneration: generation, AnchorNode: visibleNode,
			},
		},
	}
	out := &AppliedOut{
		AtUTCns: timeNow().UnixNano(), NewNodes: newNodes,
		Node: visibleNode, Line: handle.Line, Generation: generation,
	}
	if err := w.appendCaptureRecord(captureNodeOp(handle.Operation, "applied"), "applied", ask, out, staged); err != nil {
		return err
	}
	*result = CaptureResult{
		Operation: handle.Operation, Node: visibleNode, Line: handle.Line,
		Generation: generation, ToolNode: toolNode,
	}
	return nil
}

// captureChainNodes allocates the nodes the chain of a capture needs.
//
// An image that is reused contributes no node: a pre-image that equals
// the head is the head, a verified image that equals the pre-image is the
// pre-image, and an observation that equals the verified image is the
// verified image.
func captureChainNodes(idx *index, handle CaptureHandle, install captureInstall) (NodeID, NodeID, NodeID, []NodeID) {
	preNode, toolNode, visibleNode := handle.Head, handle.Head, handle.Head
	newNodes := []NodeID{}
	next := idx.nextNode
	if install.PreTree != handle.BaseTree {
		preNode = next
		newNodes = append(newNodes, next)
		next++
	}
	if install.ToolTree != install.PreTree {
		toolNode = next
		newNodes = append(newNodes, next)
		next++
	} else {
		toolNode = preNode
	}
	if install.VisibleTree != install.ToolTree {
		visibleNode = next
		newNodes = append(newNodes, next)
		next++
	} else {
		visibleNode = toolNode
	}
	return preNode, toolNode, visibleNode, newNodes
}

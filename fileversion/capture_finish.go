package fileversion

import (
	"context"
	"fmt"
)

// The final records of a capture.
//
// A capture that landed advances the shared line and moves the copy to
// the visible image. A capture whose head moved keeps its own line and
// waits in the pending branch, and the seat stays with it.

// captureFinish writes the final record of a capture.
//
// A capture that landed advances the shared line and moves the copy to
// the visible image. A capture whose head moved keeps its own line and
// waits in the pending branch, and the seat stays with it.
func (w *Workspace) captureFinish(ctx context.Context, req CapturePostRequest, install captureInstall,
	window ScanWindow, pending bool) (CaptureResult, error) {
	handle := req.Handle
	classTree := install.VisibleTree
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
	factsTree := ""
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
	if pending {
		return w.capturePending(ctx, handle, install, observation, factsTree, window, staged)
	}
	return w.captureApplied(ctx, req, install, observation, factsTree, window, staged)
}

// captureApplied writes the record of a capture that landed.
func (w *Workspace) captureApplied(ctx context.Context, req CapturePostRequest, install captureInstall,
	observation Observation, factsTree string, window ScanWindow, staged map[Hash]stagedObject) (CaptureResult, error) {
	handle := req.Handle
	var generation uint64
	err := w.withProject(ctx, func(idx *index) error {
		state, ok := idx.ext.copies[handle.Copy.CopyID]
		if !ok {
			return fmt.Errorf("fileversion: the copy %q is not registered: %w", handle.Copy.CopyID, ErrNotFound)
		}
		generation = state.Generation
		return nil
	})
	if err != nil {
		return CaptureResult{}, err
	}
	hostRun := handle.HostRunNo
	ask := &AppliedAsk{
		Project:    w.project,
		Obligation: handle.Obligation,
		CaptureOp:  handle.Operation,
		Copy:       handle.Copy,
		Head:       handle.Head,
		PreImage:   install.PreNode,
		ToolImage: NodeImage{
			Kind: "existing", NodeID: install.ToolNode, Tree: install.ToolTree,
			Role: "tool", HostRunNo: &hostRun,
		},
		K:                install.ToolNode,
		Observed:         observation,
		ToolFactsTree:    factsTree,
		PostWindow:       window,
		ExecutionOutcome: req.Outcome,
		Route:            "normal",
		VisibleImage: NodeImage{
			Kind: "existing", NodeID: install.VisibleNode, Tree: install.VisibleTree,
			DescriptionBy: handle.DescriptionBy, DescriptionText: handle.Description,
			Role: "visible", HostRunNo: &hostRun, Window: &window,
		},
		BindingEffect: &BindEffect{
			Reason: "capture", CopyID: handle.Copy.CopyID, NewR: w.registration,
			NewGeneration: generation,
			NewV:          VersionRef{LineID: install.Line, NodeID: install.VisibleNode},
			Thread:        w.thread,
			ExpectedAfter: Expectation{
				CopyID: handle.Copy.CopyID, ExpectedLine: install.Line,
				ExpectedGeneration: generation, AnchorNode: install.VisibleNode,
			},
		},
	}
	out := &AppliedOut{
		AtUTCns: timeNow().UnixNano(), Node: install.VisibleNode,
		Line: install.Line, Generation: generation,
	}
	err = w.withProject(ctx, func(idx *index) error {
		return w.appendCaptureRecord(captureNodeOp(handle.Operation, "applied"), "applied", ask, out, staged)
	})
	if err != nil {
		return CaptureResult{}, err
	}
	return CaptureResult{
		Operation: handle.Operation, Node: install.VisibleNode, Line: install.Line,
		Generation: generation, ToolNode: install.ToolNode,
	}, nil
}

// capturePending pins a capture whose head moved.
//
// The record fixes K, the observation, the spare line and the save duty.
// No public line, copy, thread or generation changes.
func (w *Workspace) capturePending(ctx context.Context, handle CaptureHandle, install captureInstall,
	observation Observation, factsTree string, window ScanWindow, staged map[Hash]stagedObject) (CaptureResult, error) {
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
		PreImage:      install.PreNode,
		SpareLine:     install.Line,
		K:             install.ToolNode,
		Observed:      observation,
		ToolFactsTree: factsTree,
		SaveOp:        saveOp,
		PostWindow:    window,
		OwnerKind:     "capture",
	}
	out := &BackupLinePendingOut{AtUTCns: timeNow().UnixNano()}
	err = w.withProject(ctx, func(idx *index) error {
		return w.appendCaptureRecord(captureNodeOp(handle.Operation, "pending"), "backup_line_pending", ask, out, staged)
	})
	if err != nil {
		return CaptureResult{}, err
	}
	return CaptureResult{
		Operation: handle.Operation, Node: install.VisibleNode, Line: install.Line,
		ToolNode: install.ToolNode, Pending: true,
	}, nil
}

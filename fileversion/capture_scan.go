package fileversion

import (
	"context"
)

// The two live scans of an unknown write set.
//
// The Pre scan is the pre-image: the stage is seeded from the pinned
// tree and never from a second live copy. The Post scan reads the live
// scope again after the writers stopped, and it is never a diff against
// the staging area: what the write-back installed and what a person
// changed afterwards are two different things, and only the live tree
// tells them apart.

// prepareScan admits a call whose write set is unknown.
//
// The scan is published as a node of its own, so the pre-image is a
// pinned tree and not a promise about the live tree.
func (w *Workspace) prepareScan(ctx context.Context, req CaptureRequest) (CaptureHandle, error) {
	if err := w.checkCapture(ctx, req, 0); err != nil {
		return CaptureHandle{}, err
	}
	result, err := w.FullScan(ctx, req.Seat, ScanRequest{
		Occasion: ScanUnknownPre,
		Base:     req.Base,
		Rules:    req.Scope.Rules,
		Never:    req.Scope.Never,
		Program:  req.Program,
	})
	if err != nil {
		return CaptureHandle{}, err
	}
	baseRoot, err := w.nodeRoot(ctx, req.Base.NodeID)
	if err != nil {
		return CaptureHandle{}, err
	}
	obligation := req.Obligation
	out, err := w.CommitScan(ctx, ScanCommitRequest{
		Seat:         req.Seat,
		Occasion:     ScanUnknownPre,
		ScanOp:       captureNodeOp(req.Operation, "scan"),
		NodeOp:       captureNodeOp(req.Operation, "scannode"),
		Obligation:   &obligation,
		Phase:        "manual",
		Copy:         req.Copy,
		Base:         req.Base,
		ExpectedHead: req.Base.NodeID,
		Generation:   req.Copy.Generation,
		Scope:        req.Scope,
		Result:       result,
	})
	if err != nil {
		return CaptureHandle{}, err
	}
	tree, err := w.nodeRoot(ctx, out.Node)
	if err != nil {
		return CaptureHandle{}, err
	}
	image := NodeImage{
		Kind: "existing", NodeID: out.Node, Parent: req.Base.NodeID, Tree: tree.String(),
		DescriptionBy: req.DescriptionBy, DescriptionText: req.Description, Role: "preImage",
	}
	source := VersionRef{LineID: out.Line, NodeID: out.Node}
	return w.admitCapture(ctx, req, ScanRange{Kind: "scan", ScopeHash: req.Scope.Hash},
		nil, image, baseRoot, out.Node, source)
}

// observeScan reads the live state of an unknown write set.
//
// Every file of the scope is read again. A path that vanished is absent,
// and a path the scope never held is not part of the image.
func (w *Workspace) observeScan(ctx context.Context, req CapturePostRequest, window ScanWindow) (map[string]FileState, ScanWindow, error) {
	handle := req.Handle
	result, err := w.FullScan(ctx, req.Seat, ScanRequest{
		Occasion: ScanUnknownPost,
		Base:     handle.Base,
		Rules:    handle.Scope.Rules,
		Never:    handle.Scope.Never,
		Program:  handle.Program,
	})
	if err != nil {
		return nil, window, err
	}
	states := map[string]FileState{}
	for path, file := range result.Files {
		blob := file.Hash.String()
		states[path] = FileState{Type: fileTypeRegular, Blob: &blob, Size: file.Size, Mode: file.Mode}
	}
	for _, path := range result.Removed {
		states[path] = FileState{Type: fileTypeAbsent}
	}
	return states, result.Window, nil
}

// captureHook is a test seam: it sees the steps of the capture lane.
var captureHook func(step string)

// captureStep names one step of the capture lane to the test seam.
func captureStep(step string) {
	if captureHook != nil {
		captureHook(step)
	}
}

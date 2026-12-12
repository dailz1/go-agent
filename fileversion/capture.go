package fileversion

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// The capture lane.
//
// A capture is the file side of one tool call. It has two halves.
//
// The Pre half admits the call. It checks the guard of the round, the
// policy, the stop capability, the bounds and the physical reservations,
// reads the approved targets alone and pins their pre-image. Under the
// project lock it rechecks the actual copy and the expected line head,
// publishes the objects and the trees and writes the prepared record.
// That sync is the file side admission point: before it the call may not
// run, after it the pre-image and the head are pinned.
//
// The Post half closes the call. It takes the stop proof, reads the live
// state of the recorded targets only, builds the verified image and the
// observed image, and installs the chain H → P → Twrite → visible.
//
// The pre-image is never published as the shared line head. Two copies
// prepare from H independently, and each of them keeps its own pre-image.

// Prepare admits one tool call.
//
// The known-target lane reads the approved targets alone and pins their
// pre-image. The unknown-set lane runs a full scan and pins the scanned
// tree. Both end with the prepared record, and that sync is the file side
// admission point.
func (w *Workspace) Prepare(ctx context.Context, req CaptureRequest) (CaptureHandle, error) {
	if req.UnknownSet {
		return w.prepareScan(ctx, req)
	}
	return w.prepareTargets(ctx, req)
}

// prepareTargets admits a known-target call.
//
// Only the approved targets and the ancestors they need are read: the
// workspace is never enumerated and no sibling is touched. The pre-image
// keeps the differences from the committed base, so a manual change made
// before the call survives the capture.
func (w *Workspace) prepareTargets(ctx context.Context, req CaptureRequest) (CaptureHandle, error) {
	requested, err := captureTargets(req.Targets)
	if err != nil {
		return CaptureHandle{}, err
	}
	approved, err := captureApprovedPaths(req.Rows)
	if err != nil {
		return CaptureHandle{}, err
	}
	if err := checkCaptureTargets(requested, approved); err != nil {
		return CaptureHandle{}, err
	}
	if err := w.checkCapture(ctx, req, len(approved)); err != nil {
		return CaptureHandle{}, err
	}
	reads, err := w.ReadTargets(ctx, TargetRequest{Targets: approved, Base: req.Base, Copy: &req.Copy})
	if err != nil {
		return CaptureHandle{}, err
	}
	baseRoot, err := w.nodeRoot(ctx, req.Base.NodeID)
	if err != nil {
		return CaptureHandle{}, err
	}
	changes := captureChanges(w.path, reads.Reads)
	staged, root, err := w.store.nodeStage(
		NodeRequest{Line: req.Base.LineID, Parent: req.Base.NodeID, Changes: changes},
		nodeState{parentRoot: baseRoot},
	)
	if err != nil {
		return CaptureHandle{}, fmt.Errorf("fileversion: stage the pre-image: %w", err)
	}
	image := NodeImage{
		Kind: "new", Parent: req.Base.NodeID, Tree: root.String(),
		DescriptionBy: req.DescriptionBy, DescriptionText: req.Description,
		Role: "preImage",
	}
	handle, err := w.admitCapture(ctx, req, ScanRange{
		Kind: "targets", PlanSeal: &req.Plan, ScopeHash: req.Scope.Hash, Targets: approved,
	}, staged, image, baseRoot, req.Base.NodeID, req.Base)
	if err != nil {
		w.store.discardStaged(staged)
		return CaptureHandle{}, err
	}
	return handle, nil
}

// admitCapture writes the prepared record and publishes the objects it
// roots in one transaction under the project lock.
//
// The copy, the generation, the obligation and the expected line head are
// checked again here. A head that already moved is refused: the caller
// has to branch explicitly or rebind.
func (w *Workspace) admitCapture(ctx context.Context, req CaptureRequest, scope ScanRange,
	staged map[Hash]stagedObject, image NodeImage, baseRoot Hash, head NodeID, source VersionRef) (CaptureHandle, error) {
	var handle CaptureHandle
	err := w.withProject(ctx, func(idx *index) error {
		if err := w.recheckAdmission(idx, req, head); err != nil {
			return err
		}
		window := req.Window
		ask := &PreparedAsk{
			Project:    w.project,
			Obligation: req.Obligation,
			Copy:       req.Copy,
			Call:       req.Call,
			Range:      scope,
			Window:     window,
			SourceV:    source,
			Head:       head,
			PreImage:   image,
			PreObservation: Observation{
				BaseTree: baseRoot.String(), ResultTree: image.Tree,
				ClassificationTree: image.Tree, Window: window,
			},
			Grant:          req.Grant,
			Stop:           req.Stop,
			Limits:         req.Limits,
			ReservationIDs: req.ReservationIDs,
		}
		out := &PreparedOut{AtUTCns: timeNow().UnixNano(), SpareLine: idx.nextLine}
		if err := w.appendCaptureRecord(req.Operation, "prepared", ask, out, staged); err != nil {
			return err
		}
		handle = CaptureHandle{
			Operation: req.Operation, Obligation: req.Obligation, Copy: req.Copy,
			Line: source.LineID, Head: head,
			Base: req.Base, Scope: req.Scope,
			PreImage: image, PreTree: image.Tree, BaseTree: baseRoot.String(),
			Range:          ask.Range,
			Window:         window,
			Targets:        scope.Targets,
			ScopeHash:      req.Scope.Hash,
			SpareLine:      out.SpareLine,
			Limits:         req.Limits,
			ReservationIDs: req.ReservationIDs,
			Call:           req.Call,
			Grant:          req.Grant,
			UnknownSet:     req.UnknownSet,
			Program:        req.Program,
			HostRunNo:      req.HostRunNo,
			Description:    req.Description,
			DescriptionBy:  req.DescriptionBy,
		}
		return nil
	})
	if err != nil {
		return CaptureHandle{}, err
	}
	return handle, nil
}

// appendCaptureRecord appends one typed capture record and publishes the
// objects it roots with it. The caller holds the project lock.
func (w *Workspace) appendCaptureRecord(op OperationID, kind string, ask RecordAsk, out RecordOut,
	staged map[Hash]stagedObject) error {
	if err := emptyAssignmentArrays(out); err != nil {
		return err
	}
	askBytes, err := encodeCanonical(ask)
	if err != nil {
		return fmt.Errorf("fileversion: encode the %s ask: %w", kind, err)
	}
	outBytes, err := encodeCanonical(out)
	if err != nil {
		return fmt.Errorf("fileversion: encode the %s result: %w", kind, err)
	}
	rec := record{
		Seq: w.store.idx.seq + 1, Fmt: logFormat,
		Op: string(op), Step: kind, Kind: kind, Ask: askBytes, Out: outBytes,
	}
	prepared, err := prepareRecord(rec)
	if err != nil {
		return err
	}
	if len(staged) > 0 {
		_, added, err := w.store.planPublication(staged)
		if err != nil {
			return err
		}
		if err := w.store.admit(added); err != nil {
			return err
		}
	}
	_, err = w.store.commitRecord(prepared, nil, staged)
	return err
}

// captureTargets checks the approved paths and returns them sorted and
// without duplicates.
func captureTargets(targets []string) ([]string, error) {
	paths, err := targetPaths(targets)
	if err != nil {
		return nil, err
	}
	slices.Sort(paths)
	return paths, nil
}

// captureChanges turns the read targets into the deltas of the pre-image.
func captureChanges(root string, reads []TargetRead) []Change {
	changes := make([]Change, 0, len(reads))
	for _, read := range reads {
		if read.Absent {
			changes = append(changes, Change{Path: read.Path, Delete: true})
			continue
		}
		changes = append(changes, Change{
			Path: read.Path,
			Src:  Source{Path: filepath.Join(root, filepath.FromSlash(read.Path))},
			Hash: read.Hash,
			Mode: read.Mode,
		})
	}
	return changes
}

// nodeRoot returns the tree digest of a committed node.
func (w *Workspace) nodeRoot(ctx context.Context, node NodeID) (Hash, error) {
	var root Hash
	err := w.withProject(ctx, func(idx *index) error {
		state := idx.nodes[node]
		if state == nil || state.deleted {
			return fmt.Errorf("fileversion: node %v: %w", node, ErrNotFound)
		}
		root = state.root
		return nil
	})
	if err != nil {
		return root, err
	}
	return root, nil
}

// captureSpareLineName names the line the late conflict reserves.
func captureSpareLineName(op OperationID) string {
	name := "spare-" + strings.ReplaceAll(string(op), ":", "-")
	if len(name) > 64 {
		name = name[:64]
	}
	return name
}

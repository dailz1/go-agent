package fileversion

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
)

// The Post of a capture.
//
// The Post runs after the writers are stopped. It reads the live state of
// the recorded targets only, builds the verified image and the observed
// image and installs them.
//
// Twrite is P overlaid with the verified per-path final states, Fseen is P
// overlaid with the actual scoped observations, and both inherit the paths
// nobody checked. A path the tool wrote and a path somebody else changed
// stay apart: the tool's change list holds only the paths with a verified
// receipt.
//
// If the verified net content changed, K is Twrite and a child of P. If
// only observed changes exist, K is the observed child of P and it is
// labelled manual or unknown, and Twrite stays P. If neither changed, P
// is reused. A write of K followed by a restore of J keeps both.

// CapturePostRequest is the Post of an admitted call.
type CapturePostRequest struct {
	// Seat is the seat the call ran under.
	Seat *Seat

	// Handle is what the Pre admitted.
	Handle CaptureHandle

	// Proof is the whole-operation stop proof. The live state is read
	// only after it arrives.
	Proof StopProof

	// Outcome says how the call ended: completed, toolError, cancelled
	// or unknown.
	Outcome string
}

// CaptureResult is what the Post produced.
type CaptureResult struct {
	// Operation is the capture the result belongs to.
	Operation OperationID

	// Node is the visible node the capture installed.
	Node NodeID

	// Line is the line the capture advanced.
	Line LineID

	// Generation is the generation of the copy after the capture.
	Generation uint64

	// ToolNode is K: the node the verified content landed in.
	ToolNode NodeID

	// Pending reports that the shared line moved and the capture waits
	// in the pending branch.
	Pending bool
}

// captureWrite is one verified write of a capture.
type captureWrite struct {
	// Path is the path the write touched.
	Path string

	// Ordinal is the position of the write in the operation.
	Ordinal uint64

	// Old is the state the write expected.
	Old FileState

	// New is the state the write installed.
	New FileState

	// control says the write was a directory control step: it created the
	// approved ancestor and it never belongs to the file difference of a
	// tool. The receipt of such a write stays durable and verifiable,
	// but the tool wrote no file there.
	control bool
}

// Post closes an admitted call.
//
// The stop proof comes first: the live state is read only after the
// writers are stopped. The proof is written down as the durable stop
// evidence of the operation, and the capture continues from there.
func (w *Workspace) Post(ctx context.Context, req CapturePostRequest) (CaptureResult, error) {
	handle := req.Handle
	if err := checkStopProof(handle, req.Proof); err != nil {
		return CaptureResult{}, err
	}
	if err := w.recordStop(ctx, handle, req.Proof); err != nil {
		return CaptureResult{}, err
	}
	observed, window, err := w.observeCapture(ctx, req)
	if err != nil {
		return CaptureResult{}, err
	}
	writes, err := w.verifiedCapture(ctx, handle)
	if err != nil {
		return CaptureResult{}, err
	}
	return w.installCapture(ctx, req, observed, window, writes)
}

// observeCapture reads the live state the capture covers.
//
// A known-target call reads the window the preparation recorded and
// nothing else. An unknown write set reads the whole scope again: the
// second scan is a live scan, never a diff against the staging area.
func (w *Workspace) observeCapture(ctx context.Context, req CapturePostRequest) (map[string]FileState, ScanWindow, error) {
	handle := req.Handle
	window := captureWindow()
	captureStep("postRead")
	recorded, err := w.captureRecordedRange(ctx, handle)
	if err != nil {
		return nil, window, err
	}
	if recorded.Kind == "scan" {
		return w.observeScan(ctx, req, window)
	}
	reads, err := w.ReadTargets(ctx, TargetRequest{
		Targets: recorded.Targets, Base: handle.Base, Copy: &handle.Copy,
	})
	if err != nil {
		return nil, window, err
	}
	states := map[string]FileState{}
	for _, read := range reads.Reads {
		if read.Absent {
			states[read.Path] = FileState{Type: fileTypeAbsent}
			continue
		}
		blob := read.Hash.String()
		states[read.Path] = FileState{Type: fileTypeRegular, Blob: &blob, Size: read.Size, Mode: read.Mode}
	}
	return states, window, nil
}

// captureRecordedRange returns the range the preparation recorded.
//
// The log is the source of truth: the read set of the Post is the window
// the preparation pinned, not the one the handle carries. A handle that
// names a path outside the window, or a scope that is not the recorded
// one, is refused.
func (w *Workspace) captureRecordedRange(ctx context.Context, handle CaptureHandle) (ScanRange, error) {
	var recorded ScanRange
	err := w.withProject(ctx, func(idx *index) error {
		prepared, ok := idx.preparedAskOf(handle.Operation)
		if !ok {
			return fmt.Errorf("fileversion: the preparation %q is not in the log: %w",
				handle.Operation, ErrNotFound)
		}
		recorded = prepared.Range
		return nil
	})
	if err != nil {
		return recorded, err
	}
	switch recorded.Kind {
	case "targets":
		for _, path := range handle.Targets {
			if !slices.Contains(recorded.Targets, path) {
				return recorded, fmt.Errorf("fileversion: the path %q is not in the recorded window: %w",
					path, ErrInvalid)
			}
		}
	case "scan":
		digest, err := scopeDigest(handle.Scope)
		if err != nil {
			return recorded, err
		}
		if digest != recorded.ScopeHash {
			return recorded, fmt.Errorf("fileversion: the scope is not the recorded one: %w", ErrApprovalStale)
		}
	default:
		return recorded, fmt.Errorf("fileversion: the recorded range %q is not known: %w",
			recorded.Kind, ErrInvalid)
	}
	return recorded, nil
}

// verifiedCapture lists the verified writes of the capture.
//
// Only a verified receipt counts. An intent without a receipt, a refused
// write and an indeterminate write contribute nothing: the tool is never
// credited with an increment nobody proved.
func (w *Workspace) verifiedCapture(ctx context.Context, handle CaptureHandle) ([]captureWrite, error) {
	var writes []captureWrite
	err := w.withProject(ctx, func(idx *index) error {
		owners := map[string]bool{
			string(handle.Operation):                             true,
			string(captureNodeOp(handle.Operation, "writeplan")): true,
		}
		type intentRef struct {
			op      string
			ordinal uint64
		}
		refs := make([]intentRef, 0, len(idx.ext.intents))
		for _, intent := range idx.ext.intents {
			if owners[intent.Op] {
				refs = append(refs, intentRef{op: intent.Op, ordinal: intent.Ordinal})
			}
		}
		slices.SortFunc(refs, func(a, b intentRef) int {
			if a.op != b.op {
				return strings.Compare(a.op, b.op)
			}
			return cmp.Compare(a.ordinal, b.ordinal)
		})
		for _, ref := range refs {
			ask, ok := receiptOf(idx, OperationID(ref.op), ref.ordinal)
			if !ok || ask.Status != writeStatusVerified || ask.NewF == nil {
				continue
			}
			writes = append(writes, captureWrite{
				Path: ask.Path, Ordinal: ref.ordinal, Old: ask.OldF, New: *ask.NewF,
				control: ask.Action == writeActionEnsureParent,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return writes, nil
}

// captureWindow names the window of one live read.
func captureWindow() ScanWindow {
	now := timeNow().UnixNano()
	return ScanWindow{Attempt: 1, StartUTCns: now, EndUTCns: now}
}

// captureNodeOp derives the operation ID of one node of the chain.
func captureNodeOp(op OperationID, stage string) OperationID {
	return OperationID(string(op) + ":" + stage)
}

package fileversion

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// The commit of a scan.
//
// The result of a scan is published under the project lock. The seat, the
// scope, the generation, the base and the line head are checked again
// there: a scan that was taken against another head is a conflict, not a
// version.
//
// A scan that found no difference points at the old node and still writes
// its window and its result. A scan that found a difference publishes the
// immutable objects and the trees first and writes the record after them.

// scanPhases are the capture phases a scan result may belong to.
var scanPhases = []string{"opening", "openingHeld", "roundEnd", "manual", "refusedPre"}

// ScanCommitRequest is one request to publish the result of a full scan.
type ScanCommitRequest struct {
	// Seat is the seat the scan ran under.
	Seat *Seat

	// Occasion names why the scan ran.
	Occasion ScanOccasion

	// ScanOp is the operation identifier of the scan.
	ScanOp OperationID

	// NodeOp is the operation identifier of the node commit, when the
	// scan found a difference.
	NodeOp OperationID

	// Obligation is the duty the scan serves.
	Obligation *ObligationID

	// Phase is the capture phase the scan belongs to.
	Phase string

	// Copy is the copy the scan belongs to.
	Copy CopyState

	// Base is the committed version the scan was compared against.
	Base VersionRef

	// ExpectedHead is the line head the caller expects.
	ExpectedHead NodeID

	// Generation is the copy generation the caller expects.
	Generation uint64

	// Scope is the frozen scope of the operation.
	Scope ScanScope

	// Result is what the scan observed.
	Result ScanResult
}

// CommitScan publishes the result of a full scan.
//
// The seat identity, the scope, the generation, the base and the line head
// are checked under the project lock. A head that moved is a conflict: the
// conflict is recorded and the ordinary admission stops.
//
// A scan with no difference points at the old node and writes its window
// and its result. A scan with a difference publishes the objects and the
// trees first and writes the record after them.
func (w *Workspace) CommitScan(ctx context.Context, req ScanCommitRequest) (ScanResultOut, error) {
	if req.Seat == nil {
		return ScanResultOut{}, fmt.Errorf("fileversion: the scan commit has no seat: %w", ErrInvalid)
	}
	if !req.Occasion.Valid() {
		return ScanResultOut{}, fmt.Errorf("fileversion: unknown scan occasion %q: %w", req.Occasion, ErrInvalid)
	}
	if !req.ScanOp.Valid() {
		return ScanResultOut{}, fmt.Errorf("fileversion: the scan commit has no operation: %w", ErrInvalid)
	}
	if !slices.Contains(scanPhases, req.Phase) {
		return ScanResultOut{}, fmt.Errorf("fileversion: unknown scan phase %q: %w", req.Phase, ErrInvalid)
	}
	if req.Phase == "opening" && req.Obligation == nil {
		return ScanResultOut{}, fmt.Errorf("fileversion: the opening scan has no obligation: %w", ErrInvalid)
	}
	if err := checkScanScope(req); err != nil {
		return ScanResultOut{}, err
	}

	var head NodeID
	var baseTree string
	err := w.withProject(ctx, func(idx *index) error {
		if req.Seat.copyID != req.Copy.CopyID {
			return fmt.Errorf("fileversion: the seat holds another copy: %w", ErrInvalid)
		}
		if req.Seat.identity != w.rootID {
			return fmt.Errorf("fileversion: the seat holds another root: %w", ErrRootChanged)
		}
		state := idx.ext.copies[req.Copy.CopyID]
		if state == nil {
			return fmt.Errorf("fileversion: copy %q is not registered: %w", req.Copy.CopyID, ErrInvalid)
		}
		if state.Registration.RegistrationID != w.registration.RegistrationID {
			return fmt.Errorf("fileversion: copy %q belongs to another root: %w", req.Copy.CopyID, ErrRootChanged)
		}
		if state.Generation != req.Generation {
			return fmt.Errorf("fileversion: the generation of copy %q changed: %w", req.Copy.CopyID, ErrGenerationChanged)
		}
		if !idx.alive(req.Base.NodeID) {
			return fmt.Errorf("fileversion: node %v: %w", req.Base.NodeID, ErrNotFound)
		}
		baseTree = idx.nodes[req.Base.NodeID].root.String()
		head = idx.lines[req.Base.LineID].Head
		return nil
	})
	if err != nil {
		return ScanResultOut{}, err
	}
	if head != req.Base.NodeID {
		return ScanResultOut{}, w.writeHeadConflict(ctx, req, baseTree, head)
	}
	if req.ExpectedHead != 0 && req.ExpectedHead != head {
		return ScanResultOut{}, fmt.Errorf("fileversion: the line head is %v, not %v: %w", head, req.ExpectedHead, ErrStartConflict)
	}

	changes := w.scanChanges(req)
	node := req.Base.NodeID
	tree := baseTree
	if len(changes) > 0 {
		if !req.NodeOp.Valid() || req.NodeOp == req.ScanOp {
			return ScanResultOut{}, fmt.Errorf("fileversion: the scan commit has no node operation: %w", ErrInvalid)
		}
		// The objects and the trees are published first; the record of the
		// scan is written after them.
		result, err := w.store.CommitNode(ctx, string(req.NodeOp), NodeRequest{
			Line:    req.Base.LineID,
			Parent:  req.Base.NodeID,
			Changes: changes,
		})
		if err != nil {
			return ScanResultOut{}, fmt.Errorf("fileversion: commit the scan: %w", err)
		}
		node = result.ID
		tree, err = w.nodeTree(ctx, node)
		if err != nil {
			return ScanResultOut{}, err
		}
	}

	image := &NodeImage{
		Kind:   "existing",
		NodeID: node,
		Parent: req.Base.NodeID,
		Tree:   tree,
	}
	if req.Result.Program != nil {
		image.LastPairedProgramTree = req.Result.Program.Tree
	}
	ask := &ScanResultAsk{
		Project:      w.project,
		Obligation:   req.Obligation,
		ScanOp:       req.ScanOp,
		ScanTry:      req.Result.Window.Attempt,
		Copy:         req.Copy,
		Phase:        req.Phase,
		BaseV:        req.Base,
		ExpectedHead: req.ExpectedHead,
		Status:       "ok",
		Image:        image,
		// The scan attributes nothing yet: the classification tree is the
		// result tree until the capture lane replaces it.
		Observation: &Observation{
			BaseTree:           baseTree,
			ResultTree:         tree,
			ClassificationTree: tree,
			Window:             req.Result.Window,
		},
		AttemptWindows: req.Result.Attempts,
	}
	out := &ScanResultOut{Node: node, Line: req.Base.LineID, Window: req.Result.Window}
	if _, _, err := w.store.AppendOperation(ctx, string(req.ScanOp), ask, out); err != nil {
		return ScanResultOut{}, fmt.Errorf("fileversion: write the scan result: %w", err)
	}
	return *out, nil
}

// checkScanScope checks that the scope of the commit is the scope the scan
// ran under.
func checkScanScope(req ScanCommitRequest) error {
	digest, err := scopeDigest(req.Scope)
	if err != nil {
		return err
	}
	if digest != req.Scope.Hash {
		return fmt.Errorf("fileversion: the scan scope changed: %w", ErrInvalid)
	}
	if req.Result.Scope.Hash != "" && req.Result.Scope.Hash != req.Scope.Hash {
		return fmt.Errorf("fileversion: the scan scope is not the scope of the result: %w", ErrInvalid)
	}
	return nil
}

// scanChanges turns the difference the scan found into the changes of a
// node request.
func (w *Workspace) scanChanges(req ScanCommitRequest) []Change {
	var changes []Change
	for _, path := range req.Result.Added {
		changes = append(changes, w.scanChange(req, path))
	}
	for _, path := range req.Result.Modified {
		changes = append(changes, w.scanChange(req, path))
	}
	for _, path := range req.Result.Removed {
		changes = append(changes, Change{Path: path, Delete: true})
	}
	slices.SortFunc(changes, func(a, b Change) int {
		return strings.Compare(a.Path, b.Path)
	})
	return changes
}

// scanChange is the change of one path the scan found.
func (w *Workspace) scanChange(req ScanCommitRequest, path string) Change {
	file := req.Result.Files[path]
	return Change{
		Path: path,
		Src:  Source{Path: filepath.Join(w.path, filepath.FromSlash(path))},
		Hash: file.Hash,
		Mode: file.Mode,
	}
}

// nodeTree reads the tree of a committed node under the project lock.
func (w *Workspace) nodeTree(ctx context.Context, node NodeID) (string, error) {
	var tree string
	err := w.withProject(ctx, func(idx *index) error {
		state := idx.nodes[node]
		if state == nil || state.deleted {
			return fmt.Errorf("fileversion: node %v: %w", node, ErrNotFound)
		}
		tree = state.root.String()
		return nil
	})
	return tree, err
}

// writeHeadConflict records the conflict of a scan whose line head moved
// and closes the ordinary admission.
//
// The record keeps the stable part: the committed base stays pinned as the
// image the conflict holds.
func (w *Workspace) writeHeadConflict(ctx context.Context, req ScanCommitRequest, baseTree string, head NodeID) error {
	if req.Obligation == nil {
		return fmt.Errorf("fileversion: the head conflict has no obligation: %w", ErrInvalid)
	}
	ask := &HeadConflictAsk{
		Project:       w.project,
		Obligation:    *req.Obligation,
		ConflictID:    "conflict-" + string(req.ScanOp),
		Copy:          req.Copy,
		OriginalV:     req.Base,
		ObservedHead:  head,
		ScanOp:        req.ScanOp,
		RetainedImage: &NodeImage{Kind: "existing", NodeID: req.Base.NodeID, Tree: baseTree},
	}
	out := &HeadConflictOut{}
	if _, _, err := w.store.AppendOperation(ctx, string(req.ScanOp), ask, out); err != nil {
		return fmt.Errorf("fileversion: write the head conflict: %w", err)
	}
	return fmt.Errorf("fileversion: the line head moved to %v: %w", head, ErrStartConflict)
}

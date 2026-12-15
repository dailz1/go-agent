package fileversion

// The savepoint of a managed run.
//
// The savepoint is the frame that closes a duty. It installs the paired
// nodes of the round, advances the ordinary binding, clears the dirty
// versions that match and closes the duty, all in one frame under the
// project lock.
//
// The frame checks the facts of the completion before it writes anything:
// the duty, the save operation the duty owed, the owner that holds it,
// the copy state the run left behind, the program receipts of a dirty
// program and the head the run installs on. A stale completion releases
// nothing.
//
// The retry of a matched savepoint returns the original receipt: it
// installs nothing and clears no newer dirty version.

import (
	"context"
	"fmt"
	"slices"
)

// The reasons a duty may finish with.
const (
	// FinishSaved is the reason of a duty whose round was saved: the
	// run was joined, the opening was completed, the writers stopped
	// and the independent end-of-round scan settled the round.
	FinishSaved = "saved"

	// FinishSetupNotEstablished is the reason of a duty that reached no
	// run: the setup failed before the invocation entered the session.
	FinishSetupNotEstablished = "setupNotEstablished"

	// FinishCancelledReadOnlyResume is the reason of a duty whose
	// read-only resume was cancelled: the thread answered with a
	// snapshot and nothing of it was executed.
	FinishCancelledReadOnlyResume = "cancelledReadOnlyResume"

	// FinishExplicitDisposition is the reason of a duty whose retained
	// state was authorized explicitly. The frame holds that state and
	// never releases an unsafe live writer onto a reusable root.
	FinishExplicitDisposition = "explicitDisposition"

	// FinishSwitched is the reason of a duty whose round switched the
	// copy: the switch commit is the file side of the round, it bound the
	// copy and the thread at the new generation, and no end scan and no
	// savepoint follow it. The duty was established and its run joined.
	FinishSwitched = "switched"
)

// Savepoint is the request that finishes one duty with a saved savepoint.
//
// The request names the facts the frame checks and the nodes the frame
// installs: the round-start node and the round-end node are the pair, and
// the end node must descend from the round-start node. A head another
// holder advanced is not in the run's own chain, and the frame refuses
// it instead of overwriting it.
type Savepoint struct {
	// Operation is the host-issued operation ID of the frame.
	Operation OperationID

	// Obligation names the duty the frame closes.
	Obligation ObligationID

	// Owner is the holder of the seat that closes the duty.
	Owner Owner

	// LastC is the copy state the run left behind.
	LastC CopyState

	// SaveOp is the operation ID of the save the duty owed.
	SaveOp OperationID

	// Opening is the reference to the committed opening of the duty.
	Opening *RecordRef

	// OpeningNode is the node the round-start scan committed.
	OpeningNode NodeID

	// BaseNode is the node the end-of-round scan was taken against.
	BaseNode NodeID

	// Node is the node the frame installs: the round-end node.
	Node NodeID

	// Line is the line the nodes belong to.
	Line LineID

	// Window is the window of the end-of-round scan.
	Window ScanWindow

	// Program are the receipts of the program components the round
	// paired. A receipt of a dirty program must match a dirty version of
	// the duty.
	Program []ProgramReceipt

	// Cleared are the dirty versions the frame clears. Every one of them
	// must be dirty in the duty, and no other version is cleared.
	Cleared []uint64

	// Session is the session record that confirms the round.
	Session *SessionRef

	// Disposition names the authorized retained state of an explicit
	// disposition.
	Disposition string

	// Binding advances the ordinary binding to the installed node. An
	// ordinary save preserves the generation.
	Binding *BindEffect

	// Generation is the generation the copy keeps.
	Generation uint64

	// Redirect completes the redirect that froze the duty. A frozen duty
	// closes only with it; an unfrozen duty carries none.
	Redirect *RedirectCompletion
}

// SavepointOutcome is what the savepoint frame committed.
type SavepointOutcome struct {
	// Saved reports that the frame committed the savepoint.
	Saved bool

	// Node is the node the frame installed.
	Node NodeID

	// Line is the line the node belongs to.
	Line LineID

	// Generation is the generation the copy keeps.
	Generation uint64
}

// Savepoint finishes one duty with a saved savepoint.
//
// The frame checks the duty, the save operation the duty owed, the owner
// that holds it, the copy state the run left behind, the program receipts
// of a dirty program and the head under the project lock. Only then does
// it write the obligation_finish record: a stale completion releases
// nothing.
//
// The retry of a matched savepoint returns the original receipt. It
// installs nothing and clears no newer dirty version.
func (w *Workspace) Savepoint(ctx context.Context, req Savepoint) (SavepointOutcome, error) {
	if !req.Operation.Valid() {
		return SavepointOutcome{}, fmt.Errorf("fileversion: the savepoint names no operation: %w", ErrInvalid)
	}
	if req.Obligation == "" {
		return SavepointOutcome{}, fmt.Errorf("fileversion: the savepoint names no duty: %w", ErrInvalid)
	}
	var outcome SavepointOutcome
	err := w.withProject(ctx, func(idx *index) error {
		ask := &ObligationFinishAsk{
			Project:          w.project,
			Obligation:       req.Obligation,
			Owner:            req.Owner,
			LastC:            req.LastC,
			SaveOp:           req.SaveOp,
			Reason:           FinishSaved,
			OpeningRef:       req.Opening,
			EndObservation:   savepointObservation(idx, req),
			PairedImage:      savepointPairedImage(idx, req),
			ProgramReceipts:  req.Program,
			ClearedVersions:  req.Cleared,
			SessionProof:     req.Session,
			DispositionID:    req.Disposition,
			BindingEffect:    req.Binding,
			RedirectComplete: redirectCompleteOf(req.Redirect),
		}
		askBytes, err := encodeCanonical(ask)
		if err != nil {
			return fmt.Errorf("fileversion: encode the savepoint ask: %w", err)
		}
		// The retry of a matched savepoint returns the original receipt:
		// it installs nothing and clears no newer dirty version.
		prior, err := idx.lookupReceipt(string(req.Operation), "obligation_finish", "obligation_finish", askBytes)
		if err != nil {
			return err
		}
		if prior.seq != 0 {
			var finish ObligationFinishOut
			if err := DecodeOut(prior.out, &finish); err != nil {
				return err
			}
			outcome = SavepointOutcome{
				Saved:      true,
				Node:       finish.Node,
				Line:       finish.Line,
				Generation: finish.Generation,
			}
			return nil
		}
		if err := checkSavepoint(idx, req); err != nil {
			return err
		}
		// The receipts of the frame name the trees of the programs the
		// round paired, and a tree that is not a published object is no
		// tree at all: such a receipt clears no dirty version.
		if err := w.checkProgramTreesPublished(req.Program); err != nil {
			return err
		}
		result := &ObligationFinishOut{
			AtUTCns:    timeNow().UnixNano(),
			Node:       req.Node,
			Line:       req.Line,
			Generation: req.Generation,
		}
		committed, _, err := w.appendRunRecord(req.Operation, "obligation_finish", ask, result)
		if err != nil {
			return err
		}
		finish, ok := committed.(*ObligationFinishOut)
		if !ok {
			return fmt.Errorf("fileversion: the savepoint committed %T", committed)
		}
		outcome = SavepointOutcome{
			Saved:      true,
			Node:       finish.Node,
			Line:       finish.Line,
			Generation: finish.Generation,
		}
		return nil
	})
	if err != nil {
		return SavepointOutcome{}, err
	}
	return outcome, nil
}

// checkSavepoint checks the facts of one completion.
//
// The duty must be open, established and joined, the owner must be the
// one that holds it, the save operation must be the one the duty owed,
// the copy must be the one the run left behind, the program receipts must
// match the dirty state of the duty and the head must be inside the run's
// own chain.
func checkSavepoint(idx *index, req Savepoint) error {
	obligation, ok := idx.ext.obligations[string(req.Obligation)]
	if !ok {
		return fmt.Errorf("fileversion: the duty %q is not open: %w", req.Obligation, ErrNotFound)
	}
	if !obligation.Established {
		return fmt.Errorf("fileversion: the duty %q has no established run: %w", req.Obligation, ErrInvalid)
	}
	if !obligation.Exited {
		return fmt.Errorf("fileversion: the duty %q has no joined run: %w", req.Obligation, ErrInvalid)
	}
	if obligation.Owner != req.Owner {
		return fmt.Errorf("fileversion: the duty %q belongs to the holder %q at the epoch %d: %w",
			req.Obligation, obligation.Owner.HolderID, obligation.Owner.ClaimEpoch, ErrInvalid)
	}
	if obligation.SaveOp != req.SaveOp {
		return fmt.Errorf("fileversion: the duty %q owed the save %q: %w",
			req.Obligation, obligation.SaveOp, ErrInvalid)
	}
	state, ok := idx.ext.copies[req.LastC.CopyID]
	if !ok {
		return fmt.Errorf("fileversion: the copy %q is not registered: %w", req.LastC.CopyID, ErrNotFound)
	}
	if state.Generation != req.LastC.Generation {
		return fmt.Errorf("fileversion: the copy %q is at generation %d: %w",
			req.LastC.CopyID, state.Generation, ErrGenerationChanged)
	}
	for _, receipt := range req.Program {
		if receipt.Outcome != "complete" {
			return fmt.Errorf("fileversion: the program receipt of %q is %q: %w",
				receipt.Credential.CredentialID, receipt.Outcome, ErrInvalid)
		}
		if receipt.Credential.Copy.CopyID != req.LastC.CopyID {
			return fmt.Errorf("fileversion: the program receipt of %q belongs to another copy: %w",
				receipt.Credential.CredentialID, ErrInvalid)
		}
		// A receipt of an older generation belongs to a duty that already
		// moved: it never commits and it never clears a dirty version.
		if receipt.Credential.Copy.Generation != state.Generation {
			return fmt.Errorf("fileversion: the program receipt of %q names the generation %d, not %d: %w",
				receipt.Credential.CredentialID, receipt.Credential.Copy.Generation,
				state.Generation, ErrInvalid)
		}
		if !obligation.Dirty[receipt.ActualDirtyVersion] {
			return fmt.Errorf("fileversion: the version %d of the program is not dirty: %w",
				receipt.ActualDirtyVersion, ErrInvalid)
		}
	}
	if err := checkSavepointReceipts(idx, req); err != nil {
		return err
	}
	if req.OpeningNode != 0 {
		line, ok := idx.lines[obligation.Version.LineID]
		if !ok {
			return fmt.Errorf("fileversion: the line %v of the duty does not exist: %w",
				obligation.Version.LineID, ErrNotFound)
		}
		if !descendsFrom(idx, line.Head, req.OpeningNode) {
			return fmt.Errorf("fileversion: the head %v of the line %v is not the chain of the opening %v: %w",
				line.Head, line.ID, req.OpeningNode, ErrLineAdvanced)
		}
		if line.Head != req.Node {
			return fmt.Errorf("fileversion: the head %v of the line %v moved past the node %v: %w",
				line.Head, line.ID, req.Node, ErrLineAdvanced)
		}
	}
	return checkSavepointBinding(idx, req)
}

// checkSavepointReceipts checks the program receipts of one savepoint.
//
// Every receipt must name the complete tree of a program of the copy, and
// the dirty versions the receipts carry must be exactly the versions the
// frame clears. A receipt of version 12 never clears version 13, and a
// version no receipt covers is never cleared.
func checkSavepointReceipts(idx *index, req Savepoint) error {
	covered := make(map[uint64]bool, len(req.Program))
	for _, receipt := range req.Program {
		if receipt.FilesTree == "" || receipt.ActualHash == "" {
			return fmt.Errorf("fileversion: the program receipt of %q names no complete program tree: %w",
				receipt.Credential.CredentialID, ErrInvalid)
		}
		if receipt.FilesTree != receipt.ActualHash {
			return fmt.Errorf("fileversion: the program receipt of %q names the tree %q and the hash %q: %w",
				receipt.Credential.CredentialID, receipt.FilesTree, receipt.ActualHash, ErrInvalid)
		}
		if _, ok := idx.ext.programs[receipt.ActualInstanceID]; !ok {
			return fmt.Errorf("fileversion: the program receipt of %q names the instance %q, which is not attached: %w",
				receipt.Credential.CredentialID, receipt.ActualInstanceID, ErrInvalid)
		}
		covered[receipt.ActualDirtyVersion] = true
	}
	for _, version := range req.Cleared {
		if !covered[version] {
			return fmt.Errorf("fileversion: the frame clears the version %d, no receipt covers it: %w",
				version, ErrInvalid)
		}
	}
	for version := range covered {
		if !slices.Contains(req.Cleared, version) {
			return fmt.Errorf("fileversion: the receipt of the version %d is not cleared: %w",
				version, ErrInvalid)
		}
	}
	return nil
}

// checkSavepointBinding checks the binding the frame advances.
//
// An ordinary save preserves the generation: the frame moves the copy to
// the installed node and never grows the generation behind it.
func checkSavepointBinding(idx *index, req Savepoint) error {
	if req.Binding == nil {
		return nil
	}
	effect := req.Binding
	state, ok := idx.ext.copies[effect.CopyID]
	if !ok {
		return fmt.Errorf("fileversion: the copy %q is not registered: %w", effect.CopyID, ErrNotFound)
	}
	if effect.NewGeneration != state.Generation {
		return fmt.Errorf("fileversion: the generation %d does not follow %d: %w",
			effect.NewGeneration, state.Generation, ErrInvalid)
	}
	if effect.NewV.NodeID != 0 && !idx.alive(effect.NewV.NodeID) {
		return fmt.Errorf("fileversion: node %v: %w", effect.NewV.NodeID, ErrNotFound)
	}
	if effect.NewV.LineID != 0 && state.Line != effect.NewV.LineID {
		return fmt.Errorf("fileversion: the copy %q is on the line %v: %w",
			effect.CopyID, state.Line, ErrInvalid)
	}
	return nil
}

// descendsFrom reports whether one node is another node or descends from
// it.
//
// The chain of a node is the chain of its parent: a head inside the chain
// of the opening belongs to the run, and a head outside it was advanced
// by somebody else.
func descendsFrom(idx *index, node, ancestor NodeID) bool {
	for node != 0 {
		if node == ancestor {
			return true
		}
		state := idx.nodes[node]
		if state == nil {
			return false
		}
		node = state.Parent
	}
	return false
}

// savepointObservation builds the observation of the end-of-round scan.
//
// The frame reads the trees of the nodes it names: the tree the scan was
// taken against and the tree the round ended with.
func savepointObservation(idx *index, req Savepoint) *Observation {
	return &Observation{
		BaseTree:           nodeTreeOf(idx, req.BaseNode),
		ResultTree:         nodeTreeOf(idx, req.Node),
		ClassificationTree: nodeTreeOf(idx, req.Node),
		Window:             req.Window,
	}
}

// savepointPairedImage builds the image of the round-start node.
//
// The frame reads the tree of the node it pairs with the installed node:
// the pair is the round-start node and the round-end node.
func savepointPairedImage(idx *index, req Savepoint) *NodeImage {
	if req.OpeningNode == 0 {
		return nil
	}
	image := &NodeImage{Kind: "existing", NodeID: req.OpeningNode}
	if state := idx.nodes[req.OpeningNode]; state != nil {
		image.Parent = state.Parent
	}
	image.Tree = nodeTreeOf(idx, req.OpeningNode)
	return image
}

// nodeTreeOf returns the tree of one node under the project lock.
func nodeTreeOf(idx *index, node NodeID) string {
	if node == 0 {
		return ""
	}
	state := idx.nodes[node]
	if state == nil {
		return ""
	}
	return state.root.String()
}

// LineHead returns the head of one line.
//
// The head is the state the line shows: a scan that is taken against it
// compares the live tree with the last committed state.
func (w *Workspace) LineHead(ctx context.Context, line LineID) (NodeID, error) {
	var head NodeID
	err := w.withProject(ctx, func(idx *index) error {
		info, ok := idx.lines[line]
		if !ok {
			return fmt.Errorf("fileversion: the line %v does not exist: %w", line, ErrNotFound)
		}
		head = info.Head
		return nil
	})
	if err != nil {
		return 0, err
	}
	return head, nil
}

// RunChainHead returns the node the run's own chain produced.
//
// The chain is the opening the duty published, advanced by the captures
// the run itself applied. A line head that another holder advanced is
// outside the chain: a scan taken against it would read somebody else's
// work as the round's own.
func (w *Workspace) RunChainHead(ctx context.Context, obligationID ObligationID, opening NodeID) (NodeID, error) {
	var head NodeID
	err := w.withProject(ctx, func(idx *index) error {
		obligation, ok := idx.ext.obligations[string(obligationID)]
		if !ok {
			return fmt.Errorf("fileversion: the duty %q is not open: %w", obligationID, ErrNotFound)
		}
		state, ok := idx.ext.copies[obligation.Copy.CopyID]
		if !ok {
			return fmt.Errorf("fileversion: the copy %q is not registered: %w", obligation.Copy.CopyID, ErrNotFound)
		}
		head = opening
		if state.Node != opening && descendsFrom(idx, state.Node, opening) {
			head = state.Node
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return head, nil
}

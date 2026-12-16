package fileversion

import (
	"context"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"
)

// The late conflict of a capture.
//
// A capture that prepared from a line head another copy advanced afterwards
// keeps its own line. The pending record pins the exact captured K, the full
// scoped observation, the facts and the save duty, and it changes no public
// line, copy, thread, generation or dirty owner.
//
// The fork boundary scan is a new and separate full scan of the scope. It
// runs after K was pinned and it is compared against that K, so a retry
// repeats the scan and nothing else: the tool never runs again and K is
// never rebuilt from today's workspace.
//
// The late fork lands in one applied frame. The spare line, the pinned
// after-image, the final binding, the generation, every uncleared dirty
// version, the revocation of the old credentials and the save duty of the
// new generation move together, and the line that won stays untouched.

// pendingFork is the folded state of the pending branch of one capture.
//
// The branch holds the exact captured K, the full scoped observation, the
// facts and the save duty. None of it is public: the line it reserves holds
// no copy, no thread and no generation.
type pendingFork struct {
	// Obligation is the duty the capture serves.
	Obligation ObligationID

	// CaptureOp is the capture that pinned the branch.
	CaptureOp OperationID

	// Copy is the copy the capture prepared on.
	Copy CopyState

	// Head is the line head the capture prepared from.
	Head NodeID

	// PreImage is the pre-image the capture pinned.
	PreImage NodeID

	// SpareLine is the line the branch reserves.
	SpareLine LineID

	// K is the exact captured after-image.
	K NodeID

	// Observed is the full scoped observation of the capture.
	Observed Observation

	// FactsTree is the tree of the facts of the tool.
	FactsTree string

	// SaveOp is the save operation the duty owes.
	SaveOp OperationID

	// PostWindow is the window the observation was taken in.
	PostWindow ScanWindow
}

// pendingForkOf returns the pending branch a capture operation pinned.
//
// The newest record wins: a capture that was retried after a crash keeps the
// branch it pinned last.
func (idx *index) pendingForkOf(op OperationID) (pendingFork, bool) {
	var found pendingFork
	var seq uint64
	seen := false
	for key, r := range idx.receipts {
		if key.step != "backup_line_pending" {
			continue
		}
		var ask BackupLinePendingAsk
		if err := decodeCanonicalShape(r.ask, &ask); err != nil {
			continue
		}
		if ask.CaptureOp != op {
			continue
		}
		if seen && r.seq <= seq {
			continue
		}
		seq, seen = r.seq, true
		found = pendingFork{
			Obligation: ask.Obligation,
			CaptureOp:  ask.CaptureOp,
			Copy:       ask.Copy,
			Head:       ask.Head,
			PreImage:   ask.PreImage,
			SpareLine:  ask.SpareLine,
			K:          ask.K,
			Observed:   ask.Observed,
			FactsTree:  ask.ToolFactsTree,
			SaveOp:     ask.SaveOp,
			PostWindow: ask.PostWindow,
		}
	}
	return found, seen
}

// ForkBoundaryRequest is one request for the boundary scan of a fork.
type ForkBoundaryRequest struct {
	// Seat is the seat the capture holds.
	Seat *Seat

	// CaptureOp is the capture whose pending branch is scanned.
	CaptureOp OperationID

	// Copy is the copy the capture runs on.
	Copy CopyState

	// Scope is the frozen scope of the operation.
	Scope ScanScope

	// Program is the resident program the capture belongs to.
	Program *ProgramComponent
}

// forkBoundary is what the boundary scan observed.
type forkBoundary struct {
	// pending is the branch the scan belongs to.
	pending pendingFork

	// kTree is the tree of the pinned after-image.
	kTree string

	// base holds the states of the pinned after-image.
	base map[string]FileState

	// states holds the states the scan observed.
	states map[string]FileState

	// changes are the deltas between the pinned after-image and the
	// observed tree.
	changes []Change

	// window is the window of the attempt that settled.
	window ScanWindow
}

// ForkBoundary runs the boundary scan of a pending fork.
//
// The scan is a new and separate full scan of the scope, taken after the
// pinned K was recorded and compared against that K. A scan that fails
// publishes nothing: the pinned after-image, the observation and the save
// duty stay where they are, and the caller may run the scan again.
func (w *Workspace) ForkBoundary(ctx context.Context, req ForkBoundaryRequest) (ForkBoundaryResult, error) {
	boundary, err := w.forkBoundary(ctx, req)
	if err != nil {
		return ForkBoundaryResult{}, err
	}
	return ForkBoundaryResult{
		Line:        boundary.pending.SpareLine,
		K:           boundary.pending.K,
		Observation: boundary.observation(),
		Window:      boundary.window,
	}, nil
}

// ForkBoundaryResult is what the boundary scan observed.
type ForkBoundaryResult struct {
	// Line is the spare line the branch reserves.
	Line LineID

	// K is the pinned after-image the scan was taken against.
	K NodeID

	// Observation is the observation of the boundary scan.
	Observation Observation

	// Window is the window of the attempt that settled.
	Window ScanWindow
}

// forkBoundary reads the pinned branch and scans the boundary of it.
//
// The scan is compared against the pinned K and never against today's
// workspace: the pinned after-image is the base of the comparison, and a
// failure of the scan leaves it exactly where it is.
func (w *Workspace) forkBoundary(ctx context.Context, req ForkBoundaryRequest) (forkBoundary, error) {
	var pending pendingFork
	err := w.withProject(ctx, func(idx *index) error {
		found, ok := idx.pendingForkOf(req.CaptureOp)
		if !ok {
			return fmt.Errorf("fileversion: the capture %q has no pending branch: %w",
				req.CaptureOp, ErrNotFound)
		}
		pending = found
		return nil
	})
	if err != nil {
		return forkBoundary{}, err
	}
	if req.Seat == nil {
		return forkBoundary{}, fmt.Errorf("fileversion: the boundary scan has no seat: %w", ErrInvalid)
	}
	if req.Seat.CopyID() != req.Copy.CopyID {
		return forkBoundary{}, fmt.Errorf("fileversion: the seat holds the copy %q, not %q: %w",
			req.Seat.CopyID(), req.Copy.CopyID, ErrInvalid)
	}
	result, err := w.FullScan(ctx, req.Seat, ScanRequest{
		Occasion: ScanPreFork,
		Base:     VersionRef{LineID: pending.SpareLine, NodeID: pending.K},
		Rules:    req.Scope.Rules,
		Never:    req.Scope.Never,
		Program:  req.Program,
	})
	if err != nil {
		return forkBoundary{}, err
	}
	states := map[string]FileState{}
	for path, file := range result.Files {
		blob := file.Hash.String()
		states[path] = FileState{Type: fileTypeRegular, Blob: &blob, Size: file.Size, Mode: file.Mode}
	}
	for _, path := range result.Removed {
		states[path] = FileState{Type: fileTypeAbsent}
	}
	tree, err := w.nodeRoot(ctx, pending.K)
	if err != nil {
		return forkBoundary{}, err
	}
	paths := make([]string, 0, len(states))
	for path := range states {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	base, err := w.captureStates(tree.String(), paths)
	if err != nil {
		return forkBoundary{}, err
	}
	changes, err := w.captureDelta(base, states, true)
	if err != nil {
		return forkBoundary{}, err
	}
	return forkBoundary{
		pending: pending, kTree: tree.String(), base: base, states: states,
		changes: changes, window: result.Window,
	}, nil
}

// observation returns the observation of the boundary scan.
//
// The result tree is the tree of the pinned after-image: the scan publishes
// nothing, and the frame that installs the boundary child names its tree.
func (b forkBoundary) observation() Observation {
	return Observation{
		BaseTree: b.kTree, ResultTree: b.kTree,
		ClassificationTree: b.kTree, Window: b.window,
	}
}

// ForkReplacement is the replacement of the save duty of one program.
//
// The instance and the engineering project do not change: the fork moves the
// duty of a program to the new generation, and the program itself stays the
// program it was.
type ForkReplacement struct {
	// Program is the instance and the engineering project the duty belongs
	// to.
	Program Program

	// SaveOp is the save operation of the new generation.
	SaveOp OperationID

	// Credential is the credential of the new generation. The frame binds
	// it; the holder hands it out after the frame is durable.
	Credential ProgramCredential
}

// LateForkRequest is one request to publish the branch of a late conflict.
type LateForkRequest struct {
	// Seat is the seat the capture holds.
	Seat *Seat

	// CaptureOp is the capture whose pending branch is published.
	CaptureOp OperationID

	// Copy is the copy the capture runs on.
	Copy CopyState

	// Scope is the frozen scope of the operation.
	Scope ScanScope

	// Program is the resident program the capture belongs to.
	Program *ProgramComponent

	// Outcome says how the call ended: completed, toolError, cancelled or
	// unknown.
	Outcome string

	// Replacements are the save duties of the new generation: one per
	// program that carries an uncleared dirty version.
	Replacements []ForkReplacement

	// Notice is the notice a UI switch that lost its line queues with the
	// binding of the frame. A capture and a model switch pass none.
	Notice *OutboxItem
}

// LateForkResult is what the late fork published.
type LateForkResult struct {
	// Line is the line the branch is on.
	Line LineID

	// Node is the node the copy is bound to: the pinned after-image or the
	// boundary child that hangs on it.
	Node NodeID

	// Boundary is the boundary child of the pinned after-image, zero when
	// the boundary scan found no difference.
	Boundary NodeID

	// Generation is the generation of the copy after the fork.
	Generation uint64

	// Transfers are the duties that moved to the new generation.
	Transfers []Transfer
}

// ForkLateConflict publishes the branch of a late conflict.
//
// The boundary scan runs first and it is the only part a retry repeats: the
// pinned after-image is never rebuilt from today's workspace and the tool
// never runs again. The scan succeeds, the old generation is drained, and
// then one applied frame installs the spare line, the pinned after-image,
// the final binding, the generation, every uncleared dirty version, the
// revocation of the old credentials and the save duty of the new generation.
//
// A failure before the frame publishes nothing: the pending branch, the
// pinned after-image and the old owner stay where they are.
func (w *Workspace) ForkLateConflict(ctx context.Context, req LateForkRequest) (LateForkResult, error) {
	boundary, err := w.forkBoundary(ctx, ForkBoundaryRequest{
		Seat: req.Seat, CaptureOp: req.CaptureOp, Copy: req.Copy,
		Scope: req.Scope, Program: req.Program,
	})
	if err != nil {
		return LateForkResult{}, err
	}
	// The tree of the boundary child is staged outside the project lock.
	var staged map[Hash]stagedObject
	childTree := boundary.kTree
	if len(boundary.changes) > 0 {
		root, objects, err := w.captureStageTree(boundary.kTree, boundary.base, boundary.states, true)
		if err != nil {
			return LateForkResult{}, err
		}
		childTree = root.String()
		staged = objects
	}
	var result LateForkResult
	err = w.withProject(ctx, func(idx *index) error {
		return w.forkLateConflict(idx, req, boundary, childTree, staged, &result)
	})
	if err != nil {
		return LateForkResult{}, err
	}
	return result, nil
}

// forkLateConflict writes the applied frame of the late fork.
//
// Everything the frame moves moves together: the spare line, the pinned
// after-image, the binding, the generation, the dirty duty and the
// credentials of the copy.
func (w *Workspace) forkLateConflict(idx *index, req LateForkRequest, boundary forkBoundary,
	childTree string, staged map[Hash]stagedObject, result *LateForkResult) error {
	pending := boundary.pending
	copyState, ok := idx.ext.copies[req.Copy.CopyID]
	if !ok {
		return fmt.Errorf("fileversion: the copy %q is not registered: %w", req.Copy.CopyID, ErrNotFound)
	}
	if copyState.Generation != pending.Copy.Generation {
		return fmt.Errorf("fileversion: the copy %q is at generation %d, not %d: %w",
			req.Copy.CopyID, copyState.Generation, pending.Copy.Generation, ErrGenerationChanged)
	}
	// A program that still writes under the old generation keeps its duty
	// where it is: the fork waits for the writer to stop.
	if err := idx.checkOldGenerationDrained(copyState); err != nil {
		return err
	}
	generation := copyState.Generation + 1
	newCopy := CopyState{
		CopyID: copyState.CopyID, RegistrationID: copyState.Registration.RegistrationID,
		Generation: generation,
	}
	transfers, err := forkTransfersOf(idx, copyState, newCopy, pending, req.Replacements)
	if err != nil {
		return err
	}
	// The published node is the pinned after-image, or the boundary child
	// that hangs on it when the scan found a difference.
	published := pending.K
	newNodes := []NodeID{}
	visible := NodeImage{
		Kind: "existing", NodeID: pending.K, Tree: boundary.kTree, Role: "tool",
	}
	if len(boundary.changes) > 0 {
		published = idx.nextNode
		newNodes = append(newNodes, published)
		visible = NodeImage{
			Kind: "new", NodeID: published, Tree: childTree, Role: "tool",
		}
	}
	outcome := req.Outcome
	if outcome == "" {
		outcome = "completed"
	}
	observation := boundary.observation()
	observation.ResultTree = childTree
	observation.ClassificationTree = childTree
	ask := &AppliedAsk{
		Project:    w.project,
		Obligation: pending.Obligation,
		CaptureOp:  req.CaptureOp,
		Copy:       req.Copy,
		Head:       pending.Head,
		PreImage:   pending.PreImage,
		ToolImage: NodeImage{
			Kind: "existing", NodeID: pending.K, Tree: boundary.kTree, Role: "tool",
		},
		K:                   pending.K,
		Observed:            pending.Observed,
		ToolFactsTree:       pending.FactsTree,
		PostWindow:          pending.PostWindow,
		ExecutionOutcome:    outcome,
		Route:               "backup",
		SpareLine:           &pending.SpareLine,
		BoundaryObservation: &observation,
		VisibleImage:        visible,
		BindingEffect: &BindEffect{
			Reason: "captureFork", CopyID: copyState.CopyID,
			NewR: w.registration, NewGeneration: generation,
			NewV:   VersionRef{LineID: pending.SpareLine, NodeID: published},
			Thread: w.thread,
			ExpectedAfter: Expectation{
				CopyID: copyState.CopyID, ExpectedLine: pending.SpareLine,
				ExpectedGeneration: generation, AnchorNode: published,
			},
		},
		Transfers: transfers,
		Outbox:    req.Notice,
	}
	out := &AppliedOut{
		AtUTCns: timeNow().UnixNano(), NewNodes: newNodes,
		Node: published, Line: pending.SpareLine, Generation: generation,
	}
	if err := w.appendCaptureRecord(captureNodeOp(req.CaptureOp, "applied"), "applied", ask, out, staged); err != nil {
		return err
	}
	*result = LateForkResult{
		Line: pending.SpareLine, Node: published, Generation: generation,
		Transfers: transfers,
	}
	if len(boundary.changes) > 0 {
		result.Boundary = published
	}
	return nil
}

// appliedForkChain works out the chain the backup route installs.
//
// The chain is the pinned after-image and, when the boundary scan found a
// difference, the boundary child that hangs on it. The spare line is set to
// the last node of the chain and the copy moves there.
func (idx *index) appliedForkChain(r record, ask *AppliedAsk, out *AppliedOut) (appliedChain, error) {
	chain := appliedChain{line: out.Line}
	pending, ok := idx.pendingForkOf(ask.CaptureOp)
	if !ok {
		return chain, fmt.Errorf("the capture %q has no pending branch", ask.CaptureOp)
	}
	if pending.K != ask.K {
		return chain, fmt.Errorf("the after-image %v is not the pinned %v", ask.K, pending.K)
	}
	if ask.SpareLine == nil || *ask.SpareLine != pending.SpareLine {
		return chain, fmt.Errorf("the spare line of the record is not the reserved one")
	}
	// The branch is published on the reserved line. A record that names
	// another line would move the head of the line that won the race.
	if out.Line != pending.SpareLine {
		return chain, fmt.Errorf("the record publishes the branch on the line %v, not the reserved %v",
			out.Line, pending.SpareLine)
	}
	if ask.Head != pending.Head {
		return chain, fmt.Errorf("the head %v is not the head the capture prepared from %v",
			ask.Head, pending.Head)
	}
	// The separate boundary scan has to be done: a record without its
	// observation never publishes the branch.
	if ask.BoundaryObservation == nil {
		return chain, fmt.Errorf("the backup route has no boundary observation")
	}
	if _, ok := idx.lines[out.Line]; !ok {
		return chain, fmt.Errorf("the line %v does not exist", out.Line)
	}
	published := out.Node
	if published == ask.K {
		if len(out.NewNodes) != 0 {
			return chain, fmt.Errorf("the record allocates %d nodes but the chain needs none",
				len(out.NewNodes))
		}
	} else {
		if len(out.NewNodes) != 1 || out.NewNodes[0] != published {
			return chain, fmt.Errorf("the boundary node %v is not the node the record allocates", published)
		}
		desc, err := captureDesc(captureAuthor, "the boundary of the fork")
		if err != nil {
			return chain, err
		}
		if !validRecordHash(ask.VisibleImage.Tree) {
			return chain, fmt.Errorf("the tree root of node %v is not a hash", published)
		}
		state := &indexNodeState{NodeInfo: NodeInfo{
			ID: published, Parent: ask.K, Line: chain.line,
			Created: time.Unix(0, timeNow().UnixNano()).UTC(),
		}}
		if _, err := hex.Decode(state.root[:], []byte(ask.VisibleImage.Tree)); err != nil {
			return chain, fmt.Errorf("the tree root of node %v: %w", published, err)
		}
		state.addRevision(r.Seq, desc)
		chain.nodes = []appliedNode{{
			id: published, parent: ask.K, tree: ask.VisibleImage.Tree, desc: desc, state: state,
		}}
	}
	chain.head = published
	return chain, nil
}

// forkTransfersOf builds the transfers that move the dirty duty of the copy
// to the new generation.
//
// The instance and the engineering project of a program do not change, the
// versions that no paired commit cleared keep their numbers, the high water
// does not move, and every credential of the old generation is revoked. A
// program with an uncleared version and no replacement is refused: the duty
// would stay behind in a generation that may not save any more.
func forkTransfersOf(idx *index, copyState *copyState, newCopy CopyState, pending pendingFork,
	replacements []ForkReplacement) ([]Transfer, error) {
	oldCopy := CopyState{
		CopyID: copyState.CopyID, RegistrationID: copyState.Registration.RegistrationID,
		Generation: copyState.Generation,
	}
	transfers := []Transfer{}
	for _, program := range idx.ext.programs {
		if program.Copy.CopyID != copyState.CopyID {
			continue
		}
		outstanding := programDirtyStateOf(program).Outstanding
		replacement, ok := forkReplacementOf(replacements, program)
		if len(outstanding) == 0 && !ok {
			continue
		}
		if !ok {
			return nil, fmt.Errorf("the program %q has %d uncleared versions and no replacement: %w",
				program.InstanceID, len(outstanding), ErrInvalid)
		}
		paired := program.PairedNode
		transfers = append(transfers, Transfer{
			Program: Program{
				InstanceID:           program.InstanceID,
				EngineeringProjectID: program.EngineeringProjectID,
			},
			OldC:                 oldCopy,
			NewC:                 newCopy,
			Obligation:           program.Obligation,
			OldSavedThrough:      program.SavedThrough,
			High:                 program.High,
			OutstandingVersions:  outstanding,
			OldSaveOps:           []OperationID{pending.SaveOp},
			NewSaveOps:           []OperationID{replacement.SaveOp},
			LastPairedRef:        &paired,
			RevokedCredentialIDs: idx.programCredentialIDs(copyState, program),
			NewCredentials:       []ProgramCredential{replacement.Credential},
		})
	}
	slices.SortFunc(transfers, func(a, b Transfer) int {
		return strings.Compare(a.Program.InstanceID, b.Program.InstanceID)
	})
	return transfers, nil
}

// forkReplacementOf returns the replacement of the duty of one program.
func forkReplacementOf(replacements []ForkReplacement, program *programState) (ForkReplacement, bool) {
	for _, replacement := range replacements {
		if replacement.Program.InstanceID == program.InstanceID {
			return replacement, true
		}
	}
	return ForkReplacement{}, false
}

// copyCredentialIDs lists the credentials the copy was issued at its
// generation.
//
// The credentials are the ones the intents of the copy issued. They are
// listed in the order of their IDs, so the revocation is the same set every
// time the fork is prepared.
func (idx *index) copyCredentialIDs(copyState *copyState) []string {
	ids := []string{}
	for _, credential := range idx.copyCredentials(copyState) {
		ids = append(ids, credential.credential.CredentialID)
	}
	slices.Sort(ids)
	return ids
}

// programCredentialIDs lists the credentials one program of the copy was
// issued at its generation.
func (idx *index) programCredentialIDs(copyState *copyState, program *programState) []string {
	ids := []string{}
	for _, credential := range idx.copyCredentials(copyState) {
		if credential.credential.Program.InstanceID != program.InstanceID {
			continue
		}
		ids = append(ids, credential.credential.CredentialID)
	}
	slices.Sort(ids)
	return ids
}

// copyCredential is one credential the copy was issued, with the state of
// the attempt that owns it.
type copyCredential struct {
	// credential is the credential the intent issued.
	credential ProgramCredential

	// attempt is the state of the attempt the credential belongs to.
	attempt programAttemptState
}

// copyCredentials lists the credentials the copy was issued at its
// generation.
func (idx *index) copyCredentials(copyState *copyState) []copyCredential {
	out := []copyCredential{}
	for key, r := range idx.receipts {
		var credential ProgramCredential
		switch key.step {
		case "save_intent":
			var ask SaveIntentAsk
			if err := decodeCanonicalShape(r.ask, &ask); err != nil {
				continue
			}
			credential = ask.Credential
		case "load_intent":
			var ask LoadIntentAsk
			if err := decodeCanonicalShape(r.ask, &ask); err != nil {
				continue
			}
			credential = ask.Credential
		default:
			continue
		}
		if credential.Copy.CopyID != copyState.CopyID ||
			credential.Copy.Generation != copyState.Generation {
			continue
		}
		attempt, _ := idx.attemptOf(credential.CredentialID)
		out = append(out, copyCredential{credential: credential, attempt: attempt})
	}
	slices.SortFunc(out, func(a, b copyCredential) int {
		return strings.Compare(a.credential.CredentialID, b.credential.CredentialID)
	})
	return out
}

// checkOldGenerationDrained refuses a fork while a program of the copy still
// writes under the old generation.
//
// An attempt that redeemed its credential and is neither retired nor
// verified is a writer that is still running. The fork waits for it: the
// duty may only move when the old generation is quiet.
func (idx *index) checkOldGenerationDrained(copyState *copyState) error {
	for _, credential := range idx.copyCredentials(copyState) {
		attempt := credential.attempt
		if !attempt.consumed || attempt.retired || attempt.verified != "" {
			continue
		}
		return fmt.Errorf("the credential %q of the old generation is still running: %w",
			credential.credential.CredentialID, ErrInvalid)
	}
	return nil
}

// checkForkTransfers checks the transfers of a backup route.
//
// Every program of the copy that carries an uncleared version is moved: the
// instance and the engineering project stay, the numbers of the versions
// stay, the high water does not move and the old save operation is the one
// the duty owed. Every credential of the old generation is revoked, and
// every new credential is bound to the new generation, to the program and
// to one of the new save operations.
func checkForkTransfers(idx *index, ask *AppliedAsk, copyState *copyState, generation uint64) error {
	if err := boundedList("the transfers", len(ask.Transfers)); err != nil {
		return err
	}
	newCopy := CopyState{
		CopyID: copyState.CopyID, RegistrationID: copyState.Registration.RegistrationID,
		Generation: generation,
	}
	transferred := map[string]bool{}
	for _, transfer := range ask.Transfers {
		program, ok := idx.ext.programs[transfer.Program.InstanceID]
		if !ok {
			return fmt.Errorf("the program %q is not attached: %w",
				transfer.Program.InstanceID, ErrInvalid)
		}
		if program.EngineeringProjectID != transfer.Program.EngineeringProjectID {
			return fmt.Errorf("the program %q belongs to the engineering project %q, not %q: %w",
				program.InstanceID, program.EngineeringProjectID,
				transfer.Program.EngineeringProjectID, ErrInvalid)
		}
		if program.Copy.CopyID != copyState.CopyID {
			return fmt.Errorf("the program %q belongs to the copy %q: %w",
				program.InstanceID, program.Copy.CopyID, ErrInvalid)
		}
		if transferred[program.InstanceID] {
			return fmt.Errorf("the program %q is transferred twice: %w", program.InstanceID, ErrInvalid)
		}
		transferred[program.InstanceID] = true
		if transfer.Obligation != program.Obligation {
			return fmt.Errorf("the transfer of the program %q names the duty %q, not %q: %w",
				program.InstanceID, transfer.Obligation, program.Obligation, ErrInvalid)
		}
		if transfer.OldC.CopyID != copyState.CopyID ||
			transfer.OldC.RegistrationID != copyState.Registration.RegistrationID ||
			transfer.OldC.Generation != copyState.Generation {
			return fmt.Errorf("the transfer of the program %q names the copy %q at generation %d: %w",
				program.InstanceID, transfer.OldC.CopyID, transfer.OldC.Generation, ErrInvalid)
		}
		if transfer.NewC.CopyID != newCopy.CopyID ||
			transfer.NewC.RegistrationID != newCopy.RegistrationID ||
			transfer.NewC.Generation != newCopy.Generation {
			return fmt.Errorf("the transfer of the program %q names the copy %q at generation %d: %w",
				program.InstanceID, transfer.NewC.CopyID, transfer.NewC.Generation, ErrInvalid)
		}
		if transfer.High != program.High {
			return fmt.Errorf("the transfer of the program %q names the high water %d, not %d: %w",
				program.InstanceID, transfer.High, program.High, ErrInvalid)
		}
		if transfer.OldSavedThrough != program.SavedThrough {
			return fmt.Errorf("the transfer of the program %q names the saved through %d, not %d: %w",
				program.InstanceID, transfer.OldSavedThrough, program.SavedThrough, ErrInvalid)
		}
		if !sameVersions(transfer.OutstandingVersions, programDirtyStateOf(program).Outstanding) {
			return fmt.Errorf("the transfer of the program %q names the versions %v, not %v: %w",
				program.InstanceID, transfer.OutstandingVersions,
				programDirtyStateOf(program).Outstanding, ErrInvalid)
		}
		if len(transfer.NewSaveOps) == 0 {
			return fmt.Errorf("the transfer of the program %q names no save of the new generation: %w",
				program.InstanceID, ErrInvalid)
		}
		if err := checkForkCredentials(idx, ask, transfer, newCopy); err != nil {
			return err
		}
	}
	// Every program that carries an uncleared version is moved.
	for _, program := range idx.ext.programs {
		if program.Copy.CopyID != copyState.CopyID {
			continue
		}
		if len(programDirtyStateOf(program).Outstanding) == 0 {
			continue
		}
		if !transferred[program.InstanceID] {
			return fmt.Errorf("the program %q keeps its dirty versions in the old generation: %w",
				program.InstanceID, ErrInvalid)
		}
	}
	// Every credential of the old generation is revoked.
	issued := idx.copyCredentialIDs(copyState)
	revoked := map[string]bool{}
	for _, transfer := range ask.Transfers {
		for _, id := range transfer.RevokedCredentialIDs {
			revoked[id] = true
		}
	}
	for _, id := range issued {
		if !revoked[id] {
			return fmt.Errorf("the credential %q of the old generation is not revoked: %w",
				id, ErrInvalid)
		}
	}
	for _, transfer := range ask.Transfers {
		for _, id := range transfer.RevokedCredentialIDs {
			if !slices.Contains(issued, id) {
				return fmt.Errorf("the credential %q was never issued for the copy: %w",
					id, ErrInvalid)
			}
		}
	}
	return nil
}

// checkForkCredentials checks the credentials of one transfer.
//
// The new credentials are bound: they name the project, the copy at the new
// generation, the program of the transfer and one of the new save
// operations, and they carry a dirty version the transfer moves. A credential
// that was issued before is refused: an attempt never starts with the
// credential of another one.
func checkForkCredentials(idx *index, ask *AppliedAsk, transfer Transfer, newCopy CopyState) error {
	for _, credential := range transfer.NewCredentials {
		if credential.CredentialID == "" {
			return fmt.Errorf("the transfer of the program %q names no credential: %w",
				transfer.Program.InstanceID, ErrInvalid)
		}
		if credential.Project != ask.Project {
			return fmt.Errorf("the credential %q names the project %q: %w",
				credential.CredentialID, credential.Project, ErrInvalid)
		}
		if credential.Copy.CopyID != newCopy.CopyID ||
			credential.Copy.RegistrationID != newCopy.RegistrationID ||
			credential.Copy.Generation != newCopy.Generation {
			return fmt.Errorf("the credential %q names the copy %q at generation %d: %w",
				credential.CredentialID, credential.Copy.CopyID,
				credential.Copy.Generation, ErrInvalid)
		}
		if credential.Program != transfer.Program {
			return fmt.Errorf("the credential %q names the program %q: %w",
				credential.CredentialID, credential.Program.InstanceID, ErrInvalid)
		}
		if !slices.Contains(transfer.NewSaveOps, credential.OperationID) {
			return fmt.Errorf("the credential %q names the operation %q, which is no save of the new generation: %w",
				credential.CredentialID, credential.OperationID, ErrInvalid)
		}
		if !slices.Contains(transfer.OutstandingVersions, credential.DirtyVersion) {
			return fmt.Errorf("the credential %q carries the version %d, which the transfer does not move: %w",
				credential.CredentialID, credential.DirtyVersion, ErrInvalid)
		}
		if _, issued := idx.ext.credentials[credential.CredentialID]; issued {
			return fmt.Errorf("the credential %q is already issued: %w",
				credential.CredentialID, ErrInvalid)
		}
	}
	return nil
}

// planSourceFinishedDirectoryPending records that the files of the source are
// finished while the directory decision still waits.
//
// The record breaks the cycle of a cancelled run that met a start conflict
// and chose a new directory: the decision waits for the directory and the
// directory waits for the source. The physical handoff may happen once the
// source is finished, and the logical freeze of the duty stays until the
// directory is complete or the decision is revoked.
func (idx *index) planSourceFinishedDirectoryPending(r record, ask *SourceFinishedAsk,
	_ *SourceFinishedOut) (recordRefs, func(), error) {
	obligation, ok := idx.ext.obligations[string(ask.Obligation)]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("obligation %q is not open", ask.Obligation)
	}
	if obligation.Owner != ask.Owner {
		return recordRefs{}, nil, fmt.Errorf("the record comes from another holder")
	}
	decision, err := idx.resolveRef(ask.DecisionRef)
	if err != nil {
		return recordRefs{}, nil, err
	}
	if decision.Kind != "conflict_decision" {
		return recordRefs{}, nil, fmt.Errorf("the decision owner is a %s record", decision.Kind)
	}
	var chosen ConflictDecisionAsk
	found, ok := idx.receipts[receiptKey{decision.Op, decision.Step}]
	if !ok {
		return recordRefs{}, nil, fmt.Errorf("the decision %q is not in the log", decision.Op)
	}
	if err := decodeCanonicalShape(found.ask, &chosen); err != nil {
		return recordRefs{}, nil, err
	}
	if chosen.Choice != "newDirectory" {
		return recordRefs{}, nil, fmt.Errorf("the decision chose %q, not a new directory", chosen.Choice)
	}
	if chosen.Obligation != ask.Obligation {
		return recordRefs{}, nil, fmt.Errorf("the decision belongs to the duty %q, not %q",
			chosen.Obligation, ask.Obligation)
	}
	if !idx.alive(ask.SourceV.NodeID) {
		return recordRefs{}, nil, fmt.Errorf("node %v is not alive", ask.SourceV.NodeID)
	}
	refs := recordRefs{Nodes: compactNodes(ask.SourceV.NodeID)}
	return refs, func() {
		obligation.SourceDone = true
		idx.addHolder(r.Op, "source_finished_directory_pending", r.Seq, refs,
			"the finished source holds its version")
	}, nil
}

// sameVersions reports whether two lists of dirty versions are the same.
func sameVersions(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// applyForkTransfers moves the dirty duty of the programs of the copy to the
// new generation.
//
// The instance and the engineering project do not change, the versions keep
// their numbers, the old credentials are retired and the save duty of the
// new generation replaces the one of the old generation. The duty of the
// capture moves with them: it continues in the new generation, and only the
// new generation may save.
func applyForkTransfers(idx *index, ask *AppliedAsk, out *AppliedOut) {
	for _, transfer := range ask.Transfers {
		program, ok := idx.ext.programs[transfer.Program.InstanceID]
		if !ok {
			continue
		}
		program.Copy = transfer.NewC
		if duty, ok := idx.ext.obligations[string(transfer.Obligation)]; ok {
			duty.Copy = transfer.NewC
			if len(transfer.NewSaveOps) > 0 {
				duty.SaveOp = transfer.NewSaveOps[0]
			}
		}
		for _, id := range transfer.RevokedCredentialIDs {
			idx.ext.retired[id] = string(ask.CaptureOp)
		}
	}
	if copyState, ok := idx.ext.copies[ask.BindingEffect.CopyID]; ok {
		newCopy := CopyState{
			CopyID: copyState.CopyID, RegistrationID: copyState.Registration.RegistrationID,
			Generation: out.Generation,
		}
		if duty, ok := idx.ext.obligations[string(ask.Obligation)]; ok {
			duty.Copy = newCopy
		}
	}
}

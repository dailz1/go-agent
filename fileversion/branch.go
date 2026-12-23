package fileversion

// The directory branch: a copy that moves to another directory.
//
// A branch has two phases and a handoff between them. The first phase
// runs under the existing source seat: it saves the source the way a
// switch does, opens a new independent line at the selected target,
// seals the plan from an empty destination to that target and registers
// the intent. It takes no root registration lock and creates nothing at
// the destination, so the source invocation finishes without ever asking
// for the registry: that asymmetry is what keeps two well-behaved
// processes from waiting for each other.
//
// The handoff runs after the run, its workers and its writers exited and
// the source cleanup completed. It marks the intent ready for the second
// phase and releases the source seat.
//
// The second phase starts with no copy lock. It takes the registry lock,
// the source and the new copy locks in ascending copy order and the
// project lock per record, answers an existing completion first, checks
// the intent again, prepares the place, creates and confirms every
// missing container before anything goes into it, materializes the
// pinned node through the write service, inventories the destination and
// publishes the new copy with its thread binding in one completion
// record.
//
// A cancellation withdraws the intent before the preparation. After the
// preparation an ordinary cancellation reports that the materialization
// started, and a successor that holds every lock of the second phase may
// still cancel once it proves that no component was created. Nothing is
// ever deleted on the way.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// ErrBranchCancelled reports that the branch was cancelled and that the
// second phase has nothing to materialize.
var ErrBranchCancelled = errors.New("fileversion: branch cancelled")

// BranchRegistered is the status phase one returns: the intent is in the
// log and the place does not exist yet.
const BranchRegistered = "registered, awaiting materialization"

// The visibility of a copy in the ledger.
const (
	// copyVisibilityUnpublished is a copy whose number and place are
	// reserved and whose directory is not public yet.
	copyVisibilityUnpublished = "unpublished"
	// copyVisibilityOnline is a copy whose directory is complete and
	// public.
	copyVisibilityOnline = "online"
)

// The resident state the new copy is registered in: the branch never
// loads the instance of the source.
const branchProgramStateUnloaded = "unloaded"

// branchesDirName is the default directory the new copies live in: a
// sibling of the workspace.
const branchesDirName = ".branches"

// The stages at which the second phase can be cut. The tests stop the
// phase at one of them and resume it the way a crash and a reopen would.
const (
	// branchCutBeforePrepare is right before the transaction that records
	// the preparation, outside the project lock.
	branchCutBeforePrepare = "beforePrepare"
	// branchCutPlace is after every container is confirmed and the root
	// registered, before any file.
	branchCutPlace = "place"
	// branchCutCopy is after the unpublished copy is installed.
	branchCutCopy = "copy"
	// branchCutWrites is after the rows are written and inventoried.
	branchCutWrites = "writes"
	// branchCutBeforeComplete is right before the completion record.
	branchCutBeforeComplete = "beforeComplete"
	// branchCutAfterLine is right after the new line is opened and before
	// the completion record.
	branchCutAfterLine = "afterLine"
)

// branchCut is the power-cut seam of the second phase: the tests stop
// the phase at a named stage and resume it afterwards. It is nil outside
// the tests.
var branchCut func(stage string) error

// cutBranch stops the phase at a stage when a cut is armed there.
func cutBranch(stage string) error {
	if branchCut == nil {
		return nil
	}
	return branchCut(stage)
}

// branchSync syncs a directory of the destination and branchAcquireCopy
// takes a copy lock for the second phase. Both are the library's own
// functions; the tests wrap them to observe that every created component
// and its parent are synced and that the copy locks come in ascending
// order.
var (
	branchSync        = syncDirectory
	branchAcquireCopy = (*Workspace).acquireCopy
)

// BranchRequest is one request to plan a directory branch.
//
// The request names the facts the plan checks, the same ones a switch
// names, and the three things a branch adds: the exact live target the
// new copy shows, the name of the new independent line it starts, and
// the thread key reserved for the new copy in its session store
// namespace. No conversation history is copied.
type BranchRequest struct {
	// Operation is the host-issued operation ID of the branch. The
	// intent record is written under it, so a retry of the plan finds
	// the same intent before anything is allocated again.
	Operation OperationID

	// Seat is the existing seat of the source copy.
	Seat *Seat

	// Obligation names the duty the branch serves.
	Obligation ObligationID

	// Owner is the holder of the seat.
	Owner Owner

	// Copy is the physical copy the branch reads.
	Copy CopyState

	// Thread is the durable thread the source belongs to.
	Thread ThreadRef

	// Expect is the thread's expectation of the copy, when the caller
	// has one.
	Expect *Expectation

	// Base is the committed version the source shows: the head H.
	Base VersionRef

	// TargetV is the exact live target the new copy shows.
	TargetV VersionRef

	// NewLineName is the name of the new independent line. An empty
	// name gets the default: the leaf of the destination.
	NewLineName string

	// NewThread is the thread key reserved for the new copy: the
	// session store namespace and the thread identifier the host chose.
	NewThread ThreadRef

	// NewCopyID is the identifier of the new copy. An empty ID gets the
	// default: b- plus the first 32 hex digits of the digest of the
	// operation.
	NewCopyID string

	// Leaf is the requested safe leaf name of the destination. An
	// empty leaf gets the default: b- plus the SHA-256 hex of the
	// operation ID.
	Leaf string

	// BranchesDir is the directory the destination lives in. An empty
	// directory is the default: the sibling .branches/ of the
	// workspace.
	BranchesDir string

	// FrontEnd names who asked for the branch: a model or the owner.
	FrontEnd string

	// Rules are the scope rules of the full scan of the source.
	Rules Scope

	// Never are the absolute paths the scan must never read.
	Never []string

	// Program is the last completed program component the scan carries.
	Program *ProgramComponent

	// SaveOp names the save operation of the duty. It owns the source
	// save.
	SaveOp OperationID

	// ConflictRef names the start conflict the branch answers, when a
	// decision chose a new directory.
	ConflictRef *RecordRef

	// Approve shows the plan and returns the consent that approves it.
	// The consent has to name the saved source, the target, the scope,
	// the selection and the seal of the rows. Without an approval the
	// source stays saved and nothing is registered.
	Approve func(BranchPlan) (Consent, error)
}

// BranchPlan is the plan a branch was prepared from.
//
// The plan names the saved source P, the pinned node the new copy shows
// and the new line that node opens, the destination the copy will live
// in and the rows of the plan from an empty destination to that node.
// It carries no write authority: the second phase verifies everything
// again before it creates anything.
type BranchPlan struct {
	// Operation is the operation the plan belongs to.
	Operation OperationID

	// RequestID is the ID of the request record.
	RequestID string

	// RequestRef is the reference of the request record.
	RequestRef RecordRef

	// Registration is the durable identity of the source root.
	Registration Registration

	// Copy is the copy the branch reads.
	Copy CopyState

	// Thread is the thread the source belongs to.
	Thread ThreadRef

	// Owner is the holder of the seat.
	Owner Owner

	// Obligation is the duty the branch serves.
	Obligation ObligationID

	// Source is the saved source P.
	Source NodeID

	// SourceTree is the tree of the saved source.
	SourceTree string

	// SourceV is the version the saved source belongs to.
	SourceV VersionRef

	// Generation is the generation the source copy keeps. The plan
	// never changes it.
	Generation uint64

	// SaveOp is the save operation of the duty.
	SaveOp OperationID

	// Scope is the frozen scope of the scan of the source.
	Scope ScanScope

	// ScopeHash identifies the frozen scope.
	ScopeHash string

	// Window is the window of the scan attempt that settled, and
	// Attempts are the windows of every attempt.
	Window   ScanWindow
	Attempts []ScanWindow

	// HandEdits are the paths the scan found changed.
	HandEdits []string

	// TargetV is the exact live target the request selected.
	TargetV VersionRef

	// Node is the exact target the new copy shows. The new line opens
	// at the completion with a child of this node, so the target stays
	// the pinned content and the line is public only with the copy.
	Node NodeID

	// Tree is the tree of the target.
	Tree string

	// LineName is the name of the new independent line the completion
	// opens; the line itself has no identifier before that.
	LineName string

	// NewCopyID is the identifier of the new copy, and NewCopy its
	// state: generation one, no registration until the place exists.
	NewCopyID string
	NewCopy   CopyState

	// NewT is the thread key reserved for the new copy.
	NewT ThreadRef

	// Selection is the selection the request made.
	Selection Selection

	// ConflictRef names the start conflict the branch answers.
	ConflictRef *RecordRef

	// Destination is where the new copy will live: the existing
	// ancestor, its identity and the components that are missing.
	Destination Destination

	// Rows are the plan from the empty destination to the pinned node:
	// one row per missing directory, top-down, then one row per file.
	Rows []PlanRow

	// Seal is the seal of the rows.
	Seal PlanSeal
}

// BranchIntent is what the first phase returns: the intent is in the
// log, the place does not exist yet and the second phase waits for the
// handoff.
type BranchIntent struct {
	// IntentID is the operation ID the intent was written under.
	IntentID string

	// IntentRef is the reference of the intent record.
	IntentRef RecordRef

	// Status is BranchRegistered.
	Status string

	// Plan is the plan the intent sealed.
	Plan BranchPlan

	// CopyCode is the number the intent reserved for the new copy.
	CopyCode uint64
}

// branchLeafNames returns the leaf of the destination and the default
// line name of a branch.
//
// A requested leaf is used as it is when it is safe: a non-empty name
// of lowercase letters, digits, dot, dash and underscore that does not
// start with a dot and is not longer than an operation identifier. The
// default leaf is b- plus the SHA-256 hex of the operation ID, so two
// operations never share a destination and a retry of one operation
// finds the same name.
func branchLeaf(operation OperationID, leaf string) (string, error) {
	if leaf == "" {
		sum := sha256.Sum256([]byte(operation))
		return "b-" + hex.EncodeToString(sum[:]), nil
	}
	if !validBranchLeaf(leaf) {
		return "", fmt.Errorf("fileversion: the leaf %q is not a safe destination name: %w", leaf, ErrInvalid)
	}
	return leaf, nil
}

// validBranchLeaf reports whether a name can be the leaf of a
// destination: it names one directory under .branches/, so it holds no
// separator and it is never a relative path.
func validBranchLeaf(leaf string) bool {
	if leaf == "" || len(leaf) > maxOperationIDLen || leaf[0] == '.' || leaf[0] == '-' {
		return false
	}
	for i := range len(leaf) {
		switch b := leaf[i]; {
		case 'a' <= b && b <= 'z', '0' <= b && b <= '9', b == '.', b == '_', b == '-':
		default:
			return false
		}
	}
	return leaf != "." && leaf != ".."
}

// PlanBranch plans one directory branch and registers its intent.
//
// The plan takes the existing seat of the source copy. The source is
// saved as a switch saves it, under the bounded window of the capture
// contract, and the request record of the operation is committed. The
// exact target is pinned; the new independent line is opened only at the
// completion, with a child of the target as its first node, so no line
// is public before the copy is and a cancelled branch leaves none.
//
// The plan from the empty destination to that target is sealed, the
// approval names the seal, and the intent is written under the project
// lock: it reserves the copy code, the line name, the thread key and the
// target place, all private and exclusive. The plan takes no root
// registration lock, creates no .branches/, opens no session and does
// not wait for the second phase. A retry answers with the intent the
// operation committed.
func (s *Seat) PlanBranch(ctx context.Context, req BranchRequest) (BranchIntent, error) {
	w := s.workspace
	if w == nil {
		return BranchIntent{}, fmt.Errorf("fileversion: the seat holds no workspace: %w", ErrInvalid)
	}
	if !req.Operation.Valid() {
		return BranchIntent{}, fmt.Errorf("fileversion: the branch names no operation: %w", ErrInvalid)
	}
	if req.Approve == nil {
		return BranchIntent{}, fmt.Errorf("fileversion: the branch has no approval: %w", ErrApprovalRequired)
	}
	if req.TargetV.NodeID == 0 {
		return BranchIntent{}, fmt.Errorf("fileversion: the branch names no target: %w", ErrInvalid)
	}
	if req.NewThread.ThreadID == "" || req.NewThread.StoreNamespace == "" {
		return BranchIntent{}, fmt.Errorf("fileversion: the branch names no thread key: %w", ErrInvalid)
	}
	leaf, err := branchLeaf(req.Operation, req.Leaf)
	if err != nil {
		return BranchIntent{}, err
	}
	lineName := req.NewLineName
	if lineName == "" {
		lineName = leaf
	}
	newCopyID := req.NewCopyID
	if newCopyID == "" {
		sum := sha256.Sum256([]byte(req.Operation))
		newCopyID = "b-" + hex.EncodeToString(sum[:16])
	}
	if !validCopyID(newCopyID) {
		return BranchIntent{}, fmt.Errorf("fileversion: the copy ID %q is not usable: %w", newCopyID, ErrInvalid)
	}
	branches := req.BranchesDir
	if branches == "" {
		branches = filepath.Join(filepath.Dir(w.path), branchesDirName)
	}
	destination, err := branchDestination(branches, leaf)
	if err != nil {
		return BranchIntent{}, err
	}
	// A destination that overlaps the source root is refused before
	// anything is saved: the source registration is this handle's own
	// fact, so the check needs no registry lock.
	if overlapsPath(destination.CanonicalPath, w.registration.CanonicalPath) {
		return BranchIntent{}, fmt.Errorf("fileversion: the destination %s overlaps the source root %s: %w",
			destination.CanonicalPath, w.registration.CanonicalPath, ErrRootOverlap)
	}
	// The source is saved as a switch saves it. The request record is
	// the key of the operation: a retry finds it before a scan
	// allocates a node.
	plan, err := s.PlanSwitch(ctx, SwitchRequest{
		Operation:  req.Operation,
		Seat:       req.Seat,
		Obligation: req.Obligation,
		Owner:      req.Owner,
		Copy:       req.Copy,
		Thread:     req.Thread,
		Expect:     req.Expect,
		Base:       req.Base,
		Selection: Selection{
			Action:      switchActionWhole,
			Route:       switchRouteNewLine,
			TargetV:     req.TargetV,
			NewLineName: lineName,
			Destination: leaf,
			NewT:        &req.NewThread,
		},
		FrontEnd:    req.FrontEnd,
		Rules:       req.Rules,
		Never:       req.Never,
		Program:     req.Program,
		SaveOp:      req.SaveOp,
		ConflictRef: req.ConflictRef,
		Branch:      true,
	})
	if err != nil {
		return BranchIntent{}, fmt.Errorf("fileversion: plan the branch %q: %w", req.Operation, err)
	}
	// The new independent line opens at the target. The storage core
	// opens a line with a node, so the first node of the line is a
	// child of the target that changes nothing: the line points at a
	// node of its own, and the pinned node has the tree of the target.
	// The new independent line is opened at the completion, not here:
	// phase one reserves its name privately through the request and the
	// intent, and nothing of the line is public before the copy is. The
	// plan is built from the exact target; the first node of the line is
	// its child with the same tree, so the rows are the same.
	tree, err := w.nodeRoot(ctx, req.TargetV.NodeID)
	if err != nil {
		return BranchIntent{}, fmt.Errorf("fileversion: read the tree of the target: %w", err)
	}
	newCopy := CopyState{CopyID: newCopyID, Generation: 1}
	rows, err := w.branchRows(ctx, req.TargetV.NodeID, newCopy)
	if err != nil {
		return BranchIntent{}, err
	}
	seal, err := SealPlanRows(string(switchPlanOp(req.Operation)), rows)
	if err != nil {
		return BranchIntent{}, err
	}
	branch := BranchPlan{
		Operation:    req.Operation,
		RequestID:    plan.RequestID,
		RequestRef:   plan.RequestRef,
		Registration: w.registration,
		Copy:         plan.Copy,
		Thread:       plan.Thread,
		Owner:        plan.Owner,
		Obligation:   plan.Obligation,
		Source:       plan.Source,
		SourceTree:   plan.SourceTree,
		SourceV:      plan.SourceV,
		Generation:   plan.Generation,
		SaveOp:       plan.SaveOp,
		Scope:        plan.Scope,
		ScopeHash:    plan.ScopeHash,
		Window:       plan.Window,
		Attempts:     plan.Attempts,
		HandEdits:    plan.HandEdits,
		TargetV:      req.TargetV,
		Node:         req.TargetV.NodeID,
		Tree:         tree.String(),
		LineName:     lineName,
		NewCopyID:    newCopyID,
		NewCopy:      newCopy,
		NewT:         req.NewThread,
		Selection: Selection{
			Action:      switchActionWhole,
			Route:       switchRouteNewLine,
			TargetV:     req.TargetV,
			NewLineName: lineName,
			Destination: leaf,
			NewT:        &req.NewThread,
		},
		ConflictRef: req.ConflictRef,
		Destination: destination,
		Rows:        rows,
		Seal:        seal,
	}
	consent, err := req.Approve(branch)
	if err != nil {
		return BranchIntent{}, fmt.Errorf("fileversion: the branch %q was not approved: %w", req.Operation, err)
	}
	if err := checkBranchApproval(branch, consent); err != nil {
		return BranchIntent{}, err
	}
	intent, err := w.registerBranchIntent(ctx, branch, consent)
	if err != nil {
		return BranchIntent{}, err
	}
	return intent, nil
}

// branchDestination names where a new copy will live.
//
// The planned path is walked up to its deepest existing ancestor. The
// ancestor is resolved through its symlinks, so the canonical path of
// the destination is the canonical ancestor joined with the components
// that are missing. Nothing is created: the first phase creates no
// .branches/ and no component of the destination.
func branchDestination(branches, leaf string) (Destination, error) {
	if !filepath.IsAbs(branches) {
		return Destination{}, fmt.Errorf("fileversion: the branches directory %s is not absolute: %w", branches, ErrInvalid)
	}
	planned := filepath.Join(branches, leaf)
	var missing []string
	current := planned
	for {
		_, err := os.Lstat(current)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return Destination{}, fmt.Errorf("fileversion: stat %s: %w", current, err)
		}
		missing = append([]string{filepath.Base(current)}, missing...)
		parent := filepath.Dir(current)
		if parent == current {
			return Destination{}, fmt.Errorf("fileversion: the destination %s has no existing ancestor: %w", planned, ErrInvalid)
		}
		current = parent
	}
	canonical, identity, fsID, err := resolveRootPath(current)
	if err != nil {
		return Destination{}, fmt.Errorf("fileversion: resolve the ancestor of the destination: %w", err)
	}
	return Destination{
		CanonicalPath:        filepath.Join(canonical, filepath.Join(missing...)),
		ExistingAncestorPath: canonical,
		AncestorFsID:         fsID,
		AncestorHandleType:   "dir",
		AncestorHandle:       identity.handle(),
		MissingComponents:    missing,
	}, nil
}

// lineOfCommit returns the line and the node the commit of the operation
// installed, and whether that commit is recorded at all.
func (idx *index) lineOfCommit(op string) (LineID, NodeID, bool) {
	stored, ok := idx.receipts[receiptKey{op, stepCommit}]
	if !ok {
		return 0, 0, false
	}
	out, err := nodeOutOf(stored.out)
	if err != nil {
		return 0, 0, false
	}
	return out.Line, out.ID, true
}

// branchLineNameTaken reports whether the name of the new line is held by
// a live line or by the request of another operation. The request of
// this operation holds the name privately until the completion opens the
// line under it.
func branchLineNameTaken(idx *index, op, name string) (bool, string) {
	if line, ok := idx.names[name]; ok {
		return true, fmt.Sprintf("the line %v", line)
	}
	for requestID := range idx.ext.switches {
		if requestID == op {
			continue
		}
		stored, ok := idx.receipts[receiptKey{requestID, "switch_request"}]
		if !ok {
			continue
		}
		if operationCancelled(idx, OperationID(requestID)) {
			continue
		}
		var ask SwitchRequestAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			continue
		}
		if ask.Selection.NewLineName == name {
			return true, fmt.Sprintf("the request %s", requestID)
		}
	}
	return false, ""
}

// branchLine opens the new independent line of a branch at the target.
//
// The storage core opens a line with a node. The first node of the new
// line is a child of the target and holds the tree of the target, so the
// exact live target the request selected is the content the new copy
// shows and the line points at a node of its own. The line is opened at
// the completion, so it is public exactly when the copy is; the commit
// is keyed by the operation, so a retry of an interrupted publication
// finds the same node.
func (w *Workspace) branchLine(ctx context.Context, op OperationID, name string, target NodeID,
	precondition func(*index) error) (NodeID, LineID, error) {
	result, err := w.store.commitNodeWith(ctx, string(op)+":line", NodeRequest{
		NewLine: name, Parent: target,
		Desc: Description{By: ByAuto, Text: "branch from v" + fmt.Sprint(target)},
	}, precondition)
	if err != nil {
		return 0, 0, fmt.Errorf("fileversion: open the line of the branch: %w", err)
	}
	return result.ID, result.Line, nil
}

// branchRows builds the plan from an empty destination to a node.
//
// Every file of the node is created, and every directory that holds one
// of them is created first, from the top down. The rows read no site:
// an empty destination holds nothing, so every expected state is absent
// and the credential of a row stands for the witnessed absence of its
// path on the new copy at generation one.
func (w *Workspace) branchRows(ctx context.Context, node NodeID, newCopy CopyState) ([]PlanRow, error) {
	entries, err := w.store.Manifest(ctx, node)
	if err != nil {
		return nil, fmt.Errorf("fileversion: read the pinned node of the branch: %w", err)
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("fileversion: the pinned node %v holds no file: %w", node, ErrInvalid)
	}
	absent := FileState{Type: fileTypeAbsent}
	directory := FileState{Type: fileTypeDirectory, Mode: 0o755}
	var parents []string
	seen := map[string]bool{}
	for _, entry := range entries {
		for current := path.Dir(entry.Path); current != "." && current != "/"; current = path.Dir(current) {
			if !seen[current] {
				seen[current] = true
				parents = append(parents, current)
			}
		}
	}
	// The parents are created from the top down, so every one of them
	// has a parent by the time it is created.
	slices.SortFunc(parents, func(a, b string) int {
		if da, db := strings.Count(a, "/"), strings.Count(b, "/"); da != db {
			return da - db
		}
		return strings.Compare(a, b)
	})
	rows := make([]PlanRow, 0, len(parents)+len(entries))
	for _, parent := range parents {
		rows = append(rows, PlanRow{
			Path:              parent,
			AllowedActions:    []string{writeActionEnsureParent},
			ExpectedF:         absent,
			DesiredF:          &directory,
			AllowedNewParents: []string{parent},
			ReadID:            readIDOf(UpdateRequest{Path: parent, Copy: newCopy}, absent),
		})
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Path)
	}
	slices.Sort(names)
	for _, name := range names {
		entry := entryOf(entries, name)
		blob := entry.Hash.String()
		state := FileState{Type: fileTypeRegular, Blob: &blob, Size: entry.Size, Mode: entry.Mode}
		rows = append(rows, PlanRow{
			Path:           name,
			AllowedActions: []string{writeActionCreate},
			ExpectedF:      absent,
			DesiredF:       &state,
			MaxNewBytes:    int64(entry.Size),
			ReadID:         readIDOf(UpdateRequest{Path: name, Copy: newCopy}, absent),
		})
	}
	return rows, nil
}

// entryOf returns the entry of a manifest path.
func entryOf(entries []ManifestEntry, name string) Entry {
	for _, entry := range entries {
		if entry.Path == name {
			return entry.Entry
		}
	}
	return Entry{}
}

// checkBranchApproval checks that the consent approves the exact plan.
//
// The seal is recomputed from the rows, so an approval names the plan
// and not the caller's word for it. The consent names the saved source,
// the target, the scope, the selection and the seal; a plan whose rows
// changed after the approval does not match it.
func checkBranchApproval(plan BranchPlan, consent Consent) error {
	if consent.Principal == "" {
		return fmt.Errorf("fileversion: the branch has no consent: %w", ErrApprovalRequired)
	}
	if consent.DecisionID == "" {
		return fmt.Errorf("fileversion: the consent names no decision: %w", ErrApprovalRequired)
	}
	if consent.SourceC != plan.Copy || consent.SourceC.Generation != plan.Generation {
		return fmt.Errorf("fileversion: the consent names the copy %q at generation %d, the plan names %q at generation %d: %w",
			consent.SourceC.CopyID, consent.SourceC.Generation, plan.Copy.CopyID, plan.Generation, ErrApprovalStale)
	}
	if consent.SourceV != plan.SourceV || consent.SourceV.NodeID != plan.Source {
		return fmt.Errorf("fileversion: the consent names the source %v, the plan saved %v: %w",
			consent.SourceV, plan.SourceV, ErrApprovalStale)
	}
	if consent.SourceTree == "" || consent.SourceTree != plan.SourceTree {
		return fmt.Errorf("fileversion: the consent names the source tree %q, the plan saved %q: %w",
			consent.SourceTree, plan.SourceTree, ErrApprovalStale)
	}
	if consent.SourceR.RegistrationID != "" && consent.SourceR != plan.Registration {
		return fmt.Errorf("fileversion: the consent names the registration %q, the plan names %q: %w",
			consent.SourceR.RegistrationID, plan.Registration.RegistrationID, ErrApprovalStale)
	}
	if consent.ActorT != (ThreadRef{}) && plan.Thread != (ThreadRef{}) && consent.ActorT != plan.Thread {
		return fmt.Errorf("fileversion: the consent names the thread %q/%q, the plan names %q/%q: %w",
			consent.ActorT.StoreNamespace, consent.ActorT.ThreadID,
			plan.Thread.StoreNamespace, plan.Thread.ThreadID, ErrApprovalStale)
	}
	if consent.TargetV != plan.TargetV {
		return fmt.Errorf("fileversion: the consent names the target %v, the plan names %v: %w",
			consent.TargetV, plan.TargetV, ErrApprovalStale)
	}
	if consent.ScopeHash != plan.ScopeHash {
		return fmt.Errorf("fileversion: the consent names the scope %q, the plan names %q: %w",
			consent.ScopeHash, plan.ScopeHash, ErrApprovalStale)
	}
	digest, err := switchSelectionDigest(plan.Selection)
	if err != nil {
		return err
	}
	if consent.SelectionDigest != digest {
		return fmt.Errorf("fileversion: the consent names the selection %q, the plan names %q: %w",
			consent.SelectionDigest, digest, ErrApprovalStale)
	}
	seal, err := SealPlanRows(string(switchPlanOp(plan.Operation)), plan.Rows)
	if err != nil {
		return fmt.Errorf("fileversion: the rows of the branch cannot be sealed: %w", err)
	}
	if seal.Digest != plan.Seal.Digest {
		return fmt.Errorf("fileversion: the plan seals %q, its rows seal %q: %w",
			plan.Seal.Digest, seal.Digest, ErrApprovalStale)
	}
	if consent.SealDigest != seal.Digest {
		return fmt.Errorf("fileversion: the consent names the plan %q, the rows seal %q: %w",
			consent.SealDigest, seal.Digest, ErrApprovalStale)
	}
	if consent.ExpiresUTCns > 0 && timeNow().UnixNano() > consent.ExpiresUTCns {
		return fmt.Errorf("fileversion: the consent expired: %w", ErrApprovalStale)
	}
	return nil
}

// registerBranchIntent writes the plan part and the intent of a branch
// under the project lock.
//
// The intent reserves the copy code, the line name, the thread key and
// the target place, and pins the saved source and the exact target. All
// of that is private: nothing is registered physically, no directory is
// created and the source generation does not move. The new copy
// identifier and the thread key, named by its namespace pair, must be
// free, and the destination must still be absent.
//
// The intent of an operation is immutable. A retry is compared with the
// record the operation committed, ask for ask: a retry that names
// another destination, copy, thread, line, consent or seal is a
// mismatch, and an identical retry answers with the receipt and the plan
// that receipt names, never with the plan the caller rebuilt.
func (w *Workspace) registerBranchIntent(ctx context.Context, plan BranchPlan, consent Consent) (BranchIntent, error) {
	op := plan.Operation
	if !op.Valid() {
		return BranchIntent{}, fmt.Errorf("fileversion: the branch names no operation: %w", ErrInvalid)
	}
	if plan.Destination.CanonicalPath == "" || len(plan.Destination.MissingComponents) == 0 {
		return BranchIntent{}, fmt.Errorf("fileversion: the branch names no destination: %w", ErrInvalid)
	}
	obligation := plan.Obligation
	ask := &DirIntentAsk{
		Project:      w.project,
		SourceRef:    plan.RequestRef,
		Registration: plan.Registration,
		Copy:         plan.Copy,
		P:            plan.Source,
		TargetV:      plan.TargetV,
		TargetScope:  plan.Scope.Rules,
		Seal:         plan.Seal,
		Consent:      consent,
		Destination:  plan.Destination,
		NewCopyID:    plan.NewCopyID,
		NewT:         plan.NewT,
		NewLineName:  plan.LineName,
		Obligation:   &obligation,
		ConflictRef:  plan.ConflictRef,
	}
	askBytes, err := encodeCanonical(ask)
	if err != nil {
		return BranchIntent{}, fmt.Errorf("fileversion: encode the intent of the branch: %w", err)
	}
	var intent BranchIntent
	err = w.withProject(ctx, func(idx *index) error {
		// The approval of a branch that answers a start conflict names the
		// decision the conflict holds now: a superseded decision registers
		// nothing.
		if plan.ConflictRef != nil {
			if _, err := checkDecisionCurrent(idx, *plan.ConflictRef, consent.DecisionID); err != nil {
				return err
			}
		}
		if stored, done := idx.receipts[receiptKey{string(op), "dir_intent"}]; done {
			if !bytes.Equal(stored.ask, askBytes) {
				return fmt.Errorf("fileversion: the branch %q was already registered for another directory ask: %w",
					op, ErrOperationMismatch)
			}
			var out DirIntentOut
			if err := decodeCanonicalShape(stored.out, &out); err != nil {
				return err
			}
			var named DirIntentAsk
			if err := decodeCanonicalShape(stored.ask, &named); err != nil {
				return err
			}
			// The receipt is the answer: the plan it names is the plan
			// of record, whatever the caller rebuilt.
			plan.Destination = named.Destination
			plan.NewCopyID = named.NewCopyID
			plan.NewT = named.NewT
			plan.LineName = named.NewLineName
			plan.NewCopy = CopyState{CopyID: named.NewCopyID, Generation: 1}
			intent = BranchIntent{
				IntentID:  out.IntentID,
				IntentRef: foldedRef(idx, string(op), "dir_intent"),
				Status:    BranchRegistered,
				Plan:      plan,
				CopyCode:  out.CopyCode,
			}
			return nil
		}
		// The approval ran before this transaction: a cancellation it
		// recorded stops the registration here.
		if operationCancelled(idx, op) {
			return fmt.Errorf("fileversion: the branch %q was cancelled: %w", op, ErrBranchCancelled)
		}
		if _, exists := idx.ext.copies[plan.NewCopyID]; exists {
			return fmt.Errorf("fileversion: the copy %q is already registered: %w", plan.NewCopyID, ErrLineNameTaken)
		}
		if _, reserved := idx.ext.resPins[reservationSeat+"/"+plan.NewCopyID]; reserved {
			return fmt.Errorf("fileversion: the copy %q is reserved by another intent: %w", plan.NewCopyID, ErrLineNameTaken)
		}
		if _, bound := idx.ext.threads[threadKey(plan.NewT)]; bound {
			return fmt.Errorf("fileversion: the thread %q/%q is already bound: %w",
				plan.NewT.StoreNamespace, plan.NewT.ThreadID, ErrLineNameTaken)
		}
		if _, reserved := idx.ext.resPins[reservationThread+"/"+threadKey(plan.NewT)]; reserved {
			return fmt.Errorf("fileversion: the thread %q/%q is reserved by another intent: %w",
				plan.NewT.StoreNamespace, plan.NewT.ThreadID, ErrLineNameTaken)
		}
		// The target place is exclusive: two intents never reserve one
		// canonical destination, whatever copy, thread or line they name.
		if holders := idx.ext.resPins[reservationTarget+"/"+plan.Destination.CanonicalPath]; len(holders) > 0 {
			return fmt.Errorf("fileversion: the destination %s is reserved by another intent: %w",
				plan.Destination.CanonicalPath, ErrLineNameTaken)
		}
		if taken, where := branchLineNameTaken(idx, string(op), plan.LineName); taken {
			return fmt.Errorf("fileversion: the line name %q is taken by %s: %w", plan.LineName, where, ErrLineNameTaken)
		}
		if _, err := os.Lstat(plan.Destination.CanonicalPath); err == nil {
			return fmt.Errorf("fileversion: the destination %s already exists: %w",
				plan.Destination.CanonicalPath, ErrWriteConflict)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("fileversion: stat the destination %s: %w", plan.Destination.CanonicalPath, err)
		}
		code := idx.ext.nextCopyCode + 1
		partAsk := &PlanPartAsk{
			Project: w.project, OwnerOp: op, PlanID: string(switchPlanOp(op)), Index: 0, Rows: plan.Rows,
		}
		partOut := &PlanPartOut{
			AtUTCns: timeNow().UnixNano(), Digest: planPartDigest(plan.Rows), RowCount: uint64(len(plan.Rows)),
		}
		if _, err := w.appendSwitchRecord(switchPlanOp(op), partAsk, partOut, nil); err != nil {
			return err
		}
		// The line of the copy is opened at the completion; the intent
		// reserves its name and pins the target it opens at.
		out := &DirIntentOut{
			AtUTCns: timeNow().UnixNano(), NewCopyCodes: []uint64{code},
			IntentID: string(op), CopyCode: code,
		}
		result, err := w.appendSwitchRecord(op, ask, out, nil)
		if err != nil {
			return err
		}
		committed, ok := result.(*DirIntentOut)
		if !ok {
			return fmt.Errorf("fileversion: the intent committed %T", result)
		}
		intent = BranchIntent{
			IntentID:  committed.IntentID,
			IntentRef: foldedRef(idx, string(op), "dir_intent"),
			Status:    BranchRegistered,
			Plan:      plan,
			CopyCode:  committed.CopyCode,
		}
		return nil
	})
	if err != nil {
		return BranchIntent{}, err
	}
	return intent, nil
}

// BranchHandoff is the request to hand a registered branch over to the
// second phase.
type BranchHandoff struct {
	// Intent is the operation the intent was written under.
	Intent OperationID

	// Seat is the seat the intent was planned under. The handoff
	// releases it once the record is durable. A seat that was already
	// released is accepted: there is nothing left to release.
	Seat *Seat

	// Owner is the holder that hands the branch over.
	Owner Owner

	// SourceC is the copy the source was left at.
	SourceC CopyState

	// ExitRef names the run_exit record of the source run, StopRef the
	// proof that its writers stopped, OpeningRef the opening of the
	// source, EndSaveRef the savepoint that saved its round, and
	// SessionTerminalRef the confirmation of a cancelled session. An
	// idle interface operation names none of them.
	ExitRef, StopRef, OpeningRef, EndSaveRef, SessionTerminalRef *RecordRef
}

// HandoffBranch marks a registered branch ready for the second phase and
// releases the source seat.
//
// The record is written after the actual run, its workers and its
// writers exited and the required source cleanup completed: a duty that
// established a run must have exited it, hold no pending writer
// credential and have finished its end save. A duty that met a start
// conflict and chose a new directory finishes its files through the
// record that leaves the directory decision pending, and then the
// physical handoff may happen while the logical freeze of the duty
// stays. An idle interface operation asserts no source run.
//
// The handoff changes no source binding: the copy, its generation and
// its line stay where the save left them, and the conflict and
// cancellation barriers of the duty stay where they are. A retry
// answers with the record the operation committed. Once the record is
// durable the source seat is released.
func (w *Workspace) HandoffBranch(ctx context.Context, req BranchHandoff) (RecordRef, error) {
	if !req.Intent.Valid() {
		return RecordRef{}, fmt.Errorf("fileversion: the handoff names no intent: %w", ErrInvalid)
	}
	if req.Seat != nil && req.Seat.workspace != w {
		return RecordRef{}, fmt.Errorf("fileversion: the seat belongs to another workspace: %w", ErrInvalid)
	}
	handoffOp := OperationID(string(req.Intent) + ":handoff")
	var ref RecordRef
	err := w.withProject(ctx, func(idx *index) error {
		if info, ok := idx.ext.records[recordKey(string(handoffOp), "dir_handoff")]; ok {
			ref = RecordRef{Seq: info.Seq, Op: string(handoffOp), Step: "dir_handoff"}
			return nil
		}
		if operationCancelled(idx, req.Intent) {
			return fmt.Errorf("fileversion: the branch %q was cancelled: %w", req.Intent, ErrBranchCancelled)
		}
		intentRef := RecordRef{Op: string(req.Intent), Step: "dir_intent"}
		intent, err := idx.resolveRef(intentRef)
		if err != nil {
			return fmt.Errorf("fileversion: the branch %q has no intent: %w", req.Intent, err)
		}
		if intent.Kind != "dir_intent" {
			return fmt.Errorf("fileversion: the branch %q is a %s record: %w", req.Intent, intent.Kind, ErrInvalid)
		}
		state := idx.ext.dirs[string(req.Intent)]
		if state == nil {
			return fmt.Errorf("fileversion: the branch %q is not registered: %w", req.Intent, ErrNotFound)
		}
		if state.Stage != "intent" {
			return fmt.Errorf("fileversion: the branch %q is in the stage %q, not intent: %w",
				req.Intent, state.Stage, ErrPendingWork)
		}
		var ask DirIntentAsk
		stored, ok := idx.receipts[receiptKey{string(req.Intent), "dir_intent"}]
		if !ok {
			return fmt.Errorf("fileversion: the intent of %q is not in the log: %w", req.Intent, ErrNotFound)
		}
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			return err
		}
		if req.Seat != nil && req.Seat.copyID != ask.Copy.CopyID {
			return fmt.Errorf("fileversion: the seat holds the copy %q, the intent reads %q: %w",
				req.Seat.copyID, ask.Copy.CopyID, ErrInvalid)
		}
		if req.SourceC != (CopyState{}) && req.SourceC != ask.Copy {
			return fmt.Errorf("fileversion: the handoff names the copy %q at generation %d, the intent reads %q at generation %d: %w",
				req.SourceC.CopyID, req.SourceC.Generation, ask.Copy.CopyID, ask.Copy.Generation, ErrGenerationChanged)
		}
		if err := checkBranchSourceFinished(idx, &ask, req); err != nil {
			return err
		}
		out := &DirHandoffOut{AtUTCns: timeNow().UnixNano()}
		handoff := &DirHandoffAsk{
			Project:            w.project,
			IntentRef:          RecordRef{Seq: intent.Seq, Op: string(req.Intent), Step: "dir_intent"},
			Owner:              req.Owner,
			SourceC:            ask.Copy,
			ExitRef:            req.ExitRef,
			StopRef:            req.StopRef,
			OpeningRef:         req.OpeningRef,
			EndSaveRef:         req.EndSaveRef,
			SessionTerminalRef: req.SessionTerminalRef,
		}
		if _, err := w.appendSwitchRecord(handoffOp, handoff, out, nil); err != nil {
			return err
		}
		ref = foldedRef(idx, string(handoffOp), "dir_handoff")
		return nil
	})
	if err != nil {
		return RecordRef{}, err
	}
	if req.Seat != nil {
		if err := req.Seat.Release(ctx); err != nil {
			return ref, err
		}
	}
	return ref, nil
}

// checkBranchSourceFinished checks that the source of a branch has no
// work left.
//
// The writers come first and know nothing of the run: a program of the
// copy that still holds a redeemed credential may change the tree,
// whether or not a run of the duty was ever established. A duty that
// never established a run then has nothing else to wait for. A duty
// that established one must have exited it. An ordinary branch needs
// the end save of the duty: the savepoint that finished it, named by the
// handoff. A branch that answers a start conflict needs the record that
// says the files of the source are finished while the directory decision
// waits, and the confirmation that the cancelled session settled: the
// redirect of the duty in its settled stage with a terminal proof. The
// logical freeze of the duty stays until the directory completes or the
// decision is revoked.
func checkBranchSourceFinished(idx *index, ask *DirIntentAsk, req BranchHandoff) error {
	for name, ref := range map[string]*RecordRef{
		"exit": req.ExitRef, "stop": req.StopRef, "opening": req.OpeningRef, "end save": req.EndSaveRef,
	} {
		if ref == nil {
			continue
		}
		info, err := idx.resolveRef(*ref)
		if err != nil {
			return fmt.Errorf("fileversion: the %s reference of the handoff does not resolve: %w", name, err)
		}
		want := map[string]string{"exit": "run_exit", "stop": "stopped", "opening": "boundary_open", "end save": "obligation_finish"}[name]
		if info.Kind != want {
			return fmt.Errorf("fileversion: the %s reference of the handoff is a %s record, not %s: %w",
				name, info.Kind, want, ErrInvalid)
		}
	}
	for _, program := range idx.ext.programs {
		if program.Copy.CopyID != ask.Copy.CopyID {
			continue
		}
		if credential, pending := idx.pendingProgramWriter(program.InstanceID); pending {
			return fmt.Errorf("fileversion: the program %q still holds the credential %q: %w",
				program.InstanceID, credential, ErrStopPending)
		}
	}
	if ask.Obligation == nil {
		return nil
	}
	duty, ok := idx.ext.obligations[string(*ask.Obligation)]
	if !ok {
		return fmt.Errorf("fileversion: the duty %q of the intent is not open: %w", *ask.Obligation, ErrNotFound)
	}
	if !duty.Established {
		// An idle interface operation asserts no source run.
		return nil
	}
	if !duty.Exited {
		return fmt.Errorf("fileversion: the run of the duty %q has not exited: %w", *ask.Obligation, ErrPendingWork)
	}
	if ask.ConflictRef != nil {
		if !duty.SourceDone && !duty.Finished {
			return fmt.Errorf("fileversion: the source of the duty %q is not finished: %w", *ask.Obligation, ErrSavePending)
		}
		return checkDutySessionSettled(idx, *ask.Obligation, req.SessionTerminalRef)
	}
	if !duty.Finished {
		return fmt.Errorf("fileversion: the end save of the duty %q is not complete: %w", *ask.Obligation, ErrSavePending)
	}
	if req.EndSaveRef == nil {
		return fmt.Errorf("fileversion: the handoff names no end save of the duty %q: %w", *ask.Obligation, ErrInvalid)
	}
	return nil
}

// checkBranchSessionConfirmation checks that the cancelled session of the
// duty settled: the confirmation is the redirect_confirmed record of the
// duty's redirect in a settled stage, and it carries a terminal proof of
// the session or a proof that no run started. Any other record named in
// its place proves nothing.
func checkBranchSessionConfirmation(idx *index, ask *DirIntentAsk, req BranchHandoff) error {
	if req.SessionTerminalRef == nil {
		return fmt.Errorf("fileversion: the cancelled run of the duty %q has no session confirmation: %w",
			*ask.Obligation, ErrSavePending)
	}
	info, err := idx.resolveRef(*req.SessionTerminalRef)
	if err != nil {
		return fmt.Errorf("fileversion: the session confirmation of the handoff does not resolve: %w", err)
	}
	if info.Kind != "redirect_confirmed" {
		return fmt.Errorf("fileversion: the session confirmation of the handoff is a %s record, not a redirect_confirmed: %w",
			info.Kind, ErrInvalid)
	}
	var confirmed RedirectConfirmedAsk
	if err := idx.receiptInto(info.Op, info.Step, &confirmed, nil); err != nil {
		return err
	}
	if confirmed.Obligation != *ask.Obligation {
		return fmt.Errorf("fileversion: the session confirmation belongs to the duty %q, not %q: %w",
			confirmed.Obligation, *ask.Obligation, ErrInvalid)
	}
	if confirmed.Stage != "S" && confirmed.Stage != "D" {
		return fmt.Errorf("fileversion: the redirect of the duty %q is in the stage %q, not settled: %w",
			*ask.Obligation, confirmed.Stage, ErrSavePending)
	}
	if confirmed.TerminalRef == nil && confirmed.NoStartProof == nil {
		return fmt.Errorf("fileversion: the redirect of the duty %q confirms no terminal state: %w",
			*ask.Obligation, ErrSavePending)
	}
	return nil
}

// BranchMaterialize is the request of the second phase of a branch.
type BranchMaterialize struct {
	// Intent is the operation the intent was written under.
	Intent OperationID

	// Capacity holds the reservations of the materialization. Without
	// it the branch reserves nothing and the preparation refuses.
	Capacity *CapacityManager

	// Limits are the bounds of the writes of the materialization.
	Limits CaptureLimits
}

// BranchOutcome is what the second phase of a branch produced.
type BranchOutcome struct {
	// Completed reports that the completion record is durable.
	Completed bool

	// IntentRef, PrepareRef and CompleteRef are the references of the
	// intent, the preparation and the completion records.
	IntentRef, PrepareRef, CompleteRef RecordRef

	// Copy is the new copy: its identifier, its registration and
	// generation one. Code is the number the intent reserved for it.
	Copy CopyState
	Code uint64

	// Line and Node are the new line and the pinned node it points at.
	Line LineID
	Node NodeID

	// Thread is the thread key the completion bound to the copy.
	Thread ThreadRef

	// Registration is the durable identity of the destination root, and
	// Destination its canonical path.
	Registration Registration
	Destination  string

	// Components are the containers the phase created and confirmed.
	Components int

	// Writes are the receipts of the verified writes, in order.
	Writes []WriteReceipt
}

// branchHint is what the second phase reads before it takes a lock: the
// two copies whose locks it has to take. A read before the locks is a
// hint only; everything is checked again under them.
type branchHint struct {
	sourceCopy string
	newCopy    string
}

// MaterializeBranch materializes a registered and handed-off branch and
// publishes the new copy.
//
// The phase starts with no copy lock. It takes the root registry lock,
// then the copy locks of the source and of the new copy in ascending
// copy order, and it holds them through the bounded materialization. The
// project lock is the innermost one: every record and every write of the
// write service takes it and releases it, and nothing under the outer
// locks ever waits for it while holding it.
//
// An existing completion answers first. Otherwise the phase checks the
// handoff, the cancellation, the physical identity and the generation of
// the source, the private reservations of the intent, the fresh thread
// key, every pinned target object, the capacity, the absence of the
// destination and its nonoverlap with every registration, and nothing
// under these locks waits for the user. The preparation is then
// recorded, every approved missing container is created exclusively and
// confirmed before anything goes into it, the pinned node is
// materialized through the write service, the destination is
// inventoried, and the new copy is published with its thread binding in
// one completion record. The source copy and its session do not change.
func (w *Workspace) MaterializeBranch(ctx context.Context, req BranchMaterialize) (BranchOutcome, error) {
	if !req.Intent.Valid() {
		return BranchOutcome{}, fmt.Errorf("fileversion: the materialization names no intent: %w", ErrInvalid)
	}
	if req.Capacity == nil {
		return BranchOutcome{}, fmt.Errorf("fileversion: the branch reserves no capacity: %w", ErrReserveUnavailable)
	}
	// The phase starts with no lock: a handle that holds a copy lock or
	// the project lock is refused the registry lock instead of waiting.
	if w.holdsInnerLock() {
		return BranchOutcome{}, lockOrderError("the root registry lock")
	}
	hint, err := w.branchHint(ctx, req.Intent)
	if err != nil {
		return BranchOutcome{}, err
	}
	releaseRegistry, err := w.acquireRegistry(ctx)
	if err != nil {
		return BranchOutcome{}, err
	}
	defer releaseRegistry()
	copies := []string{hint.sourceCopy, hint.newCopy}
	slices.Sort(copies)
	var releases []func()
	defer func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}()
	for _, copyID := range copies {
		release, err := branchAcquireCopy(w, ctx, copyID)
		if err != nil {
			return BranchOutcome{}, err
		}
		releases = append(releases, release)
	}
	key := seatKey{repo: w.store.info.id, copyID: hint.newCopy}
	if err := claimSeat(key); err != nil {
		return BranchOutcome{}, err
	}
	defer releaseSeat(key)
	if outcome, done, err := w.branchCompletion(ctx, req.Intent); done || err != nil {
		return outcome, err
	}
	if err := w.store.withReadIndex(ctx, func(idx *index) error {
		return checkBranchIntentExits(idx, req.Intent)
	}); err != nil {
		return BranchOutcome{}, err
	}
	prepared, err := w.prepareBranch(ctx, req, hint)
	if err != nil {
		return BranchOutcome{}, err
	}
	place, err := w.createBranchPlace(ctx, prepared)
	if err != nil {
		return BranchOutcome{}, err
	}
	defer func() { _ = place.root.Close() }()
	if err := cutBranch(branchCutPlace); err != nil {
		return BranchOutcome{}, err
	}
	if err := w.registerBranchCopy(ctx, prepared, place); err != nil {
		return BranchOutcome{}, err
	}
	if err := cutBranch(branchCutCopy); err != nil {
		return BranchOutcome{}, err
	}
	writes, err := w.materializeBranch(ctx, prepared, place, req.Limits)
	if err != nil {
		return BranchOutcome{}, err
	}
	if err := inventoryBranch(prepared, place, writes); err != nil {
		return BranchOutcome{}, err
	}
	if err := cutBranch(branchCutWrites); err != nil {
		return BranchOutcome{}, err
	}
	if err := cutBranch(branchCutBeforeComplete); err != nil {
		return BranchOutcome{}, err
	}
	return w.completeBranch(ctx, prepared, place, writes)
}

// holdsInnerLock reports whether the handle holds a lock the registry
// lock is outer to. The hint below reads the ledger under the project
// lock, so a handle that already holds one must be refused before that
// read instead of waiting for its own lock.
func (w *Workspace) holdsInnerLock() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.held.registry || len(w.held.copies) > 0 || w.held.project
}

// branchHint reads the two copies of an intent before any lock is taken.
func (w *Workspace) branchHint(ctx context.Context, intent OperationID) (branchHint, error) {
	var hint branchHint
	err := w.store.withReadIndex(ctx, func(idx *index) error {
		stored, ok := idx.receipts[receiptKey{string(intent), "dir_intent"}]
		if !ok {
			return fmt.Errorf("fileversion: the branch %q has no intent: %w", intent, ErrNotFound)
		}
		var ask DirIntentAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			return err
		}
		hint = branchHint{sourceCopy: ask.Copy.CopyID, newCopy: ask.NewCopyID}
		return nil
	})
	return hint, err
}

// branchCompletion returns the completion an operation already committed.
//
// The receipt is the whole answer: the writes the materialization
// verified and the components it confirmed are read back from the log,
// so a retry reports the original publication and not an empty one.
func (w *Workspace) branchCompletion(ctx context.Context, intent OperationID) (BranchOutcome, bool, error) {
	var outcome BranchOutcome
	done := false
	err := w.withProject(ctx, func(idx *index) error {
		info, ok := idx.ext.records[recordKey(string(intent)+":complete", "dir_complete")]
		if !ok {
			return nil
		}
		stored, ok := idx.receipts[receiptKey{string(intent) + ":complete", "dir_complete"}]
		if !ok {
			return fmt.Errorf("fileversion: the completion of %q is not in the log: %w", intent, ErrNotFound)
		}
		var ask DirCompleteAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			return err
		}
		var out DirCompleteOut
		if err := decodeCanonicalShape(stored.out, &out); err != nil {
			return err
		}
		intentInfo := idx.ext.records[recordKey(string(intent), "dir_intent")]
		prepareInfo := idx.ext.records[recordKey(string(intent)+":prepare", "dir_prepare")]
		outcome = BranchOutcome{
			Completed:    true,
			IntentRef:    RecordRef{Seq: intentInfo.Seq, Op: string(intent), Step: "dir_intent"},
			PrepareRef:   RecordRef{Seq: prepareInfo.Seq, Op: string(intent) + ":prepare", Step: "dir_prepare"},
			CompleteRef:  RecordRef{Seq: info.Seq, Op: string(intent) + ":complete", Step: "dir_complete"},
			Copy:         CopyState{CopyID: ask.Bind.CopyID, RegistrationID: ask.FinalR.RegistrationID, Generation: ask.Bind.NewGeneration},
			Code:         out.CopyCode,
			Line:         out.Line,
			Node:         ask.PinnedNode,
			Thread:       ask.NewT,
			Registration: ask.FinalR,
			Destination:  ask.FinalR.CanonicalPath,
		}
		identityOp := OperationID(string(intent) + ":identity")
		for ordinal := uint64(1); ; ordinal++ {
			receipt, ok := receiptOf(idx, identityOp, ordinal)
			if !ok {
				break
			}
			outcome.Writes = append(outcome.Writes, receiptFromAsk(receipt))
		}
		for position := uint64(0); ; position++ {
			component := string(ChildOperationID(intent, "component", position))
			if _, ok := idx.ext.records[recordKey(component, "dir_identity")]; !ok {
				break
			}
			outcome.Components++
		}
		if _, ok := idx.ext.records[recordKey(string(identityOp), "dir_identity")]; ok {
			outcome.Components++
		}
		done = true
		return nil
	})
	return outcome, done, err
}

// branchPreparation is what the second phase settled before it creates
// anything: the intent, its plan rows and data, the handoff and the
// preparation references, the reservations and the new copy's state.
type branchPreparation struct {
	intent    DirIntentAsk
	intentRef RecordRef
	handoff   RecordRef
	prepare   RecordRef
	reserve   RecordRef
	reserved  []string
	rows      []switchRow
	newCopy   CopyState

	// node is the pinned target the new copy shows, with its tree; the
	// line opens at the completion. code is the number the intent
	// reserved for the copy.
	node NodeID
	tree string
	code uint64
}

// prepareBranch checks the intent under the locks of the second phase
// and records the preparation.
func (w *Workspace) prepareBranch(ctx context.Context, req BranchMaterialize, hint branchHint) (branchPreparation, error) {
	op := req.Intent
	var prepared branchPreparation
	err := w.withProject(ctx, func(idx *index) error {
		if operationCancelled(idx, op) {
			return fmt.Errorf("fileversion: the branch %q was cancelled: %w", op, ErrBranchCancelled)
		}
		intentInfo, ok := idx.ext.records[recordKey(string(op), "dir_intent")]
		if !ok {
			return fmt.Errorf("fileversion: the branch %q has no intent: %w", op, ErrNotFound)
		}
		stored, ok := idx.receipts[receiptKey{string(op), "dir_intent"}]
		if !ok {
			return fmt.Errorf("fileversion: the intent of %q is not in the log: %w", op, ErrNotFound)
		}
		var ask DirIntentAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			return err
		}
		if ask.Copy.CopyID != hint.sourceCopy || ask.NewCopyID != hint.newCopy {
			return fmt.Errorf("fileversion: the locks were taken for the copies %q and %q, the intent names %q and %q: %w",
				hint.sourceCopy, hint.newCopy, ask.Copy.CopyID, ask.NewCopyID, ErrInvalid)
		}
		// A decision superseded after the intent was registered authorizes
		// no destination work: the materialization stops before it creates
		// anything.
		if ask.ConflictRef != nil {
			if _, err := checkDecisionCurrent(idx, *ask.ConflictRef, ask.Consent.DecisionID); err != nil {
				return err
			}
		}
		state := idx.ext.dirs[string(op)]
		if state == nil {
			return fmt.Errorf("fileversion: the branch %q is not registered: %w", op, ErrNotFound)
		}
		// A prepared branch is an interrupted attempt of this very
		// operation: its records answer the retry and the place is
		// continued, never started twice.
		if state.Stage != "handoff" && state.Stage != "prepared" {
			return fmt.Errorf("fileversion: the branch %q is in the stage %q, not handoff: %w", op, state.Stage, ErrPendingWork)
		}
		var out DirIntentOut
		if err := decodeCanonicalShape(stored.out, &out); err != nil {
			return err
		}
		handoffInfo, ok := idx.ext.records[recordKey(string(op)+":handoff", "dir_handoff")]
		if !ok {
			return fmt.Errorf("fileversion: the branch %q has no handoff: %w", op, ErrPendingWork)
		}
		// The source physical identity and generation are the ones the
		// intent named. The source copy keeps its binding; only a
		// same-generation save may have moved its node since.
		source, ok := idx.ext.copies[ask.Copy.CopyID]
		if !ok {
			return fmt.Errorf("fileversion: the source copy %q is not registered: %w", ask.Copy.CopyID, ErrNotFound)
		}
		if source.Generation != ask.Copy.Generation {
			return fmt.Errorf("fileversion: the source copy %q is at generation %d, the intent named %d: %w",
				ask.Copy.CopyID, source.Generation, ask.Copy.Generation, ErrGenerationChanged)
		}
		if source.Registration != ask.Registration {
			return fmt.Errorf("fileversion: the source copy %q belongs to another root: %w", ask.Copy.CopyID, ErrRootChanged)
		}
		// The private reservations of the intent are still held by it.
		for _, held := range []string{
			reservationSeat + "/" + ask.NewCopyID,
			reservationTarget + "/" + ask.Destination.CanonicalPath,
			reservationThread + "/" + threadKey(ask.NewT),
		} {
			if !idx.ext.resPins[held][string(op)] {
				return fmt.Errorf("fileversion: the intent %q no longer holds its reservation %s: %w", op, held, ErrInvalid)
			}
		}
		// The thread key is fresh: nothing before the completion binds
		// it, so a bound key belongs to somebody else.
		if _, bound := idx.ext.threads[threadKey(ask.NewT)]; bound {
			return fmt.Errorf("fileversion: the thread %q/%q is already bound: %w",
				ask.NewT.StoreNamespace, ask.NewT.ThreadID, ErrLineNameTaken)
		}
		if _, exists := idx.ext.copies[ask.NewCopyID]; exists {
			if _, ours := idx.ext.records[recordKey(string(op)+":copy", "copy_register")]; !ours {
				return fmt.Errorf("fileversion: the copy %q is already registered: %w", ask.NewCopyID, ErrLineNameTaken)
			}
		}
		if !idx.alive(ask.P) || !idx.alive(ask.TargetV.NodeID) {
			return fmt.Errorf("fileversion: a node the intent %q pinned is not alive: %w", op, ErrNotFound)
		}
		// The target the intent pinned is the content the copy shows; the
		// line it opens at the completion does not exist yet, and the
		// name it will carry is still free.
		target := idx.nodes[ask.TargetV.NodeID]
		if target == nil || target.deleted {
			return fmt.Errorf("fileversion: the target %v of the intent %q is not alive: %w", ask.TargetV.NodeID, op, ErrNotFound)
		}
		// The name the intent reserved is free, unless this operation itself
		// still owns the line it committed: a retry after the cut that
		// follows the line commit finds that line installed under the name
		// and must reach the idempotent commit instead of being refused as
		// a taken name. A line renamed away since no longer holds the name:
		// the name is checked again like any other, and a retry that would
		// reach the completion with a line of another name is refused here
		// instead of as a corrupt completion record.
		if line, node, ours := idx.lineOfCommit(string(op) + ":line"); !ours || line != idx.names[ask.NewLineName] {
			if taken, where := branchLineNameTaken(idx, string(op), ask.NewLineName); taken {
				return fmt.Errorf("fileversion: the line name %q is taken by %s: %w", ask.NewLineName, where, ErrLineNameTaken)
			}
			if ours {
				return fmt.Errorf("fileversion: the line %v of the operation no longer holds the name %q: %w",
					line, ask.NewLineName, ErrInvalid)
			}
		} else if head := idx.lines[line].Head; head != node {
			// A node committed on the new line after the cut moved its head
			// past the node the completion expects to publish.
			return fmt.Errorf("fileversion: the line %v of the operation advanced from node %v to %v after the cut: %w",
				line, node, head, ErrLineAdvanced)
		}
		prepared.node = ask.TargetV.NodeID
		prepared.tree = target.root.String()
		prepared.code = out.CopyCode
		prepared.intent = ask
		prepared.intentRef = RecordRef{Seq: intentInfo.Seq, Op: string(op), Step: "dir_intent"}
		prepared.handoff = RecordRef{Seq: handoffInfo.Seq, Op: string(op) + ":handoff", Step: "dir_handoff"}
		return nil
	})
	if err != nil {
		return branchPreparation{}, err
	}
	// Every pinned target object is read back before anything is created.
	// The pinned node is the node the new copy shows; it holds the tree
	// of the exact target.
	target, err := w.verifySwitchTarget(ctx, prepared.node)
	if err != nil {
		return branchPreparation{}, err
	}
	// The source root still is the physical object the intent named.
	if err := verifyRegistration(prepared.intent.Registration); err != nil {
		return branchPreparation{}, err
	}
	rows, err := w.branchRowsFromPlan(ctx, prepared.intent, target)
	if err != nil {
		return branchPreparation{}, err
	}
	if err := preflightBranch(rows, req.Limits); err != nil {
		return branchPreparation{}, err
	}
	reserved, err := w.reserveBranchCapacity(ctx, op, prepared.intent, rows, req)
	if err != nil {
		return branchPreparation{}, err
	}
	prepared.rows = rows
	prepared.reserved = reserved
	prepared.newCopy = CopyState{CopyID: prepared.intent.NewCopyID, Generation: 1}
	// The destination is absent, or an interrupted attempt of this
	// operation confirmed exactly what exists. Nothing here overlaps a
	// registration, live, offline or unpublished.
	if err := w.checkBranchPlace(ctx, op, prepared.intent.Destination); err != nil {
		return branchPreparation{}, err
	}
	if err := cutBranch(branchCutBeforePrepare); err != nil {
		return branchPreparation{}, err
	}
	prepareOp := OperationID(string(op) + ":prepare")
	var prepare RecordRef
	err = w.withProject(ctx, func(idx *index) error {
		// The cancellation races this record in the ledger: both append
		// under the project lock, so whichever lands first decides. A
		// cancellation already in the log stops the preparation here, in
		// the transaction that would record it, and never after it.
		if operationCancelled(idx, op) {
			return fmt.Errorf("fileversion: the branch %q was cancelled: %w", op, ErrBranchCancelled)
		}
		if err := checkBranchDutyExits(idx, &prepared.intent); err != nil {
			return err
		}
		ask := &DirPrepareAsk{
			Project:        w.project,
			IntentRef:      prepared.intentRef,
			HandoffRef:     prepared.handoff,
			SourceR:        prepared.intent.Registration,
			SourceC:        prepared.intent.Copy,
			Destination:    prepared.intent.Destination,
			Seal:           prepared.intent.Seal,
			ReservationIDs: reserved,
		}
		out := &DirPrepareOut{AtUTCns: timeNow().UnixNano()}
		if _, err := w.appendSwitchRecord(prepareOp, ask, out, nil); err != nil {
			return err
		}
		prepare = foldedRef(idx, string(prepareOp), "dir_prepare")
		return nil
	})
	if err != nil {
		return branchPreparation{}, err
	}
	prepared.prepare = prepare
	if info, ok := w.recordRef(ctx, string(op)+":reserve", "reserve"); ok {
		prepared.reserve = info
	}
	return prepared, nil
}

// verifyRegistration checks that a registered root still is the physical
// object its registration names.
func verifyRegistration(reg Registration) error {
	canonical, identity, fsID, err := resolveRootPath(reg.CanonicalPath)
	if err != nil {
		return fmt.Errorf("fileversion: the root %s of the registration %q: %w",
			reg.CanonicalPath, reg.RegistrationID, err)
	}
	registered, ok := parseIdentity(reg.PersistentRootHandle)
	if !ok {
		return fmt.Errorf("fileversion: the registration %q has no usable handle: %w", reg.RegistrationID, ErrCorruptLog)
	}
	if canonical != reg.CanonicalPath || identity != registered || fsID != reg.FsID {
		return fmt.Errorf("fileversion: the root %s is no longer the registered root %q: %w",
			reg.CanonicalPath, reg.RegistrationID, ErrRootChanged)
	}
	marker, err := readRootMarker(canonical)
	if err != nil || marker != reg.MarkerID {
		return fmt.Errorf("fileversion: the root %s carries another marker: %w", canonical, ErrRootChanged)
	}
	return nil
}

// branchRowsFromPlan validates the sealed rows of an intent against the
// pinned target and turns them into the rows the write service gets.
//
// From an empty destination every target file is created and every
// ancestor of a target file is an approved parent. A row that deletes,
// replaces or names a path outside the target, a row that expects a
// present state, a parent the approval does not name and a target path
// the plan omits all refuse the materialization before anything is
// created. The bytes of a row come from the object store, never from a
// site.
func (w *Workspace) branchRowsFromPlan(ctx context.Context, intent DirIntentAsk, target []ManifestEntry) ([]switchRow, error) {
	partInfo, ok := w.recordRef(ctx, string(switchPlanOp(OperationID(intent.SourceRef.Op))), "plan_part")
	if !ok || intent.Seal.PlanID != string(switchPlanOp(OperationID(intent.SourceRef.Op))) {
		return nil, fmt.Errorf("fileversion: the intent %q seals no recorded plan: %w", intent.SourceRef.Op, ErrApprovalStale)
	}
	var part PlanPartAsk
	err := w.store.withReadIndex(ctx, func(idx *index) error {
		stored, ok := idx.receipts[receiptKey{partInfo.Op, "plan_part"}]
		if !ok {
			return fmt.Errorf("fileversion: the plan part of %q is not in the log: %w", partInfo.Op, ErrNotFound)
		}
		return decodeCanonicalShape(stored.ask, &part)
	})
	if err != nil {
		return nil, err
	}
	seal, err := SealPlanRows(part.PlanID, part.Rows)
	if err != nil {
		return nil, err
	}
	if seal.Digest != intent.Seal.Digest || seal.RowCount != intent.Seal.RowCount {
		return nil, fmt.Errorf("fileversion: the intent seals %q, the recorded rows seal %q: %w",
			intent.Seal.Digest, seal.Digest, ErrApprovalStale)
	}
	desired := map[string]Entry{}
	for _, entry := range target {
		desired[entry.Path] = entry.Entry
	}
	parents := map[string]bool{}
	for name := range desired {
		for current := path.Dir(name); current != "." && current != "/"; current = path.Dir(current) {
			parents[current] = true
		}
	}
	seen := make(map[string]bool, len(part.Rows))
	rows := make([]switchRow, 0, len(part.Rows))
	for _, approved := range part.Rows {
		if len(approved.AllowedActions) != 1 {
			return nil, fmt.Errorf("fileversion: the row of %q names %d actions: %w", approved.Path, len(approved.AllowedActions), ErrInvalid)
		}
		if seen[approved.Path] {
			return nil, fmt.Errorf("fileversion: the plan repeats the path %q: %w", approved.Path, ErrInvalid)
		}
		seen[approved.Path] = true
		action := approved.AllowedActions[0]
		if approved.ExpectedF.Type != fileTypeAbsent {
			return nil, fmt.Errorf("fileversion: the row %q expects a present state on an empty destination: %w", approved.Path, ErrInvalid)
		}
		if err := validChangePath(approved.Path); err != nil {
			return nil, fmt.Errorf("fileversion: the row %q names an unusable path: %w", approved.Path, ErrInvalid)
		}
		row := switchRow{path: approved.Path, action: action, row: approved}
		switch action {
		case writeActionEnsureParent:
			if !parents[approved.Path] {
				return nil, fmt.Errorf("fileversion: the parent row %q is no ancestor of a target file: %w", approved.Path, ErrInvalid)
			}
			if approved.DesiredF == nil || approved.DesiredF.Type != fileTypeDirectory || approved.DesiredF.Mode == 0 {
				return nil, fmt.Errorf("fileversion: the parent row %q names no directory mode: %w", approved.Path, ErrInvalid)
			}
			if !slices.Contains(approved.AllowedNewParents, approved.Path) {
				return nil, fmt.Errorf("fileversion: the approval does not name the parent %q: %w", approved.Path, ErrApprovalStale)
			}
			row.mode = approved.DesiredF.Mode
		case writeActionCreate:
			want, inTarget := desired[approved.Path]
			if !inTarget {
				return nil, fmt.Errorf("fileversion: the row %q is not a path of the target: %w", approved.Path, ErrInvalid)
			}
			blob := want.Hash.String()
			wantState := FileState{Type: fileTypeRegular, Blob: &blob, Size: want.Size, Mode: want.Mode}
			if approved.DesiredF == nil || !sameFileState(*approved.DesiredF, wantState) {
				return nil, fmt.Errorf("fileversion: the row %q does not match the target's file state: %w", approved.Path, ErrInvalid)
			}
			data, err := w.captureBlob(blob)
			if err != nil {
				return nil, fmt.Errorf("fileversion: read the target object of %q: %w", approved.Path, err)
			}
			row.data = data
			row.mode = want.Mode
		default:
			return nil, fmt.Errorf("fileversion: the row %q takes the action %q: %w", approved.Path, action, ErrInvalid)
		}
		rows = append(rows, row)
	}
	for name := range desired {
		if !seen[name] {
			return nil, fmt.Errorf("fileversion: the plan omits the target path %q: %w", name, ErrInvalid)
		}
	}
	for parent := range parents {
		if !seen[parent] {
			return nil, fmt.Errorf("fileversion: the plan omits the parent %q: %w", parent, ErrInvalid)
		}
	}
	return rows, nil
}

// preflightBranch checks the bounds of the rows before the first write.
func preflightBranch(rows []switchRow, limits CaptureLimits) error {
	if limits.MaxPaths > 0 && int64(len(rows)) > limits.MaxPaths {
		return fmt.Errorf("fileversion: the plan names %d paths, past the bound of %d: %w", len(rows), limits.MaxPaths, ErrOutputLimit)
	}
	if limits.MaxWrites > 0 && int64(len(rows)) > limits.MaxWrites {
		return fmt.Errorf("fileversion: the plan names %d writes, past the bound of %d: %w", len(rows), limits.MaxWrites, ErrOutputLimit)
	}
	for _, row := range rows {
		if row.action != writeActionCreate {
			continue
		}
		pastLimit := limits.MaxFileBytes > 0 && int64(len(row.data)) > limits.MaxFileBytes
		pastRow := row.row.MaxNewBytes > 0 && int64(len(row.data)) > row.row.MaxNewBytes
		if pastLimit || pastRow {
			return fmt.Errorf("fileversion: the new content of %q is %d bytes, past the bound of the row or of the limits: %w",
				row.path, len(row.data), ErrOutputLimit)
		}
	}
	return nil
}

// reserveBranchCapacity reserves the space the materialization needs.
//
// The bytes the new content takes and the inodes it needs are allocated
// before the first write, for the workspace and for the recovery space.
// The reservation belongs to the operation of the branch, whose records
// so far are the request and the intent.
func (w *Workspace) reserveBranchCapacity(ctx context.Context, op OperationID, intent DirIntentAsk, rows []switchRow,
	req BranchMaterialize) ([]string, error) {
	var need int64
	var inodes uint64
	for _, row := range rows {
		if row.action != writeActionCreate && row.action != writeActionEnsureParent {
			continue
		}
		need += int64(len(row.data))
		inodes++
	}
	allocations := make([]Allocation, 0, 2)
	for _, class := range []string{"workspace", "recovery"} {
		arena, ok := req.Capacity.plan.arenaOf(class)
		if !ok {
			return nil, fmt.Errorf("fileversion: the %s class has no arena: %w", class, ErrUnsupported)
		}
		allocations = append(allocations, Allocation{
			ReservationID:   switchReservationID(op, class),
			FsID:            arena.FsID,
			Class:           class,
			ArenaID:         arena.ArenaID,
			AllocatedBytes:  need,
			AllocatedInodes: inodes,
		})
	}
	ask := ReserveAsk{
		Project:     w.project,
		OwnerOp:     op,
		Copy:        intent.Copy,
		Limits:      req.Limits,
		Allocations: allocations,
	}
	out, err := req.Capacity.reserveWith(ctx, w.store, string(op)+":reserve", ask,
		func(idx *index) error {
			return checkOperationNotCancelled(idx, op)
		})
	if err != nil {
		return nil, err
	}
	return out.ReservationIDs, nil
}

// checkBranchPlace checks the destination of an intent before anything
// is created: the ancestor still is the object the intent resolved, every
// registration is clear of the destination, and the destination and its
// missing components either do not exist or are confirmed by an earlier
// attempt of this very operation. A directory that exists without a
// confirmation of this operation is never adopted, not even when it is
// empty.
func (w *Workspace) checkBranchPlace(ctx context.Context, op OperationID, dest Destination) error {
	if len(dest.MissingComponents) == 0 {
		return fmt.Errorf("fileversion: the destination %s exists since the intent: %w", dest.CanonicalPath, ErrWriteConflict)
	}
	canonical, identity, fsID, err := resolveRootPath(dest.ExistingAncestorPath)
	if err != nil {
		return fmt.Errorf("fileversion: resolve the ancestor of the destination: %w", err)
	}
	if canonical != dest.ExistingAncestorPath || identity.handle() != dest.AncestorHandle || fsID != dest.AncestorFsID {
		return fmt.Errorf("fileversion: the ancestor %s of the destination was replaced: %w", dest.ExistingAncestorPath, ErrRootChanged)
	}
	file, err := w.registry.read()
	if err != nil {
		return err
	}
	// A registration this very operation confirmed is the destination
	// itself resumed, not an obstacle; every other registration has to
	// be clear of the destination by path and by physical ancestry: a
	// registered root that was renamed away from its recorded path still
	// holds its directories, and a destination under one of them overlaps
	// it whatever the paths say.
	own, err := w.confirmedRootHandle(ctx, op, dest)
	if err != nil {
		return err
	}
	for _, root := range file.Roots {
		if own != "" && root.Registration.PersistentRootHandle == own {
			continue
		}
		if overlapsPath(dest.CanonicalPath, root.Registration.CanonicalPath) {
			return fmt.Errorf("fileversion: the destination %s overlaps the registered root %s: %w",
				dest.CanonicalPath, root.Registration.CanonicalPath, ErrRootOverlap)
		}
	}
	if err := physicalAncestryOverlap(dest, file.Roots, own); err != nil {
		return err
	}
	for i := range dest.MissingComponents {
		component := filepath.Join(dest.ExistingAncestorPath, filepath.Join(dest.MissingComponents[:i+1]...))
		info, err := os.Lstat(component)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("fileversion: stat the component %s of the destination: %w", component, err)
		}
		id, ok := devInoOf(info)
		if !ok {
			return fmt.Errorf("fileversion: the component %s of the destination has no identity: %w", component, ErrUnsupported)
		}
		confirmed, err := w.componentConfirmed(ctx, op, dest, i, RootIdentity{Dev: id.Dev, Ino: id.Ino})
		if err != nil {
			return err
		}
		if !confirmed {
			return fmt.Errorf("fileversion: the component %s of the destination exists and this intent confirmed nothing: %w",
				component, ErrRootChanged)
		}
	}
	return nil
}

// confirmedRootHandle returns the physical identity of the destination
// root that an earlier attempt of the operation confirmed, or nothing.
func (w *Workspace) confirmedRootHandle(ctx context.Context, op OperationID, dest Destination) (string, error) {
	var handle string
	err := w.store.withReadIndex(ctx, func(idx *index) error {
		stored, ok := idx.receipts[receiptKey{string(op) + ":identity", "dir_identity"}]
		if !ok {
			return nil
		}
		var ask DirIdentityAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			return err
		}
		if ask.CanonicalPath == dest.CanonicalPath {
			handle = ask.PersistentHandle
		}
		return nil
	})
	return handle, err
}

// physicalAncestryOverlap refuses a destination whose existing ancestor
// is, or lies under, a registered root. Every directory from the
// ancestor up to the filesystem root is compared by its device and
// inode numbers with the handle of every registration; the recorded
// path of a registration is not consulted, so a root renamed after its
// registration is caught by what it is and not by where the registry
// says it is.
func physicalAncestryOverlap(dest Destination, roots []RegisteredRoot, own string) error {
	registered := map[string]string{}
	for _, root := range roots {
		if own != "" && root.Registration.PersistentRootHandle == own {
			continue
		}
		registered[root.Registration.PersistentRootHandle] = root.Registration.CanonicalPath
	}
	if len(registered) == 0 {
		return nil
	}
	current := dest.ExistingAncestorPath
	for {
		_, identity, _, err := resolveRootPath(current)
		if err != nil {
			return fmt.Errorf("fileversion: resolve the ancestor %s of the destination: %w", current, err)
		}
		if path, hit := registered[identity.handle()]; hit {
			return fmt.Errorf("fileversion: the ancestor %s of the destination is the registered root %s: %w",
				current, path, ErrRootOverlap)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return nil
		}
		current = parent
	}
}

// componentConfirmed reports whether an earlier attempt of the operation
// recorded the identity of a component of the destination.
func (w *Workspace) componentConfirmed(ctx context.Context, op OperationID, dest Destination, position int, identity RootIdentity) (bool, error) {
	componentOp := string(ChildOperationID(op, "component", uint64(position)))
	if position == len(dest.MissingComponents)-1 {
		componentOp = string(op) + ":identity"
	}
	var confirmed bool
	err := w.store.withReadIndex(ctx, func(idx *index) error {
		stored, ok := idx.receipts[receiptKey{componentOp, "dir_identity"}]
		if !ok {
			return nil
		}
		var ask DirIdentityAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			return err
		}
		component := filepath.Join(dest.ExistingAncestorPath, filepath.Join(dest.MissingComponents[:position+1]...))
		confirmed = ask.ComponentIndex == uint64(position) && ask.CanonicalPath == component &&
			ask.PersistentHandle == identity.handle() && ask.FsID == filesystemID(identity)
		return nil
	})
	return confirmed, err
}

// foldedRef returns the reference of one record the caller just appended
// or found again: the sequence number is the one the record has in the
// log, never the tail of the log, so a retry that appended nothing names
// the record it found.
func foldedRef(idx *index, op, step string) RecordRef {
	return RecordRef{Seq: idx.ext.records[recordKey(op, step)].Seq, Op: op, Step: step}
}

// recordRef returns the reference of one folded record.
func (w *Workspace) recordRef(ctx context.Context, op, step string) (RecordRef, bool) {
	var ref RecordRef
	found := false
	err := w.store.withReadIndex(ctx, func(idx *index) error {
		info, ok := idx.ext.records[recordKey(op, step)]
		if ok {
			ref = RecordRef{Seq: info.Seq, Op: op, Step: step}
			found = true
		}
		return nil
	})
	if err != nil {
		return RecordRef{}, false
	}
	return ref, found
}

// branchPlace is the confirmed destination of a branch.
type branchPlace struct {
	// registration is the durable identity of the destination root.
	registration Registration

	// identity is the physical identity of the destination root, read
	// through the descriptor the phase opened right after the exclusive
	// create.
	identity RootIdentity

	// root is the held descriptor of the destination root.
	root *os.File

	// components are the containers the phase created and confirmed.
	components []branchComponent
}

// branchComponent is one confirmed container of a destination.
type branchComponent struct {
	// index is the position of the component among the missing ones.
	index int

	// path is the canonical path of the component.
	path string

	// handle is the physical identity of the component.
	handle string
}

// createBranchPlace creates and confirms every approved missing
// container of the destination, the empty root last.
//
// Each component is created exclusively under the verified ancestor: an
// unexpected EEXIST is not a success, and a component that exists is
// relied on only when an earlier attempt of this operation confirmed
// exactly its identity. Every created component is opened right away,
// its identity is read through that descriptor, its directory and its
// parent chain are synced, and its identity record is durable before the
// next component relies on it. No file, marker included, goes into the
// final root before its identity is confirmed.
func (w *Workspace) createBranchPlace(ctx context.Context, prepared branchPreparation) (branchPlace, error) {
	op := OperationID(prepared.intentRef.Op)
	dest := prepared.intent.Destination
	canonical, identity, _, err := resolveRootPath(dest.ExistingAncestorPath)
	if err != nil {
		return branchPlace{}, fmt.Errorf("fileversion: resolve the ancestor of the destination: %w", err)
	}
	if identity.handle() != dest.AncestorHandle {
		return branchPlace{}, fmt.Errorf("fileversion: the ancestor %s of the destination was replaced: %w",
			dest.ExistingAncestorPath, ErrRootChanged)
	}
	place := branchPlace{}
	parent := canonical
	parentHandle := identity.handle()
	for i, name := range dest.MissingComponents {
		component := filepath.Join(parent, name)
		final := i == len(dest.MissingComponents)-1
		created, handle, file, err := createComponent(component)
		if err != nil {
			return branchPlace{}, err
		}
		if !created {
			confirmed, err := w.componentConfirmed(ctx, op, dest, i, parseIdentityOrZero(handle))
			if err != nil {
				return branchPlace{}, err
			}
			if !confirmed {
				if file != nil {
					_ = file.Close()
				}
				return branchPlace{}, fmt.Errorf("fileversion: the component %s of the destination exists and this intent confirmed nothing: %w",
					component, ErrRootChanged)
			}
		} else {
			if err := branchSync(component); err != nil {
				file.Close()
				return branchPlace{}, fmt.Errorf("fileversion: sync the component %s of the destination: %w", component, err)
			}
			if err := branchSync(parent); err != nil {
				file.Close()
				return branchPlace{}, fmt.Errorf("fileversion: sync the parent of the component %s: %w", component, err)
			}
		}
		if final {
			if _, err := w.confirmComponent(ctx, op, prepared, dest, i, component, handle, parentHandle, true); err != nil {
				file.Close()
				return branchPlace{}, err
			}
			place.identity = parseIdentityOrZero(handle)
			place.root = file
		} else {
			file.Close()
			if _, err := w.confirmComponent(ctx, op, prepared, dest, i, component, handle, parentHandle, false); err != nil {
				return branchPlace{}, err
			}
		}
		place.components = append(place.components, branchComponent{index: i, path: component, handle: handle})
		parent = component
		parentHandle = handle
	}
	// The registry resolves the path again and refuses a replaced root,
	// a copy of a registered root and an overlapping path. The marker it
	// writes is the first file in the root, and it goes in only now that
	// the identity of the root is confirmed in the ledger.
	registration, err := w.registry.registerRoot(dest.CanonicalPath)
	if err != nil {
		place.root.Close()
		return branchPlace{}, err
	}
	if parseIdentityOrZero(registration.PersistentRootHandle) != place.identity {
		place.root.Close()
		return branchPlace{}, fmt.Errorf("fileversion: the destination %s was replaced before its registration: %w",
			dest.CanonicalPath, ErrRootChanged)
	}
	if registration.CanonicalPath != dest.CanonicalPath {
		place.root.Close()
		return branchPlace{}, fmt.Errorf("fileversion: the destination %s resolves to %s: %w",
			dest.CanonicalPath, registration.CanonicalPath, ErrRootChanged)
	}
	if err := w.registry.registerCopyLocked(registration.RegistrationID, prepared.intent.NewCopyID); err != nil {
		place.root.Close()
		return branchPlace{}, err
	}
	place.registration = registration
	return place, nil
}

// parseIdentityOrZero reads a durable handle, and the zero identity when
// it does not parse.
func parseIdentityOrZero(handle string) RootIdentity {
	id, _ := parseIdentity(handle)
	return id
}

// createComponent creates one container exclusively and opens it.
//
// An existing path is reported, never created: the caller decides
// whether an identity record of its own confirms it. The descriptor is
// the one the verification reads, so the identity is the identity of the
// directory the caller holds.
func createComponent(component string) (created bool, handle string, file *os.File, err error) {
	created = true
	if mkdirErr := os.Mkdir(component, 0o755); mkdirErr != nil {
		if !errors.Is(mkdirErr, fs.ErrExist) {
			return false, "", nil, fmt.Errorf("fileversion: create the component %s of the destination: %w", component, mkdirErr)
		}
		created = false
	}
	file, identity, err := openRootDirectory(component)
	if err != nil {
		return false, "", nil, fmt.Errorf("fileversion: open the component %s of the destination: %w", component, err)
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return false, "", nil, fmt.Errorf("fileversion: stat the component %s of the destination: %w", component, err)
	}
	if !info.IsDir() {
		file.Close()
		return false, "", nil, fmt.Errorf("fileversion: the component %s of the destination is not a directory: %w", component, ErrUnsupportedPathType)
	}
	return created, identity.handle(), file, nil
}

// confirmComponent makes the identity of one component durable.
//
// The record of an intermediate component lives under a child operation
// of the branch; the record of the final root lives under the identity
// operation, because the writes of the materialization are owned by it.
// A retry of a confirmed component answers with the record it committed.
func (w *Workspace) confirmComponent(ctx context.Context, op OperationID, prepared branchPreparation, dest Destination,
	position int, component, handle, parentHandle string, final bool) (RecordRef, error) {
	identity, ok := parseIdentity(handle)
	if !ok {
		return RecordRef{}, fmt.Errorf("fileversion: the component %s of the destination has no usable identity: %w", component, ErrUnsupported)
	}
	identityOp := ChildOperationID(op, "component", uint64(position))
	if final {
		identityOp = OperationID(string(op) + ":identity")
	}
	var ref RecordRef
	err := w.withProject(ctx, func(idx *index) error {
		ask := &DirIdentityAsk{
			Project:          w.project,
			PrepareRef:       prepared.prepare,
			ComponentIndex:   uint64(position),
			ParentIdentity:   parentHandle,
			CanonicalPath:    component,
			FsID:             filesystemID(identity),
			HandleType:       "dir",
			PersistentHandle: handle,
		}
		out := &DirIdentityOut{AtUTCns: timeNow().UnixNano()}
		if _, err := w.appendSwitchRecord(identityOp, ask, out, nil); err != nil {
			return err
		}
		ref = foldedRef(idx, string(identityOp), "dir_identity")
		return nil
	})
	return ref, err
}

// registerCopyLocked adds a copy to a registered root while the caller
// holds the registry lock. It is the body of RegisterCopy without the
// lock: a second lock of the same file would wait for the one held.
func (r *RootRegistry) registerCopyLocked(registrationID, copyID string) error {
	if !validCopyID(copyID) {
		return fmt.Errorf("fileversion: the copy ID %q is not usable: %w", copyID, ErrInvalid)
	}
	file, err := r.read()
	if err != nil {
		return err
	}
	for i := range file.Roots {
		if file.Roots[i].Registration.RegistrationID != registrationID {
			continue
		}
		if !slices.Contains(file.Roots[i].CopyIDs, copyID) {
			file.Roots[i].CopyIDs = append(file.Roots[i].CopyIDs, copyID)
			slices.Sort(file.Roots[i].CopyIDs)
		}
		return r.write(file)
	}
	return fmt.Errorf("fileversion: the registration %q is unknown: %w", registrationID, ErrNotFound)
}

// registerBranchCopy installs the unpublished physical copy in the
// ledger at generation one.
//
// The copy belongs to the registration the place just received, shows
// the pinned node on the new line, and keeps the number the intent
// reserved for it. The record names the intent it came from, and it is
// the last step of confirming the final component: only now does a
// write of the materialization have a copy to act on.
func (w *Workspace) registerBranchCopy(ctx context.Context, prepared branchPreparation, place branchPlace) error {
	copyOp := OperationID(prepared.intentRef.Op + ":copy")
	registration := place.registration
	return w.withProject(ctx, func(idx *index) error {
		ask := &CopyRegisterAsk{
			Project:           w.project,
			CopyID:            prepared.intent.NewCopyID,
			Registration:      &registration,
			ScopeHash:         prepared.intent.Consent.ScopeHash,
			Visibility:        copyVisibilityUnpublished,
			InitialV:          prepared.intent.TargetV,
			BaselineImage:     NodeImage{Kind: "existing", NodeID: prepared.node, Tree: prepared.tree},
			DirectoryIntentID: OperationID(prepared.intentRef.Op),
		}
		out := &CopyRegisterOut{
			AtUTCns: timeNow().UnixNano(), Generation: 1,
			CopyCode: prepared.code, Node: prepared.node, Line: prepared.intent.TargetV.LineID,
		}
		_, err := w.appendSwitchRecord(copyOp, ask, out, nil)
		return err
	})
}

// materializeBranch runs the rows of the branch through the write
// service on the destination.
//
// The destination is a workspace handle over the confirmed root: it
// shares the repository and the registry of the source, and its
// registration is the one the place received. Its seat stands for the
// new copy at generation one, and the writes are owned by the identity
// operation of the root. The grant of the writes is the destination
// capability: it is bound to the confirmed registration, to the new
// copy at generation one and to the seal of the plan the consent
// approved. Every write takes and releases the project lock itself; the
// registry lock and both copy locks stay held around the whole bounded
// materialization.
func (w *Workspace) materializeBranch(ctx context.Context, prepared branchPreparation, place branchPlace,
	limits CaptureLimits) ([]WriteReceipt, error) {
	dest := &Workspace{
		store:        w.store,
		registry:     w.registry,
		project:      w.project,
		thread:       prepared.intent.NewT,
		path:         place.registration.CanonicalPath,
		root:         place.root,
		rootID:       place.identity,
		registration: place.registration,
		copies:       []string{prepared.newCopy.CopyID},
	}
	seat := &Seat{copyID: prepared.newCopy.CopyID, identity: place.identity, mode: "write", workspace: dest}
	op := OperationID(prepared.intentRef.Op)
	target := prepared.node
	grant := Grant{
		GrantID:           string(ChildOperationID(op, "destination", 1)),
		RegistrationID:    place.registration.RegistrationID,
		SourceC:           CopyState{CopyID: prepared.newCopy.CopyID, RegistrationID: place.registration.RegistrationID, Generation: 1},
		SourceV:           prepared.intent.TargetV,
		TargetNode:        &target,
		PlanOrScopeDigest: prepared.intent.Seal.Digest,
	}
	identityOp := OperationID(string(op) + ":identity")
	// An interrupted attempt of this operation may have installed some
	// of its rows: a verified receipt answers for its row again, an
	// intent without a receipt is an unproved write that parks the
	// branch, and nothing is adopted by the bytes that happen to be
	// there.
	done := map[uint64]WriteReceipt{}
	err := w.withProject(ctx, func(idx *index) error {
		for i := range prepared.rows {
			ordinal := uint64(i + 1)
			receipt, verified := receiptOf(idx, identityOp, ordinal)
			if !verified {
				if _, started := intentAsk(idx, identityOp, ordinal); started {
					return fmt.Errorf("fileversion: the write %d of the branch %q started and has no receipt: %w",
						ordinal, op, ErrRecoveryRequired)
				}
				continue
			}
			done[ordinal] = receiptFromAsk(receipt)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var receipts []WriteReceipt
	for i, row := range prepared.rows {
		ordinal := uint64(i + 1)
		if receipt, verified := done[ordinal]; verified {
			receipts = append(receipts, receipt)
			continue
		}
		read, err := dest.ReadForUpdate(ctx, seat, UpdateRequest{Path: row.path, Copy: grant.SourceC})
		if err != nil {
			return receipts, err
		}
		if !read.Absent {
			return receipts, fmt.Errorf("fileversion: the path %q of the destination is not empty: %w", row.path, ErrWriteConflict)
		}
		request := WriteRequest{
			Operation: identityOp,
			Ordinal:   ordinal,
			Row:       row.row,
			Read:      read.Credential,
			Grant:     grant,
			Limits:    limits,
			Data:      row.data,
			Mode:      row.mode,
		}
		var receipt WriteReceipt
		switch row.action {
		case writeActionCreate:
			receipt, err = dest.Create(ctx, seat, request)
		case writeActionEnsureParent:
			receipt, err = dest.EnsureParent(ctx, seat, request)
		default:
			err = fmt.Errorf("fileversion: the row of %q takes no action of a branch: %w", row.path, ErrInvalid)
		}
		if receipt.Operation != "" {
			receipts = append(receipts, receipt)
		}
		if err != nil {
			return receipts, err
		}
	}
	return receipts, nil
}

// inventoryBranch walks every entry of the destination, hidden names
// included, and allows only what the branch itself put there, and
// requires everything the branch owed.
//
// The one control entry is the marker of the root, and it has to carry
// the identity the registration minted: a regular file of that name
// with other bytes is somebody else's entry. An approved directory is a
// parent row. A proven plan entry is a file row whose verified receipt
// names the inode that is there now and whose bytes hash to the object
// the row wanted: the same bytes under another inode say nothing about
// who created them. Every planned file and every approved directory has
// to be there. Any other entry, a missing one or a foreign marker parks
// the whole branch, and nothing is cleaned on the way out.
func inventoryBranch(prepared branchPreparation, place branchPlace, writes []WriteReceipt) error {
	parents := map[string]bool{}
	files := map[string]*PlanRow{}
	for i := range prepared.rows {
		row := &prepared.rows[i]
		if row.action == writeActionEnsureParent {
			parents[row.path] = true
		} else {
			files[row.path] = &row.row
		}
	}
	byPath := map[string]WriteReceipt{}
	for _, receipt := range writes {
		if receipt.Verified() {
			byPath[receipt.Path] = receipt
		}
	}
	parentModes := map[string]uint32{}
	for i := range prepared.rows {
		if row := &prepared.rows[i]; row.action == writeActionEnsureParent && row.row.DesiredF != nil {
			parentModes[row.path] = row.row.DesiredF.Mode
		}
	}
	seenFiles := map[string]bool{}
	seenDirs := map[string]bool{}
	seenMarker := false
	pathOf := func(rel string) string { return filepath.Join(place.registration.CanonicalPath, rel) }
	err := filepath.WalkDir(place.registration.CanonicalPath, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(place.registration.CanonicalPath, name)
		if err != nil || rel == "." {
			return err
		}
		if rel == rootMarkerName {
			if !entry.Type().IsRegular() {
				return fmt.Errorf("fileversion: the marker of the destination is not a regular file: %w", ErrWriteConflict)
			}
			data, err := os.ReadFile(name)
			if err != nil {
				return err
			}
			if strings.TrimSpace(string(data)) != place.registration.MarkerID {
				return fmt.Errorf("fileversion: the marker of the destination is not the one the registration minted: %w", ErrWriteConflict)
			}
			seenMarker = true
			return nil
		}
		if entry.IsDir() {
			if !parents[rel] {
				return fmt.Errorf("fileversion: the destination holds the unknown directory %q: %w", rel, ErrWriteConflict)
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if info.Mode().Perm() != os.FileMode(parentModes[rel]) {
				return fmt.Errorf("fileversion: the directory %q of the destination holds the mode %o, the plan sealed %o: %w",
					rel, info.Mode().Perm(), parentModes[rel], ErrWriteConflict)
			}
			seenDirs[rel] = true
			return nil
		}
		row, ok := files[rel]
		if !ok || !entry.Type().IsRegular() {
			return fmt.Errorf("fileversion: the destination holds the unknown entry %q: %w", rel, ErrWriteConflict)
		}
		receipt, ok := byPath[rel]
		if !ok || row.DesiredF == nil || row.DesiredF.Blob == nil {
			return fmt.Errorf("fileversion: the file %q of the destination has no verified receipt: %w", rel, ErrRecoveryRequired)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		identity, ok := identityOf(info)
		if !ok || identity != receipt.InstalledIdentity {
			return fmt.Errorf("fileversion: the file %q of the destination is not the inode the write installed: %w", rel, ErrWriteConflict)
		}
		if info.Mode().Perm() != os.FileMode(row.DesiredF.Mode) || info.Size() != int64(row.DesiredF.Size) {
			return fmt.Errorf("fileversion: the file %q of the destination holds the mode %o and %d bytes, the plan sealed %o and %d: %w",
				rel, info.Mode().Perm(), info.Size(), row.DesiredF.Mode, row.DesiredF.Size, ErrWriteConflict)
		}
		data, err := os.ReadFile(pathOf(rel))
		if err != nil {
			return err
		}
		if contentIDOf(data) != *row.DesiredF.Blob {
			return fmt.Errorf("fileversion: the file %q of the destination holds other bytes than the plan: %w", rel, ErrWriteConflict)
		}
		seenFiles[rel] = true
		return nil
	})
	if err != nil {
		return err
	}
	if !seenMarker {
		return fmt.Errorf("fileversion: the marker of the destination is missing: %w", ErrWriteConflict)
	}
	for name := range files {
		if !seenFiles[name] {
			return fmt.Errorf("fileversion: the planned file %q is missing from the destination: %w", name, ErrRecoveryRequired)
		}
	}
	for name := range parents {
		if !seenDirs[name] {
			return fmt.Errorf("fileversion: the approved directory %q is missing from the destination: %w", name, ErrRecoveryRequired)
		}
	}
	return nil
}

// completeBranch publishes the new copy, its line and its thread in one
// completion record.
//
// The record gives the new copy its registration, its line and the
// pinned node at generation one, installs the expectation of the new
// thread, turns the copy public, ends the intent and releases the pins
// it held, all in one frame: a reader of the ledger sees the new thread
// exactly when it sees the public copy, never before. The record is
// keyed by its operation, so a retry of a publication that crashed
// before it answers with the same record and installs nothing twice.
// The source copy and its session are not touched.
func (w *Workspace) completeBranch(ctx context.Context, prepared branchPreparation, place branchPlace,
	writes []WriteReceipt) (BranchOutcome, error) {
	op := OperationID(prepared.intentRef.Op)
	copyState := CopyState{CopyID: prepared.newCopy.CopyID, RegistrationID: place.registration.RegistrationID, Generation: 1}
	// The new line opens now, under the name the intent reserved, with a
	// child of the pinned target as its first node: the line is public
	// exactly when the completion makes the copy public. The commit is
	// keyed by the operation, so a retry of a publication interrupted
	// here finds the same node.
	node, line, err := w.branchLine(ctx, op, prepared.intent.NewLineName, prepared.node,
		func(idx *index) error { return checkBranchDutyExits(idx, &prepared.intent) })
	if err != nil {
		return BranchOutcome{}, err
	}
	if err := cutBranch(branchCutAfterLine); err != nil {
		return BranchOutcome{}, err
	}
	version := VersionRef{LineID: line, NodeID: node}
	expected := Expectation{CopyID: copyState.CopyID, ExpectedLine: line, ExpectedGeneration: 1, AnchorNode: node}
	control := make([]string, 0, len(place.components))
	for _, component := range place.components {
		control = append(control, fmt.Sprintf("%d %s %s", component.index, component.path, component.handle))
	}
	slices.Sort(control)
	receipts := make([]string, 0, len(writes))
	for _, receipt := range writes {
		receipts = append(receipts, fmt.Sprintf("%d %s %s", receipt.Ordinal, receipt.Path, receipt.InstalledIdentity))
	}
	slices.Sort(receipts)
	bind := BindPlus{
		Reason: "branch", CopyID: copyState.CopyID, NewR: place.registration, NewGeneration: 1, NewV: version,
		Thread: prepared.intent.NewT, ExpectedAfter: expected, DirectoryIntentID: string(op),
		ResidentAfter: branchProgramStateUnloaded,
	}
	if prepared.intent.ConflictRef != nil && prepared.intent.Obligation != nil {
		// The transaction that records the completion names the decision
		// the intent answers.
		bind.DecisionFinish = &DecisionFinish{Obligation: *prepared.intent.Obligation}
	}
	completeOp := OperationID(string(op) + ":complete")
	var redirectComplete *RecordRef
	outcome := BranchOutcome{
		IntentRef:    prepared.intentRef,
		PrepareRef:   prepared.prepare,
		Copy:         copyState,
		Code:         prepared.code,
		Line:         line,
		Node:         node,
		Thread:       prepared.intent.NewT,
		Registration: place.registration,
		Destination:  place.registration.CanonicalPath,
		Components:   len(place.components),
		Writes:       writes,
	}
	err = w.withProject(ctx, func(idx *index) error {
		if err := checkBranchDutyExits(idx, &prepared.intent); err != nil {
			return err
		}
		if bind.DecisionFinish != nil {
			// The directory decision completes with the directory: the
			// conflict and the decision the intent answered are named.
			finish, err := decisionFinishOfIntent(idx, &prepared.intent)
			if err != nil {
				return err
			}
			bind.DecisionFinish = finish
			// A frozen source duty closes only with the completion of its
			// redirect: the frame names the confirmation here, under the
			// lock, and its planner checks it against the freeze.
			complete, err := idx.redirectCompletionOf(finish.Obligation)
			if err != nil {
				return err
			}
			redirectComplete = complete
		}
		ask := &DirCompleteAsk{
			Project:    w.project,
			IntentRef:  prepared.intentRef,
			PrepareRef: prepared.prepare,
			FinalR:     place.registration,
			EndCheck: EndCheck{
				Direction:          "forward",
				ScopeHash:          prepared.intent.Consent.ScopeHash,
				Seal:               prepared.intent.Seal,
				ReceiptSetDigest:   controlSetDigest(receipts),
				ControlSetDigest:   controlSetDigest(control),
				RootRegistrationID: place.registration.RegistrationID,
			},
			PinnedNode:       node,
			NewLineID:        line,
			NewT:             prepared.intent.NewT,
			Bind:             bind,
			ProgramState:     branchProgramStateUnloaded,
			RedirectComplete: redirectComplete,
		}
		out := &DirCompleteOut{AtUTCns: timeNow().UnixNano(), CopyCode: prepared.code, Line: line}
		if _, err := w.appendSwitchRecord(completeOp, ask, out, nil); err != nil {
			return err
		}
		outcome.CompleteRef = foldedRef(idx, string(completeOp), "dir_complete")
		return nil
	})
	if err != nil {
		return BranchOutcome{}, err
	}
	outcome.Completed = true
	return outcome, nil
}

// decisionFinishOfIntent names the conflict decision a directory intent
// answers: the conflict it names, the duty of the intent and the decision
// its consent approved. The conflict has to still hold exactly that
// decision.
func decisionFinishOfIntent(idx *index, intent *DirIntentAsk) (*DecisionFinish, error) {
	if intent.ConflictRef == nil || intent.Obligation == nil {
		return nil, fmt.Errorf("fileversion: the intent names no conflict decision: %w", ErrInvalid)
	}
	ref, err := idx.resolveRef(*intent.ConflictRef)
	if err != nil {
		return nil, fmt.Errorf("fileversion: the conflict of the intent does not resolve: %w", err)
	}
	if ref.Kind != "head_conflict" {
		return nil, fmt.Errorf("fileversion: the conflict reference of the intent is a %s record: %w", ref.Kind, ErrInvalid)
	}
	var conflict HeadConflictAsk
	if err := idx.receiptInto(ref.Op, ref.Step, &conflict, nil); err != nil {
		return nil, err
	}
	state, ok := idx.ext.conflicts[conflict.ConflictID]
	if !ok {
		return nil, fmt.Errorf("fileversion: the conflict %q is not recorded: %w", conflict.ConflictID, ErrNotFound)
	}
	if state.Obligation != *intent.Obligation || conflict.Obligation != *intent.Obligation {
		return nil, fmt.Errorf("fileversion: the conflict %q belongs to another duty than the intent: %w", conflict.ConflictID, ErrInvalid)
	}
	if state.Decision == "" {
		return nil, fmt.Errorf("fileversion: the conflict %q has no decision: %w", conflict.ConflictID, ErrPendingWork)
	}
	if state.Decision != intent.Consent.DecisionID {
		return nil, fmt.Errorf("fileversion: the conflict %q holds the decision %q, the consent of the intent names %q: %w",
			conflict.ConflictID, state.Decision, intent.Consent.DecisionID, ErrApprovalStale)
	}
	return &DecisionFinish{
		Obligation: *intent.Obligation, ConflictID: conflict.ConflictID, DecisionID: state.Decision,
		ConflictRef: intent.ConflictRef,
	}, nil
}

// controlSetDigest digests a sorted list of identities.
func controlSetDigest(lines []string) string {
	digest := sha256.New()
	for _, line := range lines {
		writeLengthPrefixed(digest, []byte(line))
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// BranchCancel is the request to cancel a registered branch before it
// publishes its copy.
type BranchCancel struct {
	// Intent is the operation the intent was written under.
	Intent OperationID

	// Seat is the source seat the request is cancelled under, when the
	// first phase still holds it.
	Seat *Seat

	// DecisionID identifies the explicit cancellation.
	DecisionID string

	// Owner is the holder that cancels.
	Owner Owner

	// Reason says why.
	Reason string

	// Successor reports that the caller wants every lock of the second
	// phase taken: a successor that finds the preparation recorded may
	// still cancel once it proves that no component was created.
	Successor bool

	// DispositionRef names the record that disposed of the intent.
	DispositionRef *RecordRef
}

// CancelBranch cancels a registered branch.
//
// Before the preparation the cancellation is written under the seat
// and the project lock, and the source the first phase saved stays
// saved. The cancellation races the preparation in the ledger: when it
// wins there is no destination work, and when the preparation won an
// ordinary cancellation reports that the materialization started. A
// successor that takes every lock of the second phase may still cancel
// after it proves that no component of the destination was created.
//
// The cancellation removes only the authority of this operation and
// the reservations it no longer needs; the copy code it burned stays
// burned. Nothing is deleted: an unconfirmed or partly filled
// destination is left as it is. A retry answers with the record the
// operation committed.
func (w *Workspace) CancelBranch(ctx context.Context, req BranchCancel) (RecordRef, error) {
	if !req.Intent.Valid() {
		return RecordRef{}, fmt.Errorf("fileversion: the cancellation names no intent: %w", ErrInvalid)
	}
	if req.DecisionID == "" {
		return RecordRef{}, fmt.Errorf("fileversion: the cancellation names no decision: %w", ErrInvalid)
	}
	if req.Seat != nil && req.Seat.workspace != w {
		return RecordRef{}, fmt.Errorf("fileversion: the seat belongs to another workspace: %w", ErrInvalid)
	}
	if !req.Successor {
		return w.cancelBranchOrdinary(ctx, req)
	}
	return w.cancelBranchSuccessor(ctx, req)
}

// cancelBranchOrdinary cancels a branch whose preparation was not
// recorded yet.
func (w *Workspace) cancelBranchOrdinary(ctx context.Context, req BranchCancel) (RecordRef, error) {
	if req.Seat != nil && !w.seatLive(req.Seat) {
		return RecordRef{}, fmt.Errorf("fileversion: the seat of the copy %q was released: %w", req.Seat.CopyID(), ErrInvalid)
	}
	return w.cancelBranchLocked(ctx, req, false)
}

// seatLive reports whether a seat still holds the copy lock it was
// given.
func (w *Workspace) seatLive(seat *Seat) bool {
	if seat == nil || seat.workspace != w {
		return false
	}
	w.mu.Lock()
	live := w.held.copies[seat.copyID]
	w.mu.Unlock()
	if !live {
		return false
	}
	// The acquisition is the authority: the token of this seat has to be
	// the token the process holds for its copy. A release retired it, and
	// a reader that seated the same copy afterwards holds another token,
	// whatever the copy lock says.
	key := seatKey{repo: w.store.info.id, copyID: seat.copyID}
	current, ok := activeSeats.Load(key)
	held, same := current.(*seatToken)
	return ok && same && seat.token != nil && held.serial == seat.token.serial
}

// cancelBareRequest withdraws the switch request of an operation that
// registered no intent. The request holds anchors and no reservation, so
// the cancellation names it as its owner and releases what it holds.
func (w *Workspace) cancelBareRequest(idx *index, req BranchCancel, request recordInfo) (RecordRef, error) {
	cancelOp := OperationID(string(req.Intent) + ":cancel")
	stage := idx.ext.switches[string(req.Intent)]
	if stage == nil {
		return RecordRef{}, fmt.Errorf("fileversion: the branch %q is not registered: %w", req.Intent, ErrNotFound)
	}
	ask := &OperationCancelAsk{
		Project:        w.project,
		OwnerRef:       RecordRef{Seq: request.Seq, Op: string(req.Intent), Step: "switch_request"},
		DecisionID:     req.DecisionID,
		Owner:          req.Owner,
		ExpectedStage:  stage.Stage,
		Reason:         req.Reason,
		DispositionRef: req.DispositionRef,
	}
	out := &OperationCancelOut{AtUTCns: timeNow().UnixNano()}
	if _, err := w.appendSwitchRecord(cancelOp, ask, out, nil); err != nil {
		return RecordRef{}, err
	}
	return foldedRef(idx, string(cancelOp), "operation_cancel"), nil
}

// cancelBranchSuccessor cancels a branch under every lock of the second
// phase after proving that no component was created.
func (w *Workspace) cancelBranchSuccessor(ctx context.Context, req BranchCancel) (RecordRef, error) {
	if w.holdsInnerLock() {
		return RecordRef{}, lockOrderError("the root registry lock")
	}
	hint, err := w.branchHint(ctx, req.Intent)
	if err != nil {
		return RecordRef{}, err
	}
	releaseRegistry, err := w.acquireRegistry(ctx)
	if err != nil {
		return RecordRef{}, err
	}
	defer releaseRegistry()
	copies := []string{hint.sourceCopy, hint.newCopy}
	slices.Sort(copies)
	var releases []func()
	defer func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}()
	for _, copyID := range copies {
		release, err := branchAcquireCopy(w, ctx, copyID)
		if err != nil {
			return RecordRef{}, err
		}
		releases = append(releases, release)
	}
	return w.cancelBranchLocked(ctx, req, true)
}

// cancelBranchLocked writes the cancellation under the project lock and
// releases the reservations the intent no longer needs.
func (w *Workspace) cancelBranchLocked(ctx context.Context, req BranchCancel, successor bool) (RecordRef, error) {
	cancelOp := OperationID(string(req.Intent) + ":cancel")
	var ref RecordRef
	err := w.withProject(ctx, func(idx *index) error {
		if info, ok := idx.ext.records[recordKey(string(cancelOp), "operation_cancel")]; ok {
			// The terminal of the release is the cancellation this request
			// asks for: a record that sits at its key and names another
			// request, or another decision, releases nothing.
			if err := idx.cancelRecordAnswers(cancelOp, req); err != nil {
				return err
			}
			ref = RecordRef{Seq: info.Seq, Op: string(cancelOp), Step: "operation_cancel"}
			return nil
		}
		if _, done := idx.ext.records[recordKey(string(req.Intent)+":complete", "dir_complete")]; done {
			return fmt.Errorf("fileversion: the branch %q is complete: %w", req.Intent, ErrInvalid)
		}
		if err := checkOperationCancellable(idx, req.Intent); err != nil {
			return err
		}
		intentInfo, ok := idx.ext.records[recordKey(string(req.Intent), "switch_request")]
		if !ok {
			return fmt.Errorf("fileversion: the branch %q has no request: %w", req.Intent, ErrNotFound)
		}
		if req.Seat != nil {
			stored, ok := idx.receipts[receiptKey{string(req.Intent), "switch_request"}]
			if !ok {
				return fmt.Errorf("fileversion: the branch %q has no request: %w", req.Intent, ErrNotFound)
			}
			var ask SwitchRequestAsk
			if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
				return err
			}
			if req.Seat.copyID != ask.Base.Copy.CopyID {
				return fmt.Errorf("fileversion: the seat holds the copy %q, the request reads %q: %w",
					req.Seat.copyID, ask.Base.Copy.CopyID, ErrInvalid)
			}
		}
		laneOp, state := idx.ownedDirLane(string(req.Intent))
		if state == nil {
			// A request whose intent was never registered, because its
			// approval was refused, is cancelled as a request alone: its
			// lane is withdrawn and nothing else exists.
			var err error
			ref, err = w.cancelBareRequest(idx, req, intentInfo)
			return err
		}
		if state.Stage != "intent" && state.Stage != "handoff" {
			if !successor {
				return fmt.Errorf("fileversion: the branch %q is in the stage %q: the materialization started: %w",
					req.Intent, state.Stage, ErrPendingWork)
			}
			if err := w.noComponentCreated(ctx, idx, OperationID(laneOp)); err != nil {
				return err
			}
		}
		ask := &OperationCancelAsk{
			Project:        w.project,
			OwnerRef:       RecordRef{Seq: intentInfo.Seq, Op: string(req.Intent), Step: "switch_request"},
			DecisionID:     req.DecisionID,
			Owner:          req.Owner,
			ExpectedStage:  state.Stage,
			Reason:         req.Reason,
			DispositionRef: req.DispositionRef,
		}
		out := &OperationCancelOut{AtUTCns: timeNow().UnixNano()}
		if _, err := w.appendSwitchRecord(cancelOp, ask, out, nil); err != nil {
			return err
		}
		ref = foldedRef(idx, string(cancelOp), "operation_cancel")
		return nil
	})
	if err != nil {
		return RecordRef{}, err
	}
	if err := w.withProject(ctx, func(idx *index) error {
		ids, err := reservationIDsOf(idx, req.Intent)
		if err != nil {
			return err
		}
		held := make([]string, 0, len(ids))
		for _, id := range ids {
			if state, known := idx.ext.reservations[id]; !known || !state.Released {
				held = append(held, id)
			}
		}
		if len(held) == 0 {
			return nil
		}
		// One record releases a bounded list: the reservations of an
		// operation that recorded several of them are released in as many
		// records as the bound takes, each under the first key no release
		// of the operation holds.
		for len(held) > 0 {
			batch := held
			if len(batch) > maxTerminalList {
				batch = held[:maxTerminalList]
			}
			held = held[len(batch):]
			key := switchChildOp(req.Intent, ":release")
			for n := 2; ; n++ {
				if _, taken := idx.ext.records[recordKey(string(key), "reserve_release")]; !taken {
					break
				}
				key = switchChildOp(req.Intent, ":release:"+strconv.Itoa(n))
			}
			release := &ReserveReleaseAsk{
				Project:        w.project,
				OwnerOp:        req.Intent,
				ReservationIDs: batch,
				TerminalRef:    ref,
			}
			if _, err := w.appendSwitchRecord(key, release, &ReserveReleaseOut{AtUTCns: timeNow().UnixNano()}, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return ref, err
	}
	return ref, nil
}

// cancelRecordAnswers reports whether the cancellation filed under a
// record ID is the cancellation this request asks for: the record names
// the request of the operation, with the same decision, owner, reason and
// disposition. The stage is not compared: it is read from the state the
// cancellation changed.
func (idx *index) cancelRecordAnswers(op OperationID, req BranchCancel) error {
	stored, ok := idx.receipts[receiptKey{string(op), "operation_cancel"}]
	if !ok {
		return fmt.Errorf("fileversion: the cancellation %q is not in the log: %w", op, ErrNotFound)
	}
	var prior OperationCancelAsk
	if err := decodeCanonicalShape(stored.ask, &prior); err != nil {
		return err
	}
	if prior.OwnerRef.Op != string(req.Intent) || prior.OwnerRef.Step != "switch_request" ||
		prior.DecisionID != req.DecisionID || prior.Owner != req.Owner || prior.Reason != req.Reason ||
		!sameRecordRef(prior.DispositionRef, req.DispositionRef) {
		return fmt.Errorf("fileversion: the cancellation %q was recorded for another request: %w", op, ErrOperationMismatch)
	}
	return nil
}

func sameRecordRef(a, b *RecordRef) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// reservationIDsOf returns the IDs of every reservation the operation
// recorded, whatever record ID each of them was filed under.
func reservationIDsOf(idx *index, op OperationID) ([]string, error) {
	seen := map[string]bool{}
	var ids []string
	for _, stored := range idx.receipts {
		if stored.kind != "reserve" {
			continue
		}
		var ask ReserveAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			return nil, err
		}
		if ask.OwnerOp != op {
			continue
		}
		var out ReserveOut
		if err := decodeCanonicalShape(stored.out, &out); err != nil {
			return nil, err
		}
		for _, id := range out.ReservationIDs {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	slices.Sort(ids)
	return ids, nil
}

// noComponentCreated proves that nothing of the destination exists.
//
// No identity record of the operation may be in the log, and neither the
// destination nor any of its missing components may exist on the disk.
// A directory that exists, even empty, was created by someone and is
// left to an explicit disposition.
func (w *Workspace) noComponentCreated(ctx context.Context, idx *index, intent OperationID) error {
	dest, err := branchDestinationOf(idx, intent)
	if err != nil {
		return err
	}
	for i := range dest.MissingComponents {
		componentOp := string(ChildOperationID(intent, "component", uint64(i)))
		if i == len(dest.MissingComponents)-1 {
			componentOp = string(intent) + ":identity"
		}
		if _, recorded := idx.ext.records[recordKey(componentOp, "dir_identity")]; recorded {
			return fmt.Errorf("fileversion: the component %d of the branch %q was created: %w", i, intent, ErrPendingWork)
		}
		if _, err := os.Lstat(filepath.Join(dest.ExistingAncestorPath, filepath.Join(dest.MissingComponents[:i+1]...))); err == nil {
			return fmt.Errorf("fileversion: the component %d of the branch %q exists: %w", i, intent, ErrPendingWork)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("fileversion: stat the component %d of the branch %q: %w", i, intent, err)
		}
	}
	return nil
}

// branchDestinationOf reads the destination an intent named.
func branchDestinationOf(idx *index, intent OperationID) (Destination, error) {
	stored, ok := idx.receipts[receiptKey{string(intent), "dir_intent"}]
	if !ok {
		return Destination{}, fmt.Errorf("fileversion: the branch %q has no intent: %w", intent, ErrNotFound)
	}
	var ask DirIntentAsk
	if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
		return Destination{}, err
	}
	return ask.Destination, nil
}

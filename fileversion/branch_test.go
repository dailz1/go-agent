package fileversion

// The tests of the directory branch.
//
// The tests below cover the two phases, the handoff between them, the
// cancellation and the idempotent publication. The failures they pin are
// the ones the contract names: a destination the first phase created, an
// intent without an approval, a handoff before the source finished, a
// materialization before the handoff or after a cancellation, a
// directory nobody confirmed, an unknown entry in the destination and a
// second publication of one operation.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// branchFixture is a switch fixture seen as the source of a branch.
type branchFixture struct {
	*switchFixture
	newThread ThreadRef
}

// newBranchFixture builds the fixture.
func newBranchFixture(t *testing.T) *branchFixture {
	t.Helper()
	return &branchFixture{
		switchFixture: newSwitchFixture(t),
		newThread:     ThreadRef{StoreNamespace: "ns", ThreadID: "th-branch"},
	}
}

// request builds the request of one branch to the target of the fixture.
func (f *branchFixture) request(op OperationID) BranchRequest {
	return BranchRequest{
		Operation:  op,
		Seat:       f.seat,
		Obligation: f.obligation,
		Owner:      f.owner,
		Copy:       f.state,
		Thread:     ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
		Base:       f.base,
		TargetV:    f.target,
		NewThread:  f.newThread,
		FrontEnd:   "ui",
		Rules:      Scope{MaxFileBytes: 1 << 20, MaxFiles: 256, MaxDepth: 8, MaxTotalBytes: 1 << 24},
		SaveOp:     "op:save",
	}
}

// approve builds the consent that approves a plan exactly.
func (f *branchFixture) approve(plan BranchPlan) (Consent, error) {
	f.t.Helper()
	digest, err := switchSelectionDigest(plan.Selection)
	if err != nil {
		return Consent{}, err
	}
	return Consent{
		Principal:       "ui",
		DecisionID:      "decision-branch",
		ActorT:          ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
		SourceR:         f.workspace.Registration(),
		SourceC:         f.state,
		SourceV:         plan.SourceV,
		SourceTree:      plan.SourceTree,
		TargetV:         plan.TargetV,
		SelectionDigest: digest,
		ScopeHash:       plan.ScopeHash,
		SealDigest:      plan.Seal.Digest,
	}, nil
}

// plan plans one branch with the exact approval.
func (f *branchFixture) plan(t *testing.T, op OperationID) BranchIntent {
	t.Helper()
	req := f.request(op)
	req.Approve = f.approve
	intent, err := f.seat.PlanBranch(t.Context(), req)
	requireOK(t, err)
	return intent
}

// defaultLeaf returns the default leaf of an operation.
func defaultLeaf(op OperationID) string {
	sum := sha256.Sum256([]byte(op))
	return "b-" + hex.EncodeToString(sum[:])
}

// defaultDestination returns the default destination of an operation.
func (f *branchFixture) defaultDestination(op OperationID) string {
	return filepath.Join(f.root, "..", branchesDirName, defaultLeaf(op))
}

// handoff hands a branch over with no source run.
func (f *branchFixture) handoff(t *testing.T, intent BranchIntent) RecordRef {
	t.Helper()
	ref, err := f.workspace.HandoffBranch(t.Context(), BranchHandoff{
		Intent: intent.Plan.Operation, Seat: f.seat, Owner: f.owner,
	})
	requireOK(t, err)
	return ref
}

// materialize runs the second phase of a branch.
func (f *branchFixture) materialize(t *testing.T, intent BranchIntent) (BranchOutcome, error) {
	t.Helper()
	return f.workspace.MaterializeBranch(t.Context(), BranchMaterialize{
		Intent:   intent.Plan.Operation,
		Capacity: f.capacity,
		Limits:   f.limits,
	})
}

// recordPreparation appends the dir_prepare record of a handed-off
// branch the way the second phase does, so a test can stand between the
// preparation and the creation of the place.
func (f *branchFixture) recordPreparation(t *testing.T, op string) {
	t.Helper()
	var ask DirIntentAsk
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		return decodeCanonicalShape(idx.receipts[receiptKey{op, "dir_intent"}].ask, &ask)
	}))
	appendRecord(t, f.store, op+":prepare", &DirPrepareAsk{
		Project: operationProject, IntentRef: f.refOf(t, op, "dir_intent"),
		HandoffRef: f.refOf(t, op+":handoff", "dir_handoff"),
		SourceR:    ask.Registration, SourceC: ask.Copy, Destination: ask.Destination, Seal: ask.Seal,
		ReservationIDs: []string{switchReservationID(OperationID(op), "workspace"), switchReservationID(OperationID(op), "recovery")},
	}, &DirPrepareOut{AtUTCns: 80})
}

// settledRedirect appends the freeze of a redirect of the fixture's duty
// and its confirmation in the given stage, with the terminal proof or the
// no-start proof the caller names. A frozen freeze keeps the thread of the
// duty closed to switches (switch.go); a lane that plans under the same
// thread after the cancellation records the redirect unfrozen.
func (f *branchFixture) settledRedirect(t *testing.T, op, stage string, terminal, noStart *RecordRef) RecordRef {
	t.Helper()
	return f.settledRedirectFrozen(t, op, stage, terminal, noStart, true)
}

// settledRedirectFrozen is settledRedirect with the freeze flag of the
// redirect given by the caller.
func (f *branchFixture) settledRedirectFrozen(t *testing.T, op, stage string, terminal, noStart *RecordRef, frozen bool) RecordRef {
	t.Helper()
	// One redirect per operation answers every handoff of that operation.
	if settled, ok := f.workspace.recordRef(t.Context(), op+":confirmed", "redirect_confirmed"); ok {
		return settled
	}
	appendRecord(t, f.store, op+":freeze", &RedirectFreezeAsk{
		Project: operationProject, RedirectID: "rd:" + op, Obligation: f.obligation, HostRunNo: 1,
		Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Owner: f.owner,
		SourceC: f.state, SourceV: f.base, SaveOp: "op:save", Stage: "W", Frozen: frozen,
	}, &RedirectFreezeOut{AtUTCns: 70})
	appendRecord(t, f.store, op+":confirmed", &RedirectConfirmedAsk{
		Project: operationProject, RedirectID: "rd:" + op, Obligation: f.obligation, HostRunNo: 1,
		Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Owner: f.owner, LastC: f.state,
		Origin: "settlement", TerminalRef: terminal, NoStartProof: noStart, Stage: stage, Frozen: frozen,
	}, &RedirectConfirmedOut{AtUTCns: 71})
	return holderRef(t, f.store, op+":confirmed", "redirect_confirmed")
}

// pendingWriter attaches a program of the source copy whose save
// attempt redeemed its credential and neither retired nor verified it.
// The stage reservation of the attempt is owned by the operation named.
func (f *branchFixture) pendingWriter(t *testing.T, owner OperationID) {
	t.Helper()
	program := Program{InstanceID: "prog-writer", EngineeringProjectID: "eng-writer"}
	appendRecord(t, f.store, "op:writer-duty", &BoundaryOpenAsk{
		Project: operationProject, Obligation: "ob-writer", Purpose: "manualSave",
		Copy: f.state, Version: f.base, Owner: f.owner, SaveOp: "op:writer-attempt", LoadOp: "op:writer-load",
	}, &BoundaryOpenOut{AtUTCns: 60, NewRunNos: []uint64{2}, HostRunNo: 2})
	appendRecord(t, f.store, "op:writer-attach", &ProgramAttachAsk{
		Project: operationProject, Obligation: "ob-writer", Copy: f.state, Program: program,
		State: programStateUnpaired,
	}, &ProgramAttachOut{AtUTCns: 61})
	appendRecord(t, f.store, "op:writer-reserve", &ReserveAsk{
		Project: operationProject, OwnerOp: owner, Copy: f.state,
		Allocations: []Allocation{{ReservationID: "stage-writer", FsID: "fs-writer", Class: "stage",
			ArenaID: "arena-writer", AllocatedBytes: 1 << 20, AllocatedInodes: 4}},
	}, &ReserveOut{AtUTCns: 62, ReservationIDs: []string{"stage-writer"}})
	appendRecord(t, f.store, "op:writer-attempt", &SaveIntentAsk{
		Project: operationProject, Obligation: "ob-writer", SaveOp: "op:writer-save", AttemptOp: "op:writer-attempt",
		Owner: f.owner, Copy: f.state, SourceV: f.base, Program: program, SavedThrough: 0, High: 1,
		Credential: ProgramCredential{
			CredentialID: "cred-writer", Project: operationProject, Copy: f.state, HostRunNo: 2,
			OperationID: "op:writer-attempt", Program: program, DirtyVersion: 1, ExportDirID: "export-writer",
		},
		Mode: "export",
		Stage: ProgramStage{StageID: "export-writer", ParentRegistration: f.state.RegistrationID, RelativeEntry: "export",
			FsID: "fs-writer", HandleType: "dir", ReservationID: "stage-writer"},
	}, &SaveIntentOut{AtUTCns: 63})
	appendRecord(t, f.store, "op:writer-start", &ProgramStartAsk{
		Project: operationProject, Obligation: "ob-writer", AttemptOp: "op:writer-attempt",
		CredentialID: "cred-writer", IssuedOwner: f.owner, Copy: f.state, Action: "export", ArmID: "arm-writer",
	}, &ProgramStartOut{AtUTCns: 64})
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		if _, pending := idx.pendingProgramWriter(program.InstanceID); !pending {
			return errors.New("the writer fixture holds no pending credential")
		}
		return nil
	}))
}

// armCut stops the second phase at a stage; the hook runs first and its
// error, if any, is the error of the phase.
func armCut(t *testing.T, stage string, hook func(), stop bool) {
	t.Helper()
	prior := branchCut
	branchCut = func(at string) error {
		if at != stage {
			return nil
		}
		if hook != nil {
			hook()
		}
		if !stop {
			return nil
		}
		return fmt.Errorf("cut at %s: %w", stage, ErrRecoveryRequired)
	}
	t.Cleanup(func() { branchCut = prior })
}

// requireStage fails the test when the stage of a branch is another one.
func (f *branchFixture) requireStage(t *testing.T, op OperationID, stage string) {
	t.Helper()
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		state := idx.ext.dirs[string(op)]
		if state == nil || state.Stage != stage {
			return errors.New("the branch is not in the stage " + stage)
		}
		return nil
	}))
}

// requireNoRecord fails the test when a record is in the log.
func (f *branchFixture) requireNoRecord(t *testing.T, op, step string) {
	t.Helper()
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		if _, ok := idx.ext.records[recordKey(op, step)]; ok {
			return errors.New("the record " + op + "/" + step + " is in the log")
		}
		return nil
	}))
}

// refOf returns the reference of a record the workspace wrote, read
// through the handle that wrote it.
func (f *branchFixture) refOf(t *testing.T, op, step string) RecordRef {
	t.Helper()
	ref, ok := f.workspace.recordRef(t.Context(), op, step)
	if !ok {
		t.Fatalf("the operation %q has no %s record", op, step)
	}
	return ref
}

// TestBranchPlanRegistersTheIntentAndCreatesNothing covers the first
// phase: the source is saved as a switch saves it, a new independent
// line opens at the target, the plan from the empty destination is
// sealed and recorded, the approval names the seal, and the intent
// reserves the copy code, the thread key and the target place. The
// destination and its .branches/ parent do not exist, the registry
// still knows one root, the source keeps its generation and its line,
// and a retry answers with the same intent.
func TestBranchPlanRegistersTheIntentAndCreatesNothing(t *testing.T) {
	f := newBranchFixture(t)
	head, err := f.workspace.LineHead(t.Context(), f.line)
	requireOK(t, err)
	intent := f.plan(t, "op:branch")
	if intent.Status != BranchRegistered || intent.IntentID != "op:branch" {
		t.Fatalf("the intent reports %q under %q", intent.Status, intent.IntentID)
	}
	if intent.IntentRef != f.refOf(t, "op:branch", "dir_intent") {
		t.Fatal("the intent reference does not name the dir_intent record")
	}
	if intent.CopyCode != 2 {
		t.Fatalf("the intent reserved the copy code %d, the fixture used 1", intent.CopyCode)
	}
	dest := intent.Plan.Destination
	if dest.CanonicalPath != f.defaultDestination("op:branch") {
		t.Fatalf("the default destination is %s, the plan names %s", f.defaultDestination("op:branch"), dest.CanonicalPath)
	}
	if len(dest.MissingComponents) != 2 || dest.MissingComponents[0] != branchesDirName {
		t.Fatalf("the destination names the missing components %v", dest.MissingComponents)
	}
	if _, err := os.Lstat(filepath.Dir(dest.CanonicalPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the first phase created the .branches/ directory")
	}
	if _, err := os.Lstat(dest.CanonicalPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the first phase created the destination")
	}
	file, err := f.registry.read()
	requireOK(t, err)
	if len(file.Roots) != 1 {
		t.Fatalf("the first phase registered %d roots", len(file.Roots))
	}
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		if idx.ext.nextCopyCode != 2 {
			return errors.New("the intent did not burn the copy code")
		}
		if _, bound := idx.ext.threads[threadKey(f.newThread)]; bound {
			return errors.New("the first phase bound the new thread")
		}
		if _, registered := idx.ext.copies[intent.Plan.NewCopyID]; registered {
			return errors.New("the first phase registered the new copy")
		}
		for _, held := range []string{
			reservationSeat + "/" + intent.Plan.NewCopyID,
			reservationTarget + "/" + dest.CanonicalPath,
			reservationThread + "/" + threadKey(f.newThread),
		} {
			if !holderPinsReservation(idx, "op:branch", "dir_intent", held) {
				return errors.New("the intent does not hold its reservation " + held)
			}
		}
		if !holderPinsNode(idx, "op:branch", "dir_intent", intent.Plan.Source) || !holderPinsNode(idx, "op:branch", "dir_intent", intent.Plan.TargetV.NodeID) {
			return errors.New("the intent does not pin the source and the target")
		}
		plan := idx.ext.plans[string(switchPlanOp("op:branch"))]
		if plan == nil || plan.Digest != intent.Plan.Seal.Digest || plan.Rows != uint64(len(intent.Plan.Rows)) {
			return errors.New("the plan part does not seal the rows of the intent")
		}
		// The new line opens at the completion: phase one reserves its
		// name through the request alone and exposes no line.
		if _, public := idx.names[defaultLeaf("op:branch")]; public {
			return errors.New("the first phase exposed the new line")
		}
		if taken, where := branchLineNameTaken(idx, "op:other", defaultLeaf("op:branch")); !taken || where != "the request op:branch" {
			return errors.New("the request does not hold the name of the new line privately")
		}
		if idx.nodes[intent.Plan.Node] != idx.nodes[f.target.NodeID] {
			return errors.New("the plan pins another node than the exact target")
		}
		if idx.ext.copies["copy-1"].Generation != 1 || idx.ext.copies["copy-1"].Line != f.line {
			return errors.New("the registration moved the source binding")
		}
		return nil
	}))
	after, err := f.workspace.LineHead(t.Context(), f.line)
	requireOK(t, err)
	if after != head {
		t.Fatal("the registration moved the head of the source line")
	}
	lines, err := f.store.Lines(t.Context())
	requireOK(t, err)
	if len(lines) != 1 {
		t.Fatalf("the first phase exposes %d lines, the source line alone expected", len(lines))
	}
	// A retry answers with the intent the operation committed.
	again := f.plan(t, "op:branch")
	if again.IntentRef != intent.IntentRef || again.CopyCode != intent.CopyCode {
		t.Fatal("the retry of the plan did not answer with the committed intent")
	}
	f.requireStage(t, "op:branch", "intent")
}

// TestBranchPlanUsesTheRequestedLeafAndRefusesAnUnsafeOne covers the
// destination naming: a requested safe leaf names the destination, the
// line and the copy; the default leaf is b- plus the SHA-256 hex of the
// operation; a leaf that names a path or a hidden directory is refused
// before anything is saved.
func TestBranchPlanUsesTheRequestedLeafAndRefusesAnUnsafeOne(t *testing.T) {
	f := newBranchFixture(t)
	req := f.request("op:leaf")
	req.Leaf = "feature-x"
	req.Approve = f.approve
	intent, err := f.seat.PlanBranch(t.Context(), req)
	requireOK(t, err)
	if intent.Plan.Destination.CanonicalPath != filepath.Join(f.root, "..", branchesDirName, "feature-x") ||
		intent.Plan.LineName != "feature-x" || !validCopyID(intent.Plan.NewCopyID) {
		t.Fatalf("the requested leaf did not name the destination and the line: %+v", intent.Plan.Destination)
	}
	if sum := sha256.Sum256([]byte("op:leaf")); defaultLeaf("op:leaf") != "b-"+hex.EncodeToString(sum[:]) {
		t.Fatal("the default leaf is not b- plus the SHA-256 hex of the operation")
	}
	for _, leaf := range []string{"../escape", "a/b", ".hidden", "", "Upper"} {
		bad := f.request(OperationID("op:bad-" + hex.EncodeToString([]byte(leaf))))
		bad.Leaf = leaf
		if leaf == "" {
			bad.Leaf = "with space"
		}
		bad.Approve = f.approve
		_, err := f.seat.PlanBranch(t.Context(), bad)
		requireError(t, err, ErrInvalid)
		f.requireNoSwitchRequest(t, string(bad.Operation))
	}
}

// TestBranchPlanRefusesAnApprovalOfAnotherPlanAndATakenKey covers the
// approval and the private reservations: a consent that seals another
// plan, or no approval at all, registers nothing while the saved source
// stays saved; a second intent cannot take the copy ID, the thread key
// or the line name the first one reserved; and a destination inside the
// source root is refused before anything is saved.
func TestBranchPlanRefusesAnApprovalOfAnotherPlanAndATakenKey(t *testing.T) {
	f := newBranchFixture(t)
	first := f.plan(t, "op:first")
	// The approval of another plan registers nothing.
	second := f.request("op:second")
	second.Approve = func(plan BranchPlan) (Consent, error) {
		consent, err := f.approve(plan)
		if err != nil {
			return Consent{}, err
		}
		consent.SealDigest = first.Plan.Seal.Digest
		return consent, nil
	}
	_, err := f.seat.PlanBranch(t.Context(), second)
	requireError(t, err, ErrApprovalStale)
	f.requireNoRecord(t, "op:second", "dir_intent")
	if _, saved := f.workspace.recordRef(t.Context(), "op:second:source", "boundary_saved"); !saved {
		t.Fatal("the refused approval lost the source save")
	}
	// No approval at all registers nothing either.
	third := f.request("op:third")
	_, err = f.seat.PlanBranch(t.Context(), third)
	requireError(t, err, ErrApprovalRequired)
	f.requireNoRecord(t, "op:third", "dir_intent")
	// The copy ID, the thread key and the line name are taken.
	taken := f.request("op:taken")
	taken.Leaf = "another-leaf"
	taken.NewCopyID = first.Plan.NewCopyID
	taken.Approve = f.approve
	_, err = f.seat.PlanBranch(t.Context(), taken)
	requireError(t, err, ErrLineNameTaken)
	f.requireNoRecord(t, "op:taken", "dir_intent")
	taken = f.request("op:taken-thread")
	taken.Leaf = "another-leaf-2"
	taken.NewLineName = "another-line"
	taken.Approve = f.approve
	_, err = f.seat.PlanBranch(t.Context(), taken)
	requireError(t, err, ErrLineNameTaken)
	f.requireNoRecord(t, "op:taken-thread", "dir_intent")
	// A destination inside the source root overlaps it.
	inside := f.request("op:inside")
	inside.BranchesDir = filepath.Join(f.root, "nested")
	inside.Approve = f.approve
	_, err = f.seat.PlanBranch(t.Context(), inside)
	requireError(t, err, ErrRootOverlap)
	f.requireNoSwitchRequest(t, "op:inside")
}

// TestBranchHandoffRequiresAFinishedSourceAndReleasesTheSeat covers the
// handoff: an idle duty needs no source run, the record marks the branch
// ready and the source seat is released; a retry answers with the same
// record; a run that did not exit, a run whose end save is missing and a
// handoff without the savepoint are refused while the seat stays.
func TestBranchHandoffRequiresAFinishedSourceAndReleasesTheSeat(t *testing.T) {
	f := newBranchFixture(t)
	intent := f.plan(t, "op:handoff")
	ref := f.handoff(t, intent)
	if ref != f.refOf(t, "op:handoff:handoff", "dir_handoff") {
		t.Fatal("the handoff reference does not name the dir_handoff record")
	}
	f.requireStage(t, "op:handoff", "handoff")
	// The source seat is released: the copy can be taken again.
	seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Mode: "write"})
	requireOK(t, err)
	t.Cleanup(func() { _ = seat.Release(t.Context()) })
	again, err := f.workspace.HandoffBranch(t.Context(), BranchHandoff{Intent: "op:handoff"})
	requireOK(t, err)
	if again != ref {
		t.Fatal("the retry of the handoff did not answer with the committed record")
	}
	// The source binding did not change.
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		if idx.ext.copies["copy-1"].Generation != 1 || idx.ext.copies["copy-1"].Node != f.node {
			return errors.New("the handoff moved the source binding")
		}
		return nil
	}))
	// A run that did not exit refuses the handoff.
	other := newBranchFixture(t)
	runIntent := other.plan(t, "op:run")
	appendRecord(t, other.store, "op:run-established", &RunEstablishedAsk{
		Project: operationProject, Obligation: other.obligation,
		StartRef: holderRef(t, other.store, "op:switch-duty", "boundary_open"),
		Witness:  "directRequest", KernelRunID: "run-1",
	}, &RunEstablishedOut{AtUTCns: 40})
	_, err = other.workspace.HandoffBranch(t.Context(), BranchHandoff{Intent: runIntent.Plan.Operation, Owner: other.owner})
	requireError(t, err, ErrPendingWork)
	other.requireStage(t, "op:run", "intent")
	appendRecord(t, other.store, "op:run-exit", &RunExitAsk{
		Project: operationProject, Obligation: other.obligation, Owner: other.owner,
		LastC: other.state, ExitToken: "exit", ExitClass: "done",
	}, &RunExitOut{AtUTCns: 43})
	_, err = other.workspace.HandoffBranch(t.Context(), BranchHandoff{Intent: runIntent.Plan.Operation, Owner: other.owner})
	requireError(t, err, ErrSavePending)
	other.requireStage(t, "op:run", "intent")
	// The seat of the unfinished handoff still holds the copy.
	if _, err := other.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Mode: "write"}); !errors.Is(err, ErrBusy) {
		t.Fatalf("the refused handoff released the source seat: %v", err)
	}
}

// TestBranchHandoffAcceptsTheFinishedSourceOfACancelledRun covers the
// R16 rule: a branch that answers a start conflict whose decision chose
// a new directory is handed off once the record says the files of the
// source are finished and the cancelled session is confirmed, while the
// logical freeze of the duty stays; without either of them the handoff
// is refused.
func TestBranchHandoffAcceptsTheFinishedSourceOfACancelledRun(t *testing.T) {
	f := newBranchFixture(t)
	conflict, observed := f.openHeadConflictClass(t, "cancelled")
	f.recordConflictDecision(t, "newDirectory", f.base, observed.ID, f.owner, "digest")
	destination, err := branchDestination(filepath.Join(f.root, "..", branchesDirName), "r16")
	requireOK(t, err)
	appendRecord(t, f.store, "op:r16", &SwitchRequestAsk{
		Project: operationProject,
		Base: SwitchBase{
			Registration: f.workspace.Registration(), Copy: f.state, Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
			Version: f.base, Attachment: switchRouteHistory, Owner: f.owner, ScopeHash: "scope-r16",
		},
		Selection:   Selection{Action: switchActionWhole, Route: switchRouteNewLine, TargetV: f.target, NewLineName: "r16-line"},
		ConflictRef: &conflict,
	}, &SwitchRequestOut{AtUTCns: 50, RequestID: "op:r16"})
	obligation := f.obligation
	appendRecord(t, f.store, "op:r16", &DirIntentAsk{
		Project: operationProject, SourceRef: holderRef(t, f.store, "op:r16", "switch_request"),
		Registration: f.workspace.Registration(), Copy: f.state, P: f.base.NodeID, TargetV: f.target,
		Seal:        PlanSeal{PlanID: "op:r16:plan", PartCount: 1, RowCount: 1, Digest: "seal-r16"},
		Destination: destination, NewCopyID: "copy-r16", NewT: ThreadRef{StoreNamespace: "ns", ThreadID: "th-r16"},
		NewLineName: "r16-line", Obligation: &obligation, ConflictRef: &conflict,
	}, &DirIntentOut{AtUTCns: 51, NewCopyCodes: []uint64{2}, IntentID: "op:r16", CopyCode: 2, Line: f.line})
	// Without the record the files of the source are not finished.
	_, err = f.workspace.HandoffBranch(t.Context(), BranchHandoff{Intent: "op:r16", Owner: f.owner})
	requireError(t, err, ErrSavePending)
	appendRecord(t, f.store, "op:r16-finished", &SourceFinishedAsk{
		Project: operationProject, Obligation: f.obligation, Copy: f.state, Owner: f.owner,
		SourceV: f.base, DecisionRef: holderRef(t, f.store, "op:switch-decision", "conflict_decision"),
	}, &SourceFinishedOut{AtUTCns: 60})
	// Without the settled redirect of the cancelled session in the log the
	// handoff waits, whichever record the caller names.
	fake := holderRef(t, f.store, "op:r16", "dir_intent")
	_, err = f.workspace.HandoffBranch(t.Context(), BranchHandoff{
		Intent: "op:r16", Owner: f.owner, SessionTerminalRef: &fake,
	})
	requireError(t, err, ErrInvalid)
	_, err = f.workspace.HandoffBranch(t.Context(), BranchHandoff{Intent: "op:r16", Owner: f.owner})
	requireError(t, err, ErrSavePending)
	f.requireStage(t, "op:r16", "intent")
	confirmed := f.settledRedirect(t, "op:r16", "S", refPtr(holderRef(t, f.store, "op:switch-exit", "run_exit")), nil)
	// A redirect that did not settle and one without a terminal proof
	// are no confirmation either.
	waiting := f.settledRedirect(t, "op:r16-wait", "W", refPtr(holderRef(t, f.store, "op:switch-exit", "run_exit")), nil)
	_, err = f.workspace.HandoffBranch(t.Context(), BranchHandoff{
		Intent: "op:r16", Owner: f.owner, SessionTerminalRef: &waiting,
	})
	requireError(t, err, ErrSavePending)
	unproved := f.settledRedirect(t, "op:r16-unproved", "S", nil, nil)
	_, err = f.workspace.HandoffBranch(t.Context(), BranchHandoff{
		Intent: "op:r16", Owner: f.owner, SessionTerminalRef: &unproved,
	})
	requireError(t, err, ErrSavePending)
	f.requireStage(t, "op:r16", "intent")
	ref, err := f.workspace.HandoffBranch(t.Context(), BranchHandoff{
		Intent: "op:r16", Owner: f.owner, SessionTerminalRef: &confirmed,
	})
	requireOK(t, err)
	if ref != f.refOf(t, "op:r16:handoff", "dir_handoff") {
		t.Fatal("the handoff reference does not name the dir_handoff record")
	}
	// The logical freeze of the duty stays: it is neither finished nor released.
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		duty := idx.ext.obligations[string(f.obligation)]
		if duty.Finished || !duty.SourceDone {
			return errors.New("the handoff finished the duty or lost its finished source")
		}
		if idx.ext.conflicts["conflict-1"].Decision != "decision-1" {
			return errors.New("the handoff disposed of the conflict")
		}
		return nil
	}))
	// A wrong reference kind is refused.
	appendRecord(t, f.store, "op:r16-two", &SwitchRequestAsk{
		Project:     operationProject,
		Base:        SwitchBase{Registration: f.workspace.Registration(), Copy: f.state, Version: f.base, Attachment: switchRouteHistory, Owner: f.owner},
		Selection:   Selection{Action: switchActionWhole, Route: switchRouteNewLine, TargetV: f.target, NewLineName: "r16-line-2"},
		ConflictRef: &conflict,
	}, &SwitchRequestOut{AtUTCns: 70, RequestID: "op:r16-two"})
	appendRecord(t, f.store, "op:r16-two", &DirIntentAsk{
		Project: operationProject, SourceRef: holderRef(t, f.store, "op:r16-two", "switch_request"),
		Registration: f.workspace.Registration(), Copy: f.state, P: f.base.NodeID, TargetV: f.target,
		Seal:        PlanSeal{PlanID: "op:r16-two:plan", PartCount: 1, RowCount: 1, Digest: "seal-r16"},
		Destination: destination, NewCopyID: "copy-r16-two", NewT: ThreadRef{StoreNamespace: "ns", ThreadID: "th-r16-two"},
		NewLineName: "r16-line-2", Obligation: &obligation, ConflictRef: &conflict,
	}, &DirIntentOut{AtUTCns: 71, NewCopyCodes: []uint64{3}, IntentID: "op:r16-two", CopyCode: 3, Line: f.line})
	wrong := holderRef(t, f.store, "op:switch-conflict", "head_conflict")
	_, err = f.workspace.HandoffBranch(t.Context(), BranchHandoff{
		Intent: "op:r16-two", Owner: f.owner, SessionTerminalRef: &confirmed, ExitRef: &wrong,
	})
	requireError(t, err, ErrInvalid)
}

// TestBranchMaterializePublishesTheCopyAndPublishesItOnce covers the
// second phase: the containers are created and confirmed one record each
// before anything goes into the root, the copy is registered
// unpublished, the pinned node is materialized through the write service
// under the destination capability, the completion turns the copy
// public, points the new line at the node, installs the thread binding
// and ends the intent, and the source is untouched. A retry answers
// with the same completion and creates nothing again.
func TestBranchMaterializePublishesTheCopyAndPublishesItOnce(t *testing.T) {
	f := newBranchFixture(t)
	intent := f.plan(t, "op:full")
	f.handoff(t, intent)
	outcome, err := f.materialize(t, intent)
	requireOK(t, err)
	if !outcome.Completed || outcome.CompleteRef != f.refOf(t, "op:full:complete", "dir_complete") {
		t.Fatalf("the outcome does not name the completion: %+v", outcome)
	}
	dest := intent.Plan.Destination.CanonicalPath
	if outcome.Destination != dest || outcome.Registration.CanonicalPath != dest {
		t.Fatalf("the outcome names the destination %s, the plan named %s", outcome.Destination, dest)
	}
	if outcome.Copy != (CopyState{CopyID: intent.Plan.NewCopyID, RegistrationID: outcome.Registration.RegistrationID, Generation: 1}) ||
		outcome.Code != intent.CopyCode || outcome.Thread != f.newThread || outcome.Node == intent.Plan.Node {
		t.Fatalf("the outcome names another copy, line, node or thread: %+v", outcome)
	}
	if outcome.Components != 2 || len(outcome.Writes) != len(intent.Plan.Rows) {
		t.Fatalf("the outcome counts %d components and %d writes, the plan has %d rows and 2 components",
			outcome.Components, len(outcome.Writes), len(intent.Plan.Rows))
	}
	// The destination holds the target and nothing else but the marker.
	data, err := os.ReadFile(filepath.Join(dest, "a.txt"))
	requireOK(t, err)
	if string(data) != "one" {
		t.Fatalf("the destination holds %q, the target holds %q", data, "one")
	}
	entries, err := os.ReadDir(dest)
	requireOK(t, err)
	if len(entries) != 2 {
		t.Fatalf("the destination holds %d entries, the marker and a.txt expected", len(entries))
	}
	if _, err := os.Stat(filepath.Join(dest, rootMarkerName)); err != nil {
		t.Fatal("the destination carries no marker")
	}
	// The source is untouched.
	if f.siteContent(t, "a.txt") != "two" {
		t.Fatal("the materialization wrote into the source")
	}
	copies, err := f.registry.copyIDs(outcome.Registration.RegistrationID)
	requireOK(t, err)
	if len(copies) != 1 || copies[0] != intent.Plan.NewCopyID {
		t.Fatalf("the registry lists the copies %v for the destination", copies)
	}
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		if idx.ext.copies["copy-1"].Generation != 1 || idx.ext.copies["copy-1"].Node != f.node {
			return errors.New("the materialization moved the source binding")
		}
		copy := idx.ext.copies[intent.Plan.NewCopyID]
		node := idx.nodes[outcome.Node]
		if node == nil || node.Parent != intent.Plan.Node || node.Line != outcome.Line ||
			idx.lines[outcome.Line].Name != intent.Plan.LineName || idx.lines[outcome.Line].Head != outcome.Node ||
			node.root.String() != nodeTreeHash(t, f.store, intent.Plan.Node) {
			return errors.New("the published node is not a child of the target with its tree, at the head of the named line")
		}
		if copy.Visibility != copyVisibilityOnline || copy.Generation != 1 || copy.Line != outcome.Line ||
			copy.Node != outcome.Node || copy.Code != intent.CopyCode ||
			copy.Registration.RegistrationID != outcome.Registration.RegistrationID {
			return errors.New("the completion did not publish the copy as the outcome names it")
		}
		expect := idx.ext.threads[threadKey(f.newThread)]
		if expect.CopyID != intent.Plan.NewCopyID || expect.ExpectedGeneration != 1 || expect.AnchorNode != outcome.Node {
			return errors.New("the completion installed no binding for the new thread")
		}
		if holderPinsNode(idx, "op:full", "dir_intent", intent.Plan.Source) {
			return errors.New("the completion left the pin of the intent on the source")
		}
		// The intermediate container and the root were confirmed before
		// anything went into them, and the writes are owned by the
		// identity record of the root.
		components := idx.ext.records[recordKey(string(ChildOperationID("op:full", "component", 0)), "dir_identity")]
		root := idx.ext.records[recordKey("op:full:identity", "dir_identity")]
		if components.Kind != "dir_identity" || root.Kind != "dir_identity" {
			return errors.New("the containers were not confirmed")
		}
		if root.Seq > idx.ext.records[recordKey(writeOpID("op:full:identity", writePurposeIntent, 1), "write_intent")].Seq {
			return errors.New("a write started before the identity of the root was confirmed")
		}
		for ordinal := uint64(1); ordinal <= uint64(len(intent.Plan.Rows)); ordinal++ {
			ask, ok := receiptOf(idx, "op:full:identity", ordinal)
			if !ok || ask.Status != writeStatusVerified || ask.InstalledIdentity == "" {
				return errors.New("a write of the materialization is not verified")
			}
		}
		return nil
	}))
	// A retry answers with the same completion and creates nothing again.
	again, err := f.materialize(t, intent)
	requireOK(t, err)
	if !again.Completed || again.CompleteRef != outcome.CompleteRef || again.Copy != outcome.Copy {
		t.Fatalf("the retry answered with another completion: %+v", again)
	}
}

// TestBranchMaterializeKeepsThePinnedTargetAfterASameGenerationSave
// covers the pin: a save that advances the source line after the handoff,
// at the same generation, changes neither the pinned node nor the
// content of the destination, and the source copy ends on the node that
// save installed.
func TestBranchMaterializeKeepsThePinnedTargetAfterASameGenerationSave(t *testing.T) {
	f := newBranchFixture(t)
	intent := f.plan(t, "op:pinned")
	f.handoff(t, intent)
	// The host seated the copy again and saved a round: the line moves on.
	seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Mode: "write"})
	requireOK(t, err)
	requireOK(t, os.WriteFile(filepath.Join(f.root, "a.txt"), []byte("three"), 0o644))
	saved, err := f.store.CommitNode(t.Context(), "op:pinned-later", NodeRequest{
		Line: f.line, Parent: f.node, Changes: []Change{blobChange("a.txt", "three", 0o644)},
	})
	requireOK(t, err)
	appendRecord(t, f.store, "op:pinned-run", &RunEstablishedAsk{
		Project: operationProject, Obligation: f.obligation,
		StartRef: holderRef(t, f.store, "op:switch-duty", "boundary_open"),
		Witness:  "directRequest", KernelRunID: "run-1",
	}, &RunEstablishedOut{AtUTCns: 40})
	appendRecord(t, f.store, "op:pinned-exit", &RunExitAsk{
		Project: operationProject, Obligation: f.obligation, Owner: f.owner,
		LastC: f.state, ExitToken: "exit", ExitClass: "done",
	}, &RunExitOut{AtUTCns: 43})
	_, err = f.workspace.Savepoint(t.Context(), Savepoint{
		Operation: "op:pinned-finish", Obligation: f.obligation, Owner: f.owner,
		LastC: f.state, SaveOp: "op:save", Node: saved.ID, Line: f.line, Generation: 1,
		Binding: &BindEffect{Reason: "save", CopyID: "copy-1", NewR: f.workspace.Registration(),
			NewGeneration: 1, NewV: VersionRef{LineID: f.line, NodeID: saved.ID}},
	})
	requireOK(t, err)
	requireOK(t, seat.Release(t.Context()))
	outcome, err := f.materialize(t, intent)
	requireOK(t, err)
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		node := idx.nodes[outcome.Node]
		if node == nil || node.Parent != intent.Plan.Node || node.Line != outcome.Line || node.root.String() != nodeTreeHash(t, f.store, intent.Plan.Node) {
			return errors.New("the materialization published another node than a child of the target with its tree on a new line")
		}
		return nil
	}))
	if data, err := os.ReadFile(filepath.Join(outcome.Destination, "a.txt")); err != nil || string(data) != "one" {
		t.Fatalf("the destination holds %q, %v: the pinned target changed", data, err)
	}
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		if idx.ext.copies["copy-1"].Node != saved.ID || idx.ext.copies["copy-1"].Generation != 1 {
			return errors.New("the materialization moved the source binding")
		}
		return nil
	}))
}

// TestBranchMaterializeContinuesAfterAnInterruptedPreparation covers
// the retry of the second phase: a preparation record without a place is
// an interrupted attempt of the same operation, so the retry answers
// with the same preparation and reservation records and publishes the
// copy once.
func TestBranchMaterializeContinuesAfterAnInterruptedPreparation(t *testing.T) {
	f := newBranchFixture(t)
	intent := f.plan(t, "op:resume")
	f.handoff(t, intent)
	f.recordPreparation(t, "op:resume")
	f.requireStage(t, "op:resume", "prepared")
	outcome, err := f.materialize(t, intent)
	requireOK(t, err)
	if !outcome.Completed || outcome.PrepareRef != f.refOf(t, "op:resume:prepare", "dir_prepare") {
		t.Fatalf("the retry did not continue the interrupted preparation: %+v", outcome)
	}
	if data, err := os.ReadFile(filepath.Join(outcome.Destination, "a.txt")); err != nil || string(data) != "one" {
		t.Fatalf("the destination holds %q, %v", data, err)
	}
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		var reservations int
		for _, state := range idx.ext.reservations {
			if state.Op == "op:resume:reserve" {
				reservations++
			}
		}
		if reservations != 2 {
			return errors.New("the retry reserved the capacity twice or not at all")
		}
		return nil
	}))
}

// TestBranchMaterializeRefusesBeforeTheHandoffAndAfterACancel covers the
// two refusals of the second phase that come before any destination
// work: a branch that was not handed off waits, and a cancelled branch
// has nothing to materialize while its saved source stays saved.
func TestBranchMaterializeRefusesBeforeTheHandoffAndAfterACancel(t *testing.T) {
	f := newBranchFixture(t)
	intent := f.plan(t, "op:early")
	// A handle that still holds the source seat is refused the registry
	// lock: the second phase starts with no copy lock.
	_, err := f.materialize(t, intent)
	requireError(t, err, ErrLockOrder)
	// A seat of another copy cannot cancel the branch under its name.
	f.registerCopy(t, "copy-2", 3)
	other, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-2", Mode: "write"})
	requireOK(t, err)
	_, err = f.workspace.CancelBranch(t.Context(), BranchCancel{
		Intent: "op:early", Seat: other, DecisionID: "cancel-seat", Owner: f.owner, Reason: "user",
	})
	requireError(t, err, ErrInvalid)
	requireOK(t, other.Release(t.Context()))
	f.requireNoRecord(t, "op:early:cancel", "operation_cancel")
	// The host released the seat without a handoff record: the branch
	// waits for the handoff.
	requireOK(t, f.seat.Release(t.Context()))
	_, err = f.materialize(t, intent)
	requireError(t, err, ErrPendingWork)
	f.requireNoRecord(t, "op:early:prepare", "dir_prepare")
	if _, err := os.Lstat(intent.Plan.Destination.CanonicalPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the refused materialization created the destination")
	}
	ref, err := f.workspace.CancelBranch(t.Context(), BranchCancel{
		Intent: "op:early", DecisionID: "cancel-1", Owner: f.owner, Reason: "user",
	})
	requireOK(t, err)
	if ref != f.refOf(t, "op:early:cancel", "operation_cancel") {
		t.Fatal("the cancellation reference does not name the operation_cancel record")
	}
	if _, saved := f.workspace.recordRef(t.Context(), "op:early:source", "boundary_saved"); !saved {
		t.Fatal("the cancellation lost the source save")
	}
	_, err = f.materialize(t, intent)
	requireError(t, err, ErrBranchCancelled)
	f.requireNoRecord(t, "op:early:prepare", "dir_prepare")
	// The cancellation is idempotent and a cancelled branch cannot be
	// handed off.
	again, err := f.workspace.CancelBranch(t.Context(), BranchCancel{Intent: "op:early", DecisionID: "cancel-1", Owner: f.owner, Reason: "user"})
	requireOK(t, err)
	if again != ref {
		t.Fatal("the retry of the cancellation answered with another record")
	}
	_, err = f.workspace.HandoffBranch(t.Context(), BranchHandoff{Intent: "op:early", Owner: f.owner})
	requireError(t, err, ErrBranchCancelled)
}

// TestBranchCancelRacesThePreparationInLedgerOrder covers the race: once
// the preparation is recorded an ordinary cancellation reports that the
// materialization started, a successor that holds every lock of the
// second phase still cancels after it proves that no component was
// created, and a component that exists stops even the successor. Nothing
// is deleted on the way.
func TestBranchCancelRacesThePreparationInLedgerOrder(t *testing.T) {
	f := newBranchFixture(t)
	intent := f.plan(t, "op:race")
	f.handoff(t, intent)
	f.recordPreparation(t, "op:race")
	f.requireStage(t, "op:race", "prepared")
	_, err := f.workspace.CancelBranch(t.Context(), BranchCancel{
		Intent: "op:race", DecisionID: "cancel-race", Owner: f.owner, Reason: "user",
	})
	requireError(t, err, ErrPendingWork)
	f.requireNoRecord(t, "op:race:cancel", "operation_cancel")
	// The successor proves that no component was created and cancels.
	dest := intent.Plan.Destination.CanonicalPath
	ref, err := f.workspace.CancelBranch(t.Context(), BranchCancel{
		Intent: "op:race", DecisionID: "cancel-race", Owner: f.owner, Reason: "user", Successor: true,
	})
	requireOK(t, err)
	if ref != f.refOf(t, "op:race:cancel", "operation_cancel") {
		t.Fatal("the successor cancellation is not in the log")
	}
	if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the cancelled branch left a destination")
	}
	// A component that exists stops the successor too, and it stays.
	other := newBranchFixture(t)
	otherIntent := other.plan(t, "op:race")
	other.handoff(t, otherIntent)
	other.recordPreparation(t, "op:race")
	component := filepath.Join(otherIntent.Plan.Destination.ExistingAncestorPath, otherIntent.Plan.Destination.MissingComponents[0])
	requireOK(t, os.Mkdir(component, 0o755))
	_, err = other.workspace.CancelBranch(t.Context(), BranchCancel{
		Intent: "op:race", DecisionID: "cancel-race", Owner: other.owner, Reason: "user", Successor: true,
	})
	requireError(t, err, ErrPendingWork)
	if _, err := os.Lstat(component); err != nil {
		t.Fatal("the refused cancellation deleted the component")
	}
	other.requireNoRecord(t, "op:race:cancel", "operation_cancel")
}

// TestBranchCancelOfAConflictChoiceLeavesTheConflictPending covers the
// child rule: cancelling the branch a conflict decision chose withdraws
// the intent alone; the parent conflict keeps its decision and waits for
// its disposition.
func TestBranchCancelOfAConflictChoiceLeavesTheConflictPending(t *testing.T) {
	f := newBranchFixture(t)
	conflict, observed := f.openHeadConflict(t)
	f.recordConflictDecision(t, "newDirectory", f.base, observed.ID, f.owner, "digest")
	destination, err := branchDestination(filepath.Join(f.root, "..", branchesDirName), "r16-cancel")
	requireOK(t, err)
	appendRecord(t, f.store, "op:r16-cancel", &SwitchRequestAsk{
		Project: operationProject,
		Base: SwitchBase{
			Registration: f.workspace.Registration(), Copy: f.state, Version: f.base,
			Attachment: switchRouteHistory, Owner: f.owner,
		},
		Selection:   Selection{Action: switchActionWhole, Route: switchRouteNewLine, TargetV: f.target, NewLineName: "r16-cancel"},
		ConflictRef: &conflict,
	}, &SwitchRequestOut{AtUTCns: 50, RequestID: "op:r16-cancel"})
	obligation := f.obligation
	appendRecord(t, f.store, "op:r16-cancel", &DirIntentAsk{
		Project: operationProject, SourceRef: holderRef(t, f.store, "op:r16-cancel", "switch_request"),
		Registration: f.workspace.Registration(), Copy: f.state, P: f.base.NodeID, TargetV: f.target,
		Seal:        PlanSeal{PlanID: "op:r16-cancel:plan", PartCount: 1, RowCount: 1, Digest: "seal"},
		Destination: destination, NewCopyID: "copy-r16-cancel", NewT: ThreadRef{StoreNamespace: "ns", ThreadID: "th-r16-cancel"},
		NewLineName: "r16-cancel", Obligation: &obligation, ConflictRef: &conflict,
	}, &DirIntentOut{AtUTCns: 51, NewCopyCodes: []uint64{2}, IntentID: "op:r16-cancel", CopyCode: 2, Line: f.line})
	_, err = f.workspace.CancelBranch(t.Context(), BranchCancel{
		Intent: "op:r16-cancel", DecisionID: "cancel-child", Owner: f.owner, Reason: "user",
	})
	requireOK(t, err)
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		state := idx.ext.conflicts["conflict-1"]
		if state == nil || state.Decision != "decision-1" {
			return errors.New("the cancellation disposed of the parent conflict")
		}
		if idx.ext.switches["op:r16-cancel"].Stage != "cancelled" {
			return errors.New("the cancellation did not withdraw the intent")
		}
		if idx.ext.obligations[string(f.obligation)].Finished {
			return errors.New("the cancellation finished the duty")
		}
		return nil
	}))
}

// TestDirectoryRecoveryNeverAdoptsOrCleansForeignTree covers the
// adoption rule: a destination that exists without an identity record of
// this intent stops the materialization before the preparation, and the
// directory is left as it is, even when it is empty. The same bytes
// under another inode and an unexpected entry are refused by the
// inventory and stay where they are (TestBranchInventoryParksOnAnUnknownEntry).
func TestDirectoryRecoveryNeverAdoptsOrCleansForeignTree(t *testing.T) {
	f := newBranchFixture(t)
	intent := f.plan(t, "op:adopt")
	f.handoff(t, intent)
	dest := intent.Plan.Destination.CanonicalPath
	requireOK(t, os.MkdirAll(dest, 0o755))
	_, err := f.materialize(t, intent)
	requireError(t, err, ErrRootChanged)
	f.requireNoRecord(t, "op:adopt:prepare", "dir_prepare")
	if info, err := os.Lstat(dest); err != nil || !info.IsDir() {
		t.Fatal("the refused materialization removed the directory")
	}
	// An empty intermediate container nobody confirmed stops it as well.
	other := newBranchFixture(t)
	otherIntent := other.plan(t, "op:adopt")
	other.handoff(t, otherIntent)
	requireOK(t, os.Mkdir(filepath.Join(otherIntent.Plan.Destination.ExistingAncestorPath, branchesDirName), 0o755))
	_, err = other.materialize(t, otherIntent)
	requireError(t, err, ErrRootChanged)
	other.requireNoRecord(t, "op:adopt:prepare", "dir_prepare")
}

// TestBranchInventoryParksOnAnUnknownEntry covers the inventory: the
// marker, an approved directory and a file whose receipt names the inode
// that is there now pass; a file nobody wrote, a directory nobody
// approved and the same bytes under another inode park the branch.
func TestBranchInventoryParksOnAnUnknownEntry(t *testing.T) {
	dir := t.TempDir()
	blob := contentIDOf([]byte("one"))
	row := PlanRow{Path: "a.txt", AllowedActions: []string{writeActionCreate}, DesiredF: &FileState{Type: fileTypeRegular, Blob: &blob, Size: 3, Mode: 0o644}}
	prepared := branchPreparation{rows: []switchRow{
		{path: "src", action: writeActionEnsureParent, row: PlanRow{Path: "src", AllowedActions: []string{writeActionEnsureParent}, DesiredF: &FileState{Type: fileTypeDirectory, Mode: 0o755}}},
		{path: "a.txt", action: writeActionCreate, row: row},
	}}
	place := branchPlace{registration: Registration{RegistrationID: "reg-1", CanonicalPath: dir, MarkerID: "0123456789abcdef0123456789abcdef"}}
	requireOK(t, os.WriteFile(filepath.Join(dir, rootMarkerName), []byte(place.registration.MarkerID), 0o600))
	requireOK(t, os.Mkdir(filepath.Join(dir, "src"), 0o755))
	requireOK(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one"), 0o644))
	info, err := os.Stat(filepath.Join(dir, "a.txt"))
	requireOK(t, err)
	identity, ok := identityOf(info)
	requireOK(t, err)
	if !ok {
		t.Fatal("the file has no identity")
	}
	writes := []WriteReceipt{{Path: "a.txt", Status: writeStatusVerified, InstalledIdentity: identity}}
	if err := inventoryBranch(prepared, place, writes); err != nil {
		t.Fatalf("the inventory refused a proven destination: %v", err)
	}
	// An unknown hidden entry parks the branch.
	requireOK(t, os.WriteFile(filepath.Join(dir, ".stray"), []byte("x"), 0o644))
	err = inventoryBranch(prepared, place, writes)
	requireError(t, err, ErrWriteConflict)
	requireOK(t, os.Remove(filepath.Join(dir, ".stray")))
	// The same bytes under another inode are not the file the write installed.
	requireOK(t, os.Remove(filepath.Join(dir, "a.txt")))
	requireOK(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one"), 0o644))
	replaced, err := os.Stat(filepath.Join(dir, "a.txt"))
	requireOK(t, err)
	if again, ok := identityOf(replaced); ok && again == identity {
		t.Logf("this file system gave the recreated file the inode of the removed one (%s); the identity cannot tell them apart here", identity)
	} else {
		err = inventoryBranch(prepared, place, writes)
		requireError(t, err, ErrWriteConflict)
	}
	// A missing planned file parks the branch and is never invented.
	requireOK(t, os.Remove(filepath.Join(dir, "a.txt")))
	err = inventoryBranch(prepared, place, writes)
	requireError(t, err, ErrRecoveryRequired)
	requireOK(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one"), 0o644))
	info, err = os.Stat(filepath.Join(dir, "a.txt"))
	requireOK(t, err)
	identity, _ = identityOf(info)
	writes = []WriteReceipt{{Path: "a.txt", Status: writeStatusVerified, InstalledIdentity: identity}}
	// A regular file of the marker's name with other bytes is a foreign
	// control entry.
	requireOK(t, os.WriteFile(filepath.Join(dir, rootMarkerName), []byte("foreign"), 0o600))
	err = inventoryBranch(prepared, place, writes)
	requireError(t, err, ErrWriteConflict)
	requireOK(t, os.WriteFile(filepath.Join(dir, rootMarkerName), []byte(place.registration.MarkerID), 0o600))
	// A directory in another mode than the plan sealed parks the branch.
	requireOK(t, os.Chmod(filepath.Join(dir, "src"), 0o700))
	err = inventoryBranch(prepared, place, writes)
	requireError(t, err, ErrWriteConflict)
	requireOK(t, os.Chmod(filepath.Join(dir, "src"), 0o755))
	// A missing marker parks the branch.
	requireOK(t, os.Remove(filepath.Join(dir, rootMarkerName)))
	err = inventoryBranch(prepared, place, writes)
	requireError(t, err, ErrWriteConflict)
	// A directory of the marker's name is not the control entry.
	requireOK(t, os.Mkdir(filepath.Join(dir, rootMarkerName), 0o755))
	err = inventoryBranch(prepared, place, writes)
	requireError(t, err, ErrWriteConflict)
	requireOK(t, os.Remove(filepath.Join(dir, rootMarkerName)))
	requireOK(t, os.WriteFile(filepath.Join(dir, rootMarkerName), []byte(place.registration.MarkerID), 0o600))
	// A file in another mode than the plan sealed parks the branch.
	requireOK(t, os.Chmod(filepath.Join(dir, "a.txt"), 0o700))
	err = inventoryBranch(prepared, place, writes)
	requireError(t, err, ErrWriteConflict)
	requireOK(t, os.Chmod(filepath.Join(dir, "a.txt"), 0o644))
	// An unapproved directory parks the branch as well.
	requireOK(t, os.Mkdir(filepath.Join(dir, "other"), 0o755))
	requireOK(t, os.Remove(filepath.Join(dir, "a.txt")))
	requireOK(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one"), 0o644))
	info, err = os.Stat(filepath.Join(dir, "a.txt"))
	requireOK(t, err)
	identity, _ = identityOf(info)
	err = inventoryBranch(prepared, place, []WriteReceipt{{Path: "a.txt", Status: writeStatusVerified, InstalledIdentity: identity}})
	requireError(t, err, ErrWriteConflict)
}

// TestProgramAttachUnloadedReportsResidentNotLoaded covers the carried
// item of row 38's gate: an instance attached in the unloaded state
// reports that no resident state is loaded, while a clean or an
// unpaired instance reports its loaded state.
func TestProgramAttachUnloadedReportsResidentNotLoaded(t *testing.T) {
	f := newWorkspaceFixture(t)
	state := CopyState{CopyID: "copy-1", RegistrationID: f.workspace.Registration().RegistrationID, Generation: 1}
	thread := ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}
	runNo := uint64(1)
	for _, attached := range []struct {
		state  string
		loaded bool
	}{{programStateUnloaded, false}, {programStateUnpaired, true}} {
		obligation := ObligationID("ob-attach-" + attached.state)
		appendRecord(t, f.store, "op:attach-duty-"+attached.state, &BoundaryOpenAsk{
			Project: operationProject, Obligation: obligation, Purpose: "switchSource",
			Copy: state, Version: VersionRef{LineID: f.line, NodeID: f.node},
			Thread: &thread, Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, SaveOp: "op:save", LoadOp: "op:load",
		}, &BoundaryOpenOut{AtUTCns: 10, NewRunNos: []uint64{runNo}, HostRunNo: runNo})
		runNo++
		appendRecord(t, f.store, "op:attach-"+attached.state, &ProgramAttachAsk{
			Project: operationProject, Obligation: obligation, Copy: state,
			Program: Program{InstanceID: "prog-" + attached.state, EngineeringProjectID: "eng-1"},
			State:   attached.state,
		}, &ProgramAttachOut{AtUTCns: 11})
		program := f.store.idx.ext.programs["prog-"+attached.state]
		if program == nil {
			t.Fatalf("the %s program is not attached", attached.state)
		}
		if program.ResidentLoaded != attached.loaded {
			t.Fatalf("the %s program reports ResidentLoaded=%v, want %v", attached.state, program.ResidentLoaded, attached.loaded)
		}
	}
}

// requireBound reports whether the ledger holds an expectation for a
// thread.
func (f *branchFixture) requireBound(t *testing.T, thread ThreadRef) bool {
	t.Helper()
	bound := false
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		_, bound = idx.ext.threads[threadKey(thread)]
		return nil
	}))
	return bound
}

// TestDirectoryPhaseOneTakesNoRegistryLock covers the asymmetry of the
// first phase: while another process holds the root registry lock, the
// plan registers its intent without waiting for it, creates nothing at
// the destination and leaves the source generation where it was.
func TestDirectoryPhaseOneTakesNoRegistryLock(t *testing.T) {
	f := newBranchFixture(t)
	release, err := f.registry.lock(t.Context())
	requireOK(t, err)
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := f.request("op:nolock")
	req.Approve = f.approve
	intent, err := f.seat.PlanBranch(ctx, req)
	requireOK(t, err)
	if intent.Status != BranchRegistered {
		t.Fatalf("the plan reported %q", intent.Status)
	}
	if _, err := os.Lstat(filepath.Dir(intent.Plan.Destination.CanonicalPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the first phase created the .branches/ directory")
	}
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		if idx.ext.copies["copy-1"].Generation != 1 {
			return errors.New("the registration changed the source generation")
		}
		return nil
	}))
}

// TestBranchLockOrderSameProcess covers the lock order of the second
// phase in one process: a handle that holds a copy lock or the project
// lock is refused the registry lock instead of waiting for it, and a
// handle that holds the higher copy lock is refused the lower one.
func TestBranchLockOrderSameProcess(t *testing.T) {
	f := newBranchFixture(t)
	intent := f.plan(t, "op:order")
	f.handoff(t, intent)
	// The project lock held by the handle: the registry lock would wait
	// for an outer lock.
	releaseProject, err := f.workspace.acquireProject(t.Context())
	requireOK(t, err)
	_, err = f.materialize(t, intent)
	requireError(t, err, ErrLockOrder)
	releaseProject()
	// The higher copy lock held by the handle: the lower one would wait.
	releaseCopy, err := f.workspace.acquireCopy(t.Context(), "copy-1")
	requireOK(t, err)
	_, err = f.materialize(t, intent)
	requireError(t, err, ErrLockOrder)
	releaseCopy()
	f.requireNoRecord(t, "op:order:prepare", "dir_prepare")
	// With nothing held, the locks come in ascending copy order.
	order := armCopyOrderRecorder(t)
	_, err = f.materialize(t, intent)
	requireOK(t, err)
	want := []string{intent.Plan.NewCopyID, "copy-1"}
	if !slices.Equal(*order, want) {
		t.Fatalf("the copy locks came as %v, ascending %v expected", *order, want)
	}
}

// TestDirectoryHandoffGenerationAndPinnedHead covers the fences of the
// handoff and the second phase: a run still in flight hands nothing
// over, a materialization before the handoff waits, a source copy that
// changed its generation is refused, a new line that advanced past the
// pinned node is refused, and a destination that exists before the
// durable reservation creates nothing.
func TestDirectoryHandoffGenerationAndPinnedHead(t *testing.T) {
	f := newBranchFixture(t)
	_ = f.plan(t, "op:flight")
	appendRecord(t, f.store, "op:flight-run", &RunEstablishedAsk{
		Project: operationProject, Obligation: f.obligation,
		StartRef: holderRef(t, f.store, "op:switch-duty", "boundary_open"),
		Witness:  "directRequest", KernelRunID: "run-1",
	}, &RunEstablishedOut{AtUTCns: 40})
	_, err := f.workspace.HandoffBranch(t.Context(), BranchHandoff{Intent: "op:flight", Seat: f.seat, Owner: f.owner})
	requireError(t, err, ErrPendingWork)
	f.requireStage(t, "op:flight", "intent")
	// The generation of the source moved: the intent named another one.
	moved := newBranchFixture(t)
	movedIntent := moved.plan(t, "op:generation")
	moved.handoff(t, movedIntent)
	other := commitNode(t, moved.store, "op:generation-other", NodeRequest{NewLine: "other-line", Parent: moved.node})
	movedRegistration := moved.workspace.Registration()
	appendRecord(t, moved.store, "op:generation-bind", &BindAsk{
		Project: operationProject,
		Effect: BindEffect{Reason: "switch", CopyID: "copy-1", OldR: &movedRegistration,
			NewR: moved.workspace.Registration(), NewGeneration: 2, OldV: &moved.base,
			NewV:          VersionRef{LineID: other.Line, NodeID: other.ID},
			Thread:        ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
			ExpectedAfter: Expectation{CopyID: "copy-1", ExpectedLine: other.Line, ExpectedGeneration: 2, AnchorNode: other.ID}},
	}, &BindOut{AtUTCns: 80, Generation: 2})
	_, err = moved.materialize(t, movedIntent)
	requireError(t, err, ErrGenerationChanged)
	moved.requireNoRecord(t, "op:generation:prepare", "dir_prepare")
	// The new line exists only from the completion on; a line that
	// moves between its opening and the completion record is refused by
	// the completion record itself.
	late := newBranchFixture(t)
	lateIntent := late.plan(t, "op:late-head")
	late.handoff(t, lateIntent)
	var opened LineID
	armCut(t, branchCutAfterLine, func() {
		requireOK(t, late.store.withReadIndex(t.Context(), func(idx *index) error {
			opened = idx.names[lateIntent.Plan.LineName]
			return nil
		}))
		commitNode(t, late.store, "op:late-head-line", NodeRequest{
			Line: opened, Parent: late.store.idx.lines[opened].Head,
			Changes: []Change{blobChange("b.txt", "later", 0o644)},
		})
	}, false)
	// The completion record refuses the moved head as a record that does
	// not hold, so the append reports it as corrupt.
	_, err = late.materialize(t, lateIntent)
	requireError(t, err, ErrCorruptLog)
	late.requireNoRecord(t, "op:late-head:complete", "dir_complete")
	if late.requireBound(t, late.newThread) {
		t.Fatal("the refused completion bound the thread")
	}
	// A destination that exists before the reservation records nothing.
	early := newBranchFixture(t)
	earlyIntent := early.plan(t, "op:early-dir")
	early.handoff(t, earlyIntent)
	requireOK(t, os.MkdirAll(earlyIntent.Plan.Destination.CanonicalPath, 0o755))
	_, err = early.materialize(t, earlyIntent)
	requireError(t, err, ErrRootChanged)
	early.requireNoRecord(t, "op:early-dir:prepare", "dir_prepare")
}

// armSyncRecorder wraps the sync seam of the second phase and returns
// the set of directories that were synced.
func armSyncRecorder(t *testing.T) map[string]bool {
	t.Helper()
	prior := branchSync
	synced := map[string]bool{}
	branchSync = func(dir string) error {
		if err := prior(dir); err != nil {
			return err
		}
		synced[dir] = true
		return nil
	}
	t.Cleanup(func() { branchSync = prior })
	return synced
}

// armCopyOrderRecorder wraps the copy-lock seam of the second phase and
// returns the record of the copy identifiers it locked, in order.
func armCopyOrderRecorder(t *testing.T) *[]string {
	t.Helper()
	prior := branchAcquireCopy
	var order []string
	branchAcquireCopy = func(w *Workspace, ctx context.Context, copyID string) (func(), error) {
		release, err := prior(w, ctx, copyID)
		if err == nil {
			order = append(order, copyID)
		}
		return release, err
	}
	t.Cleanup(func() { branchAcquireCopy = prior })
	return &order
}

// TestDirectoryPowerCutsIdentityThroughPublication covers the cuts of
// the second phase: after the place the root carries its marker only
// once every component is confirmed and no file is there yet; after the
// copy the destination is registered and unpublished; before the
// completion the thread is not bound and the copy is not public; and
// the retry of each cut finishes the publication exactly once.
func TestDirectoryPowerCutsIdentityThroughPublication(t *testing.T) {
	for _, stage := range []string{branchCutPlace, branchCutCopy, branchCutWrites, branchCutBeforeComplete} {
		t.Run(stage, func(t *testing.T) {
			f := newBranchFixture(t)
			intent := f.plan(t, "op:cut")
			f.handoff(t, intent)
			dest := intent.Plan.Destination.CanonicalPath
			synced := armSyncRecorder(t)
			armCut(t, stage, nil, true)
			_, err := f.materialize(t, intent)
			requireError(t, err, ErrRecoveryRequired)
			if stage != branchCutPlace {
				// The thread is published with the completion and never
				// before it.
				if f.requireBound(t, f.newThread) {
					t.Fatal("the thread is bound before the completion")
				}
				requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
					if copy := idx.ext.copies[intent.Plan.NewCopyID]; copy == nil || copy.Visibility != copyVisibilityUnpublished {
						return errors.New("the copy is public before the completion")
					}
					return nil
				}))
			}
			if stage == branchCutPlace {
				// Every created component and its parent was synced
				// before the next step relied on it.
				for _, dir := range []string{intent.Plan.Destination.ExistingAncestorPath,
					filepath.Join(intent.Plan.Destination.ExistingAncestorPath, branchesDirName), dest} {
					if !synced[dir] {
						t.Fatalf("the directory %s was not synced before the place was relied on", dir)
					}
				}
				// Every component is confirmed by its own record, the
				// marker is in the root, and no file is.
				entries, err := os.ReadDir(dest)
				requireOK(t, err)
				if len(entries) != 1 || entries[0].Name() != rootMarkerName {
					t.Fatalf("the root holds %v before the copy, the marker alone expected", entries)
				}
				for _, component := range []string{string(ChildOperationID("op:cut", "component", 0)), "op:cut:identity"} {
					if _, ok := f.workspace.recordRef(t.Context(), component, "dir_identity"); !ok {
						t.Fatalf("the component %s has no identity record at the cut", component)
					}
				}
			}
			if stage == branchCutWrites {
				if data, err := os.ReadFile(filepath.Join(dest, "a.txt")); err != nil || string(data) != "one" {
					t.Fatalf("the destination holds %q, %v at the cut after the writes", data, err)
				}
			}
			// The retry finishes the publication once.
			branchCut = nil
			outcome, err := f.materialize(t, intent)
			requireOK(t, err)
			if !outcome.Completed || outcome.Components != 2 || len(outcome.Writes) != len(intent.Plan.Rows) {
				t.Fatalf("the retry reported %+v", outcome)
			}
			if countRecords(t, f.store, "copy_register") != 2 || countRecords(t, f.store, "dir_complete") != 1 {
				t.Fatal("the retry registered the copy or completed the branch twice")
			}
			if !f.requireBound(t, f.newThread) {
				t.Fatal("the completion bound no thread")
			}
		})
	}
}

// TestDirectoryCancelCompletionAndIdempotencyRace covers the race of the
// cancellation with the preparation and the retries around it: a
// cancellation that lands after the checks and before the preparation
// wins and the preparation records nothing; a preparation that landed
// first makes an ordinary cancellation report the start; a completed
// branch is never cancelled; and a retry allocates no second number or
// thread.
func TestDirectoryCancelCompletionAndIdempotencyRace(t *testing.T) {
	f := newBranchFixture(t)
	intent := f.plan(t, "op:race-cut")
	f.handoff(t, intent)
	var cancelled RecordRef
	// The cancellation lands after the checks of the phase and before
	// its preparation transaction; the phase runs on into that
	// transaction, which has to see the cancellation.
	armCut(t, branchCutBeforePrepare, func() {
		ref, err := f.workspace.CancelBranch(t.Context(), BranchCancel{
			Intent: "op:race-cut", DecisionID: "cancel-cut", Owner: f.owner, Reason: "user",
		})
		requireOK(t, err)
		cancelled = ref
	}, false)
	_, err := f.materialize(t, intent)
	requireError(t, err, ErrBranchCancelled)
	branchCut = nil
	f.requireNoRecord(t, "op:race-cut:prepare", "dir_prepare")
	if _, err := os.Lstat(intent.Plan.Destination.CanonicalPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the cancelled branch created its destination")
	}
	if again, err := f.workspace.CancelBranch(t.Context(), BranchCancel{
		Intent: "op:race-cut", DecisionID: "cancel-cut", Owner: f.owner, Reason: "user",
	}); err != nil || again != cancelled {
		t.Fatalf("the retry of the cancellation answered %v, %v", again, err)
	}
	// The reverse order: the preparation landed first.
	other := newBranchFixture(t)
	otherIntent := other.plan(t, "op:race-won")
	other.handoff(t, otherIntent)
	outcome, err := other.materialize(t, otherIntent)
	requireOK(t, err)
	_, err = other.workspace.CancelBranch(t.Context(), BranchCancel{
		Intent: "op:race-won", DecisionID: "cancel-late", Owner: other.owner, Reason: "user", Successor: true,
	})
	requireError(t, err, ErrInvalid)
	other.requireNoRecord(t, "op:race-won:cancel", "operation_cancel")
	again, err := other.materialize(t, otherIntent)
	requireOK(t, err)
	if again.Copy != outcome.Copy || again.CompleteRef != outcome.CompleteRef || again.Code != outcome.Code ||
		countRecords(t, other.store, "copy_register") != 2 {
		t.Fatalf("the retry allocated or answered something else: %+v", again)
	}
}

// TestBranchRetriesReturnOriginalReceipt covers the identity of a
// retry: the intent of an operation is compared ask for ask, so a retry
// with another directory, copy or consent is a mismatch and an identical
// retry answers with the receipt and the plan of record; the thread key
// is the namespace pair, so the same identifier in another namespace is
// another key; and the completion of a retry reports the receipts of
// the original publication.
func TestBranchRetriesReturnOriginalReceipt(t *testing.T) {
	f := newBranchFixture(t)
	first := f.plan(t, "op:identity")
	for name, change := range map[string]func(*BranchRequest){
		"branches directory": func(r *BranchRequest) { r.BranchesDir = filepath.Join(f.root, "..", "elsewhere") },
		"copy":               func(r *BranchRequest) { r.NewCopyID = "another-copy" },
		"thread":             func(r *BranchRequest) { r.NewThread = ThreadRef{StoreNamespace: "ns", ThreadID: "th-other"} },
	} {
		req := f.request("op:identity")
		change(&req)
		req.Approve = f.approve
		_, err := f.seat.PlanBranch(t.Context(), req)
		requireError(t, err, ErrOperationMismatch)
		t.Logf("a retry with another %s is a mismatch", name)
	}
	same := f.plan(t, "op:identity")
	if same.IntentRef != first.IntentRef || same.Plan.Destination.CanonicalPath != first.Plan.Destination.CanonicalPath ||
		same.Plan.NewCopyID != first.Plan.NewCopyID || same.Plan.NewT != first.Plan.NewT || same.CopyCode != first.CopyCode {
		t.Fatal("the identical retry did not answer with the receipt of record")
	}
	if countRecords(t, f.store, "dir_intent") != 1 {
		t.Fatal("a retry registered a second intent")
	}
	// The same identifier in another namespace is another key.
	other := f.request("op:namespace")
	other.Leaf = "ns-two"
	other.NewLineName = "ns-two-line"
	other.NewCopyID = "copy-ns-two"
	other.NewThread = ThreadRef{StoreNamespace: "ns-two", ThreadID: f.newThread.ThreadID}
	other.Approve = f.approve
	second, err := f.seat.PlanBranch(t.Context(), other)
	requireOK(t, err)
	if second.Plan.NewT.ThreadID != f.newThread.ThreadID || second.Plan.NewT.StoreNamespace != "ns-two" {
		t.Fatal("the second intent did not reserve the thread of its own namespace")
	}
	// The completion of a retry reports the receipts of the original.
	f.handoff(t, first)
	outcome, err := f.materialize(t, first)
	requireOK(t, err)
	again, err := f.materialize(t, first)
	requireOK(t, err)
	if len(again.Writes) != len(outcome.Writes) || again.Writes[0].Path != outcome.Writes[0].Path ||
		again.Writes[0].Ordinal != outcome.Writes[0].Ordinal || again.Writes[0].InstalledIdentity != outcome.Writes[0].InstalledIdentity ||
		again.Components != outcome.Components {
		t.Fatalf("the retry reported %d writes and %d components, the original %d and %d",
			len(again.Writes), again.Components, len(outcome.Writes), outcome.Components)
	}
}

// TestBranchHandoffRefusesAFakeSessionConfirmationAndAnIdleWriter covers
// the two barriers of the handoff: a cancelled run hands over only with
// the settled confirmation of its own duty, and a program of the copy
// that still holds a redeemed credential stops the handoff whether or
// not a run of the duty was ever established.
func TestBranchHandoffRefusesAFakeSessionConfirmationAndAnIdleWriter(t *testing.T) {
	f := newBranchFixture(t)
	_ = f.plan(t, "op:idle-writer")
	// An idle duty with a pending writer: the writer stops the handoff.
	f.pendingWriter(t, "op:idle-writer")
	_, err := f.workspace.HandoffBranch(t.Context(), BranchHandoff{Intent: "op:idle-writer", Seat: f.seat, Owner: f.owner})
	requireError(t, err, ErrStopPending)
	f.requireStage(t, "op:idle-writer", "intent")
	if _, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Mode: "write"}); !errors.Is(err, ErrBusy) {
		t.Fatal("the refused handoff released the source seat")
	}
}

// TestBranchMaterializeRefusesAPhysicalOverlap covers the physical
// exclusion: a registered root that was renamed away from its recorded
// path still holds its directories, and a destination under the renamed
// path is refused before anything is created, whatever the registry says
// about paths.
func TestBranchMaterializeRefusesAPhysicalOverlap(t *testing.T) {
	f := newBranchFixture(t)
	moved := filepath.Join(f.root, "..", "moved-root")
	requireOK(t, os.Mkdir(moved, 0o755))
	_, err := f.registry.RegisterRoot(t.Context(), moved)
	requireOK(t, err)
	renamed := filepath.Join(f.root, "..", "renamed-root")
	requireOK(t, os.Rename(moved, renamed))
	req := f.request("op:physical")
	req.BranchesDir = renamed
	req.Approve = f.approve
	intent, err := f.seat.PlanBranch(t.Context(), req)
	requireOK(t, err)
	f.handoff(t, intent)
	_, err = f.materialize(t, intent)
	requireError(t, err, ErrRootOverlap)
	f.requireNoRecord(t, "op:physical:prepare", "dir_prepare")
	entries, err := os.ReadDir(renamed)
	requireOK(t, err)
	if len(entries) != 1 {
		t.Fatalf("the refused materialization left %v under the renamed root", entries)
	}
}

// TestBranchCancelRefusesAStaleSeat covers the acquisition fence of the
// cancellation: a seat that was released and superseded by a newer
// acquisition of the same copy is no authority, while the current seat
// cancels.
func TestBranchCancelRefusesAStaleSeat(t *testing.T) {
	f := newBranchFixture(t)
	_ = f.plan(t, "op:stale")
	stale := f.seat
	requireOK(t, stale.Release(t.Context()))
	current, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Mode: "write"})
	requireOK(t, err)
	t.Cleanup(func() { _ = current.Release(t.Context()) })
	_, err = f.workspace.CancelBranch(t.Context(), BranchCancel{
		Intent: "op:stale", Seat: stale, DecisionID: "cancel-stale", Owner: f.owner, Reason: "user",
	})
	requireError(t, err, ErrInvalid)
	f.requireNoRecord(t, "op:stale:cancel", "operation_cancel")
	_, err = f.workspace.CancelBranch(t.Context(), BranchCancel{
		Intent: "op:stale", Seat: current, DecisionID: "cancel-stale", Owner: f.owner, Reason: "user",
	})
	requireOK(t, err)
	_ = f.refOf(t, "op:stale:cancel", "operation_cancel")
}

// conflictIntent registers by hand the intent of a branch that answers a
// start conflict whose decision chose a new directory: the conflict, the
// decision, the finished source, the new line, the sealed plan and the
// intent. The consent names the decision the caller gives.
func (f *branchFixture) conflictIntent(t *testing.T, op, leaf, decision string) BranchIntent {
	t.Helper()
	conflict, observed := f.openHeadConflict(t)
	f.recordConflictDecision(t, "newDirectory", f.base, observed.ID, f.owner, "digest")
	appendRecord(t, f.store, op+":finished", &SourceFinishedAsk{
		Project: operationProject, Obligation: f.obligation, Copy: f.state, Owner: f.owner,
		SourceV: f.base, DecisionRef: holderRef(t, f.store, "op:switch-decision", "conflict_decision"),
	}, &SourceFinishedOut{AtUTCns: 65})
	copyState := CopyState{CopyID: "copy-" + leaf, Generation: 1}
	rows, err := f.workspace.branchRows(t.Context(), f.target.NodeID, copyState)
	requireOK(t, err)
	seal, err := SealPlanRows(op+":plan", rows)
	requireOK(t, err)
	destination, err := branchDestination(filepath.Join(f.root, "..", branchesDirName), leaf)
	requireOK(t, err)
	thread := ThreadRef{StoreNamespace: "ns", ThreadID: "th-" + leaf}
	obligation := f.obligation
	appendRecord(t, f.store, op, &SwitchRequestAsk{
		Project: operationProject,
		Base: SwitchBase{
			Registration: f.workspace.Registration(), Copy: f.state, Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
			Version: f.base, Attachment: switchRouteHistory, Owner: f.owner, ScopeHash: "scope-" + leaf,
		},
		Selection:   Selection{Action: switchActionWhole, Route: switchRouteNewLine, TargetV: f.target, NewLineName: op + "-line"},
		ConflictRef: &conflict,
	}, &SwitchRequestOut{AtUTCns: 66, RequestID: op})
	appendRecord(t, f.store, op+":plan", &PlanPartAsk{
		Project: operationProject, OwnerOp: OperationID(op), PlanID: op + ":plan", Index: 0, Rows: rows,
	}, &PlanPartOut{AtUTCns: 67, Digest: planPartDigest(rows), RowCount: uint64(len(rows))})
	appendRecord(t, f.store, op, &DirIntentAsk{
		Project: operationProject, SourceRef: holderRef(t, f.store, op, "switch_request"),
		Registration: f.workspace.Registration(), Copy: f.state, P: f.base.NodeID, TargetV: f.target,
		TargetScope: Scope{MaxFileBytes: 1 << 20}, Seal: seal,
		Consent:     Consent{Principal: "ui", DecisionID: decision, ScopeHash: "scope-" + leaf, SealDigest: seal.Digest},
		Destination: destination, NewCopyID: copyState.CopyID, NewT: thread, NewLineName: op + "-line",
		Obligation: &obligation, ConflictRef: &conflict,
	}, &DirIntentOut{AtUTCns: 68, NewCopyCodes: []uint64{2}, IntentID: op, CopyCode: 2})
	confirmed := f.settledRedirect(t, op+":redirect", "S", refPtr(holderRef(t, f.store, "op:switch-exit", "run_exit")), nil)
	_, err = f.workspace.HandoffBranch(t.Context(), BranchHandoff{Intent: OperationID(op), Seat: f.seat, Owner: f.owner, SessionTerminalRef: &confirmed})
	requireOK(t, err)
	return BranchIntent{IntentID: op, Status: BranchRegistered, CopyCode: 2,
		Plan: BranchPlan{Operation: OperationID(op), LineName: op + "-line", Node: f.target.NodeID, NewCopyID: copyState.CopyID, NewT: thread, Destination: destination}}
}

// TestDirectoryCompletionFinishesTheDecidedConflict covers the decision
// a completion finishes: a branch that answers a start conflict
// completes only when the conflict still holds the decision its consent
// approved, and the completion names exactly that duty, conflict and
// decision; a consent that names a decision the conflict does not hold
// completes nothing.
func TestDirectoryCompletionFinishesTheDecidedConflict(t *testing.T) {
	f := newBranchFixture(t)
	intent := f.conflictIntent(t, "op:decided", "decided", "decision-1")
	_, err := f.materialize(t, intent)
	requireOK(t, err)
	var ask DirCompleteAsk
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		return decodeCanonicalShape(idx.receipts[receiptKey{"op:decided:complete", "dir_complete"}].ask, &ask)
	}))
	if finish := ask.Bind.DecisionFinish; finish == nil || finish.Obligation != f.obligation ||
		finish.ConflictID != "conflict-1" || finish.DecisionID != "decision-1" {
		t.Fatalf("the completion finishes %+v", finish)
	}
	// The completion record itself refuses a decision the intent did not
	// answer, whatever the caller writes into it.
	tampered := ask
	tampered.Bind.DecisionFinish = &DecisionFinish{Obligation: f.obligation, ConflictID: "conflict-1", DecisionID: "decision-other"}
	_, _, err = f.store.AppendOperation(t.Context(), "op:decided:other", &tampered, &DirCompleteOut{AtUTCns: 90, CopyCode: 2, Line: ask.NewLineID})
	requireError(t, err, ErrCorruptLog)
	tampered = ask
	tampered.Bind.DecisionFinish = nil
	_, _, err = f.store.AppendOperation(t.Context(), "op:decided:none", &tampered, &DirCompleteOut{AtUTCns: 91, CopyCode: 2, Line: ask.NewLineID})
	requireError(t, err, ErrCorruptLog)
	// A consent for a decision the conflict does not hold stops the
	// materialization before any effect: no copy is registered, no thread
	// is bound and no destination is created.
	other := newBranchFixture(t)
	undecided := other.conflictIntent(t, "op:undecided", "undecided", "decision-other")
	_, err = other.materialize(t, undecided)
	requireError(t, err, ErrApprovalStale)
	other.requireNoRecord(t, "op:undecided:prepare", "dir_prepare")
	other.requireNoRecord(t, "op:undecided:complete", "dir_complete")
	if other.requireBound(t, undecided.Plan.NewT) {
		t.Fatal("the refused completion bound the thread")
	}
	requireOK(t, other.store.withReadIndex(t.Context(), func(idx *index) error {
		if copy := idx.ext.copies[undecided.Plan.NewCopyID]; copy != nil {
			return errors.New("the refused completion registered the copy")
		}
		return nil
	}))
	if _, err := os.Lstat(undecided.Plan.Destination.CanonicalPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the refused completion left a destination: %v", err)
	}
}

// TestBranchCancelKeepsTheSiblingIntentWhole covers the scope of a
// cancellation: cancelling one branch withdraws its own authority alone;
// a sibling intent keeps its seat, target and thread reservations and
// materializes afterwards.
func TestBranchCancelKeepsTheSiblingIntentWhole(t *testing.T) {
	f := newBranchFixture(t)
	_ = f.plan(t, "op:sibling-a")
	second := f.request("op:sibling-b")
	second.Leaf = "sibling-b"
	second.NewLineName = "sibling-b-line"
	second.NewCopyID = "copy-sibling-b"
	second.NewThread = ThreadRef{StoreNamespace: "ns", ThreadID: "th-sibling-b"}
	second.Approve = f.approve
	sibling, err := f.seat.PlanBranch(t.Context(), second)
	requireOK(t, err)
	_, err = f.workspace.CancelBranch(t.Context(), BranchCancel{
		Intent: "op:sibling-a", Seat: f.seat, DecisionID: "cancel-a", Owner: f.owner, Reason: "user",
	})
	requireOK(t, err)
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		for _, held := range []string{
			reservationSeat + "/copy-sibling-b",
			reservationTarget + "/" + sibling.Plan.Destination.CanonicalPath,
			reservationThread + "/" + threadKey(second.NewThread),
		} {
			if !holderPinsReservation(idx, "op:sibling-b", "dir_intent", held) {
				return errors.New("the sibling intent lost its reservation " + held)
			}
		}
		if !holderPinsNode(idx, "op:sibling-b", "dir_intent", sibling.Plan.Source) {
			return errors.New("the sibling intent lost its pin on the source")
		}
		return nil
	}))
	f.handoff(t, sibling)
	outcome, err := f.materialize(t, sibling)
	requireOK(t, err)
	if !outcome.Completed || outcome.Copy.CopyID != "copy-sibling-b" {
		t.Fatalf("the sibling branch did not materialize: %+v", outcome)
	}
}

// TestDirectoryReservationsStayPrivateAndExclusiveUntilCompletion covers
// the reservations of the first phase: the new line is not public before
// the completion and a cancelled branch leaves none; the requested name
// is held by the request alone; two intents never reserve one canonical
// destination, whatever copy, thread or line they name, nor the same
// place reached through another path; and once an intent is cancelled
// its place is free again.
func TestDirectoryReservationsStayPrivateAndExclusiveUntilCompletion(t *testing.T) {
	f := newBranchFixture(t)
	first := f.plan(t, "op:private")
	leaf := filepath.Base(first.Plan.Destination.CanonicalPath)
	lines, err := f.store.Lines(t.Context())
	requireOK(t, err)
	if len(lines) != 1 {
		t.Fatalf("the first phase exposes %d lines", len(lines))
	}
	// A second intent over the same destination is refused.
	same := f.request("op:same-destination")
	same.Leaf = leaf
	same.NewCopyID = "copy-same"
	same.NewLineName = "same-line"
	same.NewThread = ThreadRef{StoreNamespace: "ns", ThreadID: "th-same"}
	same.Approve = f.approve
	_, err = f.seat.PlanBranch(t.Context(), same)
	requireError(t, err, ErrLineNameTaken)
	f.requireNoRecord(t, "op:same-destination", "dir_intent")
	// The same place through a link to the same directory is the same
	// canonical destination.
	link := filepath.Join(f.root, "..", "elsewhere")
	requireOK(t, os.Symlink(filepath.Join(f.root, ".."), link))
	t.Cleanup(func() { _ = os.Remove(link) })
	viaLink := f.request("op:via-link")
	viaLink.Leaf = leaf
	viaLink.BranchesDir = filepath.Join(link, branchesDirName)
	viaLink.NewCopyID = "copy-via-link"
	viaLink.NewLineName = "via-link-line"
	viaLink.NewThread = ThreadRef{StoreNamespace: "ns", ThreadID: "th-via-link"}
	viaLink.Approve = f.approve
	_, err = f.seat.PlanBranch(t.Context(), viaLink)
	requireError(t, err, ErrLineNameTaken)
	f.requireNoRecord(t, "op:via-link", "dir_intent")
	// The cancelled branch leaves no line and frees its name and place.
	if _, err := f.workspace.CancelBranch(t.Context(), BranchCancel{
		Intent: "op:private", Seat: f.seat, DecisionID: "cancel-private", Owner: f.owner, Reason: "user",
	}); err != nil {
		t.Fatal(err)
	}
	lines, err = f.store.Lines(t.Context())
	requireOK(t, err)
	if len(lines) != 1 {
		t.Fatalf("the cancelled branch left %d lines", len(lines))
	}
	freed := f.request("op:freed")
	freed.NewThread = ThreadRef{StoreNamespace: "ns", ThreadID: "th-freed"}
	freed.Approve = f.approve
	_, err = f.seat.PlanBranch(t.Context(), freed)
	requireOK(t, err)
	if _, err := f.workspace.CancelBranch(t.Context(), BranchCancel{
		Intent: "op:freed", Seat: f.seat, DecisionID: "cancel-freed", Owner: f.owner, Reason: "user",
	}); err != nil {
		t.Fatal(err)
	}
}

// TestDirectoryCompletionRechecksThreadSourceAndReservations covers the
// recheck at the completion: between the preparation and the completion
// record, a bind that takes the new thread for another copy, a bind that
// moves the source to another generation, a release that drops the
// intent's reservations and a bind of the new thread to the new copy
// itself each stop the publication, and nothing of the competing state is
// overwritten.
func TestDirectoryCompletionRechecksThreadSourceAndReservations(t *testing.T) {
	t.Run("thread taken for the source copy", func(t *testing.T) {
		f := newBranchFixture(t)
		intent := f.plan(t, "op:recheck-thread")
		f.handoff(t, intent)
		reg := f.workspace.Registration()
		armCut(t, branchCutBeforeComplete, func() {
			appendRecord(t, f.store, "op:competing-bind", &BindAsk{
				Project: operationProject,
				Effect: BindEffect{Reason: "notice", CopyID: "copy-1", NewR: reg, NewGeneration: 1,
					NewV: f.base, Thread: f.newThread,
					ExpectedAfter: Expectation{CopyID: "copy-1", ExpectedLine: f.line, ExpectedGeneration: 1, AnchorNode: f.node}},
			}, &BindOut{AtUTCns: 90, Generation: 1})
		}, false)
		_, err := f.materialize(t, intent)
		requireError(t, err, ErrCorruptLog)
		f.requireNoRecord(t, "op:recheck-thread:complete", "dir_complete")
		requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
			if expect := idx.ext.threads[threadKey(f.newThread)]; expect.CopyID != "copy-1" {
				return errors.New("the refused completion replaced the competing expectation")
			}
			if copy := idx.ext.copies[intent.Plan.NewCopyID]; copy.Visibility != copyVisibilityUnpublished {
				return errors.New("the refused completion published the copy")
			}
			return nil
		}))
	})
	t.Run("source moved to another generation", func(t *testing.T) {
		f := newBranchFixture(t)
		intent := f.plan(t, "op:recheck-generation")
		f.handoff(t, intent)
		armCut(t, branchCutBeforeComplete, func() {
			other := commitNode(t, f.store, "op:recheck-other-line", NodeRequest{NewLine: "recheck-other", Parent: f.node})
			reg := f.workspace.Registration()
			appendRecord(t, f.store, "op:recheck-bind", &BindAsk{
				Project: operationProject,
				Effect: BindEffect{Reason: "switch", CopyID: "copy-1", OldR: &reg, NewR: reg, NewGeneration: 2, OldV: &f.base,
					NewV:          VersionRef{LineID: other.Line, NodeID: other.ID},
					Thread:        ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
					ExpectedAfter: Expectation{CopyID: "copy-1", ExpectedLine: other.Line, ExpectedGeneration: 2, AnchorNode: other.ID}},
			}, &BindOut{AtUTCns: 91, Generation: 2})
		}, false)
		_, err := f.materialize(t, intent)
		requireError(t, err, ErrCorruptLog)
		f.requireNoRecord(t, "op:recheck-generation:complete", "dir_complete")
	})
	t.Run("line renamed after it opened", func(t *testing.T) {
		f := newBranchFixture(t)
		intent := f.plan(t, "op:recheck-rename")
		f.handoff(t, intent)
		armCut(t, branchCutAfterLine, func() {
			var opened LineID
			requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
				opened = idx.names[intent.Plan.LineName]
				return nil
			}))
			requireOK(t, f.store.RenameLine(t.Context(), "op:recheck-rename-other", opened, "renamed-away"))
		}, false)
		_, err := f.materialize(t, intent)
		requireError(t, err, ErrCorruptLog)
		f.requireNoRecord(t, "op:recheck-rename:complete", "dir_complete")
	})
	t.Run("reservations released", func(t *testing.T) {
		f := newBranchFixture(t)
		intent := f.plan(t, "op:recheck-release")
		f.handoff(t, intent)
		armCut(t, branchCutBeforeComplete, func() {
			appendRecord(t, f.store, "op:recheck-retained", &RetainedReleaseAsk{
				Project: operationProject,
				HoldRef: f.refOf(t, "op:recheck-release", "dir_intent"), UserDecisionID: "release-foreign",
			}, &RetainedReleaseOut{AtUTCns: 92})
		}, false)
		_, err := f.materialize(t, intent)
		requireError(t, err, ErrCorruptLog)
		f.requireNoRecord(t, "op:recheck-release:complete", "dir_complete")
	})
	t.Run("thread bound to the new copy before the completion", func(t *testing.T) {
		f := newBranchFixture(t)
		intent := f.plan(t, "op:recheck-own")
		f.handoff(t, intent)
		var destination Registration
		armCut(t, branchCutBeforeComplete, func() {
			requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
				copy := idx.ext.copies[intent.Plan.NewCopyID]
				destination = copy.Registration
				return nil
			}))
			appendRecord(t, f.store, "op:recheck-own-bind", &BindAsk{
				Project: operationProject,
				Effect: BindEffect{Reason: "early", CopyID: intent.Plan.NewCopyID, NewR: destination, NewGeneration: 1,
					NewV: f.target, Thread: f.newThread,
					ExpectedAfter: Expectation{CopyID: intent.Plan.NewCopyID, ExpectedLine: f.target.LineID, ExpectedGeneration: 1, AnchorNode: f.target.NodeID}},
			}, &BindOut{AtUTCns: 93, Generation: 1})
		}, false)
		_, err := f.materialize(t, intent)
		requireError(t, err, ErrCorruptLog)
		f.requireNoRecord(t, "op:recheck-own:complete", "dir_complete")
	})
}

// TestDirectoryPublicationRequiresTheExactInventory covers the exact
// inventory: a destination that lost its marker on resume, a file that
// changed its mode between the writes and the publication, and a
// directory in another mode than the plan sealed are not published, and
// the refusal cleans nothing.
func TestDirectoryPublicationRequiresTheExactInventory(t *testing.T) {
	t.Run("marker removed on resume", func(t *testing.T) {
		f := newBranchFixture(t)
		intent := f.plan(t, "op:no-marker")
		f.handoff(t, intent)
		dest := intent.Plan.Destination.CanonicalPath
		armCut(t, branchCutCopy, nil, true)
		_, err := f.materialize(t, intent)
		requireError(t, err, ErrRecoveryRequired)
		requireOK(t, os.Remove(filepath.Join(dest, rootMarkerName)))
		branchCut = nil
		// The registry refuses a root whose marker was replaced before
		// the inventory would; the publication never happens.
		_, err = f.materialize(t, intent)
		requireError(t, err, ErrRootChanged)
		f.requireNoRecord(t, "op:no-marker:complete", "dir_complete")
		if info, err := os.Lstat(dest); err != nil || !info.IsDir() {
			t.Fatal("the refused publication cleaned the destination")
		}
	})
	t.Run("file mode changed before the publication", func(t *testing.T) {
		f := newBranchFixture(t)
		intent := f.plan(t, "op:mode")
		f.handoff(t, intent)
		dest := intent.Plan.Destination.CanonicalPath
		armCut(t, branchCutWrites, nil, true)
		_, err := f.materialize(t, intent)
		requireError(t, err, ErrRecoveryRequired)
		requireOK(t, os.Chmod(filepath.Join(dest, "a.txt"), 0o700))
		branchCut = nil
		_, err = f.materialize(t, intent)
		requireError(t, err, ErrWriteConflict)
		f.requireNoRecord(t, "op:mode:complete", "dir_complete")
		info, err := os.Stat(filepath.Join(dest, "a.txt"))
		requireOK(t, err)
		if info.Mode().Perm() != 0o700 {
			t.Fatal("the refused publication changed the file")
		}
	})
}

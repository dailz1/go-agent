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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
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
			reservationThread + "/" + f.newThread.ThreadID,
		} {
			if !idx.ext.resPins[held]["op:branch"] {
				return errors.New("the intent does not hold its reservation " + held)
			}
		}
		if !idx.ext.pins[intent.Plan.Source]["op:branch"] || !idx.ext.pins[intent.Plan.TargetV.NodeID]["op:branch"] {
			return errors.New("the intent does not pin the source and the target")
		}
		plan := idx.ext.plans[string(switchPlanOp("op:branch"))]
		if plan == nil || plan.Digest != intent.Plan.Seal.Digest || plan.Rows != uint64(len(intent.Plan.Rows)) {
			return errors.New("the plan part does not seal the rows of the intent")
		}
		line := idx.lines[intent.Plan.Line]
		if line.ID == 0 || line.Name != defaultLeaf("op:branch") || line.Head != intent.Plan.Node {
			return errors.New("the new line does not point at the pinned node")
		}
		if idx.nodes[intent.Plan.Node].Parent != f.target.NodeID || idx.nodes[intent.Plan.Node].root.String() != nodeTreeHash(t, f.store, f.target.NodeID) {
			return errors.New("the pinned node is not a child of the target with the tree of the target")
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
	conflict, observed := f.openHeadConflict(t)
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
	confirmed := holderRef(t, f.store, "op:switch-exit", "run_exit")
	// Without the record the files of the source are not finished.
	_, err = f.workspace.HandoffBranch(t.Context(), BranchHandoff{
		Intent: "op:r16", Owner: f.owner, SessionTerminalRef: &confirmed,
	})
	requireError(t, err, ErrSavePending)
	appendRecord(t, f.store, "op:r16-finished", &SourceFinishedAsk{
		Project: operationProject, Obligation: f.obligation, Copy: f.state, Owner: f.owner,
		SourceV: f.base, DecisionRef: holderRef(t, f.store, "op:switch-decision", "conflict_decision"),
	}, &SourceFinishedOut{AtUTCns: 60})
	// Without the confirmation of the cancelled session the handoff waits.
	_, err = f.workspace.HandoffBranch(t.Context(), BranchHandoff{Intent: "op:r16", Owner: f.owner})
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
		outcome.Code != intent.CopyCode || outcome.Line != intent.Plan.Line || outcome.Node != intent.Plan.Node || outcome.Thread != f.newThread {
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
		if copy.Visibility != copyVisibilityOnline || copy.Generation != 1 || copy.Line != intent.Plan.Line ||
			copy.Node != intent.Plan.Node || copy.Code != intent.CopyCode ||
			copy.Registration.RegistrationID != outcome.Registration.RegistrationID {
			return errors.New("the completion did not publish the copy as the outcome names it")
		}
		expect := idx.ext.threads[threadKey(f.newThread)]
		if expect.CopyID != intent.Plan.NewCopyID || expect.ExpectedGeneration != 1 || expect.AnchorNode != intent.Plan.Node {
			return errors.New("the completion installed no binding for the new thread")
		}
		if idx.ext.pins[intent.Plan.Source]["op:full"] {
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
	if outcome.Node != intent.Plan.Node || outcome.Line != intent.Plan.Line {
		t.Fatalf("the materialization pinned the node %v on the line %v, the intent pinned %v on %v",
			outcome.Node, outcome.Line, intent.Plan.Node, intent.Plan.Line)
	}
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
	again, err := f.workspace.CancelBranch(t.Context(), BranchCancel{Intent: "op:early", DecisionID: "cancel-1", Owner: f.owner})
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

// TestBranchMaterializeNeverAdoptsAnUnconfirmedDirectory covers the
// adoption rule: a destination that exists without an identity record of
// this intent stops the materialization before the preparation, and the
// directory is left as it is, even when it is empty.
func TestBranchMaterializeNeverAdoptsAnUnconfirmedDirectory(t *testing.T) {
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
		{path: "src", action: writeActionEnsureParent, row: PlanRow{Path: "src", AllowedActions: []string{writeActionEnsureParent}}},
		{path: "a.txt", action: writeActionCreate, row: row},
	}}
	place := branchPlace{registration: Registration{RegistrationID: "reg-1", CanonicalPath: dir}}
	requireOK(t, os.WriteFile(filepath.Join(dir, rootMarkerName), []byte("marker"), 0o600))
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
	requireOK(t, os.Mkdir(filepath.Join(dir, "src"), 0o755))
	if err := inventoryBranch(prepared, place, writes); err != nil {
		t.Fatalf("the inventory refused an approved directory: %v", err)
	}
	// An unknown hidden entry parks the branch.
	requireOK(t, os.WriteFile(filepath.Join(dir, ".stray"), []byte("x"), 0o644))
	err = inventoryBranch(prepared, place, writes)
	requireError(t, err, ErrWriteConflict)
	requireOK(t, os.Remove(filepath.Join(dir, ".stray")))
	// The same bytes under another inode are not the file the write installed.
	requireOK(t, os.Remove(filepath.Join(dir, "a.txt")))
	requireOK(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one"), 0o644))
	err = inventoryBranch(prepared, place, writes)
	requireError(t, err, ErrWriteConflict)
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

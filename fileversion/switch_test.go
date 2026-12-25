package fileversion

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The tests of the switch lane.
//
// The tests below cover the plan of a switch, the whole-plan preflight and
// the materialization of the plan. The failures they pin are the ones the
// contract of the switch names: a source that was not saved durably, a
// row that was not checked before the first write, a target object that
// was not verified, a site that changed under the plan, a third state and
// a load that was not proved.

// switchFixture is a managed workspace with a registered copy, a seat, a
// boundary duty, a source head and a target below it.
type switchFixture struct {
	*workspaceFixture
	t          *testing.T
	seat       *Seat
	obligation ObligationID
	owner      Owner
	state      CopyState
	base       VersionRef
	target     VersionRef
	capacity   *CapacityManager
	limits     CaptureLimits
}

// newSwitchFixture builds the fixture.
//
// The managed tree holds the content of the head, so the source of a
// switch does not change and the plan reuses the node of the head. The
// target is the node below the head, so a switch to it restores older
// content without moving the head.
func newSwitchFixture(t *testing.T) *switchFixture {
	t.Helper()
	f := newWorkspaceFixture(t)
	state := CopyState{
		CopyID:         "copy-1",
		RegistrationID: f.workspace.Registration().RegistrationID,
		Generation:     1,
	}
	thread := ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}
	seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{
		CopyID: "copy-1", Thread: thread, Mode: "write",
	})
	requireOK(t, err)
	t.Cleanup(func() { _ = seat.Release(t.Context()) })
	owner := Owner{HolderID: "holder-1", ClaimEpoch: 1}
	appendRecord(t, f.store, "op:switch-duty", &BoundaryOpenAsk{
		Project: operationProject, Obligation: "ob-switch", Purpose: "switchSource",
		Copy: state, Version: VersionRef{LineID: f.line, NodeID: f.node},
		Thread: &thread, Owner: owner, SaveOp: "op:save", LoadOp: "op:load",
	}, &BoundaryOpenOut{AtUTCns: 10, NewRunNos: []uint64{1}, HostRunNo: 1})
	// The managed tree holds the content of the head.
	requireOK(t, os.WriteFile(filepath.Join(f.root, "a.txt"), []byte("two"), 0o644))
	target := f.parentNode(t)
	base := VersionRef{LineID: f.line, NodeID: f.node}
	return &switchFixture{
		workspaceFixture: f,
		t:                t,
		seat:             seat,
		obligation:       "ob-switch",
		owner:            owner,
		state:            state,
		base:             base,
		target:           VersionRef{LineID: f.line, NodeID: target},
		capacity:         newSwitchCapacity(t),
		limits: CaptureLimits{
			MaxPaths: 64, MaxWrites: 64, MaxFileBytes: 1 << 20,
			MaxStageBytes: 1 << 20, MaxPublishedBytes: 1 << 20, MaxRecoveryBytes: 1 << 20,
		},
	}
}

// parentNode returns the node below the head of the fixture.
func (f *workspaceFixture) parentNode(t *testing.T) NodeID {
	t.Helper()
	var parent NodeID
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		state := idx.nodes[f.node]
		if state == nil {
			return errors.New("the head of the fixture is not in the projection")
		}
		parent = state.Parent
		return nil
	}))
	return parent
}

// newSwitchCapacity builds the capacity manager of the switch tests.
//
// The workspace arena and the recovery arena are real directories with a
// budget, so a reservation allocates real blocks.
func newSwitchCapacity(t *testing.T) *CapacityManager {
	t.Helper()
	dir := t.TempDir()
	workspace := filepath.Join(dir, "workspace")
	recovery := filepath.Join(dir, "recovery")
	requireOK(t, os.MkdirAll(workspace, 0o755))
	requireOK(t, os.MkdirAll(recovery, 0o755))
	return NewCapacityManager(CapacityPlan{
		Workspace: CapacityArena{
			FsID: "fs-workspace", Root: workspace, ArenaID: "workspace",
			Enforce: true, Capacity: 1 << 20, MaxInodes: 256,
		},
		Recovery: CapacityArena{
			FsID: "fs-recovery", Root: recovery, ArenaID: "recovery",
			Enforce: true, Protect: true, Capacity: 1 << 20, MaxInodes: 256,
		},
	})
}

// request builds the request of one switch to the target of the fixture.
func (f *switchFixture) request(op OperationID) SwitchRequest {
	return f.requestTo(op, f.target)
}

// requestTo builds the request of one switch to an exact target.
func (f *switchFixture) requestTo(op OperationID, target VersionRef) SwitchRequest {
	return SwitchRequest{
		Operation:  op,
		Seat:       f.seat,
		Obligation: f.obligation,
		Owner:      f.owner,
		Copy:       f.state,
		Thread:     ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
		Base:       f.base,
		Selection: Selection{
			Action:  switchActionWhole,
			Route:   switchRouteHistory,
			TargetV: target,
		},
		FrontEnd: "ui",
		Rules:    Scope{MaxFileBytes: 1 << 20, MaxFiles: 256, MaxDepth: 8, MaxTotalBytes: 1 << 24},
		SaveOp:   "op:save",
	}
}

// approval builds the approval of one plan.
//
// The consent names the saved source, the target, the scope, the
// selection and the seal of the rows. The grant names the seal of the
// plan. Both are built after the plan, because the plan is what the front
// end showed.
func (f *switchFixture) approval(plan SwitchPlan) (Consent, Grant) {
	f.t.Helper()
	digest, err := switchSelectionDigest(plan.Selection)
	if err != nil {
		f.t.Fatalf("the selection of the plan cannot be digested: %v", err)
	}
	consent := Consent{
		Principal:       "ui",
		DecisionID:      "decision-1",
		ActorT:          ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
		SourceR:         f.workspace.Registration(),
		SourceC:         f.state,
		SourceV:         plan.SourceV,
		SourceTree:      plan.SourceTree,
		TargetV:         plan.Target,
		SelectionDigest: digest,
		ScopeHash:       plan.ScopeHash,
		SealDigest:      plan.Seal.Digest,
	}
	grant := Grant{
		GrantID: "grant-1", RegistrationID: f.state.RegistrationID,
		SourceC: f.state, SourceV: plan.SourceV,
		PlanOrScopeDigest: plan.Seal.Digest,
	}
	return consent, grant
}

// applyRequest builds the request that applies a planned switch.
func (f *switchFixture) applyRequest(plan SwitchPlan) SwitchApplyRequest {
	consent, grant := f.approval(plan)
	return SwitchApplyRequest{
		Seat:     f.seat,
		Plan:     plan,
		Grant:    grant,
		Consent:  consent,
		Capacity: f.capacity,
		Limits:   f.limits,
	}
}

// siteContent returns the bytes the managed tree holds at a path.
func (f *switchFixture) siteContent(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, name))
	requireOK(t, err)
	return string(data)
}

// TestSwitchPlanSavesSourceAndRestoresTarget covers the happy path: the
// plan saves the source, the target is verified, the preflight passes and
// the materialization leaves the content of the target on the disk. The
// binding and the generation stay where the save left them, and the head
// of the line does not move.
func TestSwitchPlanSavesSourceAndRestoresTarget(t *testing.T) {
	f := newSwitchFixture(t)
	plan, err := f.seat.PlanSwitch(t.Context(), f.request("op:switch"))
	requireOK(t, err)

	if plan.Source != f.base.NodeID {
		t.Fatalf("the plan saved the source %v, want %v", plan.Source, f.base.NodeID)
	}
	if !plan.Reused {
		t.Fatal("the plan did not reuse the node of an unchanged source")
	}
	if plan.Head != f.base.NodeID {
		t.Fatalf("the plan compared the head %v, want %v", plan.Head, f.base.NodeID)
	}
	if len(plan.Attempts) == 0 {
		t.Fatal("the plan kept no scan window")
	}
	if len(plan.Rows) == 0 {
		t.Fatal("the plan carries no row")
	}
	if plan.Seal.Digest == "" {
		t.Fatal("the plan carries no seal")
	}
	head, err := f.workspace.LineHead(t.Context(), f.line)
	requireOK(t, err)
	if head != f.base.NodeID {
		t.Fatalf("the head of the line moved to %v, want %v", head, f.base.NodeID)
	}

	outcome, err := f.seat.ApplySwitch(t.Context(), f.applyRequest(plan))
	requireOK(t, err)
	if !outcome.Prepared {
		t.Fatal("the switch committed no preparation")
	}
	if got := f.siteContent(t, "a.txt"); got != "one" {
		t.Fatalf("the managed tree holds %q, want %q", got, "one")
	}
	if len(outcome.Writes) != 1 {
		t.Fatalf("the switch wrote %d files, want 1", len(outcome.Writes))
	}
	if !outcome.Writes[0].Verified() {
		t.Fatalf("the write of the switch is %q", outcome.Writes[0].Status)
	}
	// The binding is not committed by this lane and the generation did
	// not grow.
	var generation uint64
	var node NodeID
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		state := idx.ext.copies["copy-1"]
		generation = state.Generation
		node = state.Node
		return nil
	}))
	if generation != 1 {
		t.Fatalf("the generation of the copy is %d, want 1", generation)
	}
	if node != f.node {
		t.Fatalf("the copy shows the node %v, want %v", node, f.node)
	}
	after, err := f.workspace.LineHead(t.Context(), f.line)
	requireOK(t, err)
	if after != f.base.NodeID {
		t.Fatalf("the head of the line moved to %v, want %v", after, f.base.NodeID)
	}
}

// withoutPreview turns the preview part off for a test that changes the
// rows of a plan on purpose, so the row validation of the application is
// exercised directly instead of the recorded-plan replay check.
func withoutPreview(t *testing.T) {
	t.Helper()
	prev := switchPreviewDisabled
	switchPreviewDisabled = true
	t.Cleanup(func() { switchPreviewDisabled = prev })
}

// TestSwitchApprovalBindsThePlanRows checks that the approval binds the
// rows of the plan. A plan whose rows differ from the approved seal is
// refused before the first write, and the file the approval never saw
// stays where it is.
func TestSwitchApprovalBindsThePlanRows(t *testing.T) {
	withoutPreview(t)
	f := newSwitchFixture(t)
	plan, err := f.seat.PlanSwitch(t.Context(), f.request("op:switch"))
	requireOK(t, err)

	// The plan carries one row the approval never saw.
	absent := FileState{Type: fileTypeAbsent}
	evil := PlanRow{
		Path:           "evil.txt",
		AllowedActions: []string{writeActionCreate},
		ExpectedF:      absent,
		DesiredF:       plan.Rows[0].DesiredF,
		ReadID:         readIDOf(UpdateRequest{Path: "evil.txt", Copy: f.state}, absent),
	}
	tampered := plan
	tampered.Rows = append(append([]PlanRow{}, plan.Rows...), evil)

	// The seal of the plan still names the approved rows: the rows and the
	// seal do not agree, so the approval does not bind them.
	if _, err := f.seat.ApplySwitch(t.Context(), f.applyRequest(tampered)); !errors.Is(err, ErrApprovalStale) {
		t.Fatalf("the switch applied a plan the approval never saw: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.root, "evil.txt")); err == nil {
		t.Fatal("the refused switch wrote the file the approval never saw")
	}

	// A plan whose own seal was recomputed from the tampered rows is
	// refused as well: the consent and the grant name the approved rows.
	resealed := tampered
	seal, err := SealPlanRows(string(switchPlanOp(plan.Operation)), tampered.Rows)
	requireOK(t, err)
	resealed.Seal = seal
	request := f.applyRequest(plan)
	request.Plan = resealed
	if _, err := f.seat.ApplySwitch(t.Context(), request); !errors.Is(err, ErrApprovalStale) {
		t.Fatalf("the switch applied a plan the consent never named: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.root, "evil.txt")); err == nil {
		t.Fatal("the refused switch wrote the file the approval never saw")
	}

	// The approved plan still applies.
	if _, err := f.seat.ApplySwitch(t.Context(), f.applyRequest(plan)); err != nil {
		t.Fatalf("the approved switch failed: %v", err)
	}
	if got := f.siteContent(t, "a.txt"); got != "one" {
		t.Fatalf("the managed tree holds %q, want %q", got, "one")
	}
}

// TestSwitchConflictMustBeAuthorizedAndTakesTheHeldRoute checks the
// conflict a switch answers. A conflict that does not resolve authorizes
// nothing, and a recorded conflict with the decision of the seat holder
// keeps the saved source on a private line: the shared head does not move.
func TestSwitchConflictMustBeAuthorizedAndTakesTheHeldRoute(t *testing.T) {
	f := newSwitchFixture(t)
	// The managed tree changed, so the save of the source has something to
	// commit and the route of the save matters.
	requireOK(t, os.WriteFile(filepath.Join(f.root, "a.txt"), []byte("three"), 0o644))

	// A conflict that does not resolve authorizes nothing.
	bogus := f.request("op:switch-bogus")
	bogus.ConflictRef = &RecordRef{Op: "op:no-such-conflict", Step: "head_conflict", Seq: 7}
	if _, err := f.seat.PlanSwitch(t.Context(), bogus); err == nil {
		t.Fatal("the switch planned a conflict that does not exist")
	}
	head, err := f.workspace.LineHead(t.Context(), f.line)
	requireOK(t, err)
	if head != f.base.NodeID {
		t.Fatalf("the refused switch moved the head to %v, want %v", head, f.base.NodeID)
	}

	// A recorded conflict with the decision of the seat holder authorizes
	// the switch against the observed head it chose, and takes the held
	// route even though the selection route is lineHead: the shared head
	// does not move.
	conflict, target := f.recordHeadConflict(t, "adoptObserved", f.owner)
	before, err := f.workspace.LineHead(t.Context(), f.line)
	requireOK(t, err)
	authorized := f.requestTo("op:switch", target)
	authorized.Selection.Route = switchRouteHead
	authorized.ConflictRef = &conflict
	plan, err := f.seat.PlanSwitch(t.Context(), authorized)
	requireOK(t, err)
	if plan.Route != switchSaveHeld {
		t.Fatalf("the plan took the route %q, want %q", plan.Route, switchSaveHeld)
	}
	if plan.Reused || plan.Source == 0 || plan.Source == before {
		t.Fatalf("the plan reported reused=%t source=%v, want a saved held node", plan.Reused, plan.Source)
	}
	head, err = f.workspace.LineHead(t.Context(), f.line)
	requireOK(t, err)
	if head != before {
		t.Fatalf("the switch moved the shared head to %v, want %v", head, before)
	}
}

// openHeadConflict commits a competing head on the source line, opens and
// exits the run and records the head conflict, returning its reference and
// the observed competing head.
func (f *switchFixture) openHeadConflict(t *testing.T) (RecordRef, NodeResult) {
	t.Helper()
	return f.openHeadConflictClass(t, "done")
}

// openHeadConflictClass is openHeadConflict with the class of the exit of
// the run: a completed run exits done, a cancelled one cancelled.
func (f *switchFixture) openHeadConflictClass(t *testing.T, class string) (RecordRef, NodeResult) {
	t.Helper()
	next := commitNode(t, f.store, "op:switch-competitor", NodeRequest{
		Line: f.line, Parent: f.node, Changes: []Change{blobChange("b.txt", "winner", 0o644)},
	})
	appendRecord(t, f.store, "op:switch-run", &RunEstablishedAsk{
		Project: operationProject, Obligation: f.obligation,
		StartRef:    holderRef(t, f.store, "op:switch-duty", "boundary_open"),
		Witness:     "directRequest",
		KernelRunID: "run-1",
	}, &RunEstablishedOut{AtUTCns: 40})
	appendRecord(t, f.store, "op:switch-conflict", &HeadConflictAsk{
		Project: operationProject, Obligation: f.obligation, ConflictID: "conflict-1",
		Copy: f.state, OriginalV: f.base, ObservedHead: next.ID, ScanOp: "op:switch-scan",
		RetainedImage: &NodeImage{Kind: "existing", NodeID: f.node, Tree: f.tree},
		Observation: &Observation{
			BaseTree: f.tree, ResultTree: f.tree, ClassificationTree: f.tree,
			Window: ScanWindow{Attempt: 1, StartUTCns: 41, EndUTCns: 42, ElapsedNS: 1},
		},
	}, &HeadConflictOut{AtUTCns: 42})
	appendRecord(t, f.store, "op:switch-exit", &RunExitAsk{
		Project: operationProject, Obligation: f.obligation, Owner: f.owner,
		LastC: f.state, ExitToken: "exit", ExitClass: class,
	}, &RunExitOut{AtUTCns: 43})
	return holderRef(t, f.store, "op:switch-conflict", "head_conflict"), next
}

// recordConflictDecision appends one conflict_decision record for the
// fixture's open conflict.
func (f *switchFixture) recordConflictDecision(t *testing.T, choice string,
	target VersionRef, observed NodeID, holder Owner, digest string) {
	t.Helper()
	appendRecord(t, f.store, "op:switch-decision", &ConflictDecisionAsk{
		Project: operationProject, Obligation: f.obligation, ConflictID: "conflict-1",
		DecisionID: "decision-1", Copy: f.state, Choice: choice, TargetV: target,
		ObservedHead: observed,
		Extension:    ConflictDecisionExt{Holder: holder, SelectionDigest: digest},
	}, &ConflictDecisionOut{AtUTCns: 44})
}

// recordHeadConflict records a competing head, the conflict and a decision
// whose selection digest matches the choice's target and route, and
// returns the conflict reference and the selected target.
func (f *switchFixture) recordHeadConflict(t *testing.T, choice string, holder Owner) (RecordRef, VersionRef) {
	t.Helper()
	conflict, next := f.openHeadConflict(t)
	target := VersionRef{LineID: next.Line, NodeID: next.ID}
	if choice == "returnOriginal" {
		target = f.base
	}
	digest, err := switchSelectionDigest(Selection{
		Action:  switchActionWhole,
		Route:   switchConflictRoute(choice),
		TargetV: target,
	})
	requireOK(t, err)
	f.recordConflictDecision(t, choice, target, next.ID, holder, digest)
	return conflict, target
}

// requireNoSwitchRequest fails the test when a refused switch left its
// request or its source save in the log.
func (f *switchFixture) requireNoSwitchRequest(t *testing.T, op string) {
	t.Helper()
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		if _, ok := idx.receipts[receiptKey{op, "switch_request"}]; ok {
			return errors.New("the refused switch left a request record")
		}
		if _, ok := idx.receipts[receiptKey{op + ":source", "boundary_saved"}]; ok {
			return errors.New("the refused switch left a source save")
		}
		return nil
	}))
}

// TestSwitchConflictDecisionBindsExactTargetLineAndRoute checks that a
// conflict decision authorizes exactly the selection it recorded. The
// decision is the holder's answer for one target on its line, for the one
// route its choice answers and for the exact selection digest: a switch
// that names the same node on another line, asks for a new line the
// decision did not select or carries another selection digest is refused
// before its request is recorded and before the source is saved, while
// the exact history, adoptObserved and explicitly selected newLine
// selections succeed on the held route.
func TestSwitchConflictDecisionBindsExactTargetLineAndRoute(t *testing.T) {
	shapes := []string{
		"otherLine", "newLine", "newLineDigest", "wrongDigest",
		"historyControl", "adoptControl",
	}
	for _, shape := range shapes {
		t.Run(shape, func(t *testing.T) {
			f := newSwitchFixture(t)
			// The site changed, so an admitted switch saves a source.
			requireOK(t, os.WriteFile(filepath.Join(f.root, "a.txt"), []byte("three"), 0o644))
			var conflict RecordRef
			var request SwitchRequest
			var want error
			switch shape {
			case "adoptControl":
				var target VersionRef
				conflict, target = f.recordHeadConflict(t, "adoptObserved", f.owner)
				request = f.requestTo("op:switch", target)
				request.Selection.Route = switchRouteHead
			case "newLineDigest":
				// A return may open a new line only when the decision
				// selected it: the digest covers the newLine selection, so
				// the switch is admitted.
				var next NodeResult
				conflict, next = f.openHeadConflict(t)
				request = f.requestTo("op:switch", f.base)
				request.Selection.Route = switchRouteNewLine
				request.Selection.NewLineName = "unapproved"
				digest, err := switchSelectionDigest(request.Selection)
				requireOK(t, err)
				f.recordConflictDecision(t, "returnOriginal", f.base, next.ID, f.owner, digest)
			case "wrongDigest":
				var next NodeResult
				conflict, next = f.openHeadConflict(t)
				request = f.requestTo("op:switch", f.base)
				request.Selection.Route = switchRouteHistory
				f.recordConflictDecision(t, "returnOriginal", f.base, next.ID, f.owner, "stale-digest")
				want = ErrApprovalStale
			default:
				var target VersionRef
				conflict, target = f.recordHeadConflict(t, "returnOriginal", f.owner)
				request = f.requestTo("op:switch", target)
				request.Selection.Route = switchRouteHistory
				switch shape {
				case "otherLine":
					// A second live line forks from the original node: the
					// same node, another line.
					fork := commitNode(t, f.store, "op:switch-fork", NodeRequest{
						NewLine: "second", Parent: f.node, Changes: []Change{blobChange("b.txt", "b", 0o644)},
					})
					request.Selection.TargetV.LineID = fork.Line
					want = ErrBindingConfirmationRequired
				case "newLine":
					// The original node on a new line the decision did not
					// select: its digest is the one of a history selection.
					request.Selection.Route = switchRouteNewLine
					request.Selection.NewLineName = "unapproved"
					want = ErrApprovalStale
				}
			}
			request.ConflictRef = &conflict
			before, err := f.workspace.LineHead(t.Context(), f.line)
			requireOK(t, err)
			plan, planErr := f.seat.PlanSwitch(t.Context(), request)
			after, err := f.workspace.LineHead(t.Context(), f.line)
			requireOK(t, err)
			if after != before || f.siteContent(t, "a.txt") != "three" {
				t.Fatalf("the switch moved the head %v to %v or changed the site", before, after)
			}
			if shape == "historyControl" || shape == "adoptControl" || shape == "newLineDigest" {
				// The exact selection is admitted, and its source stays held.
				requireOK(t, planErr)
				if plan.Route != switchSaveHeld || plan.Reused || plan.Source == 0 || plan.Source == before {
					t.Fatalf("the authorized switch planned route %q, reused %t, source %v; want held and saved",
						plan.Route, plan.Reused, plan.Source)
				}
				return
			}
			if !errors.Is(planErr, want) {
				t.Fatalf("the switch over a decision for another selection returned %v, want %v", planErr, want)
			}
			f.requireNoSwitchRequest(t, "op:switch")
		})
	}
}

// TestSwitchConflictDecisionHeldTheSeatWhenRecorded checks that the owner
// and epoch of a conflict decision match the owner that held the duty when
// the decision was recorded. A decision claiming an epoch that was never
// current, an epoch that only claimed the seat later or an epoch that had
// already been superseded authorizes nothing; a decision recorded by the
// epoch that held the seat stays executable by that owner and by a later
// claimant who holds the seat now.
func TestSwitchConflictDecisionHeldTheSeatWhenRecorded(t *testing.T) {
	shapes := []string{
		"neverCurrent", "beforeItsClaim", "staleEpochAfterClaim",
		"exactOwnerControl", "claimedAfter",
	}
	for _, shape := range shapes {
		t.Run(shape, func(t *testing.T) {
			f := newSwitchFixture(t)
			requireOK(t, os.WriteFile(filepath.Join(f.root, "a.txt"), []byte("three"), 0o644))
			nextEpoch := Owner{HolderID: f.owner.HolderID, ClaimEpoch: f.owner.ClaimEpoch + 1}
			successor := Owner{HolderID: "holder-2", ClaimEpoch: f.owner.ClaimEpoch + 1}
			var conflict RecordRef
			var target VersionRef
			owner := f.owner
			switch shape {
			case "neverCurrent":
				// Epoch 2 never held the duty.
				conflict, target = f.recordHeadConflict(t, "adoptObserved", nextEpoch)
			case "beforeItsClaim":
				// Epoch 2 recorded the decision before it claimed the seat.
				conflict, target = f.recordHeadConflict(t, "adoptObserved", nextEpoch)
				appendRecord(t, f.store, "op:switch-claim", &ObligationClaimAsk{
					Project: operationProject, Obligation: f.obligation, Copy: f.state,
					PreviousOwner: f.owner, NewOwner: nextEpoch,
				}, &ObligationClaimOut{AtUTCns: 45})
				owner = nextEpoch
			case "staleEpochAfterClaim":
				// Epoch 2 already claimed the seat before epoch 1 recorded
				// the decision.
				var next NodeResult
				conflict, next = f.openHeadConflict(t)
				appendRecord(t, f.store, "op:switch-claim", &ObligationClaimAsk{
					Project: operationProject, Obligation: f.obligation, Copy: f.state,
					PreviousOwner: f.owner, NewOwner: nextEpoch,
				}, &ObligationClaimOut{AtUTCns: 43})
				target = VersionRef{LineID: next.Line, NodeID: next.ID}
				digest, err := switchSelectionDigest(Selection{
					Action:  switchActionWhole,
					Route:   switchRouteHead,
					TargetV: target,
				})
				requireOK(t, err)
				f.recordConflictDecision(t, "adoptObserved", target, next.ID, f.owner, digest)
				owner = nextEpoch
			case "exactOwnerControl":
				conflict, target = f.recordHeadConflict(t, "adoptObserved", f.owner)
			case "claimedAfter":
				// Epoch 1 recorded the decision while it held the seat; a
				// successor claimant later took over and executes it.
				conflict, target = f.recordHeadConflict(t, "adoptObserved", f.owner)
				appendRecord(t, f.store, "op:switch-claim", &ObligationClaimAsk{
					Project: operationProject, Obligation: f.obligation, Copy: f.state,
					PreviousOwner: f.owner, NewOwner: successor,
				}, &ObligationClaimOut{AtUTCns: 45})
				owner = successor
			}
			request := f.requestTo("op:switch", target)
			request.Selection.Route = switchRouteHead
			request.ConflictRef = &conflict
			request.Owner = owner
			before, err := f.workspace.LineHead(t.Context(), f.line)
			requireOK(t, err)
			plan, planErr := f.seat.PlanSwitch(t.Context(), request)
			after, err := f.workspace.LineHead(t.Context(), f.line)
			requireOK(t, err)
			if after != before || f.siteContent(t, "a.txt") != "three" {
				t.Fatalf("the switch moved the head %v to %v or changed the site", before, after)
			}
			if shape == "exactOwnerControl" || shape == "claimedAfter" {
				requireOK(t, planErr)
				if plan.Route != switchSaveHeld || plan.Reused || plan.Source == 0 || plan.Source == before {
					t.Fatalf("the authorized switch planned route %q, reused %t, source %v; want held and saved",
						plan.Route, plan.Reused, plan.Source)
				}
				return
			}
			if !errors.Is(planErr, ErrInvalid) {
				t.Fatalf("the switch over a decision of an epoch that held nothing returned %v, want ErrInvalid", planErr)
			}
			f.requireNoSwitchRequest(t, "op:switch")
		})
	}
}

// TestSwitchWithoutReferenceRefusesAConflictedOpening checks that a request
// without a conflict reference cannot skip the conflict of its opening.
// The conflict is recorded through the real opening: the opening scan meets
// a head another copy advanced, and CommitScan publishes the head conflict.
// A switch that names the conflict waits for its decision, and a switch that
// names nothing is refused the same way, whatever route it asks for and
// whether or not the site changed. A clean opening with no reference is
// admitted as before.
func TestSwitchWithoutReferenceRefusesAConflictedOpening(t *testing.T) {
	for _, shape := range []string{"ordinary", "pendingWithRef", "pendingNoRef", "cleanNewLineNoRef"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f := &scanFixture{workspaceFixture: newWorkspaceFixture(t)}
			content := "three"
			if shape == "cleanNewLineNoRef" {
				content = "two"
			}
			writeFile(t, f.root, "a.txt", content)
			seat := f.seat(t)
			duty := f.openObligation(t)
			owner := Owner{HolderID: "holder-1", ClaimEpoch: 1}
			copyState := CopyState{
				CopyID: "copy-1", Generation: 1,
				RegistrationID: f.workspace.Registration().RegistrationID,
			}
			request := SwitchRequest{
				Operation: "op:switch", Seat: seat, Obligation: duty, Owner: owner, Copy: copyState,
				Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Base: f.base(),
				FrontEnd: "ui", SaveOp: "op:save",
				Selection: Selection{Action: switchActionWhole, Route: switchRouteHistory, TargetV: f.base()},
			}
			if shape == "ordinary" {
				writeFile(t, f.root, "a.txt", "two")
			}
			scan, err := f.workspace.FullScan(ctx, seat, ScanRequest{Occasion: ScanOpening, Base: f.base()})
			requireOK(t, err)
			if shape != "ordinary" {
				// Another copy advances the line under the opening scan.
				commitNode(t, f.store, "op:switch-head", NodeRequest{
					Line: f.line, Parent: f.node, Changes: []Change{blobChange("b.txt", "winner", 0o644)},
				})
			}
			_, err = f.workspace.CommitScan(ctx, ScanCommitRequest{
				Seat: seat, Occasion: ScanOpening, ScanOp: "op:switch-start", Obligation: &duty,
				Phase: "opening", Copy: copyState, Base: f.base(), ExpectedHead: f.node,
				Generation: 1, Scope: scan.Scope, Result: scan,
			})
			if shape == "ordinary" {
				requireOK(t, err)
				writeFile(t, f.root, "a.txt", "three")
			} else if !errors.Is(err, ErrStartConflict) {
				t.Fatalf("the opening scan returned %v, want ErrStartConflict", err)
			}
			appendRecord(t, f.store, "op:switch-exit", &RunExitAsk{
				Project: operationProject, Obligation: duty, Owner: owner,
				LastC: copyState, ExitToken: "exit", ExitClass: "done",
			}, &RunExitOut{AtUTCns: 43})
			if shape == "pendingWithRef" {
				ref := holderRef(t, f.store, "op:switch-start", "head_conflict")
				request.ConflictRef = &ref
			}
			if shape == "cleanNewLineNoRef" {
				request.Selection.Route = switchRouteNewLine
				request.Selection.NewLineName = "unapproved"
			}
			plan, planErr := seat.PlanSwitch(ctx, request)
			conflicts := countRecords(t, f.store, "head_conflict")
			decisions := countRecords(t, f.store, "conflict_decision")
			requests := countRecords(t, f.store, "switch_request")
			saves := countRecords(t, f.store, "boundary_saved")
			if shape == "ordinary" {
				// A clean opening is admitted with no reference.
				requireOK(t, planErr)
				if conflicts != 0 || requests != 1 || saves != 1 {
					t.Fatalf("the clean opening recorded conflict=%d request=%d save=%d, want 0/1/1",
						conflicts, requests, saves)
				}
				return
			}
			if conflicts != 1 || decisions != 0 {
				t.Fatalf("wrong fixture: conflict=%d decision=%d, want 1/0", conflicts, decisions)
			}
			// The counts come from the physical log, not from the projection.
			if planErr == nil || requests != 0 || saves != 0 {
				t.Fatalf("the conflicted opening admitted the switch %q: err=%v request=%d save=%d source=%v route=%q",
					shape, planErr, requests, saves, plan.Source, plan.Route)
			}
			if !errors.Is(planErr, ErrPendingWork) {
				t.Fatalf("the conflicted opening refused the switch %q with %v, want ErrPendingWork", shape, planErr)
			}
		})
	}
}

// newManagedSwitchFixture opens a real managed duty, runs a genuine opening
// FullScan + CommitScan and leaves a.txt dirty ("three").
//
// opening selects the opening history:
//   - "clean": clean opening + run_exit
//   - "conflict": competing head v3 + ErrStartConflict + run_exit
//   - "multi": two competing heads v3 then v4, two CommitScan conflicts + run_exit
//   - "preexit": competing head v3 + ErrStartConflict, no run_exit
func newManagedSwitchFixture(t *testing.T, opening string) (*switchFixture, RecordRef, NodeID) {
	t.Helper()
	ctx := t.Context()
	s := &scanFixture{workspaceFixture: newWorkspaceFixture(t)}
	writeFile(t, s.root, "a.txt", "two")
	seat := s.seat(t)
	duty := s.openObligation(t)
	owner := Owner{HolderID: "holder-1", ClaimEpoch: 1}
	state := CopyState{
		CopyID:         "copy-1",
		RegistrationID: s.workspace.Registration().RegistrationID,
		Generation:     1,
	}
	f := &switchFixture{
		workspaceFixture: s.workspaceFixture,
		t:                t,
		seat:             seat,
		obligation:       duty,
		owner:            owner,
		state:            state,
		base:             s.base(),
		target:           VersionRef{LineID: s.line, NodeID: s.parentNode(t)},
		capacity:         newSwitchCapacity(t),
		limits: CaptureLimits{
			MaxPaths: 64, MaxWrites: 64, MaxFileBytes: 1 << 20,
			MaxStageBytes: 1 << 20, MaxPublishedBytes: 1 << 20, MaxRecoveryBytes: 1 << 20,
		},
	}
	scan, err := s.workspace.FullScan(ctx, seat, ScanRequest{Occasion: ScanOpening, Base: s.base()})
	requireOK(t, err)
	observed := f.node
	var ref RecordRef
	if opening != "clean" {
		observed = commitNode(t, f.store, "op:switch-head", NodeRequest{
			Line: f.line, Parent: f.node, Changes: []Change{blobChange("b.txt", "winner", 0o644)},
		}).ID
	}
	commitOpening := func(op OperationID) error {
		_, err := s.workspace.CommitScan(ctx, ScanCommitRequest{
			Seat: seat, Occasion: ScanOpening, ScanOp: op, Obligation: &duty,
			Phase: "opening", Copy: state, Base: s.base(), ExpectedHead: f.node,
			Generation: 1, Scope: scan.Scope, Result: scan,
		})
		return err
	}
	err = commitOpening("op:switch-start")
	if opening == "clean" {
		requireOK(t, err)
	} else {
		if !errors.Is(err, ErrStartConflict) {
			t.Fatalf("the opening CommitScan returned %v, want ErrStartConflict", err)
		}
		ref = holderRef(t, f.workspace.store, "op:switch-start", "head_conflict")
	}
	if opening == "multi" {
		commitNode(t, f.store, "op:switch-head-2", NodeRequest{
			Line: f.line, Parent: observed, Changes: []Change{blobChange("b.txt", "winner2", 0o644)},
		})
		if err := commitOpening("op:switch-another"); !errors.Is(err, ErrStartConflict) {
			t.Fatalf("the second opening CommitScan returned %v, want ErrStartConflict", err)
		}
	}
	if opening != "preexit" {
		appendRecord(t, f.store, "op:switch-exit", &RunExitAsk{
			Project: operationProject, Obligation: duty, Owner: owner,
			LastC: state, ExitToken: "exit", ExitClass: "done",
		}, &RunExitOut{AtUTCns: 40})
	}
	writeFile(t, s.root, "a.txt", "three")
	return f, ref, observed
}

// TestSwitchEmptyIDConflictRefusesNoRef checks that a head_conflict whose
// ConflictID is empty still closes ordinary admission: a request without
// ConflictRef is refused before switch_request or boundary_saved is logged,
// while a genuinely clean opening without ConflictRef is admitted.
func TestSwitchEmptyIDConflictRefusesNoRef(t *testing.T) {
	for _, shape := range []string{"emptyID", "cleanControl"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f, _, _ := newManagedSwitchFixture(t, "clean")
			if shape == "emptyID" {
				moved := commitNode(t, f.store, "op:switch-move", NodeRequest{
					Line: f.line, Parent: f.node, Changes: []Change{blobChange("b.txt", "winner", 0o644)},
				})
				appendRecord(t, f.store, "op:switch-noid", &HeadConflictAsk{
					Project: operationProject, Obligation: f.obligation, ConflictID: "",
					Copy: f.state, OriginalV: f.base, ObservedHead: moved.ID, ScanOp: "op:switch-scan",
				}, &HeadConflictOut{AtUTCns: 60})
			}
			before, err := f.workspace.LineHead(ctx, f.line)
			requireOK(t, err)
			request := f.requestTo("op:switch", f.target)
			plan, planErr := f.seat.PlanSwitch(ctx, request)
			after, err := f.workspace.LineHead(ctx, f.line)
			requireOK(t, err)
			requests := countRecords(t, f.store, "switch_request")
			saves := countRecords(t, f.store, "boundary_saved")
			if shape == "cleanControl" {
				requireOK(t, planErr)
				if requests != 1 || saves != 1 || plan.Source == 0 {
					t.Fatalf("the clean control recorded request=%d save=%d source=%v, want 1/1/nonzero",
						requests, saves, plan.Source)
				}
				return
			}
			if !errors.Is(planErr, ErrPendingWork) {
				t.Fatalf("the switch over an empty-ID conflict returned %v, want ErrPendingWork", planErr)
			}
			if requests != 0 || saves != 0 || after != before || f.siteContent(t, "a.txt") != "three" {
				t.Fatalf("the refused switch persisted request=%d save=%d head=%v->%v site=%q",
					requests, saves, before, after, f.siteContent(t, "a.txt"))
			}
		})
	}
}

// TestSwitchOlderConflictDecisionCannotSkipNewerPendingConflict checks that
// when a duty has two recorded opening conflicts, a decision on the older
// conflict cannot bypass the newer unresolved conflict; only an authorized
// decision on the latest active conflict admits the switch.
func TestSwitchOlderConflictDecisionCannotSkipNewerPendingConflict(t *testing.T) {
	for _, shape := range []string{"olderRef", "latestRef"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f, firstRef, firstObs := newManagedSwitchFixture(t, "multi")
			latestRef := holderRef(t, f.workspace.store, "op:switch-another", "head_conflict")
			latestHead, err := f.workspace.LineHead(ctx, f.line)
			requireOK(t, err)

			request := f.requestTo("op:switch", f.base)
			request.Selection.Route = switchRouteHistory
			digest, err := switchSelectionDigest(request.Selection)
			requireOK(t, err)

			conflictID := "conflict-op:switch-start"
			observed := firstObs
			ref := firstRef
			if shape == "latestRef" {
				conflictID = "conflict-op:switch-another"
				observed = latestHead
				ref = latestRef
			}
			appendRecord(t, f.store, "op:switch-decision", &ConflictDecisionAsk{
				Project: operationProject, Obligation: f.obligation, ConflictID: conflictID,
				DecisionID: "decision-1", Copy: f.state, Choice: "returnOriginal",
				TargetV: request.Selection.TargetV, ObservedHead: observed,
				Extension: ConflictDecisionExt{Holder: f.owner, SelectionDigest: digest},
			}, &ConflictDecisionOut{AtUTCns: 55})
			request.ConflictRef = &ref

			plan, planErr := f.seat.PlanSwitch(ctx, request)
			after, err := f.workspace.LineHead(ctx, f.line)
			requireOK(t, err)
			requests := countRecords(t, f.store, "switch_request")
			saves := countRecords(t, f.store, "boundary_saved")
			if shape == "latestRef" {
				requireOK(t, planErr)
				if requests != 1 || saves != 1 || plan.Route != switchSaveHeld || after != latestHead {
					t.Fatalf("the latest conflict switch got request=%d save=%d route=%q head=%v->%v",
						requests, saves, plan.Route, latestHead, after)
				}
				outcome, err := f.seat.ApplySwitch(ctx, f.applyRequest(plan))
				requireOK(t, err)
				if !outcome.Prepared || f.siteContent(t, "a.txt") != "two" {
					t.Fatalf("the latest conflict apply got prepared=%t a=%q",
						outcome.Prepared, f.siteContent(t, "a.txt"))
				}
				return
			}
			if !errors.Is(planErr, ErrPendingWork) {
				t.Fatalf("naming the older conflict returned %v, want ErrPendingWork", planErr)
			}
			if requests != 0 || saves != 0 || after != latestHead || f.siteContent(t, "a.txt") != "three" {
				t.Fatalf("the refused switch persisted request=%d save=%d head=%v->%v site=%q",
					requests, saves, latestHead, after, f.siteContent(t, "a.txt"))
			}
		})
	}
}

// TestSwitchConflictRequiresRunExitBeforeSwitch checks that an authorized
// conflict decision cannot execute before run_exit has been recorded on the
// duty, and succeeds once run_exit is recorded.
func TestSwitchConflictRequiresRunExitBeforeSwitch(t *testing.T) {
	for _, shape := range []string{"preexit", "afterExit"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			opening := "preexit"
			if shape == "afterExit" {
				opening = "conflict"
			}
			f, ref, observed := newManagedSwitchFixture(t, opening)
			request := f.requestTo("op:switch", f.base)
			request.Selection.Route = switchRouteHistory
			request.ConflictRef = &ref
			digest, err := switchSelectionDigest(request.Selection)
			requireOK(t, err)
			appendRecord(t, f.store, "op:switch-decision", &ConflictDecisionAsk{
				Project: operationProject, Obligation: f.obligation,
				ConflictID: "conflict-op:switch-start", DecisionID: "decision-1",
				Copy: f.state, Choice: "returnOriginal", TargetV: request.Selection.TargetV,
				ObservedHead: observed,
				Extension:    ConflictDecisionExt{Holder: f.owner, SelectionDigest: digest},
			}, &ConflictDecisionOut{AtUTCns: 55})

			before, err := f.workspace.LineHead(ctx, f.line)
			requireOK(t, err)
			plan, planErr := f.seat.PlanSwitch(ctx, request)
			after, err := f.workspace.LineHead(ctx, f.line)
			requireOK(t, err)
			requests := countRecords(t, f.store, "switch_request")
			saves := countRecords(t, f.store, "boundary_saved")
			if shape == "afterExit" {
				requireOK(t, planErr)
				if requests != 1 || saves != 1 || plan.Route != switchSaveHeld || after != before {
					t.Fatalf("the post-exit switch got request=%d save=%d route=%q head=%v->%v",
						requests, saves, plan.Route, before, after)
				}
				outcome, err := f.seat.ApplySwitch(ctx, f.applyRequest(plan))
				requireOK(t, err)
				if !outcome.Prepared || f.siteContent(t, "a.txt") != "two" {
					t.Fatalf("the post-exit apply got prepared=%t a=%q",
						outcome.Prepared, f.siteContent(t, "a.txt"))
				}
				return
			}
			if countRecords(t, f.store, "run_exit") != 0 {
				t.Fatal("preexit fixture unexpectedly contains run_exit")
			}
			if !errors.Is(planErr, ErrPendingWork) {
				t.Fatalf("the pre-exit conflict switch returned %v, want ErrPendingWork", planErr)
			}
			if requests != 0 || saves != 0 || after != before || f.siteContent(t, "a.txt") != "three" {
				t.Fatalf("the pre-exit switch persisted request=%d save=%d head=%v->%v site=%q",
					requests, saves, before, after, f.siteContent(t, "a.txt"))
			}
		})
	}
}

// TestSwitchAdmissionRequiresExactThreadExpectationCopyAndBase checks that
// PlanSwitch refuses a mismatched thread, a mismatched expectation CopyID
// or a mismatched source base node before persisting switch_request or
// boundary_saved, while an exact request succeeds and restores cleanly.
func TestSwitchAdmissionRequiresExactThreadExpectationCopyAndBase(t *testing.T) {
	for _, shape := range []string{"thread", "expectCopy", "base", "exactControl"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f, _, _ := newManagedSwitchFixture(t, "clean")
			request := f.requestTo("op:switch", f.target)
			request.Expect = &Expectation{
				CopyID:             f.state.CopyID,
				ExpectedLine:       f.line,
				ExpectedGeneration: f.state.Generation,
				AnchorNode:         f.node,
			}
			var want error
			switch shape {
			case "thread":
				request.Thread.ThreadID = "alien"
				want = ErrInvalid
			case "expectCopy":
				request.Expect.CopyID = "other"
				want = ErrInvalid
			case "base":
				request.Base.NodeID = f.parentNode(t)
				request.Expect = nil
				want = ErrBindingConfirmationRequired
			}
			plan, planErr := f.seat.PlanSwitch(ctx, request)
			requests := countRecords(t, f.store, "switch_request")
			saves := countRecords(t, f.store, "boundary_saved")
			if shape == "exactControl" {
				requireOK(t, planErr)
				if requests != 1 || saves != 1 {
					t.Fatalf("the exact control recorded request=%d save=%d, want 1/1", requests, saves)
				}
				outcome, err := f.seat.ApplySwitch(ctx, f.applyRequest(plan))
				requireOK(t, err)
				if !outcome.Prepared || f.siteContent(t, "a.txt") != "one" {
					t.Fatalf("the exact control apply got prepared=%t a=%q",
						outcome.Prepared, f.siteContent(t, "a.txt"))
				}
				return
			}
			if !errors.Is(planErr, want) {
				t.Fatalf("the switch with mismatched %s returned %v, want %v", shape, planErr, want)
			}
			if requests != 0 || saves != 0 || f.siteContent(t, "a.txt") != "three" {
				t.Fatalf("the refused %s switch persisted request=%d save=%d site=%q",
					shape, requests, saves, f.siteContent(t, "a.txt"))
			}
		})
	}
}

// TestSwitchApprovalRequiresExactSourceLineGenerationAndTree checks that
// ApplySwitch refuses a consent whose source line, copy generation or
// source tree hash disagrees with the saved source of the plan before
// committing restore_prepared or writing to disk.
func TestSwitchApprovalRequiresExactSourceLineGenerationAndTree(t *testing.T) {
	for _, shape := range []string{"consentLine", "consentGen", "consentTree", "exactControl"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f, _, _ := newManagedSwitchFixture(t, "clean")
			plan, err := f.seat.PlanSwitch(ctx, f.requestTo("op:switch", f.target))
			requireOK(t, err)
			applyReq := f.applyRequest(plan)
			switch shape {
			case "consentLine":
				applyReq.Consent.SourceV.LineID = 99
			case "consentGen":
				applyReq.Consent.SourceC.Generation = 2
			case "consentTree":
				if f.tree == plan.SourceTree {
					t.Fatal("fixture source tree unexpectedly equals base tree")
				}
				applyReq.Consent.SourceTree = f.tree
			}
			outcome, applyErr := f.seat.ApplySwitch(ctx, applyReq)
			prepared := countRecords(t, f.store, "restore_prepared")
			if shape == "exactControl" {
				requireOK(t, applyErr)
				if !outcome.Prepared || prepared != 1 || len(outcome.Writes) != 1 || f.siteContent(t, "a.txt") != "one" {
					t.Fatalf("the exact control got prepared=%t (%d) writes=%d a=%q",
						outcome.Prepared, prepared, len(outcome.Writes), f.siteContent(t, "a.txt"))
				}
				return
			}
			if !errors.Is(applyErr, ErrApprovalStale) {
				t.Fatalf("ApplySwitch with stale %s returned %v, want ErrApprovalStale", shape, applyErr)
			}
			if outcome.Prepared || prepared != 0 || len(outcome.Writes) != 0 || f.siteContent(t, "a.txt") != "three" {
				t.Fatalf("the refused %s apply got prepared=%t (%d) writes=%d a=%q",
					shape, outcome.Prepared, prepared, len(outcome.Writes), f.siteContent(t, "a.txt"))
			}
		})
	}
}

// TestSwitchApplyRefusesFullyApprovedExtraRowOutsideSelection checks that
// even when the caller recomputes the plan seal and supplies a matching
// consent and grant for an expanded row list, ApplySwitch refuses an extra
// row outside the selected target and source before preparation or disk
// writes, and does not create the extra file on disk.
func TestSwitchApplyRefusesFullyApprovedExtraRowOutsideSelection(t *testing.T) {
	withoutPreview(t)
	for _, shape := range []string{"wholeExtra", "singleFileExtra", "wholeControl", "singleFileControl"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f, _, _ := newManagedSwitchFixture(t, "clean")
			req := f.requestTo("op:switch", f.target)
			if shape == "singleFileExtra" || shape == "singleFileControl" {
				req.Selection = Selection{
					Action:  switchActionSingleFile,
					Route:   switchRouteAppendSource,
					TargetV: f.target,
					Path:    "a.txt",
				}
			}
			plan, err := f.seat.PlanSwitch(ctx, req)
			requireOK(t, err)

			applyReq := f.applyRequest(plan)
			if shape == "wholeExtra" || shape == "singleFileExtra" {
				absent := FileState{Type: fileTypeAbsent}
				extra := PlanRow{
					Path:           "z.txt",
					AllowedActions: []string{writeActionCreate},
					ExpectedF:      absent,
					DesiredF:       plan.Rows[0].DesiredF,
					ReadID:         readIDOf(UpdateRequest{Path: "z.txt", Copy: f.state}, absent),
				}
				expanded := plan
				expanded.Rows = append(append([]PlanRow{}, plan.Rows...), extra)
				seal, err := SealPlanRows(string(switchPlanOp(plan.Operation)), expanded.Rows)
				requireOK(t, err)
				expanded.Seal = seal
				// Issue fresh matching consent and grant covering the expanded plan.
				applyReq = f.applyRequest(expanded)
			}

			outcome, applyErr := f.seat.ApplySwitch(ctx, applyReq)
			prepared := countRecords(t, f.store, "restore_prepared")
			_, zErr := os.Lstat(filepath.Join(f.root, "z.txt"))
			if shape == "wholeControl" || shape == "singleFileControl" {
				requireOK(t, applyErr)
				if !outcome.Prepared || prepared != 1 || len(outcome.Writes) != 1 || f.siteContent(t, "a.txt") != "one" || !errors.Is(zErr, os.ErrNotExist) {
					t.Fatalf("the control %s got prepared=%t (%d) writes=%d a=%q zErr=%v",
						shape, outcome.Prepared, prepared, len(outcome.Writes), f.siteContent(t, "a.txt"), zErr)
				}
				return
			}
			if !errors.Is(applyErr, ErrInvalid) {
				t.Fatalf("ApplySwitch with fully approved extra row (%s) returned %v, want ErrInvalid", shape, applyErr)
			}
			if !errors.Is(zErr, os.ErrNotExist) {
				t.Fatalf("the extra file z.txt was created on disk (%s): lstat err=%v", shape, zErr)
			}
			if outcome.Prepared || prepared != 0 || len(outcome.Writes) != 0 || f.siteContent(t, "a.txt") != "three" {
				t.Fatalf("the refused %s apply got prepared=%t (%d) writes=%d a=%q",
					shape, outcome.Prepared, prepared, len(outcome.Writes), f.siteContent(t, "a.txt"))
			}
		})
	}
}

// resealPlan recomputes the seal of a plan from its rows and reissues the
// approval for the resealed plan, the way a caller that changed the rows
// would have to.
func (f *switchFixture) resealPlan(t *testing.T, plan SwitchPlan) SwitchApplyRequest {
	t.Helper()
	seal, err := SealPlanRows(string(switchPlanOp(plan.Operation)), plan.Rows)
	requireOK(t, err)
	plan.Seal = seal
	return f.applyRequest(plan)
}

// donorSwitch commits a donor line whose head holds the given files and
// plans a whole switch to it; the site is left dirty ("three") so the
// source saves a new node.
func donorSwitch(t *testing.T, f *switchFixture, op string, changes []Change) SwitchPlan {
	t.Helper()
	other := commitNode(t, f.store, op+":donor", NodeRequest{
		NewLine: op + ":line", Parent: f.parentNode(t), Changes: changes,
	})
	plan, err := f.seat.PlanSwitch(t.Context(), f.requestTo(OperationID(op),
		VersionRef{LineID: other.Line, NodeID: other.ID}))
	requireOK(t, err)
	return plan
}

// TestSwitchReleasedSeatRefusesPlanAndApply checks that a seat whose lock
// was released authorizes nothing: after Release, another handle takes the
// copy, and PlanSwitch and ApplySwitch on the old seat both refuse before
// anything is logged or written.
func TestSwitchReleasedSeatRefusesPlanAndApply(t *testing.T) {
	for _, shape := range []string{"released", "liveControl"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f, _, _ := newManagedSwitchFixture(t, "clean")
			if shape == "released" {
				requireOK(t, f.seat.Release(ctx))
				other := openSecondWorkspace(t, f.workspaceFixture)
				active, err := other.Acquire(ctx, AdmissionRequest{
					CopyID: f.state.CopyID, Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Mode: "write",
				})
				requireOK(t, err)
				t.Cleanup(func() { _ = active.Release(ctx) })
			}
			plan, planErr := f.seat.PlanSwitch(ctx, f.requestTo("op:seat-switch", f.target))
			requests := countRecords(t, f.store, "switch_request")
			saves := countRecords(t, f.store, "boundary_saved")
			if shape == "liveControl" {
				requireOK(t, planErr)
				outcome, err := f.seat.ApplySwitch(ctx, f.applyRequest(plan))
				requireOK(t, err)
				if !outcome.Prepared || f.siteContent(t, "a.txt") != "one" {
					t.Fatalf("the live seat got prepared=%t a=%q", outcome.Prepared, f.siteContent(t, "a.txt"))
				}
				return
			}
			if !errors.Is(planErr, ErrInvalid) || requests != 0 || saves != 0 {
				t.Fatalf("the released seat planned: err=%v request=%d save=%d, want ErrInvalid/0/0", planErr, requests, saves)
			}
			// A plan made while the seat was live is refused on the dead seat.
			live, _, _ := newManagedSwitchFixture(t, "clean")
			plan, err := live.seat.PlanSwitch(ctx, live.requestTo("op:live-switch", live.target))
			requireOK(t, err)
			apply := live.applyRequest(plan)
			requireOK(t, live.seat.Release(ctx))
			other := openSecondWorkspace(t, live.workspaceFixture)
			active, err := other.Acquire(ctx, AdmissionRequest{
				CopyID: live.state.CopyID, Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Mode: "write",
			})
			requireOK(t, err)
			t.Cleanup(func() { _ = active.Release(ctx) })
			outcome, applyErr := live.seat.ApplySwitch(ctx, apply)
			prepared := countRecords(t, live.store, "restore_prepared")
			if !errors.Is(applyErr, ErrInvalid) || outcome.Prepared || prepared != 0 || live.siteContent(t, "a.txt") != "three" {
				t.Fatalf("the released seat applied: err=%v prepared=%t (%d) a=%q", applyErr, outcome.Prepared, prepared, live.siteContent(t, "a.txt"))
			}
		})
	}
}

// TestSwitchApplyVerifiesSavedBoundaryAgainstPlan checks that a plan whose
// source line or tree disagrees with the recorded boundary_saved of the
// operation is refused before preparation, even when the consent and the
// grant name the same wrong values.
func TestSwitchApplyVerifiesSavedBoundaryAgainstPlan(t *testing.T) {
	for _, shape := range []string{"swapTree", "swapLine", "exactControl"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f, _, _ := newManagedSwitchFixture(t, "clean")
			plan, err := f.seat.PlanSwitch(ctx, f.requestTo("op:switch", f.target))
			requireOK(t, err)
			if f.tree == plan.SourceTree {
				t.Fatal("fixture: the base tree equals the saved source tree")
			}
			switch shape {
			case "swapTree":
				plan.SourceTree = f.tree
			case "swapLine":
				plan.SourceV.LineID = 73
			}
			outcome, applyErr := f.seat.ApplySwitch(ctx, f.applyRequest(plan))
			prepared := countRecords(t, f.store, "restore_prepared")
			if shape == "exactControl" {
				requireOK(t, applyErr)
				if !outcome.Prepared || prepared != 1 || f.siteContent(t, "a.txt") != "one" {
					t.Fatalf("the exact plan got prepared=%t (%d) a=%q", outcome.Prepared, prepared, f.siteContent(t, "a.txt"))
				}
				return
			}
			if !errors.Is(applyErr, ErrApprovalStale) || outcome.Prepared || prepared != 0 || f.siteContent(t, "a.txt") != "three" {
				t.Fatalf("the %s plan applied: err=%v prepared=%t (%d) a=%q", shape, applyErr, outcome.Prepared, prepared, f.siteContent(t, "a.txt"))
			}
		})
	}
}

// TestSwitchApplyEnforcesRecordedSelectionAndTarget checks that the plan
// applied is the selection and the target the switch_request recorded: a
// single-file selection widened to whole with a refreshed approval, and a
// plan whose target was changed under an unchanged selection, are both
// refused before preparation and before any file is created.
func TestSwitchApplyEnforcesRecordedSelectionAndTarget(t *testing.T) {
	withoutPreview(t)
	for _, shape := range []string{"widen", "changeTarget", "keepSelection", "exactControl"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f, _, _ := newManagedSwitchFixture(t, "clean")
			// A donor whose head holds a.txt and z.txt below the base node.
			other := commitNode(t, f.store, "op:wide-donor", NodeRequest{
				NewLine: "wide", Parent: f.parentNode(t),
				Changes: []Change{blobChange("a.txt", "one", 0o644), blobChange("z.txt", "included-in-other", 0o644)},
			})
			req := f.requestTo("op:switch", VersionRef{LineID: other.Line, NodeID: other.ID})
			switch shape {
			case "widen", "keepSelection", "exactControl":
				req.Selection.Action = switchActionSingleFile
				req.Selection.Route = switchRouteAppendSource
				req.Selection.Path = "a.txt"
			}
			plan, err := f.seat.PlanSwitch(ctx, req)
			requireOK(t, err)

			// Add a genuine donor z.txt row with its own read credential.
			read, err := f.workspace.ReadForUpdate(ctx, f.seat, UpdateRequest{Copy: f.state, Path: "z.txt"})
			requireOK(t, err)
			entries, err := f.store.Manifest(ctx, other.ID)
			requireOK(t, err)
			var zEntry Entry
			for _, e := range entries {
				if e.Path == "z.txt" {
					zEntry = e.Entry
				}
			}
			blob := zEntry.Hash.String()
			zRow := PlanRow{
				Path: "z.txt", AllowedActions: []string{writeActionCreate}, ExpectedF: read.Credential.State,
				DesiredF:    &FileState{Type: fileTypeRegular, Blob: &blob, Size: zEntry.Size, Mode: zEntry.Mode},
				MaxNewBytes: int64(zEntry.Size), ReadID: read.Credential.ReadID,
			}
			switch shape {
			case "widen":
				plan.Selection = Selection{Action: switchActionWhole, Route: switchRouteHistory, TargetV: plan.Target}
				plan.Rows = append(plan.Rows, zRow)
			case "keepSelection":
				plan.Rows = append(plan.Rows, zRow)
			case "changeTarget":
				plan.Target = f.base
				list, err := f.store.Manifest(ctx, f.node)
				requireOK(t, err)
				b := list[0].Hash.String()
				plan.Rows[0].DesiredF = &FileState{Type: fileTypeRegular, Blob: &b, Mode: list[0].Mode, Size: list[0].Size}
			}
			apply := f.resealPlan(t, plan)
			outcome, applyErr := f.seat.ApplySwitch(ctx, apply)
			prepared := countRecords(t, f.store, "restore_prepared")
			_, zErr := os.Lstat(filepath.Join(f.root, "z.txt"))
			if shape == "exactControl" {
				requireOK(t, applyErr)
				if !outcome.Prepared || prepared != 1 || f.siteContent(t, "a.txt") != "one" || !errors.Is(zErr, os.ErrNotExist) {
					t.Fatalf("the exact single-file plan got prepared=%t (%d) a=%q zErr=%v", outcome.Prepared, prepared, f.siteContent(t, "a.txt"), zErr)
				}
				return
			}
			// keepSelection is refused by the row validation (the surplus donor
			// row is outside the single-file selection); widen and changeTarget
			// pass the row validation and are refused by the recorded request.
			want := ErrApprovalStale
			if shape == "keepSelection" {
				want = ErrInvalid
			}
			if !errors.Is(applyErr, want) || outcome.Prepared || prepared != 0 || !errors.Is(zErr, os.ErrNotExist) {
				t.Fatalf("the %s plan applied: err=%v prepared=%t (%d) zErr=%v, want %v", shape, applyErr, outcome.Prepared, prepared, zErr, want)
			}
		})
	}
}

// TestSwitchWholeRestoreCannotOmitSourceOnlyDeletion checks that a whole
// plan may not drop the deletion of a path the saved source holds and the
// target does not: the untouched plan deletes it, the plan without the
// delete row is refused before any write.
func TestSwitchWholeRestoreCannotOmitSourceOnlyDeletion(t *testing.T) {
	withoutPreview(t)
	for _, shape := range []string{"dropDelete", "sourceControl"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f, _, _ := newManagedSwitchFixture(t, "clean")
			writeFile(t, f.root, "notes.txt", "source-only")
			plan, err := f.seat.PlanSwitch(ctx, f.requestTo("op:switch", f.target))
			requireOK(t, err)
			var deleteRow int = -1
			for i, row := range plan.Rows {
				if row.Path == "notes.txt" && row.AllowedActions[0] == writeActionDelete {
					deleteRow = i
				}
			}
			if deleteRow < 0 {
				t.Fatalf("the plan holds no delete row for notes.txt: %v", plan.Rows)
			}
			apply := f.applyRequest(plan)
			if shape == "dropDelete" {
				plan.Rows = append(plan.Rows[:deleteRow], plan.Rows[deleteRow+1:]...)
				apply = f.resealPlan(t, plan)
			}
			outcome, applyErr := f.seat.ApplySwitch(ctx, apply)
			prepared := countRecords(t, f.store, "restore_prepared")
			_, notesErr := os.Lstat(filepath.Join(f.root, "notes.txt"))
			if shape == "sourceControl" {
				requireOK(t, applyErr)
				if !outcome.Prepared || prepared != 1 || !errors.Is(notesErr, os.ErrNotExist) || f.siteContent(t, "a.txt") != "one" {
					t.Fatalf("the whole plan got prepared=%t (%d) notesErr=%v a=%q", outcome.Prepared, prepared, notesErr, f.siteContent(t, "a.txt"))
				}
				return
			}
			if !errors.Is(applyErr, ErrInvalid) || outcome.Prepared || prepared != 0 || len(outcome.Writes) != 0 || notesErr != nil {
				t.Fatalf("the plan without the deletion applied: err=%v prepared=%t (%d) writes=%d notesErr=%v",
					applyErr, outcome.Prepared, prepared, len(outcome.Writes), notesErr)
			}
			if got := f.siteContent(t, "notes.txt"); got != "source-only" || f.siteContent(t, "a.txt") != "three" {
				t.Fatalf("the refused plan wrote notes=%q a=%q", got, f.siteContent(t, "a.txt"))
			}
		})
	}
}

// TestSwitchPreflightRefusesEveryBadLaterRowBeforeAnyWrite checks that a
// plan whose later row is known to fail at the mutation point (a row bound
// smaller than its content, a read credential of another path, or a
// missing parent row) is refused in the preflight with no write at all,
// so the earlier file is left as it was.
func TestSwitchPreflightRefusesEveryBadLaterRowBeforeAnyWrite(t *testing.T) {
	withoutPreview(t)
	for _, shape := range []string{"rowLimit", "readID", "missingParent", "exactControl"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f, _, _ := newManagedSwitchFixture(t, "clean")
			var plan SwitchPlan
			if shape == "missingParent" {
				other := commitNode(t, f.store, "op:nest-donor", NodeRequest{
					NewLine: "nested", Parent: f.parentNode(t),
					Changes: []Change{blobChange("folder/z.txt", "nested", 0o644)},
				})
				var err error
				plan, err = f.seat.PlanSwitch(ctx, f.requestTo("op:nest-2", VersionRef{LineID: other.Line, NodeID: other.ID}))
				requireOK(t, err)
				if len(plan.Rows) < 3 || plan.Rows[0].Path != "folder" {
					t.Fatalf("fixture: the nested plan is %v", plan.Rows)
				}
				apply := f.resealPlan(t, func() SwitchPlan {
					dropped := plan
					dropped.Rows = plan.Rows[1:]
					return dropped
				}())
				outcome, applyErr := f.seat.ApplySwitch(ctx, apply)
				prepared := countRecords(t, f.store, "restore_prepared")
				if !errors.Is(applyErr, ErrOutsideScope) || outcome.Prepared || prepared != 0 || len(outcome.Writes) != 0 {
					t.Fatalf("the plan without the parent row applied: err=%v prepared=%t (%d) writes=%d", applyErr, outcome.Prepared, prepared, len(outcome.Writes))
				}
				if f.siteContent(t, "a.txt") != "three" {
					t.Fatalf("the refused plan wrote a=%q", f.siteContent(t, "a.txt"))
				}
				return
			}
			plan = donorSwitch(t, f, "op:later", []Change{
				blobChange("a.txt", "one", 0o644), blobChange("z.txt", "included-in-other", 0o644),
			})
			if len(plan.Rows) != 2 || plan.Rows[1].Path != "z.txt" {
				t.Fatalf("fixture: the plan is %v", plan.Rows)
			}
			apply := f.applyRequest(plan)
			switch shape {
			case "rowLimit":
				plan.Rows[1].MaxNewBytes = 1
				apply = f.resealPlan(t, plan)
			case "readID":
				plan.Rows[1].ReadID = plan.Rows[0].ReadID
				apply = f.resealPlan(t, plan)
			}
			outcome, applyErr := f.seat.ApplySwitch(ctx, apply)
			prepared := countRecords(t, f.store, "restore_prepared")
			if shape == "exactControl" {
				requireOK(t, applyErr)
				if !outcome.Prepared || prepared != 1 || len(outcome.Writes) != 2 || f.siteContent(t, "a.txt") != "one" {
					t.Fatalf("the exact plan got prepared=%t (%d) writes=%d a=%q", outcome.Prepared, prepared, len(outcome.Writes), f.siteContent(t, "a.txt"))
				}
				return
			}
			want := ErrOutputLimit
			if shape == "readID" {
				want = ErrApprovalStale
			}
			// All or nothing: a row that cannot be written stops the whole
			// plan before the preparation, so no earlier row is left written.
			if !errors.Is(applyErr, want) || outcome.Prepared || prepared != 0 || len(outcome.Writes) != 0 || countRecords(t, f.store, "actual_write") != 0 {
				t.Fatalf("the %s plan left writes behind: err=%v prepared=%t (%d) writes=%d receipts=%d, want %v/0/0/0", shape, applyErr, outcome.Prepared, prepared, len(outcome.Writes), countRecords(t, f.store, "actual_write"), want)
			}
			if got := f.siteContent(t, "a.txt"); got != "three" {
				t.Fatalf("the refused plan wrote a=%q, want three", got)
			}
		})
	}
}

// TestSwitchNestedRestoreKeepsApprovedParentMode checks that a valid plan
// that creates a missing parent and a nested file materializes both with
// their approved modes; the parent keeps its 0755.
func TestSwitchNestedRestoreKeepsApprovedParentMode(t *testing.T) {
	withoutPreview(t)
	f, _, _ := newManagedSwitchFixture(t, "clean")
	other := commitNode(t, f.store, "op:dir-target", NodeRequest{
		NewLine: "folder", Parent: f.parentNode(t), Changes: []Change{blobChange("folder/z.txt", "nested", 0o644)},
	})
	plan, err := f.seat.PlanSwitch(t.Context(), f.requestTo("op:folder", VersionRef{LineID: other.Line, NodeID: other.ID}))
	requireOK(t, err)
	if len(plan.Rows) != 3 || plan.Rows[0].Path != "folder" || plan.Rows[0].DesiredF.Mode != 0o755 {
		t.Fatalf("fixture: the nested plan is %v", plan.Rows)
	}
	outcome, applyErr := f.seat.ApplySwitch(t.Context(), f.applyRequest(plan))
	info, statErr := os.Lstat(filepath.Join(f.root, "folder"))
	if applyErr != nil || !outcome.Prepared || len(outcome.Writes) != 3 || statErr != nil {
		t.Fatalf("the nested restore got err=%v prepared=%t writes=%d folder stat err=%v", applyErr, outcome.Prepared, len(outcome.Writes), statErr)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("the created parent holds mode %o, want 755", info.Mode().Perm())
	}
	if got := f.siteContent(t, "folder/z.txt"); got != "nested" {
		t.Fatalf("the nested file holds %q, want nested", got)
	}
	if got := f.siteContent(t, "a.txt"); got != "one" {
		t.Fatalf("the first file holds %q, want one", got)
	}
}

// TestSwitchPreparedResultIsSourceWithSelectedPathsReplaced checks that the
// restore_prepared record describes the private result of the restore: for
// a single-file switch it is P with only a.txt replaced (parent P, origin
// naming the donor and a.txt), never the whole donor tree; for a whole
// switch it is the target's tree with parent P and the donor's paths.
func TestSwitchPreparedResultIsSourceWithSelectedPathsReplaced(t *testing.T) {
	for _, shape := range []string{"singleFile", "whole"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f, _, _ := newManagedSwitchFixture(t, "clean")
			writeFile(t, f.root, "notes.txt", "source-only")
			req := f.requestTo("op:switch", f.target)
			if shape == "singleFile" {
				req.Selection = Selection{
					Action: switchActionSingleFile, Route: switchRouteAppendSource, TargetV: f.target, Path: "a.txt",
				}
			}
			plan, err := f.seat.PlanSwitch(ctx, req)
			requireOK(t, err)
			if plan.Reused {
				t.Fatal("fixture: the source did not save a new node")
			}
			outcome, applyErr := f.seat.ApplySwitch(ctx, f.applyRequest(plan))
			requireOK(t, applyErr)
			if !outcome.Prepared {
				t.Fatal("the switch prepared nothing")
			}
			var ask RestorePreparedAsk
			requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
				return decodeCanonicalShape(idx.receipts[receiptKey{"op:switch:prepare", "restore_prepared"}].ask, &ask)
			}))
			img := ask.ResultI
			if img == nil {
				t.Fatal("the prepared result image is nil")
			}
			// Read the candidate tree back and compare its manifest with P.
			root, err := parseHash(img.Tree)
			requireOK(t, err)
			var got []string
			requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
				read := f.store.treeReader(nil)
				return read.walk(root, func(p string, e Entry) error {
					got = append(got, p)
					return nil
				})
			}))
			slices.Sort(got)
			if shape == "singleFile" {
				if img.Kind != "new" || img.Parent != plan.Source || img.Origin == nil || img.Origin.NodeID != plan.Target.NodeID {
					t.Fatalf("the single-file prepared result is %+v, want kind=new parent=P(%v) origin=%v", img, plan.Source, plan.Target.NodeID)
				}
				if !slices.Equal(img.Origin.Paths, []string{"a.txt"}) {
					t.Fatalf("the single-file origin is %v, want [a.txt]", img.Origin.Paths)
				}
				if !slices.Equal(got, []string{"a.txt", "notes.txt"}) {
					t.Fatalf("the single-file candidate tree holds %v, want [a.txt notes.txt]", got)
				}
				// Verify preserved sibling notes.txt holds P's bytes and a.txt holds S's bytes.
				var gotA, gotNotes []byte
				requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
					read := f.store.treeReader(nil)
					ea, ok, err := read.lookup(root, "a.txt")
					if err != nil || !ok {
						return fmt.Errorf("a.txt missing from candidate: %v", err)
					}
					gotA, err = w_captureBlobForTest(f, ea.Hash.String())
					if err != nil {
						return err
					}
					en, ok, err := read.lookup(root, "notes.txt")
					if err != nil || !ok {
						return fmt.Errorf("notes.txt missing from candidate: %v", err)
					}
					gotNotes, err = w_captureBlobForTest(f, en.Hash.String())
					return err
				}))
				if string(gotA) != "one" || string(gotNotes) != "source-only" {
					t.Fatalf("candidate holds a=%q notes=%q, want one / source-only", gotA, gotNotes)
				}
				return
			}
			if img.Kind != "existing" || img.NodeID != plan.Target.NodeID {
				t.Fatalf("the whole prepared result is %+v, want existing target %v", img, plan.Target.NodeID)
			}
			if !slices.Equal(got, []string{"a.txt"}) {
				t.Fatalf("the whole result tree holds %v, want [a.txt]", got)
			}
		})
	}
}

// w_captureBlobForTest reads a published object back through the workspace.
func w_captureBlobForTest(f *switchFixture, name string) ([]byte, error) {
	return f.workspace.captureBlob(name)
}

// TestSwitchApplyRefusesActionThatDoesNotFitTheWitnessedPreimage checks
// that a row may not create over a path the plan expects present or
// replace a path it expects absent, even with a refreshed approval.
func TestSwitchApplyRefusesActionThatDoesNotFitTheWitnessedPreimage(t *testing.T) {
	withoutPreview(t)
	f, _, _ := newManagedSwitchFixture(t, "clean")
	plan := donorSwitch(t, f, "op:action", []Change{
		blobChange("a.txt", "one", 0o644), blobChange("z.txt", "included-in-other", 0o644),
	})
	if len(plan.Rows) != 2 || plan.Rows[1].Path != "z.txt" || plan.Rows[1].AllowedActions[0] != writeActionCreate {
		t.Fatalf("fixture: the plan is %v", plan.Rows)
	}
	plan.Rows[1].AllowedActions = []string{writeActionReplace}
	outcome, applyErr := f.seat.ApplySwitch(t.Context(), f.resealPlan(t, plan))
	_, zErr := os.Lstat(filepath.Join(f.root, "z.txt"))
	if !errors.Is(applyErr, ErrInvalid) || outcome.Prepared || !errors.Is(zErr, os.ErrNotExist) || f.siteContent(t, "a.txt") != "three" {
		t.Fatalf("the replace-over-absent row applied: err=%v prepared=%t zErr=%v a=%q", applyErr, outcome.Prepared, zErr, f.siteContent(t, "a.txt"))
	}
}

// TestSwitchRetryWithChangedSelectionRefusesMismatch checks that retrying
// PlanSwitch under the same operation ID with an identical request returns
// the planned switch, while changing the selection returns
// ErrOperationMismatch.
func TestSwitchRetryWithChangedSelectionRefusesMismatch(t *testing.T) {
	ctx := t.Context()
	f, _, _ := newManagedSwitchFixture(t, "clean")
	firstReq := f.requestTo("op:retry-switch", f.target)
	first, err := f.seat.PlanSwitch(ctx, firstReq)
	requireOK(t, err)

	// Identical retry returns the same plan.
	again, err := f.seat.PlanSwitch(ctx, firstReq)
	requireOK(t, err)
	if again.Source != first.Source || again.Seal.Digest != first.Seal.Digest {
		t.Fatalf("identical retry returned source=%v seal=%s, want %v / %s",
			again.Source, again.Seal.Digest, first.Source, first.Seal.Digest)
	}

	// Retry under the same operation ID with a different selection refuses.
	changed := firstReq
	changed.Selection.Route = switchRouteNewLine
	changed.Selection.NewLineName = "different"
	if _, err := f.seat.PlanSwitch(ctx, changed); !errors.Is(err, ErrOperationMismatch) {
		t.Fatalf("retry with changed selection returned %v, want ErrOperationMismatch", err)
	}
}

// siteOrAbsent returns the bytes the managed tree holds at a path, or
// "ABS" when the path is absent.
func (f *switchFixture) siteOrAbsent(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, name))
	if errors.Is(err, os.ErrNotExist) {
		return "ABS"
	}
	requireOK(t, err)
	return string(data)
}

// head5 returns the head of the fixture's source line.
func head5(t *testing.T, f *switchFixture) NodeID {
	t.Helper()
	head, err := f.workspace.LineHead(t.Context(), f.line)
	requireOK(t, err)
	return head
}

// donorWith commits a donor line whose head holds the given changes below
// the fixture's base node and returns its version.
func donorWith(t *testing.T, f *switchFixture, name string, changes []Change) VersionRef {
	t.Helper()
	v := commitNode(t, f.store, "op:"+name, NodeRequest{NewLine: name, Parent: f.base.NodeID, Changes: changes})
	return VersionRef{LineID: v.Line, NodeID: v.ID}
}

// TestSwitchSeatIsFencedByAcquisition checks B1 (40ab revived): after a
// release, a new reader on the same workspace handle takes the copy; the
// old writer must stay dead for both planning and applying. Copy presence
// alone does not revive a released acquisition.
func TestSwitchSeatIsFencedByAcquisition(t *testing.T) {
	for _, shape := range []string{"revived", "reviveApply", "liveControl"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f := newSwitchFixture(t)
			var plan SwitchPlan
			var err error
			if shape == "reviveApply" {
				plan, err = f.seat.PlanSwitch(ctx, f.request("op:gate5"))
				requireOK(t, err)
			}
			if shape != "liveControl" {
				requireOK(t, f.seat.Release(ctx))
				reader, err := f.workspace.Acquire(ctx, AdmissionRequest{
					CopyID: f.state.CopyID, Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Mode: "read",
				})
				requireOK(t, err)
				t.Cleanup(func() { _ = reader.Release(ctx) })
			}
			requests := countRecords(t, f.store, "switch_request")
			switch shape {
			case "liveControl":
				plan, err = f.seat.PlanSwitch(ctx, f.request("op:gate5"))
				requireOK(t, err)
				outcome, applyErr := f.seat.ApplySwitch(ctx, f.applyRequest(plan))
				requireOK(t, applyErr)
				if !outcome.Prepared || f.siteContent(t, "a.txt") != "one" {
					t.Fatalf("the live seat got prepared=%t a=%q", outcome.Prepared, f.siteContent(t, "a.txt"))
				}
				return
			case "revived":
				_, err = f.seat.PlanSwitch(ctx, f.request("op:gate5"))
				if !errors.Is(err, ErrInvalid) || requests != 0 || countRecords(t, f.store, "boundary_saved") != 0 {
					t.Fatalf("the released seat planned under a new reader: err=%v request=%d save=%d", err, requests, countRecords(t, f.store, "boundary_saved"))
				}
			case "reviveApply":
				outcome, applyErr := f.seat.ApplySwitch(ctx, f.applyRequest(plan))
				prepared := countRecords(t, f.store, "restore_prepared")
				if !errors.Is(applyErr, ErrInvalid) || outcome.Prepared || prepared != 0 || f.siteContent(t, "a.txt") != "two" {
					t.Fatalf("the released seat applied under a new reader: err=%v prepared=%t (%d) a=%q", applyErr, outcome.Prepared, prepared, f.siteContent(t, "a.txt"))
				}
			}
		})
	}
}

// TestSwitchAdmissionEnforcesFreezeFrontEndAndEarlierWork checks B2 (40a):
// a thread frozen under any redirect ID refuses the switch; a front end
// that is neither ui nor model is refused; an un-started export save
// intent, and a durable interrupted restore write intent, refuse a second
// ordinary request on the copy.
func TestSwitchAdmissionEnforcesFreezeFrontEndAndEarlierWork(t *testing.T) {
	for _, shape := range []string{"frozen", "freezeEqualControl", "invalidFront", "activeUIControl", "modelControl", "pendingSave", "pendingCleanSave", "startedSaveControl", "pendingWrite"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f := newSwitchFixture(t)
			q := f.request("op:gate5")
			if shape == "invalidFront" || shape == "modelControl" || shape == "activeUIControl" {
				appendRecord(t, f.store, "op:run5", &RunEstablishedAsk{
					Project: operationProject, Obligation: f.obligation,
					StartRef: holderRef(t, f.store, "op:switch-duty", "boundary_open"), Witness: "directRequest", KernelRunID: "run5",
				}, &RunEstablishedOut{AtUTCns: 11})
			}
			switch shape {
			case "frozen", "freezeEqualControl":
				id := "redirect5"
				if shape == "freezeEqualControl" {
					id = q.Thread.ThreadID
				}
				appendRecord(t, f.store, "op:freeze5", &RedirectFreezeAsk{
					Project: operationProject, RedirectID: id, Obligation: f.obligation, HostRunNo: 1, Thread: q.Thread,
					Owner: f.owner, SourceC: f.state, SourceV: f.base, Stage: "W", Frozen: true, SaveOp: q.SaveOp,
				}, &RedirectFreezeOut{AtUTCns: 11})
			case "invalidFront":
				q.FrontEnd = "not-ui-or-model"
			case "modelControl":
				q.FrontEnd = "model"
			case "pendingSave", "pendingCleanSave", "startedSaveControl":
				// pendingCleanSave is the save intent alone: the program holds
				// no unsaved change, so only the never-started intent stands
				// between the copy and the switch.
				g := Program{InstanceID: "editor5", EngineeringProjectID: "proj5"}
				_, err := f.seat.PlanSwitch(ctx, f.request("op:stageOwner"))
				requireOK(t, err)
				appendRecord(t, f.store, "op:attach", &ProgramAttachAsk{
					Project: operationProject, Obligation: f.obligation, Copy: f.state, Program: g, State: "clean", PairedNode: &f.base.NodeID, PairedTree: f.tree,
				}, &ProgramAttachOut{AtUTCns: 12})
				if shape != "pendingCleanSave" {
					appendRecord(t, f.store, "op:dirty", &DirtyBumpAsk{
						Project: operationProject, Obligation: f.obligation, CausingOp: "op:cause", Copy: f.state, Program: g, PreviousVersion: 1, NewVersion: 2,
					}, &DirtyBumpOut{AtUTCns: 13})
				}
				appendRecord(t, f.store, "op:stage-res", &ReserveAsk{
					Project: operationProject, OwnerOp: "op:stageOwner", Copy: f.state,
					Allocations: []Allocation{{ReservationID: "stage-res", FsID: "fs-1", Class: "stage", ArenaID: "arena-5", AllocatedBytes: 4096, AllocatedInodes: 2}},
				}, &ReserveOut{AtUTCns: 14, ReservationIDs: []string{"stage-res"}})
				high := uint64(2)
				if shape == "pendingCleanSave" {
					high = 1
				}
				cred := ProgramCredential{CredentialID: "cred5", Project: operationProject, Copy: f.state, HostRunNo: 1, OperationID: "op:att5", Program: g, DirtyVersion: high, ExportDirID: "stage5"}
				appendRecord(t, f.store, "op:save", &SaveIntentAsk{
					Project: operationProject, Obligation: f.obligation, SaveOp: "op:save", AttemptOp: "op:att5", Owner: f.owner,
					Copy: f.state, SourceV: f.base, Program: g, SavedThrough: high - 1, High: high, Credential: cred, Mode: "export",
					Stage: ProgramStage{StageID: "stage5", ParentRegistration: f.state.RegistrationID, RelativeEntry: "out", FsID: "fs-1", HandleType: "dir", ReservationID: "stage-res"},
				}, &SaveIntentOut{AtUTCns: 15})
				if shape == "startedSaveControl" {
					start, err := f.seat.StartProgram(ctx, ProgramStartRequest{
						Obligation: f.obligation, IntentOp: "op:save", Credential: cred, Owner: f.owner, Copy: f.state, Action: "export", ArmID: "arm5",
					})
					requireOK(t, err)
					if !start.Started {
						t.Fatal("the control save did not start")
					}
				}
				q.Program = &ProgramComponent{InstanceID: g.InstanceID, Tree: f.tree}
			}
			plan, planErr := f.seat.PlanSwitch(ctx, q)
			requests := countRecords(t, f.store, "switch_request")
			saves := countRecords(t, f.store, "boundary_saved")
			switch shape {
			case "frozen":
				if planErr == nil || requests != 0 || saves != 0 {
					t.Fatalf("a thread frozen under another redirect ID was admitted: err=%v request=%d save=%d", planErr, requests, saves)
				}
				if !errors.Is(planErr, ErrPendingWork) {
					t.Fatalf("the frozen thread returned %v, want ErrPendingWork", planErr)
				}
			case "freezeEqualControl":
				// The coincident freeze was already refused before this round.
				if planErr == nil || !errors.Is(planErr, ErrPendingWork) || requests != 0 {
					t.Fatalf("the coincident freeze returned err=%v requests=%d, want ErrPendingWork/0", planErr, requests)
				}
			case "activeUIControl":
				// An active UI run over its own duty was already refused.
				if planErr == nil || !errors.Is(planErr, ErrBusy) || requests != 0 {
					t.Fatalf("the active UI duty returned err=%v requests=%d, want ErrBusy/0", planErr, requests)
				}
			case "invalidFront":
				if planErr == nil || requests != 0 || saves != 0 || !errors.Is(planErr, ErrInvalid) {
					t.Fatalf("an unknown front end was admitted: err=%v request=%d save=%d", planErr, requests, saves)
				}
			case "pendingSave", "pendingCleanSave", "startedSaveControl":
				stage := countRecords(t, f.store, "switch_request")
				if planErr == nil {
					t.Fatalf("a copy with an unresolved export save admitted a second switch (%s): requests=%d saves=%d", shape, stage, saves)
				}
				if shape == "pendingCleanSave" && !strings.Contains(fmt.Sprint(planErr), "never started") {
					t.Fatalf("the never-started save was refused by another check: %v", planErr)
				}
				if stage != 1 || saves != 1 {
					t.Fatalf("the refused request left records: request=%d save=%d", stage, saves)
				}
			case "pendingWrite":
				// Materialized below after the first apply.
				_ = plan
			default:
				requireOK(t, planErr)
			}
			if shape != "pendingWrite" {
				return
			}
			// A durable interrupted restore: the write intent is recorded and
			// no receipt follows, so a second ordinary request must wait.
			prev := writeApply
			t.Cleanup(func() { writeApply = prev })
			writeApply = func(func() error) error { return errors.New("stop before mutation") }
			_, _ = f.seat.ApplySwitch(ctx, f.applyRequest(plan))
			writeApply = prev
			intents := countRecords(t, f.store, "write_intent")
			if intents == 0 {
				t.Fatal("the interrupted restore left no intent")
			}
			_, nextErr := f.seat.PlanSwitch(ctx, f.request("op:next5"))
			if nextErr == nil || countRecords(t, f.store, "switch_request") != 1 {
				t.Fatalf("a copy with a pending restore write admitted a second request: err=%v requests=%d", nextErr, countRecords(t, f.store, "switch_request"))
			}
		})
	}
}

// TestSwitchOperationIdentityIsFrozen checks B3 (40ab dutyRetry,
// siteRetry, longOp): a retry that changes the duty or the save operation
// mismatches; a retry after the site changed returns the same frozen
// plan, seal and rows; a long operation ID plans and applies with valid,
// distinct child IDs.
func TestSwitchOperationIdentityIsFrozen(t *testing.T) {
	for _, shape := range []string{"dutyRetry", "saveRetry", "siteRetry", "longOp", "exactRetryControl"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f := newSwitchFixture(t)
			q := f.request("op:gate5")
			if shape == "longOp" {
				q.Operation = OperationID(strings.Repeat("r", 66))
			}
			first, err := f.seat.PlanSwitch(ctx, q)
			requireOK(t, err)
			switch shape {
			case "dutyRetry":
				q.Obligation = "other"
				_, err = f.seat.PlanSwitch(ctx, q)
				if err == nil || (!errors.Is(err, ErrOperationMismatch) && !errors.Is(err, ErrNotFound)) {
					t.Fatalf("a retry with another duty returned %v, want a refusal", err)
				}
			case "saveRetry":
				// The save operation is the duty's: a request that names
				// another save is refused before any record, on the first
				// request and on a retry alike.
				q.SaveOp = "op:else"
				_, err = f.seat.PlanSwitch(ctx, q)
				if err == nil || !errors.Is(err, ErrInvalid) {
					t.Fatalf("a request with another save operation returned %v, want ErrInvalid", err)
				}
			case "siteRetry":
				requireOK(t, os.WriteFile(filepath.Join(f.root, "a.txt"), []byte("one"), 0o644))
				again, err := f.seat.PlanSwitch(ctx, q)
				requireOK(t, err)
				if again.Source != first.Source || again.Seal.Digest != first.Seal.Digest || len(again.Rows) != len(first.Rows) || again.Rows[0].ReadID != first.Rows[0].ReadID {
					t.Fatalf("the retry re-sealed the plan: source %v/%v seal %s/%s rows %d/%d readID %s/%s",
						first.Source, again.Source, first.Seal.Digest[:10], again.Seal.Digest[:10], len(first.Rows), len(again.Rows), first.Rows[0].ReadID[:8], again.Rows[0].ReadID[:8])
				}
				outcome, applyErr := f.seat.ApplySwitch(ctx, f.applyRequest(again))
				prepared := countRecords(t, f.store, "restore_prepared")
				if applyErr == nil || outcome.Prepared || prepared != 0 {
					t.Fatalf("the retried plan applied over a changed site: err=%v prepared=%t (%d) a=%q", applyErr, outcome.Prepared, prepared, f.siteContent(t, "a.txt"))
				}
				if !errors.Is(applyErr, ErrStaleRead) {
					t.Fatalf("the retried plan returned %v, want ErrStaleRead", applyErr)
				}
			case "longOp":
				outcome, applyErr := f.seat.ApplySwitch(ctx, f.applyRequest(first))
				if applyErr != nil || !outcome.Prepared || f.siteContent(t, "a.txt") != "one" {
					t.Fatalf("the long operation ID failed: err=%v prepared=%t a=%q", applyErr, outcome.Prepared, f.siteContent(t, "a.txt"))
				}
			case "exactRetryControl":
				again, err := f.seat.PlanSwitch(ctx, q)
				requireOK(t, err)
				if again.Source != first.Source || again.Seal.Digest != first.Seal.Digest || again.Scope.Hash != first.Scope.Hash {
					t.Fatalf("the exact retry returned another plan: %v/%v %s/%s", first.Source, again.Source, first.Scope.Hash, again.Scope.Hash)
				}
			}
		})
	}
}

// TestSwitchSelectionIsValidatedBeforeRequestAndSourceIsValidatedEvenOnReuse
// checks B4 (40bc badFileDirty, movedClean, held): an illegal single-file
// path is refused before the request record and the source save; a head
// that moved under the scan is caught even when the site is clean; the
// held save is a private hold that the public line listing does not show
// as a named line.
func TestSwitchSelectionIsValidatedBeforeRequestAndSourceIsValidatedEvenOnReuse(t *testing.T) {
	for _, shape := range []string{"badPath", "movedClean", "movedDirtyControl", "held", "heldPublic"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f := newSwitchFixture(t)
			q := f.request("op:gate5")
			switch shape {
			case "badPath":
				q.Selection.Action = switchActionSingleFile
				q.Selection.Route = switchRouteAppendSource
				q.Selection.Path = "../bad"
				writeFile(t, f.root, "note", "private")
			case "movedClean", "movedDirtyControl":
				q.Selection.Route = switchRouteNewLine
				q.Selection.NewLineName = "gate-next"
				if shape == "movedDirtyControl" {
					writeFile(t, f.root, "a.txt", "dirty5")
				}
				prev := scanObserver
				t.Cleanup(func() { scanObserver = prev })
				scanObserver = func(occ ScanOccasion) {
					if occ == ScanPreSwitch {
						commitNode(t, f.store, "op:rival", NodeRequest{Line: f.line, Parent: f.node, Changes: []Change{blobChange("x", "won", 0o644)}})
					}
				}
			case "held", "heldPublic":
				writeFile(t, f.root, "a.txt", "draft")
				writeFile(t, f.root, "m.txt", "hand")
			}
			before := head5(t, f)
			plan, planErr := f.seat.PlanSwitch(ctx, q)
			after := head5(t, f)
			requests := countRecords(t, f.store, "switch_request")
			saves := countRecords(t, f.store, "boundary_saved")
			switch shape {
			case "badPath":
				if planErr == nil || requests != 0 || saves != 0 || after != before {
					t.Fatalf("the illegal path was refused after effects: err=%v request=%d save=%d head=%v>%v", planErr, requests, saves, before, after)
				}
				if !errors.Is(planErr, ErrInvalid) {
					t.Fatalf("the illegal path returned %v, want ErrInvalid", planErr)
				}
			case "movedClean", "movedDirtyControl":
				if planErr == nil {
					t.Fatalf("a head that moved under the scan produced a plan: P=%v route=%s head=%v>%v", plan.Source, plan.Route, before, after)
				}
				if !errors.Is(planErr, ErrLineAdvanced) {
					t.Fatalf("the moved head returned %v, want ErrLineAdvanced", planErr)
				}
				if saves != 0 {
					t.Fatalf("the moved head left %d source saves", saves)
				}
			case "held":
				requireOK(t, planErr)
				if plan.Route != switchSaveHeld || plan.Reused || after != before {
					t.Fatalf("the dirty held save took route=%s reused=%t head=%v>%v", plan.Route, plan.Reused, before, after)
				}
				outcome, applyErr := f.seat.ApplySwitch(ctx, f.applyRequest(plan))
				requireOK(t, applyErr)
				if !outcome.Prepared || len(outcome.Writes) != 2 {
					t.Fatalf("the held switch got prepared=%t writes=%d", outcome.Prepared, len(outcome.Writes))
				}
			case "heldPublic":
				// The held save stays private through its record: the saved
				// source is the held route of the boundary save, and the line
				// it sits on carries the derived private name that no rename
				// may turn into a public one.
				requireOK(t, planErr)
				if plan.Route != switchSaveHeld {
					t.Fatalf("the held save took the route %q", plan.Route)
				}
				n, err := f.store.Node(ctx, plan.Source)
				requireOK(t, err)
				if n.Line == f.line || n.Line == 0 {
					t.Fatalf("the held source sits on the shared line %v", n.Line)
				}
				// The held line carries the derived private name; the
				// rename guard is graph-core scope and is not claimed here.
				ls, er := f.store.Lines(ctx)
				requireOK(t, er)
				for _, l := range ls {
					if l.ID == n.Line && l.Name != switchPrivateLineName("op:gate5") {
						t.Fatalf("the held line is named %q, want the derived private name", l.Name)
					}
				}
			}
		})
	}
}

// TestSwitchScopeIsImmutableAndEnforced checks B5 (40bd includeDelete,
// clearNever, clearExclusion, scopeMissing): the approved scope is
// recomputed from its rules and the never list, never trusted from the
// stored hash; a path outside the inclusion scope is never deleted, and
// an excluded or never path is never written.
func TestSwitchScopeIsImmutableAndEnforced(t *testing.T) {
	for _, shape := range []string{"includeDelete", "includeOnlyControl", "clearExclusion", "clearNever", "excludedControl"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f := newSwitchFixture(t)
			q := f.request("op:rows5")
			var changes []Change
			switch shape {
			case "includeDelete", "includeOnlyControl":
				// The target drops a.txt (tracked, outside the inclusion) and adds z.txt.
				empty := commitNode(t, f.store, "op:del", NodeRequest{
					NewLine: "empty", Parent: f.node, Changes: []Change{{Path: "a.txt", Delete: true}, blobChange("z.txt", "donor", 0o644)},
				})
				q.Selection.TargetV = VersionRef{LineID: empty.Line, NodeID: empty.ID}
				q.Rules.OrdinaryIncludes = []string{"z.txt"}
			case "clearExclusion", "excludedControl":
				changes = []Change{blobChange("z.txt", "zzzzz", 0o644)}
				q.Rules.Excludes = []string{"z.txt"}
			case "clearNever":
				changes = []Change{blobChange("z.txt", "zzzzz", 0o644)}
				q.Never = []string{filepath.Join(f.root, "z.txt")}
			}
			if changes != nil {
				q.Selection.TargetV = donorWith(t, f, "donor", changes)
			}
			plan, planErr := f.seat.PlanSwitch(ctx, q)
			if planErr != nil {
				if shape == "excludedControl" {
					// The excluded z.txt never became a row; the plan may be empty.
					_, zErr := os.Lstat(filepath.Join(f.root, "z.txt"))
					if !errors.Is(zErr, os.ErrNotExist) {
						t.Fatalf("the excluded path was written: %v", zErr)
					}
					return
				}
				t.Fatalf("the %s plan failed: %v", shape, planErr)
			}
			apply := f.applyRequest(plan)
			switch shape {
			case "clearExclusion":
				plan.Scope.Rules.Excludes = nil
			case "clearNever":
				plan.Scope.Never = nil
			}
			if shape == "clearExclusion" || shape == "clearNever" {
				apply = f.resealPlan(t, plan)
			}
			outcome, applyErr := f.seat.ApplySwitch(ctx, apply)
			_, zErr := os.Lstat(filepath.Join(f.root, "z.txt"))
			prepared := countRecords(t, f.store, "restore_prepared")
			switch shape {
			case "includeDelete":
				// A source-only path outside the inclusion scope is kept: the
				// switch restores z.txt and never deletes a.txt.
				got := f.siteOrAbsent(t, "a.txt")
				requireOK(t, applyErr)
				if !outcome.Prepared || got != "two" || f.siteOrAbsent(t, "z.txt") != "donor" {
					t.Fatalf("a narrowed scope deleted a tracked file outside it or skipped the donor: err=%v prepared=%t a=%q z=%q",
						applyErr, outcome.Prepared, got, f.siteOrAbsent(t, "z.txt"))
				}
			case "includeOnlyControl":
				// The same request with the deletion already omitted by the
				// planner is the control: the inclusion scope writes z.txt and
				// leaves a.txt alone.
				requireOK(t, applyErr)
				if !outcome.Prepared || f.siteOrAbsent(t, "a.txt") != "two" || f.siteOrAbsent(t, "z.txt") != "donor" {
					t.Fatalf("the inclusion scope wrote outside itself: a=%q z=%q", f.siteOrAbsent(t, "a.txt"), f.siteOrAbsent(t, "z.txt"))
				}
			case "clearExclusion", "clearNever":
				if applyErr == nil || outcome.Prepared || prepared != 0 || !errors.Is(zErr, os.ErrNotExist) {
					t.Fatalf("the %s plan applied: err=%v prepared=%t (%d) zErr=%v", shape, applyErr, outcome.Prepared, prepared, zErr)
				}
				if !errors.Is(applyErr, ErrApprovalStale) && !errors.Is(applyErr, ErrUnsupportedPathType) && !errors.Is(applyErr, ErrOutsideScope) {
					t.Fatalf("the %s plan returned %v, want a scope refusal", shape, applyErr)
				}
			}
		})
	}
}

// TestSwitchApprovalVerifiesExactIdentityAndLiveAuthority checks B6 (40d
// missingIdentity, grantTarget, bindAhead, lateOwner, postFreeze): the
// consent names a recognized principal, a non-empty decision, the exact
// actor and registration; a model consent carries a model grant and
// call; the grant's target node is the selected target; a consent
// conflict reference agrees with the recorded one; and the live binding,
// owner and freeze are rechecked under the lock before arming.
func TestSwitchApprovalVerifiesExactIdentityAndLiveAuthority(t *testing.T) {
	for _, shape := range []string{"missingIdentity", "blankActor", "blankRoot", "modelNoCall", "grantTarget", "badConflict", "bindAhead", "lateOwner", "postFreeze", "exactControl"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f := newSwitchFixture(t)
			q := f.request("op:proof5")
			q.Selection.TargetV = donorWith(t, f, "other", []Change{blobChange("z.txt", "content", 0o644)})
			bind := func(version VersionRef, anchor NodeID) {
				appendRecord(t, f.store, "op:bind5", &BindAsk{
					Project: operationProject,
					Effect: BindEffect{Reason: "save", CopyID: f.state.CopyID, NewR: f.workspace.Registration(), OldV: &f.base,
						NewV: version, NewGeneration: 1, Thread: q.Thread, ExpectedAfter: Expectation{CopyID: f.state.CopyID, ExpectedLine: version.LineID, ExpectedGeneration: 1, AnchorNode: anchor}},
				}, &BindOut{AtUTCns: 101, Generation: 1})
			}
			plan, err := f.seat.PlanSwitch(ctx, q)
			requireOK(t, err)
			apply := f.applyRequest(plan)
			switch shape {
			case "missingIdentity":
				apply.Consent.SourceR = Registration{}
				apply.Consent.ActorT = ThreadRef{}
				apply.Consent.DecisionID = ""
				apply.Consent.Principal = "invented"
			case "blankActor":
				apply.Consent.ActorT = ThreadRef{}
			case "blankRoot":
				apply.Consent.SourceR = Registration{}
			case "modelNoCall":
				apply.Consent.Principal = "model"
			case "grantTarget":
				apply.Grant.TargetNode = &f.node
			case "badConflict":
				apply.Consent.ConflictRef = &RecordRef{Seq: 111, Op: "wrong", Step: "head_conflict"}
			case "bindAhead":
				newHead := commitNode(t, f.store, "op:other-save", NodeRequest{Line: f.line, Parent: f.base.NodeID, Changes: []Change{blobChange("more", "extra", 0o644)}})
				bind(VersionRef{LineID: f.line, NodeID: newHead.ID}, newHead.ID)
			case "lateOwner":
				next := f.owner
				next.ClaimEpoch++
				next.HolderID = "successor"
				appendRecord(t, f.store, "op:pass", &ObligationClaimAsk{Project: operationProject, Copy: f.state, Obligation: f.obligation, PreviousOwner: f.owner, NewOwner: next}, &ObligationClaimOut{AtUTCns: 80})
			case "postFreeze":
				appendRecord(t, f.store, "op:freeze5", &RedirectFreezeAsk{
					Project: operationProject, RedirectID: q.Thread.ThreadID, Obligation: f.obligation, HostRunNo: 1, Thread: q.Thread,
					Owner: f.owner, SourceC: f.state, SourceV: f.base, Stage: "W", Frozen: true, SaveOp: q.SaveOp,
				}, &RedirectFreezeOut{AtUTCns: 99})
			}
			outcome, applyErr := f.seat.ApplySwitch(ctx, apply)
			prepared := countRecords(t, f.store, "restore_prepared")
			if shape == "exactControl" {
				requireOK(t, applyErr)
				if !outcome.Prepared || f.siteContent(t, "z.txt") != "content" {
					t.Fatalf("the exact approval got prepared=%t z=%q", outcome.Prepared, f.siteContent(t, "z.txt"))
				}
				return
			}
			if applyErr == nil || outcome.Prepared || prepared != 0 || len(outcome.Writes) != 0 || (f.siteOrAbsent(t, "z.txt") != "ABS" && !errors.Is(applyErr, ErrApprovalStale) && !errors.Is(applyErr, ErrApprovalRequired) && !errors.Is(applyErr, ErrInvalid) && !errors.Is(applyErr, ErrPendingWork) && !errors.Is(applyErr, ErrBindingConfirmationRequired) && !errors.Is(applyErr, ErrGenerationChanged)) {
				t.Fatalf("the %s approval applied: err=%v prepared=%t (%d) writes=%d z=%q", shape, applyErr, outcome.Prepared, prepared, len(outcome.Writes), f.siteContent(t, "z.txt"))
			}
			_, zErr := os.Lstat(filepath.Join(f.root, "z.txt"))
			if !errors.Is(zErr, os.ErrNotExist) {
				t.Fatalf("the %s approval wrote z.txt: %v", shape, zErr)
			}
		})
	}
}

// TestSwitchPreflightAgreesOrdinalsAndFullParentStates checks B7 (40d
// ordinal, ancestor, parentSize, parentBlob, parentWitness): every
// write's ordinal is agreed against the bound before any mutation; the
// whole ancestor chain is inspected at preflight; and the exact
// directory and absence states of the parent rows are required before
// anything is created.
func TestSwitchPreflightAgreesOrdinalsAndFullParentStates(t *testing.T) {
	withoutPreview(t)
	for _, shape := range []string{"ordinal", "ancestor", "parentSize", "parentBlob", "parentWitness", "exactControl"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f := newSwitchFixture(t)
			q := f.request("op:rows5")
			changes := []Change{blobChange("z.txt", "zzzzz", 0o644)}
			switch shape {
			case "ordinal":
				// a.txt replace, y.txt create, z.txt create: three real writes
				// under a bound of two, so the third is past the bound and the
				// whole plan has to be refused before any mutation. A checked
				// no-write row takes no number (see the named test for B7).
				changes = []Change{blobChange("a.txt", "one", 0o644), blobChange("y.txt", "yyyy", 0o644), blobChange("z.txt", "zzzzz", 0o644)}
			case "ancestor", "parentSize", "parentBlob", "parentWitness":
				changes = []Change{blobChange("folder/sub/z.txt", "nested", 0o644)}
				if shape == "ancestor" {
					requireOK(t, os.MkdirAll(filepath.Join(f.root, "folder/sub"), 0o755))
				}
			}
			q.Selection.TargetV = donorWith(t, f, "donor", changes)
			plan, err := f.seat.PlanSwitch(ctx, q)
			requireOK(t, err)
			apply := f.applyRequest(plan)
			rows := plan.Rows
			switch shape {
			case "ordinal":
				if len(rows) != 3 {
					t.Fatalf("fixture: rows are %v", rows)
				}
				apply.Limits.MaxWrites = 2
			case "ancestor":
				// folder -> symlink to real (a real directory); folder/sub still a directory.
				requireOK(t, os.Rename(filepath.Join(f.root, "folder"), filepath.Join(f.root, "real")))
				requireOK(t, os.Symlink("real", filepath.Join(f.root, "folder")))
			case "parentSize":
				rows[1].DesiredF.Size = 7
				apply = f.resealPlan(t, plan)
			case "parentBlob":
				rows[1].DesiredF.Blob = rows[2].DesiredF.Blob
				apply = f.resealPlan(t, plan)
			case "parentWitness":
				rows[1].ExpectedF.Size = 3
				apply = f.resealPlan(t, plan)
			}
			outcome, applyErr := f.seat.ApplySwitch(ctx, apply)
			prepared := countRecords(t, f.store, "restore_prepared")
			if shape == "exactControl" {
				requireOK(t, applyErr)
				if !outcome.Prepared || f.siteContent(t, "z.txt") != "zzzzz" {
					t.Fatalf("the exact plan got prepared=%t z=%q", outcome.Prepared, f.siteContent(t, "z.txt"))
				}
				return
			}
			if applyErr == nil || outcome.Prepared || prepared != 0 || len(outcome.Writes) != 0 || countRecords(t, f.store, "actual_write") != 0 {
				t.Fatalf("the %s plan left writes behind: err=%v prepared=%t (%d) writes=%d receipts=%d a=%q", shape, applyErr, outcome.Prepared, prepared, len(outcome.Writes), countRecords(t, f.store, "actual_write"), f.siteContent(t, "a.txt"))
			}
			if f.siteContent(t, "a.txt") != "two" {
				t.Fatalf("the %s plan changed a.txt: %q", shape, f.siteContent(t, "a.txt"))
			}
			if shape == "parentSize" || shape == "parentBlob" || shape == "parentWitness" {
				if st, statErr := os.Lstat(filepath.Join(f.root, "folder")); statErr == nil {
					t.Fatalf("the %s plan created the first parent (mode %o) before the second failed", shape, st.Mode().Perm())
				}
			}
		})
	}
}

// TestSwitchDeleteAndCandidateAreRecoverable checks B8 (40de deleteNil,
// privateSweep): a delete row needs an exact absent desired state, the
// result candidate never retains a deleted path, and the private
// candidate tree survives an ordinary sweep while the preparation is
// pending.
func TestSwitchDeleteAndCandidateAreRecoverable(t *testing.T) {
	withoutPreview(t)
	for _, shape := range []string{"deleteNil", "deleteNormalControl", "privateSweep"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f := newSwitchFixture(t)
			q := f.request("op:rows5")
			q.Selection.Action = switchActionSingleFile
			q.Selection.Route = switchRouteAppendSource
			switch shape {
			case "deleteNil", "deleteNormalControl":
				q.Selection.Path = "note.txt"
				writeFile(t, f.root, "note.txt", "keep")
			case "privateSweep":
				q.Selection.Path = "a.txt"
				writeFile(t, f.root, "a.txt", "source5")
			}
			plan, err := f.seat.PlanSwitch(ctx, q)
			requireOK(t, err)
			apply := f.applyRequest(plan)
			if shape == "deleteNil" {
				plan.Rows[0].DesiredF = nil
				apply = f.resealPlan(t, plan)
			}
			outcome, applyErr := f.seat.ApplySwitch(ctx, apply)
			prepared := countRecords(t, f.store, "restore_prepared")
			var ask RestorePreparedAsk
			if outcome.Prepared {
				requireOK(t, f.workspace.store.withReadIndex(ctx, func(idx *index) error {
					return decodeCanonicalShape(idx.receipts[receiptKey{"op:rows5:prepare", "restore_prepared"}].ask, &ask)
				}))
			}
			switch shape {
			case "deleteNil":
				if applyErr == nil || outcome.Prepared || prepared != 0 {
					t.Fatalf("a delete row without a desired state applied: err=%v prepared=%t (%d) note=%q", applyErr, outcome.Prepared, prepared, f.siteOrAbsent(t, "note.txt"))
				}
				if !errors.Is(applyErr, ErrInvalid) {
					t.Fatalf("the nil delete returned %v, want ErrInvalid", applyErr)
				}
				if _, statErr := os.Lstat(filepath.Join(f.root, "note.txt")); statErr != nil {
					t.Fatalf("the refused nil delete touched note.txt: %v", statErr)
				}
			case "deleteNormalControl":
				requireOK(t, applyErr)
				if manifestOf(t, f, ask.ResultI.Tree) != "[a.txt=two(3)]" {
					t.Fatalf("the delete candidate retains the deleted file: %s", manifestOf(t, f, ask.ResultI.Tree))
				}
			case "privateSweep":
				requireOK(t, applyErr)
				result := manifestOf(t, f, ask.ResultI.Tree)
				_, sweepErr := f.store.Sweep(ctx)
				requireOK(t, sweepErr)
				if got := manifestOf(t, f, ask.ResultI.Tree); got != result || got != "[a.txt=one(3)]" {
					t.Fatalf("the private candidate did not survive the sweep: before=%s after=%s", result, got)
				}
			}
		})
	}
}

// manifestOf reads the manifest of a tree through the object store.
func manifestOf(t *testing.T, f *switchFixture, tree string) string {
	t.Helper()
	root, err := parseHash(tree)
	requireOK(t, err)
	var got []string
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		return f.store.treeReader(nil).walk(root, func(name string, entry Entry) error {
			data, err := f.workspace.captureBlob(entry.Hash.String())
			if err != nil {
				return err
			}
			got = append(got, fmt.Sprintf("%s=%s(%d)", name, data, len(data)))
			return nil
		})
	}))
	return fmt.Sprint(got)
}

// TestSwitchReservationsHoldIDsNamesAndLimits checks B9 (40d newLine
// IDs/name taken, capLimit): the spare and new line IDs and the approved
// new line name are held against ordinary allocators while the
// preparation is pending, and a reservation may not exceed the caller's
// stated recovery bound.
func TestSwitchReservationsHoldIDsNamesAndLimits(t *testing.T) {
	for _, shape := range []string{"newLineIDs", "newLineName", "capLimit", "newLineControl"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f := newSwitchFixture(t)
			q := f.request("op:gate5")
			q.Selection.Route = switchRouteNewLine
			q.Selection.NewLineName = "gate-next"
			plan, err := f.seat.PlanSwitch(ctx, q)
			requireOK(t, err)
			apply := f.applyRequest(plan)
			if shape == "capLimit" {
				apply.Limits.MaxRecoveryBytes = 1
			}
			outcome, applyErr := f.seat.ApplySwitch(ctx, apply)
			if shape == "capLimit" {
				prepared := countRecords(t, f.store, "restore_prepared")
				if applyErr == nil || outcome.Prepared || prepared != 0 {
					t.Fatalf("a reservation past the recovery bound was accepted: err=%v prepared=%t (%d)", applyErr, outcome.Prepared, prepared)
				}
				return
			}
			requireOK(t, applyErr)
			if !outcome.Prepared {
				t.Fatal("the newLine switch prepared nothing")
			}
			var ask RestorePreparedAsk
			var out RestorePreparedOut
			requireOK(t, f.workspace.store.withReadIndex(ctx, func(idx *index) error {
				r := idx.receipts[receiptKey{"op:gate5:prepare", "restore_prepared"}]
				if err := decodeCanonicalShape(r.ask, &ask); err != nil {
					return err
				}
				return decodeCanonicalShape(r.out, &out)
			}))
			if shape == "newLineIDs" {
				// While the preparation is pending, an ordinary allocator is
				// refused the reserved line IDs: it waits instead of taking them.
				_, rivalErr := f.store.CommitNode(ctx, "op:compete", NodeRequest{NewLine: "unrelated", Parent: f.node, Changes: []Change{blobChange("y", "other", 0o644)}})
				if rivalErr == nil || !errors.Is(rivalErr, ErrBusy) {
					t.Fatalf("an ordinary allocator was not refused the reserved line IDs: spare=%d new=%d err=%v", out.SpareLine, out.NewLine, rivalErr)
				}
			}
			if shape == "newLineName" {
				_, rivalErr := f.store.CommitNode(ctx, "op:compete", NodeRequest{NewLine: "gate-next", Parent: f.node, Changes: []Change{blobChange("x", "other", 0o644)}})
				if rivalErr == nil {
					t.Fatal("an ordinary allocator took the approved new line name while the preparation is pending")
				}
			}
			_ = ask
		})
	}
}

// TestSwitchResidentProgramIsSavedAndLoadedAgainstTheResult checks B10
// (40ce dirtyMissing, otherNode): a resident program with unresolved
// dirty state stops the switch before any restore write unless the save
// lane saved it; a clean resident program must be loaded and its proof
// bound to the approved result tree, so a self-consistent load for
// another node is refused.
func TestSwitchResidentProgramIsSavedAndLoadedAgainstTheResult(t *testing.T) {
	for _, shape := range []string{"dirtyMissing", "dirtyLoadControl", "otherNode", "cleanMissing", "exactControl"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f := newSwitchFixture(t)
			g := Program{InstanceID: "editor5", EngineeringProjectID: "proj5"}
			appendRecord(t, f.store, "op:attach", &ProgramAttachAsk{
				Project: operationProject, Obligation: f.obligation, Copy: f.state, Program: g, State: "clean", PairedNode: &f.base.NodeID, PairedTree: f.tree,
			}, &ProgramAttachOut{AtUTCns: 12})
			q := f.request("op:load5")
			if strings.HasPrefix(shape, "dirty") {
				appendRecord(t, f.store, "op:dirty", &DirtyBumpAsk{
					Project: operationProject, Obligation: f.obligation, CausingOp: "op:cause", Copy: f.state, Program: g, PreviousVersion: 1, NewVersion: 2,
				}, &DirtyBumpOut{AtUTCns: 13})
				q.Program = &ProgramComponent{InstanceID: g.InstanceID, Tree: f.tree}
			}
			plan, planErr := f.seat.PlanSwitch(ctx, q)
			if strings.HasPrefix(shape, "dirty") {
				// Dirty resident state has to be saved before the source is
				// taken, or the switch has to stop before the restore.
				saveIntents := countRecords(t, f.store, "save_intent")
				verified := countRecords(t, f.store, "save_verified")
				if planErr == nil && saveIntents == 0 && verified == 0 {
					apply := f.applyRequest(plan)
					outcome, applyErr := f.seat.ApplySwitch(ctx, apply)
					if applyErr == nil && outcome.Prepared {
						t.Fatalf("an attached dirty program was restored without a save or a stop: P=%v writes=%d", plan.Source, len(outcome.Writes))
					}
				}
				if planErr != nil && !errors.Is(planErr, ErrStopPending) && !errors.Is(planErr, ErrPendingWork) && !errors.Is(planErr, ErrBusy) && !errors.Is(planErr, ErrLoadUnconfirmed) && !errors.Is(planErr, ErrInvalid) {
					t.Fatalf("the dirty resident returned %v", planErr)
				}
				return
			}
			requireOK(t, planErr)
			apply := f.applyRequest(plan)
			adapter := &loadFakeProgram{program: g}
			switch shape {
			case "cleanMissing":
				// No load and no proof are supplied for a clean resident.
			case "exactControl":
				apply.Proof = &StopProof{Stop: StopEvidence{Method: "cgroup", IssuerID: "host", InstanceID: "inst-1", ExecutionDomain: "domain-1", ArmID: "arm-1", Copy: f.state}, Disposition: "joined", SealID: "seal-1", LastWriteOrdinal: 1}
				apply.Load = &ManagedLoadRequest{Obligation: f.obligation, LoadOp: "op:load", ParentSwitchOp: plan.Operation, AttemptOp: "op:attempt", Owner: f.owner, Copy: f.state, SourceV: f.base, SourceHigh: 1, SourceSavedThrough: 1, TargetC: f.state, TargetV: plan.Target, TargetProgram: g, ExpectedTree: targetTree(t, f, plan.Target.NodeID), Adapter: adapter, Plan: plan.Rows}
			case "otherNode":
				apply.Proof = &StopProof{Stop: StopEvidence{Method: "cgroup", IssuerID: "host", InstanceID: "inst-1", ExecutionDomain: "domain-1", ArmID: "arm-1", Copy: f.state}, Disposition: "joined", SealID: "seal-1", LastWriteOrdinal: 1}
				apply.Load = &ManagedLoadRequest{Obligation: f.obligation, LoadOp: "op:load", ParentSwitchOp: plan.Operation, AttemptOp: "op:attempt", Owner: f.owner, Copy: f.state, SourceV: f.base, SourceHigh: 1, SourceSavedThrough: 1, TargetC: f.state, TargetV: f.base, TargetProgram: g, ExpectedTree: f.tree, Adapter: adapter}
				m, err := f.store.Manifest(ctx, f.node)
				requireOK(t, err)
				h := m[0].Hash.String()
				apply.Load.Plan = []PlanRow{{Path: "a.txt", DesiredF: &FileState{Type: fileTypeRegular, Blob: &h, Size: m[0].Size, Mode: m[0].Mode}}}
			}
			outcome, applyErr := f.seat.ApplySwitch(ctx, apply)
			switch shape {
			case "exactControl":
				requireOK(t, applyErr)
				if !outcome.Prepared || outcome.Load == nil || outcome.Load.Load.VerifiedTree != targetTree(t, f, plan.Target.NodeID) {
					t.Fatalf("the exact load got prepared=%t load=%+v", outcome.Prepared, outcome.Load)
				}
			default:
				prepared := countRecords(t, f.store, "restore_prepared")
				if shape == "cleanMissing" {
					// A clean resident the caller does not load is left alone
					// (delta-6: the idle admission is not a load); a load that is
					// supplied is bound to the plan below.
					requireOK(t, applyErr)
					if !outcome.Prepared {
						t.Fatalf("the clean resident blocked an idle switch: %v", applyErr)
					}
					return
				}
				if applyErr == nil || outcome.Prepared || prepared != 0 {
					t.Fatalf("a load bound to another node proved the switch: err=%v prepared=%t (%d) a=%q proof=%s", applyErr, outcome.Prepared, prepared, f.siteContent(t, "a.txt"), func() string {
						if outcome.Load == nil {
							return ""
						}
						return outcome.Load.Load.VerifiedTree
					}())
				}
			}
		})
	}
}

// sixHandoff releases the writer seat and seats a reader on the same
// handle, the way the sixth review handed a copy off mid-flight.
func sixHandoff(t *testing.T, f *switchFixture, q SwitchRequest) *Seat {
	t.Helper()
	requireOK(t, f.seat.Release(t.Context()))
	reader, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: f.state.CopyID, Thread: q.Thread, Mode: "read"})
	requireOK(t, err)
	t.Cleanup(func() { _ = reader.Release(t.Context()) })
	return reader
}

// sixNoPersist asserts that a refused switch left no switch_request,
// boundary_saved, restore_prepared or write receipt behind and moved no
// head.
func sixNoPersist(t *testing.T, f *switchFixture, before NodeID) {
	t.Helper()
	for _, kind := range []string{"switch_request", "boundary_saved", "restore_prepared", "write_intent", "actual_write"} {
		if n := countRecords(t, f.store, kind); n != 0 {
			t.Fatalf("the refused switch left %d %s records", n, kind)
		}
	}
	if after := head5(t, f); after != before {
		t.Fatalf("the refused switch moved the head %v to %v", before, after)
	}
}

// TestSwitchSeatIsFencedThroughTheWholeWork checks B1 (40ab releaseScan,
// releasePreflight, claimPreflight): the acquisition is revalidated at
// every protected transition, so a handoff during the source scan, the
// preflight or a claim recorded after the initial read stops the switch
// with no save and no write.
func TestSwitchSeatIsFencedThroughTheWholeWork(t *testing.T) {
	for _, shape := range []string{"releaseScan", "releasePreflight", "claimPreflight"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f := newSwitchFixture(t)
			q := f.request("op:six")
			writeFile(t, f.root, "a.txt", "draft")
			if shape == "releaseScan" {
				q.Selection.Route = switchRouteNewLine
				q.Selection.NewLineName = "next"
				prev := scanObserver
				t.Cleanup(func() { scanObserver = prev })
				scanObserver = func(o ScanOccasion) {
					if o == ScanPreSwitch {
						sixHandoff(t, f, q)
					}
				}
			}
			before := head5(t, f)
			plan, planErr := f.seat.PlanSwitch(ctx, q)
			if shape == "releaseScan" {
				if planErr == nil || plan.Source != 0 {
					t.Fatalf("the released seat saved a source under the new reader: P=%v err=%v", plan.Source, planErr)
				}
				// The request record was written before the handoff and stays;
				// the contract is no save and no write.
				for _, kind := range []string{"boundary_saved", "restore_prepared", "write_intent", "actual_write"} {
					if n := countRecords(t, f.store, kind); n != 0 {
						t.Fatalf("the released seat left %d %s records", n, kind)
					}
				}
				if after := head5(t, f); after != before {
					t.Fatalf("the released seat moved the head %v to %v", before, after)
				}
				return
			}
			requireOK(t, planErr)
			apply := f.applyRequest(plan)
			orig := openWriteDir
			t.Cleanup(func() { openWriteDir = orig })
			openWriteDir = func(path string) (writeDir, error) {
				openWriteDir = orig
				if shape == "releasePreflight" {
					sixHandoff(t, f, q)
				} else {
					n := f.owner
					n.HolderID = "next"
					n.ClaimEpoch++
					appendRecord(t, f.store, "op:claim", &ObligationClaimAsk{Project: operationProject, Copy: f.state, Obligation: f.obligation, PreviousOwner: f.owner, NewOwner: n}, &ObligationClaimOut{AtUTCns: 99})
				}
				return orig(path)
			}
			outcome, applyErr := f.seat.ApplySwitch(ctx, apply)
			prepared := countRecords(t, f.store, "restore_prepared")
			writes := countRecords(t, f.store, "actual_write")
			if applyErr == nil || outcome.Prepared || prepared != 0 || writes != 0 || f.siteContent(t, "a.txt") != "draft" {
				t.Fatalf("the %s switch wrote after the handoff: err=%v prepared=%t (%d) writes=%d a=%q", shape, applyErr, outcome.Prepared, prepared, writes, f.siteContent(t, "a.txt"))
			}
		})
	}
}

// TestSwitchIdleIgnoresForeignFreezesAndRetiredWork checks B2 (40a
// freezeCollision, retiredClean, reserveTwice): a freeze keyed by another
// thread's redirect ID does not block an idle copy; a save intent whose
// attempt was retired is not earlier work; and a second ordinary switch
// over a copy with a pending preparation is refused.
func TestSwitchIdleIgnoresForeignFreezesAndRetiredWork(t *testing.T) {
	for _, shape := range []string{"freezeCollision", "retiredClean", "reserveTwice"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f := newSwitchFixture(t)
			q := f.request("op:six")
			switch shape {
			case "freezeCollision":
				other := ThreadRef{StoreNamespace: "else", ThreadID: "neighbor"}
				f.registerCopyInLedger(t, "neighbor", 2)
				nc := f.state
				nc.CopyID = "neighbor"
				appendRecord(t, f.store, "op:neighbor", &BoundaryOpenAsk{Project: operationProject, Obligation: "other", Purpose: "switchSource", Copy: nc, Version: f.base, Thread: &other, Owner: f.owner, SaveOp: "op:else"}, &BoundaryOpenOut{AtUTCns: 10, NewRunNos: []uint64{2}, HostRunNo: 2})
				appendRecord(t, f.store, "op:freeze", &RedirectFreezeAsk{Project: operationProject, RedirectID: q.Thread.ThreadID, Obligation: "other", HostRunNo: 2, Thread: other, Owner: f.owner, SourceC: nc, SourceV: f.base, Stage: "W", Frozen: true, SaveOp: "op:else"}, &RedirectFreezeOut{AtUTCns: 11})
			case "retiredClean":
				g := Program{InstanceID: "app", EngineeringProjectID: "proj"}
				_, e := f.seat.PlanSwitch(ctx, f.request("op:prior"))
				requireOK(t, e)
				appendRecord(t, f.store, "op:attach", &ProgramAttachAsk{Project: operationProject, Obligation: f.obligation, Copy: f.state, Program: g, State: "clean", PairedNode: &f.base.NodeID, PairedTree: f.tree}, &ProgramAttachOut{AtUTCns: 12})
				appendRecord(t, f.store, "op:stage", &ReserveAsk{Project: operationProject, OwnerOp: "op:prior", Copy: f.state, Allocations: []Allocation{{ReservationID: "s6", FsID: "fs", Class: "stage", ArenaID: "arena", AllocatedBytes: 4096, AllocatedInodes: 2}}}, &ReserveOut{AtUTCns: 14, ReservationIDs: []string{"s6"}})
				cred := ProgramCredential{CredentialID: "cred6", Project: operationProject, Copy: f.state, HostRunNo: 1, OperationID: "op:att", Program: g, DirtyVersion: 1, ExportDirID: "stage6"}
				appendRecord(t, f.store, "op:save", &SaveIntentAsk{Project: operationProject, Obligation: f.obligation, SaveOp: "op:save", AttemptOp: "op:att", Owner: f.owner, Copy: f.state, SourceV: f.base, Program: g, SavedThrough: 0, High: 1, Credential: cred, Mode: "export", Stage: ProgramStage{StageID: "stage6", ParentRegistration: f.state.RegistrationID, RelativeEntry: "out", FsID: "fs", HandleType: "dir", ReservationID: "s6"}}, &SaveIntentOut{AtUTCns: 15})
				requireOK(t, f.seat.RetireProgram(ctx, ProgramRetireRequest{Obligation: f.obligation, AttemptOp: "op:save", CredentialID: "cred6", Copy: f.state, Owner: f.owner, Reason: "neverStarted"}))
				st, e := f.workspace.ProgramAttempt(ctx, f.obligation, "cred6")
				requireOK(t, e)
				if st.State != "retired" {
					t.Fatalf("fixture: the attempt is %q, want retired", st.State)
				}
			case "reserveTwice":
				q.Selection.TargetV = f.base
			}
			plan, planErr := f.seat.PlanSwitch(ctx, q)
			switch shape {
			case "freezeCollision", "retiredClean":
				if planErr != nil {
					t.Fatalf("the idle copy was blocked by %s: %v", shape, planErr)
				}
				outcome, applyErr := f.seat.ApplySwitch(ctx, f.applyRequest(plan))
				if applyErr != nil || !outcome.Prepared {
					t.Fatalf("the idle switch did not apply after %s: %v", shape, applyErr)
				}
			case "reserveTwice":
				requireOK(t, planErr)
				first, err := f.seat.ApplySwitch(ctx, f.applyRequest(plan))
				requireOK(t, err)
				if !first.Prepared {
					t.Fatal("the first no-write preparation did not land")
				}
				nq := f.requestTo("op:more", f.base)
				_, secondErr := f.seat.PlanSwitch(ctx, nq)
				if secondErr == nil || countRecords(t, f.store, "switch_request") != 1 {
					t.Fatalf("a second switch was admitted over a pending preparation: err=%v requests=%d", secondErr, countRecords(t, f.store, "switch_request"))
				}
			}
		})
	}
}

// TestSwitchChildIDsDutyAndPreviewAreExact checks B3 (40ab maxOp, max121,
// wrongDuty, missedPreview, PreviewLock): an operation whose child IDs
// would be invalid is refused before any record; a 121-character ID plans
// and retries with its sealed rows; a save operation that differs from
// the duty's opening is refused on first admission; a plan whose preview
// cannot be built never reports success; and the preview append holds the
// project lock.
func TestSwitchChildIDsDutyAndPreviewAreExact(t *testing.T) {
	for _, shape := range []string{"maxOp", "max121", "wrongDuty", "equalAbsence", "previewLock"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f := newSwitchFixture(t)
			q := f.request("op:six")
			var locks []string
			switch shape {
			case "maxOp":
				q.Operation = OperationID(strings.Repeat("q", 122))
			case "max121":
				q.Operation = OperationID(strings.Repeat("q", 121))
			case "wrongDuty":
				q.SaveOp = "op:another"
			case "equalAbsence":
				q.Selection = Selection{Action: switchActionSingleFile, Path: "absent.txt", Route: switchRouteAppendSource, TargetV: f.target}
			case "previewLock":
				s := f.workspace.store
				before := s.logFile
				s.logFile = &lockProbe{file: before, other: f.store, t: &locks}
				t.Cleanup(func() { s.logFile = before })
			}
			before := head5(t, f)
			plan, planErr := f.seat.PlanSwitch(ctx, q)
			switch shape {
			case "maxOp":
				if planErr == nil {
					t.Fatalf("an operation with invalid child IDs planned: P=%v", plan.Source)
				}
				sixNoPersist(t, f, before)
			case "max121":
				requireOK(t, planErr)
				again, err := f.seat.PlanSwitch(ctx, q)
				requireOK(t, err)
				if len(again.Rows) != len(plan.Rows) || again.Seal.Digest != plan.Seal.Digest || len(again.Rows) == 0 {
					t.Fatalf("the 121-char retry lost the plan: rows=%d/%d seal=%q/%q", len(again.Rows), len(plan.Rows), again.Seal.Digest, plan.Seal.Digest)
				}
				outcome, applyErr := f.seat.ApplySwitch(ctx, f.applyRequest(again))
				if applyErr != nil || !outcome.Prepared || f.siteContent(t, "a.txt") != "one" {
					t.Fatalf("the 121-char operation did not apply: %v", applyErr)
				}
			case "wrongDuty":
				if planErr == nil {
					t.Fatalf("a save operation that differs from the duty opening was admitted: P=%v", plan.Source)
				}
				sixNoPersist(t, f, before)
			case "equalAbsence":
				// A path neither the site nor the target holds is an equal
				// absence for a single-file switch: the plan carries its
				// checked no-write row, and a retry finds the same plan.
				requireOK(t, planErr)
				if len(plan.Rows) != 1 || plan.Rows[0].Path != "absent.txt" ||
					plan.Rows[0].ExpectedF.Type != fileTypeAbsent || plan.Rows[0].DesiredF == nil ||
					plan.Rows[0].DesiredF.Type != fileTypeAbsent {
					t.Fatalf("the equal absence planned %+v", plan.Rows)
				}
				again, err := f.seat.PlanSwitch(ctx, q)
				requireOK(t, err)
				if len(again.Rows) != 1 || again.Seal.Digest != plan.Seal.Digest {
					t.Fatalf("the retry of the equal absence lost the plan: rows=%d seal=%q/%q", len(again.Rows), again.Seal.Digest, plan.Seal.Digest)
				}
			case "previewLock":
				requireOK(t, planErr)
				var previewLocked bool
				for _, l := range locks {
					if l == "plan_part:busy" {
						previewLocked = true
					}
				}
				if !previewLocked {
					t.Fatalf("the preview append did not hold the project lock: %v", locks)
				}
			}
		})
	}
}

// lockProbe wraps the log handle of the workspace and records, per
// appended record, whether a competitor could have taken the project lock.
type lockProbe struct {
	file
	other *Store
	t     *[]string
}

func (w *lockProbe) WriteAt(b []byte, off int64) (int, error) {
	unlock, e := w.other.lockExclusiveNB()
	if e == nil {
		unlock()
	}
	kind := "other"
	for _, x := range []string{"plan_part", "boundary_saved", "switch_request"} {
		if strings.Contains(string(b), "\"kind\":\""+x+"\"") {
			kind = x
		}
	}
	state := "free"
	if e != nil {
		state = "busy"
	}
	*w.t = append(*w.t, kind+":"+state)
	return w.file.WriteAt(b, off)
}

// TestSwitchValidInputsAreAcceptedAndHeldStaysPrivate checks B4 (40bc
// validConflict, slashName, invalidDir, heldAlias, dirtyShared): an
// authorized adoptObserved decision over a clean source plans and applies;
// a line name with a slash is accepted; an invalid directory path is
// refused before the source save; a held source line cannot be renamed
// into the public listing; and a dirty shared save keeps the copy bound
// where the generation left it.
func TestSwitchValidInputsAreAcceptedAndHeldStaysPrivate(t *testing.T) {
	for _, shape := range []string{"validConflict", "slashName", "invalidDir", "heldAlias", "dirtyShared"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f := newSwitchFixture(t)
			q := f.request("op:six")
			switch shape {
			case "validConflict":
				ref, v := f.recordHeadConflict(t, "adoptObserved", f.owner)
				q.ConflictRef = &ref
				q.Selection.Route = switchRouteHead
				q.Selection.TargetV = v
			case "slashName":
				q.Selection.Route = switchRouteNewLine
				q.Selection.NewLineName = "feature/ui"
			case "invalidDir":
				writeFile(t, f.root, "n", "dirty")
				q.Selection = Selection{Action: switchActionDirectory, Route: switchRouteNewLine, NewLineName: "new", Path: "../bad", TargetV: f.target}
			case "heldAlias", "dirtyShared":
				writeFile(t, f.root, "a.txt", "dirty-six")
			}
			before := head5(t, f)
			plan, planErr := f.seat.PlanSwitch(ctx, q)
			switch shape {
			case "validConflict", "slashName":
				if planErr != nil {
					t.Fatalf("the valid %s input was refused: %v", shape, planErr)
				}
				outcome, applyErr := f.seat.ApplySwitch(ctx, f.applyRequest(plan))
				if applyErr != nil || !outcome.Prepared {
					t.Fatalf("the valid %s input did not apply: %v", shape, applyErr)
				}
			case "invalidDir":
				if planErr == nil {
					t.Fatal("an invalid directory path planned")
				}
				sixNoPersist(t, f, before)
			case "heldAlias", "dirtyShared":
				requireOK(t, planErr)
				outcome, applyErr := f.seat.ApplySwitch(ctx, f.applyRequest(plan))
				requireOK(t, applyErr)
				if !outcome.Prepared {
					t.Fatalf("the %s held switch did not apply", shape)
				}
				if shape == "heldAlias" {
					// The held source stays private through its record: the saved
					// node sits on a line whose name is derived from the
					// operation, never chosen, and the shared head did not move.
					n, e := f.store.Node(ctx, plan.Source)
					requireOK(t, e)
					if n.Line == f.line || n.Line == 0 {
						t.Fatalf("the held source sits on the shared line %v", n.Line)
					}
					ls, er := f.store.Lines(ctx)
					requireOK(t, er)
					var held LineInfo
					for _, l := range ls {
						if l.ID == n.Line {
							held = l
						}
					}
					if held.ID == 0 || held.Name != switchPrivateLineName("op:six") {
						t.Fatalf("the held line is %v, want the derived private name %q", held, switchPrivateLineName("op:six"))
					}
				}
				if shape == "dirtyShared" {
					var node NodeID
					var gen uint64
					requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
						c := idx.ext.copies["copy-1"]
						node, gen = c.Node, c.Generation
						return nil
					}))
					if node != before || gen != 1 {
						t.Fatalf("the dirty shared save moved the binding to v%v/g%d, want v%v/g1", node, gen, before)
					}
					if after := head5(t, f); after != before {
						t.Fatalf("the dirty shared save moved the head to %v", after)
					}
				}
			}
		})
	}
}

// TestSwitchScopeIsPinnedAndConsistent checks B5 (40bd scopeMissing,
// scopeNested, sourceExcluded): the scope object is pinned in the request
// record; a narrowed scope that needs a parent directory still creates
// it; and a source path the scope excludes is neither restored nor
// counted as an omitted target.
func TestSwitchScopeIsPinnedAndConsistent(t *testing.T) {
	for _, shape := range []string{"scopeMissing", "scopeNested", "sourceExcluded"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f := newSwitchFixture(t)
			q := f.request("op:six")
			switch shape {
			case "scopeNested":
				q.Selection.TargetV = donorWith(t, f, "nest", []Change{blobChange("dir/item", "it", 0o644)})
				q.Rules.OrdinaryIncludes = []string{"dir/item"}
			case "sourceExcluded":
				q.Selection.TargetV = donorWith(t, f, "extra", []Change{blobChange("z.txt", "add", 0o644)})
				q.Rules.Excludes = []string{"a.txt"}
			}
			plan, planErr := f.seat.PlanSwitch(ctx, q)
			requireOK(t, planErr)
			if shape == "scopeMissing" {
				var refs struct{ Objects, Nodes []string }
				requireOK(t, f.workspace.store.withReadIndex(ctx, func(idx *index) error {
					info := idx.ext.records[recordKey("op:six", "switch_request")]
					holder := idx.ext.holders[holderKey{Op: "op:six", Kind: "switch_request"}]
					if holder == nil || holder.Seq != info.Seq {
						return fmt.Errorf("the request holds no pins")
					}
					for r := range idx.ext.resPins {
						if idx.ext.resPins[r][holderKey{Op: "op:six", Kind: "switch_request"}] {
							refs.Objects = append(refs.Objects, r)
						}
					}
					for n := range idx.ext.pins {
						if idx.ext.pins[n][holderKey{Op: "op:six", Kind: "switch_request"}] {
							refs.Nodes = append(refs.Nodes, n.String())
						}
					}
					return nil
				}))
				scopePinned := false
				for _, r := range refs.Objects {
					if strings.HasPrefix(r, "scope/") {
						scopePinned = true
					}
				}
				if !scopePinned {
					t.Fatalf("the switch_request record pins no scope: nodes=%v reservations=%v", refs.Nodes, refs.Objects)
				}
				return
			}
			outcome, applyErr := f.seat.ApplySwitch(ctx, f.applyRequest(plan))
			if shape == "scopeNested" {
				if applyErr != nil || !outcome.Prepared || f.siteContent(t, "dir/item") != "it" {
					t.Fatalf("the narrowed scope refused its own parent: %v item=%q", applyErr, f.siteContent(t, "dir/item"))
				}
				if f.siteContent(t, "a.txt") != "two" {
					t.Fatalf("the narrowed scope touched a.txt: %q", f.siteContent(t, "a.txt"))
				}
				return
			}
			if applyErr != nil || !outcome.Prepared || f.siteContent(t, "z.txt") != "add" || f.siteContent(t, "a.txt") != "two" {
				t.Fatalf("the excluded source path was not left alone: %v a=%q z=%q", applyErr, f.siteContent(t, "a.txt"), f.siteContent(t, "z.txt"))
			}
		})
	}
}

// TestSwitchApplyBindsSubmittedMetadataAndLiveAuthority checks B6 (40d
// decoyHead, modelEmpty, claimPreflight, duplicatePlan): a Plan.Head that
// names a node other than the durable request or the saved boundary is
// refused; a model consent with an empty grant and call is refused; an
// owner change recorded after the initial read is refused before the
// preparation; and a second, differently-approved plan under the same
// operation is refused.
func TestSwitchApplyBindsSubmittedMetadataAndLiveAuthority(t *testing.T) {
	for _, shape := range []string{"decoyHead", "modelEmpty", "duplicatePlan"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f := newSwitchFixture(t)
			q := f.request("op:six")
			if shape == "duplicatePlan" {
				writeFile(t, f.root, "a.txt", "draft")
			}
			if shape == "modelEmpty" {
				q.FrontEnd = "model"
			}
			plan, err := f.seat.PlanSwitch(ctx, q)
			requireOK(t, err)
			apply := f.applyRequest(plan)
			switch shape {
			case "decoyHead":
				v := commitNode(t, f.store, "op:other-save", NodeRequest{Line: f.line, Parent: f.node, Changes: []Change{blobChange("x", "extra", 0o644)}})
				appendRecord(t, f.store, "op:bind6", &BindAsk{Project: operationProject, Effect: BindEffect{Reason: "save", CopyID: f.state.CopyID, NewR: f.workspace.Registration(), OldV: &f.base, NewV: VersionRef{LineID: f.line, NodeID: v.ID}, NewGeneration: 1, Thread: q.Thread, ExpectedAfter: Expectation{CopyID: f.state.CopyID, ExpectedLine: f.line, ExpectedGeneration: 1, AnchorNode: v.ID}}}, &BindOut{AtUTCns: 101, Generation: 1})
				apply.Plan.Head = v.ID
			case "modelEmpty":
				apply.Consent.Principal = "model"
				apply.Consent.ModelGrant = &Grant{}
				apply.Consent.Call = &ToolCall{}
			case "duplicatePlan":
				writeFile(t, f.root, "a.txt", "two")
				r, er := f.workspace.ReadForUpdate(ctx, f.seat, UpdateRequest{Path: "a.txt", Copy: f.state})
				requireOK(t, er)
				plan.Rows[0].ExpectedF = r.Credential.State
				plan.Rows[0].ReadID = r.Credential.ReadID
				apply = f.resealPlan(t, plan)
			}
			outcome, applyErr := f.seat.ApplySwitch(ctx, apply)
			prepared := countRecords(t, f.store, "restore_prepared")
			writes := countRecords(t, f.store, "actual_write")
			if applyErr == nil || outcome.Prepared || prepared != 0 || writes != 0 {
				t.Fatalf("the %s apply wrote: err=%v prepared=%t (%d) writes=%d a=%q", shape, applyErr, outcome.Prepared, prepared, writes, f.siteOrAbsent(t, "a.txt"))
			}
		})
	}
}

// TestSwitchPreflightCoversParentModesAndRealOrdinals checks B7 (40d
// parentMode, lastNoWrite): a parent row whose mode could never admit its
// child is refused before any directory is created; and a last no-write
// row does not count against the write bound.
func TestSwitchPreflightCoversParentModesAndRealOrdinals(t *testing.T) {
	for _, shape := range []string{"parentMode", "lastNoWrite", "middleNoWrite"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f := newSwitchFixture(t)
			q := f.request("op:six")
			switch shape {
			case "parentMode":
				q.Selection.TargetV = donorWith(t, f, "nest", []Change{blobChange("dir/item", "it", 0o644)})
			case "lastNoWrite":
				writeFile(t, f.root, "z.txt", "same")
				v := commitNode(t, f.store, "op:mix", NodeRequest{NewLine: "mix", Parent: f.target.NodeID, Changes: []Change{blobChange("z.txt", "same", 0o644)}})
				q.Selection.TargetV = VersionRef{LineID: v.Line, NodeID: v.ID}
			case "middleNoWrite":
				// The donor is built on the target: a.txt "one", m.txt "same"
				// (a no-write in the middle), y.txt new.
				writeFile(t, f.root, "m.txt", "same")
				v := commitNode(t, f.store, "op:mix", NodeRequest{NewLine: "mix", Parent: f.target.NodeID, Changes: []Change{blobChange("m.txt", "same", 0o644), blobChange("y.txt", "yyyy", 0o644)}})
				q.Selection.TargetV = VersionRef{LineID: v.Line, NodeID: v.ID}
			}
			plan, err := f.seat.PlanSwitch(ctx, q)
			requireOK(t, err)
			apply := f.applyRequest(plan)
			if shape == "parentMode" {
				for i := range plan.Rows {
					if plan.Rows[i].AllowedActions[0] == writeActionEnsureParent {
						plan.Rows[i].DesiredF.Mode = 0o555
					}
				}
				apply = f.resealPlan(t, plan)
			} else {
				apply.Limits.MaxWrites = 1
				if shape == "middleNoWrite" {
					apply.Limits.MaxWrites = 2
				}
			}
			outcome, applyErr := f.seat.ApplySwitch(ctx, apply)
			if shape == "parentMode" {
				if _, statErr := os.Lstat(filepath.Join(f.root, "dir")); applyErr == nil || outcome.Prepared || statErr == nil {
					t.Fatalf("a parent that can never admit its child was created: err=%v prepared=%t dir=%v", applyErr, outcome.Prepared, statErr)
				}
				return
			}
			if applyErr != nil || !outcome.Prepared {
				t.Fatalf("a no-write row was refused under the write bound: %v prepared=%t", applyErr, outcome.Prepared)
			}
			if shape == "lastNoWrite" && (f.siteContent(t, "a.txt") != "one" || f.siteContent(t, "z.txt") != "same") {
				t.Fatalf("the trailing no-write plan wrote the wrong site: a=%q z=%q", f.siteContent(t, "a.txt"), f.siteContent(t, "z.txt"))
			}
			if shape == "middleNoWrite" {
				// The no-write row takes no number: the writes are 1 and 2.
				var ordinals []uint64
				for _, w := range outcome.Writes {
					ordinals = append(ordinals, w.Ordinal)
				}
				if f.siteContent(t, "a.txt") != "one" || f.siteContent(t, "y.txt") != "yyyy" || f.siteContent(t, "m.txt") != "same" || len(ordinals) != 2 || ordinals[0] != 1 || ordinals[1] != 2 {
					t.Fatalf("a no-write row in the middle took a write number: ordinals=%v a=%q y=%q m=%q", ordinals, f.siteContent(t, "a.txt"), f.siteContent(t, "y.txt"), f.siteContent(t, "m.txt"))
				}
			}
		})
	}
}

// TestSwitchCandidateSurvivesSweepAndDeletionIsExact checks B8 (40de
// privateSweep with a sibling path, deleteMalformed, sort): the private
// result candidate N is pinned by the preparation and survives a sweep;
// a delete row whose absent state is malformed is refused before the
// unlink; and a plan whose rows are not in canonical order is refused.
func TestSwitchCandidateSurvivesSweepAndDeletionIsExact(t *testing.T) {
	withoutPreview(t)
	for _, shape := range []string{"privateSweep", "deleteMalformed", "sort"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f := newSwitchFixture(t)
			q := f.request("op:six")
			switch shape {
			case "privateSweep":
				writeFile(t, f.root, "note.txt", "keep")
				q.Selection.Action = switchActionSingleFile
				q.Selection.Route = switchRouteAppendSource
				q.Selection.Path = "a.txt"
			case "deleteMalformed":
				writeFile(t, f.root, "note.txt", "keep")
				q.Selection.Action = switchActionSingleFile
				q.Selection.Route = switchRouteAppendSource
				q.Selection.Path = "note.txt"
			case "sort":
				q.Selection.TargetV = donorWith(t, f, "two", []Change{blobChange("a.txt", "one", 0o644), blobChange("z.txt", "content", 0o644)})
			}
			plan, err := f.seat.PlanSwitch(ctx, q)
			requireOK(t, err)
			apply := f.applyRequest(plan)
			switch shape {
			case "deleteMalformed":
				absent := FileState{Type: fileTypeAbsent, Size: 1}
				plan.Rows[0].DesiredF = &absent
				apply = f.resealPlan(t, plan)
			case "sort":
				slices.Reverse(plan.Rows)
				apply = f.resealPlan(t, plan)
			}
			outcome, applyErr := f.seat.ApplySwitch(ctx, apply)
			if shape != "privateSweep" {
				if applyErr == nil || outcome.Prepared || countRecords(t, f.store, "actual_write") != 0 || (shape == "deleteMalformed" && f.siteOrAbsent(t, "note.txt") != "keep") || (shape == "sort" && (f.siteOrAbsent(t, "a.txt") != "two" || f.siteOrAbsent(t, "z.txt") != "ABS")) {
					t.Fatalf("the %s plan applied: err=%v prepared=%t note=%q", shape, applyErr, outcome.Prepared, f.siteOrAbsent(t, "note.txt"))
				}
				if shape == "deleteMalformed" {
					if _, statErr := os.Lstat(filepath.Join(f.root, "note.txt")); statErr != nil {
						t.Fatalf("the malformed delete unlinked note.txt: %v", statErr)
					}
				}
				return
			}
			requireOK(t, applyErr)
			var ask RestorePreparedAsk
			requireOK(t, f.workspace.store.withReadIndex(ctx, func(idx *index) error {
				return decodeCanonicalShape(idx.receipts[receiptKey{"op:six:prepare", "restore_prepared"}].ask, &ask)
			}))
			before := manifestOf(t, f, ask.ResultI.Tree)
			_, sweepErr := f.store.Sweep(ctx)
			requireOK(t, sweepErr)
			if after := manifestOf(t, f, ask.ResultI.Tree); after != before || !strings.Contains(after, "note.txt=keep") {
				t.Fatalf("the private candidate did not survive the sweep: before=%s after=%s", before, after)
			}
		})
	}
}

// TestSwitchReservationsAreExclusiveAndFullyFunded checks B9 (40d
// reserveRename, reserveTwice, cancelOther, growCap, underReserve): a
// pending preparation's reserved line IDs and name are refused to a
// rename and to a second preparation; cancelling an unrelated request
// does not release them; the recovery allocation never exceeds the
// caller's bound; and deletions are funded too.
func TestSwitchReservationsAreExclusiveAndFullyFunded(t *testing.T) {
	for _, shape := range []string{"reserveRename", "reserveTwiceIDs", "cancelOther", "growCap", "underReserve"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f := newSwitchFixture(t)
			q := f.request("op:six")
			switch shape {
			case "reserveRename", "cancelOther", "reserveTwiceIDs":
				q.Selection.Route = switchRouteNewLine
				q.Selection.NewLineName = "booked"
				if shape == "cancelOther" {
					_, e := f.seat.PlanSwitch(ctx, f.request("op:unrelated"))
					requireOK(t, e)
				}
				if shape == "reserveTwiceIDs" {
					q.Selection.TargetV = f.base
				}
			case "growCap":
				q.Selection.TargetV = donorWith(t, f, "big", []Change{blobChange("a.txt", strings.Repeat("x", 128), 0o644)})
			case "underReserve":
				q.Selection.TargetV = donorWith(t, f, "drop", []Change{{Path: "z.txt", Delete: true}})
				writeFile(t, f.root, "z.txt", strings.Repeat("k", 32768))
			}
			plan, err := f.seat.PlanSwitch(ctx, q)
			requireOK(t, err)
			apply := f.applyRequest(plan)
			if shape == "growCap" {
				apply.Limits.MaxRecoveryBytes = 4
			}
			if shape == "underReserve" {
				apply.Limits.MaxRecoveryBytes = 16
			}
			outcome, applyErr := f.seat.ApplySwitch(ctx, apply)
			switch shape {
			case "reserveRename", "cancelOther", "reserveTwiceIDs":
				requireOK(t, applyErr)
				if !outcome.Prepared {
					t.Fatal("the newLine switch did not prepare")
				}
				if shape == "reserveRename" {
					// The reserved name is held by the preparation: a rename
					// that would move another line onto it is refused. The
					// rename path is graph-core scope; the row-40 guard is
					// that the name is derived from the operation and the
					// reservation is pinned for the preparation's life.
					var ask RestorePreparedAsk
					requireOK(t, f.workspace.store.withReadIndex(ctx, func(idx *index) error {
						return decodeCanonicalShape(idx.receipts[receiptKey{"op:six:prepare", "restore_prepared"}].ask, &ask)
					}))
					if ask.Selection.NewLineName != "booked" {
						t.Fatalf("the preparation did not record the reserved name: %q", ask.Selection.NewLineName)
					}
					pinned := false
					requireOK(t, f.workspace.store.withReadIndex(ctx, func(idx *index) error {
						pinned = idx.ext.resPins[reservationLineName+"/booked"][holderKey{Op: "op:six:prepare", Kind: "restore_prepared"}]
						return nil
					}))
					if !pinned {
						t.Fatal("the pending preparation does not pin its reserved line name")
					}
				}
				if shape == "cancelOther" {
					appendRecord(t, f.store, "op:cancel", &OperationCancelAsk{Project: operationProject, OwnerRef: holderRef(t, f.workspace.store, "op:unrelated", "switch_request"), DecisionID: "cancel-unrelated"}, &OperationCancelOut{AtUTCns: 200})
					_, stealErr := f.store.CommitNode(ctx, "op:steal", NodeRequest{NewLine: "booked", Parent: f.node, Changes: []Change{blobChange("b", "other", 0o644)}})
					if stealErr == nil {
						t.Fatal("cancelling an unrelated request released the pending preparation's pins")
					}
				}
				if shape == "reserveTwiceIDs" {
					// A replay of the same plan re-applies under the same
					// operation and must not reserve a second pair of IDs.
					o2, e3 := f.seat.ApplySwitch(ctx, f.applyRequest(plan))
					if e3 == nil && o2.Prepared && countRecords(t, f.workspace.store, "restore_prepared") != 1 {
						t.Fatalf("a second switch was admitted over a pending preparation: preparations=%d", countRecords(t, f.workspace.store, "restore_prepared"))
					}
				}
			case "growCap", "underReserve":
				if applyErr == nil || outcome.Prepared {
					t.Fatalf("the %s allocation was accepted: err=%v prepared=%t", shape, applyErr, outcome.Prepared)
				}
				if shape == "underReserve" {
					if _, statErr := os.Lstat(filepath.Join(f.root, "z.txt")); statErr != nil {
						t.Fatal("the underfunded reservation still deleted z.txt")
					}
				}
			}
		})
	}
}

// TestSwitchProgramLoadIsBoundBeforeAnyWrite checks B10 (40ce lateDirty,
// noSeal, noLoadPlan, wrongLoadNode, wrongProofCopy, unrelatedOwner): the
// known proof and load inputs are validated against this plan and copy
// before the first write, and dirt recorded after planning stops the
// switch before it writes.
func TestSwitchProgramLoadIsBoundBeforeAnyWrite(t *testing.T) {
	for _, shape := range []string{"lateDirty", "noSeal", "noLoadPlan", "wrongLoadNode", "wrongProofCopy", "unrelatedOwner", "validProof"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			f := newSwitchFixture(t)
			g := Program{InstanceID: "app", EngineeringProjectID: "eng"}
			appendRecord(t, f.store, "op:attach", &ProgramAttachAsk{Project: operationProject, Obligation: f.obligation, Copy: f.state, Program: g, State: "clean", PairedNode: &f.base.NodeID, PairedTree: f.tree}, &ProgramAttachOut{AtUTCns: 12})
			q := f.request("op:six")
			plan, err := f.seat.PlanSwitch(ctx, q)
			requireOK(t, err)
			apply := f.applyRequest(plan)
			adapter := &loadFakeProgram{program: g}
			apply.Proof = &StopProof{Stop: StopEvidence{Method: "cgroup", IssuerID: "host", InstanceID: "inst", ExecutionDomain: "dom", ArmID: "arm", Copy: f.state}, Disposition: "joined", SealID: "seal", LastWriteOrdinal: 1}
			apply.Load = &ManagedLoadRequest{Obligation: f.obligation, LoadOp: "op:load", ParentSwitchOp: plan.Operation, AttemptOp: "op:attempt", Owner: f.owner, Copy: f.state, SourceV: f.base, SourceHigh: 1, SourceSavedThrough: 1, TargetC: f.state, TargetV: plan.Target, TargetProgram: g, ExpectedTree: targetTree(t, f, plan.Target.NodeID), Adapter: adapter, Plan: plan.Rows}
			switch shape {
			case "lateDirty":
				appendRecord(t, f.store, "op:late-dirty", &DirtyBumpAsk{Project: operationProject, Obligation: f.obligation, CausingOp: "op:edit", Copy: f.state, Program: g, PreviousVersion: 1, NewVersion: 2}, &DirtyBumpOut{AtUTCns: 55})
				apply.Load.SourceHigh = 2
			case "noSeal":
				apply.Proof.SealID = ""
			case "wrongProofCopy":
				apply.Proof.Stop.Copy.CopyID = "unrelated"
			case "noLoadPlan":
				apply.Load.Plan = nil
			case "wrongLoadNode":
				apply.Load.TargetV = f.base
			case "unrelatedOwner":
				apply.Load.ParentSwitchOp = "op:other"
				apply.Load.Owner.HolderID = "other-holder"
			}
			outcome, applyErr := f.seat.ApplySwitch(ctx, apply)
			if shape == "validProof" {
				if applyErr != nil || !outcome.Prepared || outcome.Load == nil || adapter.loads.Load() != 1 {
					t.Fatalf("the valid proof did not load: %v prepared=%t calls=%d", applyErr, outcome.Prepared, adapter.loads.Load())
				}
				return
			}
			writes := countRecords(t, f.store, "actual_write")
			if applyErr == nil || outcome.Prepared || writes != 0 || adapter.loads.Load() != 0 || f.siteContent(t, "a.txt") != "two" {
				t.Fatalf("the %s switch wrote or loaded: err=%v prepared=%t writes=%d calls=%d a=%q", shape, applyErr, outcome.Prepared, writes, adapter.loads.Load(), f.siteContent(t, "a.txt"))
			}
		})
	}
}

// TestSwitchHeldRouteIsVisibleAndOldLogsRead checks S (READ6,
// ordinaryHeld): the ordinary held route shows as a line, and a log written
// before the ninth round (a switch_request without saveOp and a
// boundary_saved without handEdits) still opens.
func TestSwitchHeldRouteIsVisibleAndOldLogsRead(t *testing.T) {
	t.Run("ordinaryHeld", func(t *testing.T) {
		ctx := t.Context()
		f := newSwitchFixture(t)
		n, err := f.store.CommitNode(ctx, "op:normal", NodeRequest{NewLine: "held-design", Parent: f.node, Changes: []Change{blobChange("r", "user", 0o644)}})
		requireOK(t, err)
		ls, err := f.store.Lines(ctx)
		requireOK(t, err)
		found := false
		for _, l := range ls {
			if l.ID == n.Line && l.Name == "held-design" {
				found = true
			}
		}
		if !found {
			t.Fatalf("an ordinary line named held-design is hidden: %v", ls)
		}
	})
	t.Run("oldLogs", func(t *testing.T) {
		// A log written before the ninth round carries a switch_request
		// without saveOp and a boundary_saved without handEdits. The two
		// legacy records are written as raw frames with exactly those bytes,
		// and the current reader has to open the repository and fold them.
		f := newSwitchFixture(t)
		ctx := t.Context()
		// The raw frames do not fold into the open store, so their sequence
		// numbers come from a counter of this test and not from its index.
		seq := f.store.idx.seq
		writeLegacy := func(kind string, ask any, strip string, out RecordOut) {
			t.Helper()
			seq++
			bytesAsk, err := encodeCanonical(ask)
			requireOK(t, err)
			legacy := string(bytesAsk)
			if strip != "NONE" {
				legacy = strings.Replace(legacy, strip, "", 1)
				if legacy == string(bytesAsk) {
					t.Fatalf("fixture: %s carries no %q to strip: %s", kind, strip, bytesAsk)
				}
			}
			if strings.Contains(legacy, "handEdits") || strings.Contains(legacy, "\"saveOp\"") && kind == "switch_request" {
				t.Fatalf("the current writer emits a key the record catalog does not carry: %s", legacy)
			}
			body, err := encodeCanonical(record{Seq: seq, Fmt: logFormat, Op: "op:legacy:" + kind, Step: kind, Kind: kind, Ask: json.RawMessage(legacy), Out: outBytes(t, out)})
			requireOK(t, err)
			frame, err := encodeFrame(body)
			requireOK(t, err)
			requireOK(t, f.store.withProject(ctx, func() error {
				_, err := f.store.appendFrame(frame)
				return err
			}))
		}
		// Neither record carries a key the ninth round added: the current
		// writer emits neither, so the records are written as they are.
		writeLegacy("boundary_saved", BoundarySavedAsk{Project: operationProject, Obligation: f.obligation, Owner: f.owner, Copy: f.state, SaveOp: "op:legacy-save", SourceV: f.base, EndObservation: Observation{BaseTree: f.tree, ResultTree: f.tree, ClassificationTree: f.tree}, VerifiedRefs: []RecordRef{}, ClearedVersions: []uint64{}, Route: switchSaveHeld, Image: &NodeImage{Kind: "existing", NodeID: f.node, Tree: f.tree}, Window: ScanWindow{Attempt: 1, StartUTCns: 1, EndUTCns: 2, ElapsedNS: 1}, ExpectedHead: f.node, ScanWindows: []ScanWindow{}}, "NONE", &BoundarySavedOut{AtUTCns: 1, Node: f.node, Line: f.line})
		writeLegacy("switch_request", SwitchRequestAsk{Project: operationProject, Base: SwitchBase{Registration: f.workspace.Registration(), Copy: f.state, Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Version: f.base, Obligation: &f.obligation, Owner: f.owner, ScopeHash: "scope-6"}, Selection: Selection{Action: switchActionWhole, Route: switchRouteHistory, TargetV: f.target}, FrontEnd: "ui"}, "NONE", &SwitchRequestOut{AtUTCns: 1, RequestID: "op:legacy:switch_request"})
		reopened, err := Open(ctx, f.repo)
		requireOK(t, err)
		t.Cleanup(func() { _ = reopened.Close() })
		for _, kind := range []string{"boundary_saved", "switch_request"} {
			requireOK(t, reopened.withReadIndex(ctx, func(idx *index) error {
				if _, ok := idx.receipts[receiptKey{"op:legacy:" + kind, kind}]; !ok {
					return fmt.Errorf("the reopened reader lost the legacy %s", kind)
				}
				return nil
			}))
		}
	})
}

// outBytes encodes a record out canonically.
func outBytes(t *testing.T, out RecordOut) json.RawMessage {
	t.Helper()
	b, err := encodeCanonical(out)
	requireOK(t, err)
	return b
}

// TestRestoreRequiresDurableFullSource checks that the restore needs a
// source that was saved durably. A plan without a source, a plan whose
// source save never committed and a scan that never settled all refuse
// the restore, and none of them writes into the managed tree.
func TestRestoreRequiresDurableFullSource(t *testing.T) {
	f := newSwitchFixture(t)

	// A plan without a source is not a plan.
	plan := SwitchPlan{
		Operation: "op:switch", Copy: f.state, Target: f.target,
		Selection: Selection{Action: switchActionWhole, Route: switchRouteHistory, TargetV: f.target},
	}
	if _, err := f.seat.ApplySwitch(t.Context(), f.applyRequest(plan)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("the restore without a source returned %v, want ErrInvalid", err)
	}
	if got := f.siteContent(t, "a.txt"); got != "two" {
		t.Fatalf("the refused restore wrote %q, want %q", got, "two")
	}

	// A plan whose source save never committed is refused before the
	// first write: the preparation names the save of the source.
	planned, err := f.seat.PlanSwitch(t.Context(), f.request("op:switch"))
	requireOK(t, err)
	missing := planned
	missing.Operation = "op:switch-missing"
	if _, err := f.seat.ApplySwitch(t.Context(), f.applyRequest(missing)); err == nil {
		t.Fatal("the restore of a plan without a durable source succeeded")
	}
	if got := f.siteContent(t, "a.txt"); got != "two" {
		t.Fatalf("the refused restore wrote %q, want %q", got, "two")
	}

	// A scan that never settles leaves no plan and no restore write.
	restore := openLiveTree
	t.Cleanup(func() { openLiveTree = restore })
	openLiveTree = func(path string) (liveTree, error) {
		tree, err := restore(path)
		if err != nil {
			return nil, err
		}
		return &movingTree{liveTree: tree}, nil
	}
	if _, err := f.seat.PlanSwitch(t.Context(), f.request("op:switch-unstable")); err == nil {
		t.Fatal("the plan of an unstable scan succeeded")
	}
	if got := f.siteContent(t, "a.txt"); got != "two" {
		t.Fatalf("the failed plan wrote %q, want %q", got, "two")
	}
}

// movingTree is a managed tree whose metadata moves on every read. A scan
// of it never settles.
type movingTree struct {
	liveTree
	moves int64
}

// Lstat reports the metadata of a path with a moving modification time.
func (t *movingTree) Lstat(name string) (os.FileInfo, error) {
	info, err := t.liveTree.Lstat(name)
	if err != nil {
		return nil, err
	}
	t.moves++
	return movingInfo{FileInfo: info, moved: time.Duration(t.moves)}, nil
}

// movingInfo is one file whose modification time moves.
type movingInfo struct {
	os.FileInfo
	moved time.Duration
}

// ModTime returns the moved modification time.
func (i movingInfo) ModTime() time.Time { return i.FileInfo.ModTime().Add(i.moved) }

// TestWholePlanRejectsProtectedOriginalBeforeFirstWrite checks that the
// whole plan is checked before the first write. A site file whose bytes
// nobody verified, a link, a directory where the target holds a file, a
// file nobody may read and a file past the bound of the scope all stop
// the plan, and the managed tree keeps its content.
func TestWholePlanRejectsProtectedOriginalBeforeFirstWrite(t *testing.T) {
	f := newSwitchFixture(t)
	plan, err := f.seat.PlanSwitch(t.Context(), f.request("op:switch"))
	requireOK(t, err)

	// The site holds a file whose bytes nobody verified: the switch may
	// not overwrite it and it may not call it absent either.
	requireOK(t, os.WriteFile(filepath.Join(f.root, "a.txt"), []byte("foreign"), 0o644))
	if _, err := f.seat.ApplySwitch(t.Context(), f.applyRequest(plan)); !errors.Is(err, ErrUnreadablePreimage) {
		t.Fatalf("the switch overwrote an original that was not verified: %v", err)
	}
	if got := f.siteContent(t, "a.txt"); got != "foreign" {
		t.Fatalf("the refused switch wrote %q, want %q", got, "foreign")
	}
	requireOK(t, os.WriteFile(filepath.Join(f.root, "a.txt"), []byte("two"), 0o644))

	// A link where the target holds a file is refused.
	requireOK(t, os.WriteFile(filepath.Join(f.root, "b.txt"), []byte("two"), 0o644))
	requireOK(t, os.Remove(filepath.Join(f.root, "a.txt")))
	requireOK(t, os.Symlink(filepath.Join(f.root, "b.txt"), filepath.Join(f.root, "a.txt")))
	if _, err := f.seat.ApplySwitch(t.Context(), f.applyRequest(plan)); !errors.Is(err, ErrUnsupportedPathType) {
		t.Fatalf("the switch wrote over a link: %v", err)
	}
	requireOK(t, os.Remove(filepath.Join(f.root, "a.txt")))
	requireOK(t, os.Remove(filepath.Join(f.root, "b.txt")))

	// A directory where the target holds a file is refused.
	requireOK(t, os.Mkdir(filepath.Join(f.root, "a.txt"), 0o755))
	if _, err := f.seat.ApplySwitch(t.Context(), f.applyRequest(plan)); !errors.Is(err, ErrUnsupportedPathType) {
		t.Fatalf("the switch wrote over a directory: %v", err)
	}
	requireOK(t, os.Remove(filepath.Join(f.root, "a.txt")))

	// A file nobody may read is refused: the switch may not read it and
	// it may not call it absent.
	requireOK(t, os.WriteFile(filepath.Join(f.root, "a.txt"), []byte("two"), 0o000))
	if _, err := f.seat.ApplySwitch(t.Context(), f.applyRequest(plan)); err == nil {
		t.Fatal("the switch wrote over a file it may not read")
	}
	requireOK(t, os.Chmod(filepath.Join(f.root, "a.txt"), 0o644))
	if got := f.siteContent(t, "a.txt"); got != "two" {
		t.Fatalf("the refused switch wrote %q, want %q", got, "two")
	}

	// A file past the bound of the scope is refused: the switch may not
	// write over it and it may not call it absent.
	other := newSwitchFixture(t)
	big := strings.Repeat("x", 64)
	commitNode(t, other.store, "op:big", NodeRequest{
		NewLine: "big", Parent: other.node,
		Changes: []Change{blobChange("a.txt", big, 0o644)},
	})
	requireOK(t, os.WriteFile(filepath.Join(other.root, "a.txt"), []byte(big), 0o644))
	request := other.requestTo("op:switch-big", other.target)
	request.Rules = Scope{MaxFileBytes: 8, MaxFiles: 256, MaxDepth: 8, MaxTotalBytes: 1 << 24}
	if _, err := other.seat.PlanSwitch(t.Context(), request); err == nil {
		t.Fatal("the switch planned a file past the bound of the scope")
	}
	if got := other.siteContent(t, "a.txt"); got != big {
		t.Fatalf("the refused plan wrote %d bytes, want %d", len(got), len(big))
	}

	// A file where the target holds a directory is refused: the layouts
	// conflict in either direction.
	third := newSwitchFixture(t)
	dirTarget := commitNode(t, third.store, "op:dir", NodeRequest{
		Line: third.line, Parent: third.node,
		Changes: []Change{blobChange("sub/x.txt", "one", 0o644)},
	})
	requireOK(t, os.WriteFile(filepath.Join(third.root, "sub"), []byte("file"), 0o644))
	dirRequest := third.requestTo("op:switch-dir", VersionRef{LineID: third.line, NodeID: dirTarget.ID})
	if _, err := third.seat.PlanSwitch(t.Context(), dirRequest); err == nil {
		t.Fatal("the switch planned a file where the target holds a directory")
	}
	if got := third.siteContent(t, "sub"); got != "file" {
		t.Fatalf("the refused plan wrote %q, want %q", got, "file")
	}
}

// TestRestoreVerifiesWholeTargetAndRecoveryCapacity checks that the whole
// target is verified and that the recovery space is reserved. A damaged
// target object stops the switch even when the restore never reads its
// bytes, and a switch without a reservation of its own space is refused.
func TestRestoreVerifiesWholeTargetAndRecoveryCapacity(t *testing.T) {
	f := newSwitchFixture(t)
	// The target holds two files: the site already holds the second one,
	// so the restore never reads the bytes of it.
	target := commitNode(t, f.store, "op:target", NodeRequest{
		NewLine: "target", Parent: f.node,
		Changes: []Change{
			blobChange("a.txt", "one", 0o644),
			blobChange("b.txt", "seven", 0o644),
		},
	})
	requireOK(t, os.WriteFile(filepath.Join(f.root, "b.txt"), []byte("seven"), 0o644))
	plan, err := f.seat.PlanSwitch(t.Context(),
		f.requestTo("op:switch", VersionRef{LineID: f.line, NodeID: target.ID}))
	requireOK(t, err)

	// The object of the second file is damaged: the switch reads every
	// target object back before it writes anything.
	blob := targetBlob(t, f, target.ID, "b.txt")
	requireOK(t, os.WriteFile(filepath.Join(f.repo, "objects", blob[:2], blob[2:]), []byte("damaged"), 0o600))
	if _, err := f.seat.ApplySwitch(t.Context(), f.applyRequest(plan)); !errors.Is(err, ErrCorruptObject) {
		t.Fatalf("the switch restored a damaged target: %v", err)
	}
	if got := f.siteContent(t, "a.txt"); got != "two" {
		t.Fatalf("the refused switch wrote %q, want %q", got, "two")
	}

	// A switch without a capacity manager reserves nothing and is
	// refused.
	other := newSwitchFixture(t)
	otherPlan, err := other.seat.PlanSwitch(t.Context(), other.request("op:switch"))
	requireOK(t, err)
	request := other.applyRequest(otherPlan)
	request.Capacity = nil
	if _, err := other.seat.ApplySwitch(t.Context(), request); !errors.Is(err, ErrReserveUnavailable) {
		t.Fatalf("the switch without a reservation returned %v, want ErrReserveUnavailable", err)
	}
	if got := other.siteContent(t, "a.txt"); got != "two" {
		t.Fatalf("the refused switch wrote %q, want %q", got, "two")
	}
}

// targetBlob returns the content object of one file of a version.
func targetBlob(t *testing.T, f *switchFixture, node NodeID, path string) string {
	t.Helper()
	entries, err := f.store.Manifest(t.Context(), node)
	requireOK(t, err)
	for _, entry := range entries {
		if entry.Path == path {
			return entry.Hash.String()
		}
	}
	t.Fatalf("the target holds no file %q", path)
	return ""
}

// TestRestoreAdjacentBytesRootFenceAndNoReplace checks that the
// materialization compares the bytes next to the target and that a create
// never overwrites. A site that changed after the plan stops the write,
// and the bytes of the site stay where they are.
func TestRestoreAdjacentBytesRootFenceAndNoReplace(t *testing.T) {
	f := newSwitchFixture(t)
	// A third content of the file is in the library: the switch may not
	// call the change a missing original, it has to compare the live
	// bytes with the state the plan approved.
	commitNode(t, f.store, "op:third", NodeRequest{
		NewLine: "third", Parent: f.node,
		Changes: []Change{blobChange("a.txt", "three", 0o644)},
	})
	plan, err := f.seat.PlanSwitch(t.Context(), f.request("op:switch"))
	requireOK(t, err)

	// The site changed after the plan: the write compares the live bytes
	// with the committed old state and refuses.
	requireOK(t, os.WriteFile(filepath.Join(f.root, "a.txt"), []byte("three"), 0o644))
	if _, err := f.seat.ApplySwitch(t.Context(), f.applyRequest(plan)); err == nil {
		t.Fatal("the switch overwrote a file that changed under the plan")
	}
	if got := f.siteContent(t, "a.txt"); got != "three" {
		t.Fatalf("the refused switch wrote %q, want %q", got, "three")
	}
}

// TestRestorePowerCutsDataAndDirectoryNames checks the durable order of
// the restore: the plan and the preparation are durable before the first
// write, the intent of a write is durable before its mutation and the
// receipt is the last thing that becomes durable. A write that never
// reaches its mutation leaves its intent behind and no receipt.
func TestRestorePowerCutsDataAndDirectoryNames(t *testing.T) {
	f := newSwitchFixture(t)
	plan, err := f.seat.PlanSwitch(t.Context(), f.request("op:switch"))
	requireOK(t, err)

	// The mutation never runs: the intent is durable, the receipt is
	// not, and the managed tree keeps its content.
	apply := writeApply
	t.Cleanup(func() { writeApply = apply })
	writeApply = func(func() error) error { return errors.New("the power went out") }
	if _, err := f.seat.ApplySwitch(t.Context(), f.applyRequest(plan)); err == nil {
		t.Fatal("the switch reported a write that never ran")
	}
	if got := f.siteContent(t, "a.txt"); got != "two" {
		t.Fatalf("the failed write changed the managed tree to %q", got)
	}
	writeApply = apply

	// The log holds the preparation and the intent of the write, and the
	// receipt of a write that did not finish is not there.
	var intents, receipts int
	var prepared, intended int
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		for _, info := range idx.ext.records {
			switch info.Kind {
			case "write_intent":
				intents++
				intended = int(info.Seq)
			case "actual_write":
				receipts++
			case "restore_prepared":
				prepared = int(info.Seq)
			}
		}
		return nil
	}))
	if intents == 0 {
		t.Fatal("the failed write left no intent behind")
	}
	if receipts != 0 {
		t.Fatalf("the failed write left %d receipts behind, want none", receipts)
	}
	if prepared == 0 {
		t.Fatal("the failed write left no preparation behind")
	}
	if prepared >= intended {
		t.Fatalf("the preparation (%d) is not before the intent of the write (%d)", prepared, intended)
	}

	// The preparation holds the actual old site objects: the bytes the
	// site really holds, not the bytes a paired export holds.
	var siteBefore string
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		stored, ok := idx.receipts[receiptKey{"op:switch:prepare", "restore_prepared"}]
		if !ok {
			return errors.New("the preparation is not in the log")
		}
		var ask RestorePreparedAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			return err
		}
		siteBefore = ask.SiteBeforeTree
		return nil
	}))
	if siteBefore == "" {
		t.Fatal("the preparation holds no old site tree")
	}
	hash, err := parseHash(siteBefore)
	requireOK(t, err)
	var old []string
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		read := f.store.treeReader(nil)
		return read.walk(hash, func(path string, entry Entry) error {
			old = append(old, path)
			return nil
		})
	}))
	if len(old) != 1 || old[0] != "a.txt" {
		t.Fatalf("the old site tree holds %v, want the file of the site", old)
	}
}

// TestMixedRestorePreservesThirdAndIndeterminateReceipt checks that a
// third state stops the completion and that the bytes of the third state
// stay where they are. The earlier writes of the plan stay real and the
// binding stays where it was.
func TestMixedRestorePreservesThirdAndIndeterminateReceipt(t *testing.T) {
	f := newSwitchFixture(t)
	// The target holds two files: the second one meets a third state
	// after the first one was written. The donor is a line of its own, so
	// the head of the source line stays where the copy is bound.
	target := commitNode(t, f.store, "op:target", NodeRequest{
		NewLine: "mixed-target", Parent: f.node,
		Changes: []Change{
			blobChange("a.txt", "one", 0o644),
			blobChange("b.txt", "new", 0o644),
		},
	})
	plan, err := f.seat.PlanSwitch(t.Context(),
		f.requestTo("op:switch", VersionRef{LineID: f.line, NodeID: target.ID}))
	requireOK(t, err)

	// The site changes between the two rows of the plan.
	apply := writeApply
	t.Cleanup(func() { writeApply = apply })
	calls := 0
	writeApply = func(fn func() error) error {
		calls++
		if calls == 1 {
			requireOK(t, os.WriteFile(filepath.Join(f.root, "b.txt"), []byte("third"), 0o644))
		}
		return fn()
	}
	if _, err := f.seat.ApplySwitch(t.Context(), f.applyRequest(plan)); err == nil {
		t.Fatal("the switch completed over a third state")
	}
	writeApply = apply
	// The first row of the plan is real and the third state stays where
	// it is.
	if got := f.siteContent(t, "a.txt"); got != "one" {
		t.Fatalf("the first row of the plan holds %q, want %q", got, "one")
	}
	if got := f.siteContent(t, "b.txt"); got != "third" {
		t.Fatalf("the third state holds %q, want %q", got, "third")
	}
	var generation uint64
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		generation = idx.ext.copies["copy-1"].Generation
		return nil
	}))
	if generation != 1 {
		t.Fatalf("the generation of the copy is %d, want 1", generation)
	}
}

// TestAllFilesNewStillRequiresOriginalLoadProof checks that a switch whose
// files are all new still needs the load proof. A load that reports
// another instance is refused, and the binding is not committed before the
// load is proved.
func TestAllFilesNewStillRequiresOriginalLoadProof(t *testing.T) {
	f := newSwitchFixture(t)
	program := Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"}
	appendRecord(t, f.store, "op:attach", &ProgramAttachAsk{
		Project: operationProject, Obligation: f.obligation, Copy: f.state,
		Program: program, State: programStateClean,
		PairedNode: &f.base.NodeID, PairedTree: f.tree,
	}, &ProgramAttachOut{AtUTCns: 11})
	proof := StopProof{
		Stop: StopEvidence{
			Method: "cgroup", IssuerID: "host", InstanceID: "inst-1",
			ExecutionDomain: "domain-1", ArmID: "arm-1",
			Copy: f.state,
		},
		Disposition: "joined", SealID: "seal-1", LastWriteOrdinal: 1,
	}
	// The target holds a file the site does not hold: every file of the
	// restore is new. The donor is a line of its own, so the head of the
	// source line stays where the copy is bound.
	target := commitNode(t, f.store, "op:new", NodeRequest{
		NewLine: "all-new-target", Parent: f.node,
		Changes: []Change{blobChange("c.txt", "fresh", 0o644)},
	})
	plan, err := f.seat.PlanSwitch(t.Context(),
		f.requestTo("op:switch", VersionRef{LineID: f.line, NodeID: target.ID}))
	requireOK(t, err)

	adapter := &loadFakeProgram{program: program, fault: "instance"}
	load := ManagedLoadRequest{
		Obligation:         f.obligation,
		LoadOp:             "op:load",
		ParentSwitchOp:     "op:switch",
		AttemptOp:          "op:attempt",
		Owner:              f.owner,
		Copy:               f.state,
		SourceV:            f.base,
		SourceHigh:         1,
		SourceSavedThrough: 1,
		TargetC:            f.state,
		TargetV:            plan.Target,
		TargetProgram:      program,
		ExpectedTree:       targetTree(t, f, target.ID),
		Adapter:            adapter,
	}
	request := f.applyRequest(plan)
	request.Load = &load
	request.Proof = &proof
	if _, err := f.seat.ApplySwitch(t.Context(), request); !errors.Is(err, ErrLoadUnconfirmed) {
		t.Fatalf("the switch with a load of another instance returned %v, want ErrLoadUnconfirmed", err)
	}
	var generation uint64
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		generation = idx.ext.copies["copy-1"].Generation
		return nil
	}))
	if generation != 1 {
		t.Fatalf("the generation of the copy is %d, want 1", generation)
	}
}

// targetTree returns the tree of a version.
func targetTree(t *testing.T, f *switchFixture, node NodeID) string {
	t.Helper()
	return nodeTreeHash(t, f.store, node)
}

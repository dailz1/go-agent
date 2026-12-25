package fileversion

import (
	"slices"
	"testing"
)

// The composite operations carry the effects of more than one contract in
// one frame. Each test below encodes such a record, folds it and reopens the
// repository to see that the whole effect survived.

// TestCompositeAppliedCarriesProgramTransfers checks the capture contract
// and the program contract in one frame.
func TestCompositeAppliedCarriesProgramTransfers(t *testing.T) {
	f := newOperationFixture(t)
	f.prepareNew(t, "op:prepare")
	appendRecord(t, f.store, "op:stopped", &StoppedAsk{
		Project: operationProject, OwnerOp: "op:prepare", Copy: f.copyState(),
		Proof: StopProof{
			Stop: StopEvidence{
				Method: "cgroup", IssuerID: "host", InstanceID: "inst-1", ExecutionDomain: "domain-1",
				ArmID: "arm-1", OperationID: "op:prepare", Copy: f.copyState(),
			},
			Disposition: "joined", SealID: "seal-1", LastWriteOrdinal: 1,
		},
	}, &StoppedOut{AtUTCns: 20})
	appendRecord(t, f.store, "op:applied", &AppliedAsk{
		Project: operationProject, Obligation: f.obligation, CaptureOp: "op:prepare", Copy: f.copyState(),
		Head: f.second.ID, PreImage: f.second.ID + 1,
		ToolImage: NodeImage{Kind: "new", NodeID: f.second.ID + 2, Tree: f.treeSecond},
		K:         f.second.ID + 2,
		Observed: Observation{
			BaseTree: f.treeFirst, ResultTree: f.treeSecond, ClassificationTree: f.treeFirst,
			Window: ScanWindow{Attempt: 2, StartUTCns: 20, EndUTCns: 21, ElapsedNS: 1},
		},
		ToolFactsTree:    f.treeSecond,
		PostWindow:       ScanWindow{Attempt: 2, StartUTCns: 20, EndUTCns: 21, ElapsedNS: 1},
		ExecutionOutcome: "completed",
		Route:            "normal",
		VisibleImage:     NodeImage{Kind: "existing", NodeID: f.second.ID + 2, Tree: f.treeSecond},
		BindingEffect: &BindEffect{
			Reason: "apply", CopyID: f.copyID,
			NewR:          Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"},
			NewGeneration: 1,
			NewV:          VersionRef{LineID: f.second.Line, NodeID: f.second.ID + 2},
			Thread:        f.thread(),
			ExpectedAfter: Expectation{CopyID: f.copyID, ExpectedLine: f.second.Line, ExpectedGeneration: 1, AnchorNode: f.second.ID + 2},
		},
		Transfers: []Transfer{{
			Program:              Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
			OldC:                 f.copyState(),
			NewC:                 CopyState{CopyID: f.copyID, RegistrationID: "reg-1", Generation: 2},
			Obligation:           f.obligation,
			OldSavedThrough:      1,
			High:                 2,
			OutstandingVersions:  []uint64{2},
			OldSaveOps:           []OperationID{"op:save"},
			NewSaveOps:           []OperationID{"op:save-2"},
			RevokedCredentialIDs: []string{"cred-1"},
		}},
	}, &AppliedOut{AtUTCns: 21, NewNodes: []NodeID{f.second.ID + 1, f.second.ID + 2}, Node: f.second.ID + 2, Line: f.second.Line, Generation: 1})

	reopened := reopen(t, f)
	requireOK(t, reopened.withReadIndex(t.Context(), func(idx *index) error {
		copyState := idx.ext.copies[f.copyID]
		if copyState.Generation != 1 || copyState.Node != f.second.ID+2 {
			t.Fatalf("the copy is at generation %d and node %v", copyState.Generation, copyState.Node)
		}
		if len(idx.ext.transfers) != 1 || len(idx.ext.transfers[0].OutstandingVersions) != 1 ||
			idx.ext.transfers[0].OutstandingVersions[0] != 2 {
			t.Fatalf("the folded transfers are %v", idx.ext.transfers)
		}
		return nil
	}))
	if slices.Contains(pendingHolderKinds(t, reopened), "prepared") {
		t.Fatal("the preparation is still held after the applied record")
	}
}

// TestCompositeSwitchCommitInstallsBindingAndOutbox checks the switch
// contract, the binding contract and the notification in one frame: the
// commit of a UI switch moves the copy, grows the generation and queues the
// notice whose pin outlives the frame.
func TestCompositeSwitchCommitInstallsBindingAndOutbox(t *testing.T) {
	f := newOperationFixture(t)
	f.switchRequest(t, "op:switch", f.first.ID)
	window := ScanWindow{Attempt: 1, StartUTCns: 10, EndUTCns: 11, ElapsedNS: 1}
	// The plan of the switch is sealed in its part; the preparation names
	// that seal, and the commit proves the writes of the plan from it.
	rows := f.planRows()
	seal, err := SealPlanRows(string(switchPlanOp("op:switch")), rows)
	requireOK(t, err)
	appendRecord(t, f.store, "op:switch:plan", &PlanPartAsk{
		Project: operationProject, OwnerOp: "op:switch", PlanID: string(switchPlanOp("op:switch")),
		Index: 0, Rows: rows,
	}, &PlanPartOut{AtUTCns: 5, Digest: planPartDigest(rows), RowCount: uint64(len(rows))})
	appendRecord(t, f.store, "op:switch:source", &BoundarySavedAsk{
		Project: operationProject, Obligation: f.obligation, Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1},
		Copy: f.copyState(), SaveOp: "op:save", Route: "sourceHead",
		SourceV:      VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
		ExpectedHead: f.second.ID, ScanWindows: []ScanWindow{window}, Window: window,
		Image:      &NodeImage{Kind: "existing", NodeID: f.second.ID, Tree: f.treeSecond},
		RequestRef: refPtr(holderRef(t, f.store, "op:switch", "switch_request")),
	}, &BoundarySavedOut{AtUTCns: 6, Node: f.second.ID, Line: f.second.Line})
	// The switch inspects the node below the head: the copy moves to a
	// node it did not show, and the head of the line stays.
	target := VersionRef{LineID: f.second.Line, NodeID: f.first.ID}
	appendRecord(t, f.store, "op:restore", &RestorePreparedAsk{
		Project:        operationProject,
		SourceRef:      holderRef(t, f.store, "op:switch:source", "boundary_saved"),
		SourceC:        f.copyState(),
		OldG:           1,
		NewG:           2,
		P:              f.second.ID,
		TargetV:        target,
		Selection:      Selection{Action: "whole", TargetV: target, Route: switchRouteHistory},
		SourceScope:    Scope{RuleVersion: 1},
		TargetScope:    Scope{RuleVersion: 1},
		Seal:           seal,
		SiteBeforeTree: f.treeSecond,
		Consent: Consent{
			Principal: "ui", DecisionID: "decision-1", ActorT: f.thread(),
			SourceR: Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"},
			SourceC: f.copyState(), SourceV: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
			SourceTree: f.treeSecond, TargetV: target,
			SelectionDigest: "digest-1", ScopeHash: "scope-1", SealDigest: "digest-1", ExpiresUTCns: 1000,
		},
		ReservationIDs: []string{"res-2"},
	}, &RestorePreparedOut{AtUTCns: 7, PrivateNode: f.second.ID, SpareLine: 902, NewLine: 903})
	notice := &OutboxItem{
		NotificationID: string(ChildOperationID("op:switch", "ui-notice", 0)), OperationID: "op:switch", Thread: f.thread(),
		CopyID: f.copyID, Generation: 2, OldLine: f.second.Line, NewLine: f.second.Line,
		TargetNode: f.first.ID, ChangedCount: 0, TemplateVersion: 1,
	}
	notice.IdempotencyKey = switchNoticeKey(operationProject, f.thread(), notice.NotificationID)
	text, err := renderSwitchNotice(operationProject, 1, notice)
	requireOK(t, err)
	notice.ExactText = text
	registration := Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"}
	shown := VersionRef{LineID: f.second.Line, NodeID: f.second.ID}
	oldGeneration, saveOp := uint64(1), OperationID("op:save")
	appendRecord(t, f.store, "op:switch-commit", &SwitchCommitAsk{
		Project:     operationProject,
		PreparedRef: holderRef(t, f.store, "op:restore", "restore_prepared"),
		EndCheck: EndCheck{
			Direction: "forward", ScopeHash: "scope-1",
			Seal:             seal,
			ObservationTree:  f.treeFirst,
			ReceiptSetDigest: switchReceiptSetDigest(nil), ControlSetDigest: "controls-1",
			Window:             window,
			RootRegistrationID: "reg-1",
		},
		ResultNode: f.first.ID,
		VisibleI:   NodeImage{Kind: "existing", NodeID: f.first.ID, Tree: f.treeFirst, Role: "restoreResult"},
		LineEffect: LineEffect{Kind: switchLineUnchanged},
		Bind: BindPlus{
			Reason: "switch", CopyID: f.copyID,
			OldR: &registration, NewR: registration,
			OldGeneration: &oldGeneration, NewGeneration: 2,
			OldV: &shown, NewV: target,
			Thread:         f.thread(),
			ExpectedBefore: &Expectation{CopyID: f.copyID, ExpectedLine: f.second.Line, ExpectedGeneration: 1, AnchorNode: f.second.ID},
			ExpectedAfter:  Expectation{CopyID: f.copyID, ExpectedLine: f.second.Line, ExpectedGeneration: 2, AnchorNode: f.first.ID},
			DecisionID:     "decision-1", OldAttachment: "lineHead", NewAttachment: "history",
			DutyEffect: &DutyEffect{
				Obligation: f.obligation,
				OldC:       CopyState{CopyID: f.copyID, RegistrationID: "reg-1", Generation: 1},
				NewC:       CopyState{CopyID: f.copyID, RegistrationID: "reg-1", Generation: 2},
				OldSaveOp:  &saveOp,
			},
			Outbox: notice,
		},
	}, &SwitchCommitOut{AtUTCns: 22, Generation: 2, Node: f.first.ID, Line: f.second.Line})

	reopened := reopen(t, f)
	requireOK(t, reopened.withReadIndex(t.Context(), func(idx *index) error {
		copyState := idx.ext.copies[f.copyID]
		if copyState.Generation != 2 || copyState.Node != f.first.ID {
			t.Fatalf("the copy is at generation %d and node %v, want 2 at %v", copyState.Generation, copyState.Node, f.first.ID)
		}
		if head := idx.lines[f.second.Line].Head; head != f.second.ID {
			t.Fatalf("the history switch moved the head of the line to %v", head)
		}
		holders := idx.ext.pins[f.first.ID]
		if !holders[holderKey{Op: outboxHolderKey(notice.NotificationID)}] {
			t.Fatalf("the notification holds no pin, the pins are %v", holders)
		}
		return nil
	}))
}

// TestCompositeDirCompletePublishesNewCopy checks the directory change and
// the binding in one frame.
func TestCompositeDirCompletePublishesNewCopy(t *testing.T) {
	f := newOperationFixture(t)
	f.switchRequest(t, "op:switch", f.second.ID)
	f.dirIntent(t, "op:dir-intent", f.first.ID)
	appendRecord(t, f.store, "op:dir-handoff", &DirHandoffAsk{
		Project:   operationProject,
		IntentRef: holderRef(t, f.store, "op:dir-intent", "dir_intent"),
		Owner:     Owner{HolderID: "holder-1", ClaimEpoch: 1},
		SourceC:   f.copyState(),
	}, &DirHandoffOut{AtUTCns: 23})
	appendRecord(t, f.store, "op:dir-prepare", &DirPrepareAsk{
		Project:     operationProject,
		IntentRef:   holderRef(t, f.store, "op:dir-intent", "dir_intent"),
		HandoffRef:  holderRef(t, f.store, "op:dir-handoff", "dir_handoff"),
		SourceR:     Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"},
		SourceC:     f.copyState(),
		Destination: Destination{CanonicalPath: "/tmp/other", ExistingAncestorPath: "/tmp"},
		Seal:        PlanSeal{PlanID: "plan-2", PartCount: 1, RowCount: 1, Digest: "digest-2"},
	}, &DirPrepareOut{AtUTCns: 24})
	appendRecord(t, f.store, "op:dir-identity", &DirIdentityAsk{
		Project:        operationProject,
		PrepareRef:     holderRef(t, f.store, "op:dir-prepare", "dir_prepare"),
		ComponentIndex: 0,
		ParentIdentity: "parent-1",
		CanonicalPath:  "/tmp/other",
		FsID:           "fs-1",
		HandleType:     "dir",
	}, &DirIdentityOut{AtUTCns: 25})
	// The new copy of the intent is installed unpublished at the node
	// below the head before the completion publishes it: the completion
	// is what moves that copy to the head of the line, so a completion
	// that installed no node would leave it at v1.
	// The completion opens the line the intent reserved at the target
	// and pins its first node.
	opened := commitNode(t, f.store, "op:dir-line", NodeRequest{NewLine: "other", Parent: f.second.ID})
	appendRecord(t, f.store, "op:dir-copy", &CopyRegisterAsk{
		Project: operationProject, CopyID: "copy-2", Visibility: "unpublished", ScopeHash: "scope-1",
		Registration:      &Registration{RegistrationID: "reg-2", CanonicalPath: "/tmp/other", FsID: "fs-1", HandleType: "dir"},
		InitialV:          VersionRef{LineID: f.first.Line, NodeID: f.first.ID},
		BaselineImage:     NodeImage{Kind: "existing", NodeID: f.first.ID, Tree: f.treeFirst},
		DirectoryIntentID: "op:dir-intent",
	}, &CopyRegisterOut{AtUTCns: 25, Generation: 1, CopyCode: 2, Node: f.first.ID, Line: f.first.Line})
	appendRecord(t, f.store, "op:dir-complete", &DirCompleteAsk{
		Project:    operationProject,
		IntentRef:  holderRef(t, f.store, "op:dir-intent", "dir_intent"),
		PrepareRef: holderRef(t, f.store, "op:dir-prepare", "dir_prepare"),
		FinalR:     Registration{RegistrationID: "reg-2", CanonicalPath: "/tmp/other", FsID: "fs-1", HandleType: "dir"},
		EndCheck: EndCheck{
			Direction: "forward", ScopeHash: "scope-1",
			Seal:            PlanSeal{PlanID: "plan-2", PartCount: 1, RowCount: 1, Digest: "digest-2"},
			ObservationTree: f.treeSecond,
			Window:          ScanWindow{Attempt: 1, StartUTCns: 10, EndUTCns: 11, ElapsedNS: 1},
		},
		PinnedNode: opened.ID,
		NewLineID:  opened.Line,
		NewT:       ThreadRef{StoreNamespace: "ns", ThreadID: "th-2"},
		Bind: BindPlus{
			Reason: "relocate", CopyID: "copy-2",
			NewR:          Registration{RegistrationID: "reg-2", CanonicalPath: "/tmp/other", FsID: "fs-1", HandleType: "dir"},
			NewGeneration: 1,
			NewV:          VersionRef{LineID: opened.Line, NodeID: opened.ID},
			Thread:        ThreadRef{StoreNamespace: "ns", ThreadID: "th-2"},
			ExpectedAfter: Expectation{CopyID: "copy-2", ExpectedLine: opened.Line, ExpectedGeneration: 1, AnchorNode: opened.ID},
		},
		ProgramState: "clean",
	}, &DirCompleteOut{AtUTCns: 26, CopyCode: 2, Line: opened.Line})

	reopened := reopen(t, f)
	requireOK(t, reopened.withReadIndex(t.Context(), func(idx *index) error {
		copyState := idx.ext.copies["copy-2"]
		if copyState.Registration.RegistrationID != "reg-2" || copyState.Node == f.first.ID || copyState.Node != opened.ID ||
			copyState.Visibility != "online" || copyState.Line != opened.Line || idx.lines[opened.Line].Head != opened.ID {
			t.Fatalf("the new copy is registered as %q at node %v with visibility %q",
				copyState.Registration.RegistrationID, copyState.Node, copyState.Visibility)
		}
		if source := idx.ext.copies[f.copyID]; source.Registration.RegistrationID != "reg-1" || source.Node != f.second.ID {
			t.Fatalf("the completion moved the source copy to %q at node %v",
				source.Registration.RegistrationID, source.Node)
		}
		return nil
	}))
}

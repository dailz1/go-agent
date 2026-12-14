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
// contract, the binding contract and the notification in one frame.
func TestCompositeSwitchCommitInstallsBindingAndOutbox(t *testing.T) {
	f := newOperationFixture(t)
	f.switchRequest(t, "op:switch", f.second.ID)
	f.restorePrepared(t, "op:restore", f.first.ID)
	appendRecord(t, f.store, "op:switch-commit", &SwitchCommitAsk{
		Project:     operationProject,
		PreparedRef: holderRef(t, f.store, "op:restore", "restore_prepared"),
		EndCheck: EndCheck{
			Direction: "forward", ScopeHash: "scope-1",
			Seal:             PlanSeal{PlanID: "plan-1", PartCount: 1, RowCount: 1, Digest: "digest-1"},
			ObservationTree:  f.treeSecond,
			ReceiptSetDigest: "receipts-1", ControlSetDigest: "controls-1",
			Window:             ScanWindow{Attempt: 1, StartUTCns: 10, EndUTCns: 11, ElapsedNS: 1},
			RootRegistrationID: "reg-1",
		},
		ResultNode: f.first.ID,
		VisibleI:   NodeImage{Kind: "existing", NodeID: f.first.ID, Tree: f.treeFirst},
		LineEffect: LineEffect{Kind: "compareAdvance", Line: f.second.Line, ExpectedHead: f.second.ID, NewHead: f.first.ID},
		Bind: BindPlus{
			Reason: "switch", CopyID: f.copyID,
			NewR:          Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"},
			NewGeneration: 2,
			NewV:          VersionRef{LineID: f.second.Line, NodeID: f.first.ID},
			Thread:        f.thread(),
			ExpectedAfter: Expectation{CopyID: f.copyID, ExpectedLine: f.second.Line, ExpectedGeneration: 2, AnchorNode: f.first.ID},
			OldAttachment: "lineHead", NewAttachment: "lineHead",
			Outbox: &OutboxItem{
				NotificationID: "note-1", OperationID: "op:switch-commit", Thread: f.thread(),
				CopyID: f.copyID, Generation: 2, OldLine: f.second.Line, NewLine: f.second.Line,
				TargetNode: f.first.ID, ChangedCount: 1, TemplateVersion: 1,
				IdempotencyKey: "key-1", ExactText: "the line changed",
			},
		},
	}, &SwitchCommitOut{AtUTCns: 22, Generation: 2, Node: f.first.ID, Line: f.second.Line})

	reopened := reopen(t, f)
	requireOK(t, reopened.withReadIndex(t.Context(), func(idx *index) error {
		copyState := idx.ext.copies[f.copyID]
		if copyState.Generation != 2 || copyState.Node != f.first.ID {
			t.Fatalf("the copy is at generation %d and node %v", copyState.Generation, copyState.Node)
		}
		holders := idx.ext.pins[f.first.ID]
		if !holders[outboxHolderKey("note-1")] {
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
		PinnedNode: f.first.ID,
		NewLineID:  f.second.Line,
		NewT:       ThreadRef{StoreNamespace: "ns", ThreadID: "th-2"},
		Bind: BindPlus{
			Reason: "relocate", CopyID: f.copyID,
			NewR:          Registration{RegistrationID: "reg-2", CanonicalPath: "/tmp/other", FsID: "fs-1", HandleType: "dir"},
			NewGeneration: 1,
			NewV:          VersionRef{LineID: f.second.Line, NodeID: f.first.ID},
			Thread:        f.thread(),
			ExpectedAfter: Expectation{CopyID: f.copyID, ExpectedLine: f.second.Line, ExpectedGeneration: 1, AnchorNode: f.first.ID},
		},
		ProgramState: "clean",
	}, &DirCompleteOut{AtUTCns: 26, CopyCode: 2, Line: f.second.Line})

	reopened := reopen(t, f)
	requireOK(t, reopened.withReadIndex(t.Context(), func(idx *index) error {
		copyState := idx.ext.copies[f.copyID]
		if copyState.Registration.RegistrationID != "reg-2" || copyState.Node != f.first.ID {
			t.Fatalf("the copy is registered as %q at node %v",
				copyState.Registration.RegistrationID, copyState.Node)
		}
		return nil
	}))
}

package fileversion

import (
	"slices"
	"testing"
)

// TestCompositeObligationFinishClearsDirtyVersions checks the capture
// contract, the program contract and the redirect in one frame.
func TestCompositeObligationFinishClearsDirtyVersions(t *testing.T) {
	f := newOperationFixture(t)
	f.programChain(t, "op:attach", "op:dirty", "op:save", "export")
	appendRecord(t, f.store, "op:run-established", &RunEstablishedAsk{
		Project: operationProject, Obligation: f.obligation,
		StartRef:    holderRef(t, f.store, "op:obligation", "obligation_open"),
		Witness:     "directRequest",
		KernelRunID: "run-1",
	}, &RunEstablishedOut{AtUTCns: 27})
	appendRecord(t, f.store, "op:run-exit", &RunExitAsk{
		Project: operationProject, Obligation: f.obligation,
		Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, LastC: f.copyState(),
		ExitClass: "completed", FinalSentence: "done",
	}, &RunExitOut{AtUTCns: 28})
	appendRecord(t, f.store, "op:obligation-finish", &ObligationFinishAsk{
		Project: operationProject, Obligation: f.obligation,
		Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, LastC: f.copyState(),
		SaveOp: "op:save", Reason: "saved",
		OpeningRef: refPtr(holderRef(t, f.store, "op:run-established", "run_established")),
		EndObservation: &Observation{
			BaseTree: f.treeFirst, ResultTree: f.treeSecond, ClassificationTree: f.treeFirst,
			Window: ScanWindow{Attempt: 2, StartUTCns: 20, EndUTCns: 21, ElapsedNS: 1},
		},
		PairedImage: &NodeImage{Kind: "existing", NodeID: f.first.ID, Tree: f.treeFirst},
		ProgramReceipts: []ProgramReceipt{{
			Credential: ProgramCredential{
				CredentialID: "cred-1", Project: operationProject, Copy: f.copyState(), HostRunNo: 1,
				OperationID: "op:attempt", Program: Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
				DirtyVersion: 2,
			},
			Action: "save", ActualInstanceID: "prog-1", ActualEngineeringProjectID: "eng-1",
			ActualDirtyVersion: 2, Outcome: "saved", FilesTree: f.treeSecond, ActualHash: "actual-1",
			InstanceStateRevision: 1,
		}},
		ClearedVersions: []uint64{2},
	}, &ObligationFinishOut{AtUTCns: 29, Node: f.first.ID, Line: f.second.Line, Generation: 1})

	reopened := reopen(t, f)
	requireOK(t, reopened.withReadIndex(t.Context(), func(idx *index) error {
		obligation := idx.ext.obligations[string(f.obligation)]
		if !obligation.Finished {
			t.Fatal("the obligation is not finished")
		}
		if len(obligation.Dirty) != 0 {
			t.Fatalf("the dirty versions are %v", obligation.Dirty)
		}
		return nil
	}))
}

// TestCompositeProgramLossHoldsAbandonedContent checks the program contract
// and the retention contract in one frame: the content the user gave up
// waits for the explicit release of the user.
func TestCompositeProgramLossHoldsAbandonedContent(t *testing.T) {
	f := newOperationFixture(t)
	f.programChain(t, "op:attach", "op:dirty", "op:save", "export")
	lost := publishExtraTree(t, f.store, "lost.txt")
	appendRecord(t, f.store, "op:save-verified", &SaveVerifiedAsk{
		Project: operationProject, Obligation: programObligation, SaveOp: "op:save", AttemptOp: "op:save",
		Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, Copy: f.copyState(),
		Credential: ProgramCredential{
			CredentialID: "cred-1", Project: operationProject, Copy: f.copyState(), HostRunNo: 1,
			OperationID: "op:attempt", Program: Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
			DirtyVersion: 2,
		},
		ReceiptBlob: f.treeFirst, ProgramTree: f.treeSecond,
		ProofRef: f.programStopProof(t, "op:program-stopped"),
	}, &SaveVerifiedOut{AtUTCns: 30})
	appendRecord(t, f.store, "op:loss", &ProgramLossAsk{
		Project: operationProject, Obligation: programObligation, AttemptOp: "op:save-verified",
		CredentialID: "cred-1", Copy: f.copyState(),
		Owner:  Owner{HolderID: "holder-1", ClaimEpoch: 1},
		Reason: "user", ContentRef: lost, DecisionID: "decision-1",
	}, &ProgramLossOut{AtUTCns: 31})

	reopened := reopen(t, f)
	kinds := pendingHolderKinds(t, reopened)
	for _, kind := range []string{"save_verified", "program_loss"} {
		if !slices.Contains(kinds, kind) {
			t.Fatalf("the pending holders are %v, the %s is missing", kinds, kind)
		}
	}
	// The content the user gave up survives a sweep until it is released.
	_, err := f.store.Sweep(t.Context())
	requireOK(t, err)
	if !objectExists(t, f.store, lost) {
		t.Fatal("the sweep removed the content the user gave up")
	}
}

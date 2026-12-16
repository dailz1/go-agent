package fileversion

import (
	"errors"
	"testing"
)

// The tests of the late conflict of a capture.
//
// A capture that lost the race for the line keeps its after-image and waits
// in the pending branch. The boundary scan is a separate full scan that runs
// after the after-image was pinned, and the fork that publishes the branch
// moves the binding, the generation, the dirty duty and the credentials of
// the copy in one frame.

// forkFixture is the repository of the fork: a shared line with a head, the
// spare line with the chain of a pending capture, a registered copy, an open
// duty and the room for a resident program.
type forkFixture struct {
	*operationFixture
	spare   NodeResult
	k       NodeResult
	visible NodeResult
	kTree   string
}

// newForkFixture builds the repository of the fork.
func newForkFixture(t *testing.T) *forkFixture {
	t.Helper()
	f := newOperationFixture(t)
	// The chain of the pending branch hangs on the spare line: the
	// pre-image, the after-image and the visible image.
	spare := commitNode(t, f.store, "op:spare-preimage", NodeRequest{
		NewLine: "spare", Parent: f.second.ID,
		Changes: []Change{blobChange("a.txt", "three", 0o644)},
	})
	k := commitNode(t, f.store, "op:spare-k", NodeRequest{
		Line: spare.Line, Parent: spare.ID,
		Changes: []Change{blobChange("a.txt", "four", 0o644)},
	})
	visible := commitNode(t, f.store, "op:spare-visible", NodeRequest{
		Line: spare.Line, Parent: k.ID,
		Changes: []Change{blobChange("a.txt", "five", 0o644)},
	})
	return &forkFixture{
		operationFixture: f, spare: spare, k: k, visible: visible,
		kTree: nodeTreeHash(t, f.store, k.ID),
	}
}

// pendingBranch appends the preparation and the pending branch of a capture
// whose head moved.
func (f *forkFixture) pendingBranch(t *testing.T, op string) {
	t.Helper()
	f.prepareNew(t, "op:prepare")
	appendRecord(t, f.store, op, &BackupLinePendingAsk{
		Project: operationProject, Obligation: f.obligation, CaptureOp: "op:prepare",
		Copy:      f.copyState(),
		Head:      f.second.ID,
		PreImage:  f.spare.ID,
		SpareLine: f.spare.Line,
		K:         f.k.ID,
		Observed: Observation{
			BaseTree: f.treeFirst, ResultTree: f.treeSecond, ClassificationTree: f.treeFirst,
			Window: ScanWindow{Attempt: 1, StartUTCns: 10, EndUTCns: 11, ElapsedNS: 1},
		},
		ToolFactsTree: f.treeSecond,
		SaveOp:        "op:save",
		PostWindow:    ScanWindow{Attempt: 2, StartUTCns: 20, EndUTCns: 21, ElapsedNS: 1},
		OwnerKind:     "capture",
	}, &BackupLinePendingOut{AtUTCns: 6})
}

// appliedFork builds the applied record that publishes the branch.
func (f *forkFixture) appliedFork(transfers []Transfer) (*AppliedAsk, *AppliedOut) {
	spare := f.spare.Line
	ask := &AppliedAsk{
		Project: operationProject, Obligation: f.obligation, CaptureOp: "op:prepare",
		Copy:      f.copyState(),
		Head:      f.second.ID,
		PreImage:  f.spare.ID,
		ToolImage: NodeImage{Kind: "existing", NodeID: f.k.ID, Tree: f.kTree, Role: "tool"},
		K:         f.k.ID,
		Observed: Observation{
			BaseTree: f.treeFirst, ResultTree: f.treeSecond, ClassificationTree: f.treeFirst,
			Window: ScanWindow{Attempt: 1, StartUTCns: 10, EndUTCns: 11, ElapsedNS: 1},
		},
		ToolFactsTree:    f.treeSecond,
		PostWindow:       ScanWindow{Attempt: 2, StartUTCns: 20, EndUTCns: 21, ElapsedNS: 1},
		ExecutionOutcome: "completed",
		Route:            "backup",
		SpareLine:        &spare,
		BoundaryObservation: &Observation{
			BaseTree: f.kTree, ResultTree: f.kTree, ClassificationTree: f.kTree,
			Window: ScanWindow{Attempt: 3, StartUTCns: 30, EndUTCns: 31, ElapsedNS: 1},
		},
		VisibleImage: NodeImage{Kind: "existing", NodeID: f.k.ID, Tree: f.kTree, Role: "tool"},
		BindingEffect: &BindEffect{
			Reason: "captureFork", CopyID: f.copyID,
			NewR:          Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"},
			NewGeneration: 2,
			NewV:          VersionRef{LineID: f.spare.Line, NodeID: f.k.ID},
			Thread:        f.thread(),
			ExpectedAfter: Expectation{
				CopyID: f.copyID, ExpectedLine: f.spare.Line,
				ExpectedGeneration: 2, AnchorNode: f.k.ID,
			},
		},
		Transfers: transfers,
	}
	out := &AppliedOut{
		AtUTCns: 7, Node: f.k.ID, Line: f.spare.Line, Generation: 2,
	}
	return ask, out
}

// forkTransfer builds the transfer of the resident program of the fixture.
func (f *forkFixture) forkTransfer() Transfer {
	return Transfer{
		Program:              Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
		OldC:                 f.copyState(),
		NewC:                 CopyState{CopyID: f.copyID, RegistrationID: "reg-1", Generation: 2},
		Obligation:           programObligation,
		OldSavedThrough:      0,
		High:                 2,
		OutstandingVersions:  []uint64{1, 2},
		OldSaveOps:           []OperationID{"op:save"},
		NewSaveOps:           []OperationID{"op:save-2"},
		RevokedCredentialIDs: []string{"cred-1"},
		NewCredentials: []ProgramCredential{{
			CredentialID: "cred-2", Project: operationProject,
			Copy:      CopyState{CopyID: f.copyID, RegistrationID: "reg-1", Generation: 2},
			HostRunNo: 1, OperationID: "op:save-2",
			Program:      Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
			DirtyVersion: 2, ExportDirID: "stage-2",
		}},
	}
}

// programWithoutCredential attaches the resident program and marks one
// version dirty without issuing a credential.
//
// The program carries an uncleared version and no credential, so a frame that
// leaves its dirty owner behind can only be refused by the dirty owner
// itself.
func (f *forkFixture) programWithoutCredential(t *testing.T) {
	t.Helper()
	appendRecord(t, f.store, "op:boundary", &BoundaryOpenAsk{
		Project: operationProject, Obligation: programObligation,
		ParentO: &f.obligation, Purpose: "manualSave", Copy: f.copyState(),
		Version: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
		Thread:  threadPtr(f.thread()), Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1},
		SaveOp: "op:save", LoadOp: "op:load",
	}, &BoundaryOpenOut{AtUTCns: 10, HostRunNo: 1})
	appendRecord(t, f.store, "op:attach", &ProgramAttachAsk{
		Project: operationProject, Obligation: programObligation, Copy: f.copyState(),
		Program: Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
		State:   "unpaired",
	}, &ProgramAttachOut{AtUTCns: 10})
	appendRecord(t, f.store, "op:dirty", &DirtyBumpAsk{
		Project: operationProject, Obligation: f.obligation, CausingOp: "op:cause", Copy: f.copyState(),
		Program:         Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
		PreviousVersion: 1, NewVersion: 2,
	}, &DirtyBumpOut{AtUTCns: 11})
}

// TestLateForkTransfersAllOrNone checks that the fork moves the branch, the
// binding, the dirty owner and the credentials of the copy in one frame.
//
// A frame that moves the binding and leaves the dirty owner behind is
// refused, a frame that revokes no credential of the old generation is
// refused, and a receipt of the old generation never clears a dirty version
// after the fork.
func TestLateForkTransfersAllOrNone(t *testing.T) {
	t.Run("the whole transfer moves together", func(t *testing.T) {
		f := newForkFixture(t)
		f.programChain(t, "op:attach", "op:dirty", "op:save", "export")
		f.pendingBranch(t, "op:backup")
		ask, out := f.appliedFork([]Transfer{f.forkTransfer()})
		appendRecord(t, f.store, "op:applied", ask, out)
		requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
			state := idx.ext.copies[f.copyID]
			if state.Generation != 2 {
				t.Fatalf("the copy is at generation %d, want 2", state.Generation)
			}
			if state.Line != f.spare.Line || state.Node != f.k.ID {
				t.Fatalf("the copy is on the line %v at the node %v", state.Line, state.Node)
			}
			if head := idx.lines[f.spare.Line].Head; head != f.k.ID {
				t.Fatalf("the head of the branch is %v, want the pinned after-image %v", head, f.k.ID)
			}
			program := idx.ext.programs["prog-1"]
			if program.Copy.Generation != 2 {
				t.Fatalf("the program is at generation %d, want 2", program.Copy.Generation)
			}
			if program.EngineeringProjectID != "eng-1" || program.InstanceID != "prog-1" {
				t.Fatalf("the program is %q of %q", program.InstanceID, program.EngineeringProjectID)
			}
			if !sameVersions(programDirtyStateOf(program).Outstanding, []uint64{1, 2}) {
				t.Fatalf("the program carries the versions %v", programDirtyStateOf(program).Outstanding)
			}
			if _, retired := idx.ext.retired["cred-1"]; !retired {
				t.Fatal("the credential of the old generation was not retired")
			}
			duty := idx.ext.obligations[string(programObligation)]
			if duty == nil || duty.Copy.Generation != 2 {
				t.Fatalf("the duty of the program is %v", duty)
			}
			if duty.SaveOp != "op:save-2" {
				t.Fatalf("the duty owes the save %q, want the save of the new generation", duty.SaveOp)
			}
			return nil
		}))
	})
	t.Run("a frame that leaves the dirty owner behind is refused", func(t *testing.T) {
		f := newForkFixture(t)
		f.programWithoutCredential(t)
		f.pendingBranch(t, "op:backup")
		ask, out := f.appliedFork(nil)
		_, _, err := f.store.AppendOperation(t.Context(), "op:applied", ask, out)
		if err == nil {
			t.Fatal("the frame published the branch and left the dirty owner behind")
		}
	})
	t.Run("a frame that revokes no credential is refused", func(t *testing.T) {
		f := newForkFixture(t)
		f.programChain(t, "op:attach", "op:dirty", "op:save", "export")
		f.pendingBranch(t, "op:backup")
		transfer := f.forkTransfer()
		transfer.RevokedCredentialIDs = nil
		ask, out := f.appliedFork([]Transfer{transfer})
		_, _, err := f.store.AppendOperation(t.Context(), "op:applied", ask, out)
		if err == nil {
			t.Fatal("the frame published the branch and kept the credential of the old generation")
		}
	})
	t.Run("a receipt of the old generation never clears a dirty version", func(t *testing.T) {
		f := newForkFixture(t)
		f.programChain(t, "op:attach", "op:dirty", "op:save", "export")
		f.pendingBranch(t, "op:backup")
		ask, out := f.appliedFork([]Transfer{f.forkTransfer()})
		appendRecord(t, f.store, "op:applied", ask, out)
		// The run of the duty joined and left.
		appendRecord(t, f.store, "op:run-established", &RunEstablishedAsk{
			Project: operationProject, Obligation: f.obligation,
			StartRef:    holderRef(t, f.store, "op:obligation", "obligation_open"),
			Witness:     "directRequest",
			KernelRunID: "run-1",
		}, &RunEstablishedOut{AtUTCns: 39})
		appendRecord(t, f.store, "op:run-exit", &RunExitAsk{
			Project: operationProject, Obligation: f.obligation,
			Owner:         Owner{HolderID: "holder-1", ClaimEpoch: 1},
			LastC:         f.copyState(),
			ExitClass:     "completed",
			FinalSentence: "done",
		}, &RunExitOut{AtUTCns: 40})
		// The receipt of the old generation clears a dirty version of the
		// duty that moved to the new generation.
		_, _, err := f.store.AppendOperation(t.Context(), "op:finish", &ObligationFinishAsk{
			Project: operationProject, Obligation: f.obligation,
			Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, LastC: f.copyState(),
			SaveOp: "op:save", Reason: "saved",
			ProgramReceipts: []ProgramReceipt{{
				Credential: ProgramCredential{
					CredentialID: "cred-1", Project: operationProject, Copy: f.copyState(),
					HostRunNo: 1, OperationID: "op:attempt",
					Program:      Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
					DirtyVersion: 2,
				},
				Action: "export", ActualInstanceID: "prog-1",
				ActualEngineeringProjectID: "eng-1", ActualDirtyVersion: 2,
				Outcome: "complete", FilesTree: f.treeSecond, ActualHash: f.treeSecond,
			}},
			ClearedVersions: []uint64{2},
		}, &ObligationFinishOut{AtUTCns: 41, Node: f.k.ID, Line: f.spare.Line, Generation: 2})
		if err == nil {
			t.Fatal("the receipt of the old generation cleared a dirty version")
		}
	})
}

// TestLateForkAllowsNoOldGenerationLaunch checks that no attempt starts
// under the generation the fork left behind.
//
// The credential of the old generation is retired by the frame that moves the
// duty, and the launch gate refuses it.
func TestLateForkAllowsNoOldGenerationLaunch(t *testing.T) {
	f := newForkFixture(t)
	f.programChain(t, "op:attach", "op:dirty", "op:save", "export")
	f.pendingBranch(t, "op:backup")
	ask, out := f.appliedFork([]Transfer{f.forkTransfer()})
	appendRecord(t, f.store, "op:applied", ask, out)
	_, _, err := f.store.AppendOperation(t.Context(), "op:start", &ProgramStartAsk{
		Project: operationProject, Obligation: f.obligation, AttemptOp: "op:save",
		CredentialID: "cred-1", IssuedOwner: Owner{HolderID: "holder-1", ClaimEpoch: 1},
		Copy: f.copyState(), Action: "export", ArmID: "arm-1",
	}, &ProgramStartOut{AtUTCns: 41})
	if err == nil {
		t.Fatal("the credential of the old generation started an attempt")
	}
}

// TestBackupForkMovesSameInstanceAndNumbering checks that the fork moves the
// duty of the same program and keeps the numbers of its versions.
//
// A transfer of another instance, of another engineering project or with
// other version numbers is refused, and the accepted transfer keeps the
// instance, the project and the numbers.
func TestBackupForkMovesSameInstanceAndNumbering(t *testing.T) {
	t.Run("another instance is refused", func(t *testing.T) {
		f := newForkFixture(t)
		f.programChain(t, "op:attach", "op:dirty", "op:save", "export")
		f.pendingBranch(t, "op:backup")
		transfer := f.forkTransfer()
		transfer.Program = Program{InstanceID: "prog-2", EngineeringProjectID: "eng-1"}
		ask, out := f.appliedFork([]Transfer{transfer})
		_, _, err := f.store.AppendOperation(t.Context(), "op:applied", ask, out)
		if err == nil {
			t.Fatal("the fork moved the duty of another program")
		}
	})
	t.Run("another engineering project is refused", func(t *testing.T) {
		f := newForkFixture(t)
		f.programChain(t, "op:attach", "op:dirty", "op:save", "export")
		f.pendingBranch(t, "op:backup")
		transfer := f.forkTransfer()
		transfer.Program = Program{InstanceID: "prog-1", EngineeringProjectID: "eng-2"}
		transfer.NewCredentials[0].Program = Program{InstanceID: "prog-1", EngineeringProjectID: "eng-2"}
		ask, out := f.appliedFork([]Transfer{transfer})
		_, _, err := f.store.AppendOperation(t.Context(), "op:applied", ask, out)
		if err == nil {
			t.Fatal("the fork moved the duty to another engineering project")
		}
	})
	t.Run("other version numbers are refused", func(t *testing.T) {
		f := newForkFixture(t)
		f.programChain(t, "op:attach", "op:dirty", "op:save", "export")
		f.pendingBranch(t, "op:backup")
		transfer := f.forkTransfer()
		transfer.OutstandingVersions = []uint64{2, 3}
		ask, out := f.appliedFork([]Transfer{transfer})
		_, _, err := f.store.AppendOperation(t.Context(), "op:applied", ask, out)
		if err == nil {
			t.Fatal("the fork renumbered the dirty versions")
		}
	})
	t.Run("another high water is refused", func(t *testing.T) {
		f := newForkFixture(t)
		f.programChain(t, "op:attach", "op:dirty", "op:save", "export")
		f.pendingBranch(t, "op:backup")
		transfer := f.forkTransfer()
		transfer.High = 9
		ask, out := f.appliedFork([]Transfer{transfer})
		_, _, err := f.store.AppendOperation(t.Context(), "op:applied", ask, out)
		if err == nil {
			t.Fatal("the fork moved a high water the program never reached")
		}
	})
	t.Run("the same instance keeps its numbers", func(t *testing.T) {
		f := newForkFixture(t)
		f.programChain(t, "op:attach", "op:dirty", "op:save", "export")
		f.pendingBranch(t, "op:backup")
		ask, out := f.appliedFork([]Transfer{f.forkTransfer()})
		appendRecord(t, f.store, "op:applied", ask, out)
		requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
			program := idx.ext.programs["prog-1"]
			if program.InstanceID != "prog-1" || program.EngineeringProjectID != "eng-1" {
				t.Fatalf("the program is %q of %q", program.InstanceID, program.EngineeringProjectID)
			}
			if program.High != 2 {
				t.Fatalf("the high water is %d, want 2", program.High)
			}
			if !sameVersions(programDirtyStateOf(program).Outstanding, []uint64{1, 2}) {
				t.Fatalf("the program carries the versions %v", programDirtyStateOf(program).Outstanding)
			}
			return nil
		}))
	})
}

// TestBackupForkRefusesTheWinnerLine checks that a backup record publishes
// the branch on the reserved spare line.
//
// A record that names the line that won the race is refused, the winner
// keeps its head and the copy stays where it was. The same record on the
// reserved line applies and leaves the winner alone.
func TestBackupForkRefusesTheWinnerLine(t *testing.T) {
	t.Run("a record on the line that won is refused", func(t *testing.T) {
		f := newForkFixture(t)
		f.programChain(t, "op:attach", "op:dirty", "op:save", "export")
		f.pendingBranch(t, "op:backup")
		ask, out := f.appliedFork([]Transfer{f.forkTransfer()})
		out.Line = f.second.Line
		if _, _, err := f.store.AppendOperation(t.Context(), "op:applied", ask, out); err == nil {
			t.Fatal("the record published the branch on the line that won")
		}
		requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
			if head := idx.lines[f.second.Line].Head; head != f.second.ID {
				t.Fatalf("the head of the line that won is %v, want %v", head, f.second.ID)
			}
			state := idx.ext.copies[f.copyID]
			if state.Generation != 1 || state.Line != f.second.Line || state.Node != f.second.ID {
				t.Fatalf("the copy is at generation %d on the line %v at the node %v",
					state.Generation, state.Line, state.Node)
			}
			return nil
		}))
	})
	t.Run("a record on the reserved line applies", func(t *testing.T) {
		f := newForkFixture(t)
		f.programChain(t, "op:attach", "op:dirty", "op:save", "export")
		f.pendingBranch(t, "op:backup")
		ask, out := f.appliedFork([]Transfer{f.forkTransfer()})
		appendRecord(t, f.store, "op:applied", ask, out)
		requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
			if head := idx.lines[f.spare.Line].Head; head != f.k.ID {
				t.Fatalf("the head of the branch is %v, want the pinned after-image %v", head, f.k.ID)
			}
			state := idx.ext.copies[f.copyID]
			if state.Generation != 2 || state.Line != f.spare.Line || state.Node != f.k.ID {
				t.Fatalf("the copy is at generation %d on the line %v at the node %v",
					state.Generation, state.Line, state.Node)
			}
			if head := idx.lines[f.second.Line].Head; head != f.second.ID {
				t.Fatalf("the head of the line that won is %v, want %v", head, f.second.ID)
			}
			return nil
		}))
	})
}

// TestSourceFinishedDirectoryPendingAllowsHandoff checks the record that
// breaks the cycle of a cancelled run that chose a new directory.
//
// The physical handoff waits for the record that says the files of the
// source are finished, and the record keeps the logical freeze: the duty
// stays open until the directory is complete.
func TestSourceFinishedDirectoryPendingAllowsHandoff(t *testing.T) {
	f := newOperationFixture(t)
	f.switchRequest(t, "op:switch", f.second.ID)
	appendRecord(t, f.store, "op:run-established", &RunEstablishedAsk{
		Project: operationProject, Obligation: f.obligation,
		StartRef:    holderRef(t, f.store, "op:obligation", "obligation_open"),
		Witness:     "directRequest",
		KernelRunID: "run-1",
	}, &RunEstablishedOut{AtUTCns: 27})
	appendRecord(t, f.store, "op:conflict", &HeadConflictAsk{
		Project: operationProject, Obligation: f.obligation, ConflictID: "conflict-1",
		Copy: f.copyState(), OriginalV: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
		ObservedHead: f.first.ID, ScanOp: "op:scan-op",
		RetainedImage: &NodeImage{Kind: "existing", NodeID: f.first.ID, Tree: f.treeFirst},
		Observation: &Observation{
			BaseTree: f.treeFirst, ResultTree: f.treeSecond, ClassificationTree: f.treeFirst,
			Window: ScanWindow{Attempt: 1, StartUTCns: 10, EndUTCns: 11, ElapsedNS: 1},
		},
	}, &HeadConflictOut{AtUTCns: 28})
	appendRecord(t, f.store, "op:conflict-decision", &ConflictDecisionAsk{
		Project: operationProject, Obligation: f.obligation, ConflictID: "conflict-1",
		DecisionID: "decision-1", Copy: f.copyState(), Choice: "newDirectory",
		TargetV:      VersionRef{LineID: f.first.Line, NodeID: f.first.ID},
		ObservedHead: f.first.ID,
		Extension: ConflictDecisionExt{
			Holder: Owner{HolderID: "holder-1", ClaimEpoch: 1}, SelectionDigest: "digest-1",
		},
	}, &ConflictDecisionOut{AtUTCns: 29})
	conflictRef := holderRef(t, f.store, "op:conflict", "head_conflict")
	obligation := f.obligation
	appendRecord(t, f.store, "op:dir-intent", &DirIntentAsk{
		Project:      operationProject,
		SourceRef:    holderRef(t, f.store, "op:switch", "switch_request"),
		Registration: Registration{RegistrationID: "reg-2", CanonicalPath: "/tmp/other", FsID: "fs-1", HandleType: "dir"},
		Copy:         f.copyState(),
		P:            f.first.ID,
		TargetV:      VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
		TargetScope:  Scope{RuleVersion: 1},
		Seal:         PlanSeal{PlanID: "plan-2", PartCount: 1, RowCount: 1, Digest: "digest-2"},
		Consent: Consent{
			Principal: "model", DecisionID: "decision-1", ActorT: f.thread(),
			SourceR: Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"},
			SourceC: f.copyState(), SourceV: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
			SourceTree: f.treeSecond, TargetV: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
			SelectionDigest: "digest-1", ScopeHash: "scope-1", SealDigest: "digest-1", ExpiresUTCns: 1000,
		},
		Destination: Destination{CanonicalPath: "/tmp/other", ExistingAncestorPath: "/tmp"},
		NewCopyID:   "copy-2",
		NewT:        ThreadRef{StoreNamespace: "ns", ThreadID: "th-2"},
		NewLineName: "other",
		Obligation:  &obligation,
		ConflictRef: &conflictRef,
	}, &DirIntentOut{AtUTCns: 30, IntentID: "intent-1", NewCopyCodes: []uint64{2}, CopyCode: 2, Line: f.second.Line})
	intentRef := holderRef(t, f.store, "op:dir-intent", "dir_intent")
	handoff := &DirHandoffAsk{
		Project: operationProject, IntentRef: intentRef,
		Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, SourceC: f.copyState(),
	}
	// The source of the directory is not finished: the handoff waits.
	if _, _, err := f.store.AppendOperation(t.Context(), "op:dir-handoff", handoff, &DirHandoffOut{AtUTCns: 31}); err == nil {
		t.Fatal("the handoff went through without a finished source")
	}
	// The record that says the files of the source are finished.
	appendRecord(t, f.store, "op:source-finished", &SourceFinishedAsk{
		Project: operationProject, Obligation: f.obligation, Copy: f.copyState(),
		Owner:       Owner{HolderID: "holder-1", ClaimEpoch: 1},
		SourceV:     VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
		DecisionRef: holderRef(t, f.store, "op:conflict-decision", "conflict_decision"),
	}, &SourceFinishedOut{AtUTCns: 32})
	appendRecord(t, f.store, "op:dir-handoff", handoff, &DirHandoffOut{AtUTCns: 33})
	// The logical freeze stays: the duty is still open.
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		duty := idx.ext.obligations[string(f.obligation)]
		if duty == nil {
			t.Fatal("the duty of the cancelled run is gone")
		}
		if duty.Finished {
			t.Fatal("the duty of the cancelled run was finished by the handoff")
		}
		if !duty.SourceDone {
			t.Fatal("the source of the directory is not marked as finished")
		}
		return nil
	}))
}

// TestPinnedKSurvivesRepeatedBoundaryFailureAndEdit checks the boundary
// scan of a fork that lost the race for the line.
//
// The boundary scan is a separate full scan that runs after the after-image
// was pinned. A scan that fails publishes nothing, a retry repeats the scan
// and nothing else, and the pinned after-image is never rebuilt from the
// workspace: the branch hangs on it and the edit of the user lands in the
// boundary child. A record that publishes the branch without the scan, or
// with another after-image, is refused.
func TestPinnedKSurvivesRepeatedBoundaryFailureAndEdit(t *testing.T) {
	t.Run("the pinned after-image survives the failed scans", func(t *testing.T) {
		f := newCaptureFixture(t)
		handle, err := f.workspace.Prepare(t.Context(), f.request())
		requireOK(t, err)
		receipt := f.write(t, 1, "a.txt", "K")
		// Another copy wins the line while the capture runs.
		winner := commitNode(t, f.store, "op:node-3", NodeRequest{
			Line: f.line, Parent: f.node, Changes: []Change{blobChange("a.txt", "three", 0o644)},
		})
		result, err := f.workspace.Post(t.Context(), CapturePostRequest{
			Seat: f.seat, Handle: handle, Proof: f.proof(1, receipt), Outcome: "completed",
		})
		requireOK(t, err)
		if !result.Pending {
			t.Fatal("the capture did not wait in the pending branch")
		}
		var pending pendingFork
		var found bool
		requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
			pending, found = idx.pendingForkOf(captureOperation)
			return nil
		}))
		if !found || pending.K == 0 {
			t.Fatal("the pending branch pins no after-image")
		}
		if got := f.manifest(t, pending.K)["a.txt"]; got != "K" {
			t.Fatalf("the pinned after-image holds %q, want the written bytes", got)
		}
		// The boundary scan fails: the seam refuses the file of the scope.
		tree := newFakeTree(t, f.root)
		openLiveTree = func(string) (liveTree, error) { return tree, nil }
		t.Cleanup(func() {
			openLiveTree = func(path string) (liveTree, error) { return openOSTree(path) }
		})
		tree.faults["a.txt"] = errors.New("the file cannot be read")
		request := LateForkRequest{
			Seat: f.seat, CaptureOp: captureOperation, Copy: f.copyState(),
			Scope: handle.Scope, Outcome: "completed",
		}
		for attempt := 0; attempt < 2; attempt++ {
			if _, err := f.workspace.ForkLateConflict(t.Context(), request); err == nil {
				t.Fatalf("the fork published a branch after %d failed scans", attempt+1)
			}
		}
		// The failed scans changed nothing: the branch is still pending and
		// the copy still belongs to the old generation.
		requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
			state := idx.ext.copies[f.copyID]
			if state.Generation != 1 || state.Line != f.line {
				t.Fatalf("the copy is at generation %d on the line %v", state.Generation, state.Line)
			}
			if head := idx.lines[f.line].Head; head != winner.ID {
				t.Fatalf("the head of the line is %v, want the winner %v", head, winner.ID)
			}
			return nil
		}))
		// The user edits the file and the scan runs once more.
		delete(tree.faults, "a.txt")
		f.put(t, "a.txt", "manual")
		fork, err := f.workspace.ForkLateConflict(t.Context(), request)
		requireOK(t, err)
		if fork.Boundary == 0 {
			t.Fatal("the branch has no boundary child")
		}
		if fork.Generation != 2 {
			t.Fatalf("the copy is at generation %d, want 2", fork.Generation)
		}
		// The pinned after-image is still the one the capture took.
		if got := f.manifest(t, pending.K)["a.txt"]; got != "K" {
			t.Fatalf("the pinned after-image holds %q, want the written bytes", got)
		}
		// The branch hangs on the pinned after-image and holds the edit.
		if got := f.manifest(t, fork.Boundary)["a.txt"]; got != "manual" {
			t.Fatalf("the boundary child holds %q, want the edited bytes", got)
		}
		var parent NodeID
		requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
			parent = idx.nodes[fork.Boundary].Parent
			state := idx.ext.copies[f.copyID]
			if state.Generation != 2 || state.Node != fork.Boundary || state.Line != pending.SpareLine {
				t.Fatalf("the copy is at generation %d on the line %v at the node %v",
					state.Generation, state.Line, state.Node)
			}
			if head := idx.lines[f.line].Head; head != winner.ID {
				t.Fatalf("the head of the line is %v, want the winner %v", head, winner.ID)
			}
			return nil
		}))
		if parent != pending.K {
			t.Fatalf("the boundary child hangs on %v, want the pinned after-image %v",
				parent, pending.K)
		}
	})
	t.Run("a record without the boundary scan is refused", func(t *testing.T) {
		f := newForkFixture(t)
		f.pendingBranch(t, "op:backup")
		ask, out := f.appliedFork(nil)
		ask.BoundaryObservation = nil
		_, _, err := f.store.AppendOperation(t.Context(), "op:applied", ask, out)
		if err == nil {
			t.Fatal("the branch was published without the boundary scan")
		}
	})
	t.Run("a record with another after-image is refused", func(t *testing.T) {
		f := newForkFixture(t)
		f.pendingBranch(t, "op:backup")
		ask, out := f.appliedFork(nil)
		ask.K = f.visible.ID
		ask.ToolImage = NodeImage{Kind: "existing", NodeID: f.visible.ID, Tree: f.kTree, Role: "tool"}
		ask.VisibleImage = NodeImage{Kind: "existing", NodeID: f.visible.ID, Tree: f.kTree, Role: "tool"}
		out.Node = f.visible.ID
		_, _, err := f.store.AppendOperation(t.Context(), "op:applied", ask, out)
		if err == nil {
			t.Fatal("the branch was published with another after-image")
		}
	})
}

// TestPinnedPlanKeepsCandidateAndBlockerRoots checks that the sealed plan
// holds the roots of the candidate objects and of the blockers.
//
// The two roots are retention roots: the sweep does not take the candidate
// objects away before the operation settles.
func TestPinnedPlanKeepsCandidateAndBlockerRoots(t *testing.T) {
	f := newOperationFixture(t)
	f.prepareNew(t, "op:prepare")
	candidate := publishExtraTree(t, f.store, "candidate.txt")
	blocker := publishExtraTree(t, f.store, "blocker.txt")
	loose := publishExtraTree(t, f.store, "loose.txt")
	appendRecord(t, f.store, "op:write-plan", &WritePlanAsk{
		Project: operationProject, CaptureOp: "op:prepare", Copy: f.copyState(),
		StageSealID: "seal-1",
		NetPlanSeal: PlanSeal{PlanID: "plan-1", PartCount: 1, RowCount: 1, Digest: "digest-1"},
		Grant: Grant{
			GrantID: "grant-1", Request: RequestAttempt{HostRunNo: 1, Thread: f.thread(), Round: 1, Attempt: 1},
			RegistrationID: "reg-1", ArgsByteLength: 2, ArgsSHA256: "args-1",
			SourceC: f.copyState(), SourceV: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
			PlanOrScopeDigest: "digest-1", ExpiryUTCns: 1000,
		},
		CandidateTree: candidate,
		BlockerTree:   blocker,
	}, &WritePlanOut{AtUTCns: 20})
	_, err := f.store.Sweep(t.Context())
	requireOK(t, err)
	if !objectExists(t, f.store, candidate) {
		t.Fatal("the sweep took the candidate tree of the sealed plan away")
	}
	if !objectExists(t, f.store, blocker) {
		t.Fatal("the sweep took the blocker tree of the sealed plan away")
	}
	if objectExists(t, f.store, loose) {
		t.Fatal("the sweep kept an object that no record roots")
	}
}

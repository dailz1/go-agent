package fileversion

import "testing"

// The cases below cover the kinds of the program lane and the terminal
// records of the capture lane.

// programKindCases returns the cases of the program lane and of the
// terminal records.
func programKindCases() []kindCase {
	return []kindCase{
		{kind: "boundary_open", op: "op:boundary", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&BoundaryOpenAsk{
				Project: operationProject, Obligation: programObligation, ParentO: &f.obligation,
				Purpose: "manualSave", Copy: f.currentCopy(t),
				Version: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
				Thread:  threadPtr(f.thread()), Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1},
				SaveOp: "op:save", LoadOp: "op:load",
			}, &BoundaryOpenOut{AtUTCns: 30, HostRunNo: 1})
		}},
		{kind: "program_attach", op: "op:attach", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&ProgramAttachAsk{
				Project: operationProject, Obligation: programObligation, Copy: f.currentCopy(t),
				Program:    Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
				State:      "clean",
				PairedNode: &f.first.ID, PairedTree: f.treeSecond,
			}, &ProgramAttachOut{AtUTCns: 31})
		}},
		{kind: "dirty_bump", op: "op:dirty", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&DirtyBumpAsk{
				Project: operationProject, Obligation: programObligation, CausingOp: "op:cause",
				Copy:            f.currentCopy(t),
				Program:         Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
				PreviousVersion: 1, NewVersion: 2,
			}, &DirtyBumpOut{AtUTCns: 32})
		}},
		{kind: "save_intent", op: "op:save", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			seal := f.planSeal()
			return wrap(&SaveIntentAsk{
				Project: operationProject, Obligation: programObligation,
				SaveOp: "op:save", AttemptOp: "op:attempt",
				Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, Copy: f.currentCopy(t),
				SourceV:      VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
				Program:      Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
				SavedThrough: 1, High: 2,
				Credential: ProgramCredential{
					CredentialID: "cred-1", Project: operationProject, Copy: f.currentCopy(t),
					HostRunNo: 1, OperationID: "op:attempt",
					Program:      Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
					DirtyVersion: 2, ExportDirID: "stage-1",
				},
				Mode: "inPlace",
				Stage: ProgramStage{
					StageID: "stage-1", ParentRegistration: "reg-1", RelativeEntry: "out",
					FsID: "fs-1", HandleType: "dir", ReservationID: "res-1",
				},
				PlanSeal: &seal,
			}, &SaveIntentOut{AtUTCns: 33})
		}},
		{kind: "save_prepared", op: "op:save-prepared", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&SavePreparedAsk{
				Project: operationProject, Obligation: programObligation, SaveOp: "op:save",
				Copy: f.currentCopy(t), Path: "a.txt",
				J:      FileState{Type: "regular", Blob: blobPtr(contentHash([]byte("one")).String()), Size: 3, Mode: 0o644},
				ImageJ: NodeImage{Kind: "existing", NodeID: f.first.ID, Tree: f.treeFirst},
				Credential: ProgramCredential{
					CredentialID: "cred-1", Project: operationProject, Copy: f.currentCopy(t),
					HostRunNo: 1, OperationID: "op:attempt",
					Program:      Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
					DirtyVersion: 2,
				},
				PlanSeal:       f.planSeal(),
				ReservationIDs: []string{"res-2"},
			}, &SavePreparedOut{AtUTCns: 34})
		}},
		{kind: "save_verified", op: "op:verified", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&SaveVerifiedAsk{
				Project: operationProject, Obligation: programObligation, SaveOp: "op:save",
				AttemptOp: "op:save", Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, Copy: f.currentCopy(t),
				Credential: ProgramCredential{
					CredentialID: "cred-1", Project: operationProject, Copy: f.currentCopy(t),
					HostRunNo: 1, OperationID: "op:attempt",
					Program:      Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
					DirtyVersion: 2,
				},
				ReceiptBlob:      f.treeFirst,
				ProgramTree:      f.treeSecond,
				ProofRef:         holderRef(t, f.store, "op:stopped", "stopped"),
				WriteReceiptRefs: []RecordRef{holderRef(t, f.store, "op:actual-write", "actual_write")},
			}, &SaveVerifiedOut{AtUTCns: 35})
		}},
		{kind: "program_loss", op: "op:loss", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&ProgramLossAsk{
				Project: operationProject, Obligation: programObligation, AttemptOp: "op:verified",
				CredentialID: "cred-1", Copy: f.currentCopy(t),
				Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, Reason: "user",
				ContentRef: f.treeFirst, DecisionID: "decision-9",
			}, &ProgramLossOut{AtUTCns: 36})
		}},
		{kind: "load_intent", op: "op:load", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&LoadIntentAsk{
				Project: operationProject, Obligation: programObligation, ParentSwitchOp: "op:switch",
				AttemptOp: "op:attempt", Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, Copy: f.currentCopy(t),
				SourceV:       VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
				SourceProgram: &Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
				SourceHigh:    2, SourceSavedThrough: 1,
				TargetC:       f.currentCopy(t),
				TargetV:       VersionRef{LineID: f.first.Line, NodeID: f.first.ID},
				TargetProgram: Program{InstanceID: "prog-2", EngineeringProjectID: "eng-2"},
				ExpectedTree:  f.treeSecond,
				Credential: ProgramCredential{
					CredentialID: "cred-2", Project: operationProject, Copy: f.currentCopy(t),
					HostRunNo: 1, OperationID: "op:attempt",
					Program:      Program{InstanceID: "prog-2", EngineeringProjectID: "eng-2"},
					DirtyVersion: 1, TargetNode: &f.first.ID, ExpectedHash: f.treeSecond,
				},
				RestoreRef: holderRef(t, f.store, "op:restore", "restore_prepared"),
			}, &LoadIntentOut{AtUTCns: 39})
		}},
		{kind: "program_start", op: "op:start", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&ProgramStartAsk{
				Project: operationProject, Obligation: programObligation, AttemptOp: "op:load",
				CredentialID: "cred-2", IssuedOwner: Owner{HolderID: "holder-1", ClaimEpoch: 1},
				Copy: f.currentCopy(t), Action: "load", ArmID: "arm-1",
			}, &ProgramStartOut{AtUTCns: 37})
		}},
		{kind: "program_retire", op: "op:retire", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&ProgramRetireAsk{
				Project: operationProject, Obligation: programObligation, AttemptOp: "op:start",
				CredentialID: "cred-2", Copy: f.currentCopy(t),
				Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, Reason: "failedStopped",
				ProofRef: refPtr(holderRef(t, f.store, "op:stopped", "stopped")),
			}, &ProgramRetireOut{AtUTCns: 38})
		}},
		{kind: "boundary_saved", op: "op:boundary-saved", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			// The paired image and the image are absent: a manual save
			// names no image, and an absent field must not crash the store.
			return wrap(&BoundarySavedAsk{
				Project: operationProject, Obligation: f.obligation,
				Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, Copy: f.currentCopy(t),
				SaveOp: "op:save", SourceV: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
				EndObservation: Observation{
					BaseTree: f.treeFirst, ResultTree: f.treeSecond, ClassificationTree: f.treeFirst,
					Window: ScanWindow{Attempt: 2, StartUTCns: 20, EndUTCns: 21, ElapsedNS: 1},
				},
			}, &BoundarySavedOut{AtUTCns: 40, Node: f.first.ID, Line: f.second.Line})
		}},
		{kind: "obligation_finish", op: "op:obligation-finish", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			// The paired image is absent: the run installed no paired node.
			return wrap(&ObligationFinishAsk{
				Project: operationProject, Obligation: f.obligation,
				// The claim moved the duty to epoch 2: the completion of the
				// redirect comes from the holder that holds the duty now.
				Owner: Owner{HolderID: "holder-1", ClaimEpoch: 2}, LastC: f.currentCopy(t),
				SaveOp: "op:save", Reason: "saved",
				OpeningRef: refPtr(holderRef(t, f.store, "op:run-established", "run_established")),
				// The redirect of the chain froze the duty at S: the finish
				// carries the completion of that redirect with the opening,
				// the end observation and the session proof it settled on.
				RedirectComplete: refPtr(holderRef(t, f.store, "op:redirect-confirmed", "redirect_confirmed")),
				EndObservation: &Observation{
					BaseTree: f.treeFirst, ResultTree: f.treeSecond, ClassificationTree: f.treeFirst,
					Window: ScanWindow{Attempt: 2, StartUTCns: 20, EndUTCns: 21, ElapsedNS: 1},
				},
				SessionProof: &SessionRef{Thread: f.thread(), Seq: 7, RecordID: "run-1-cancel", Kind: "run_cancelled", Schema: 2, PayloadSHA256: "cancel-digest"},
			}, &ObligationFinishOut{AtUTCns: 41, Node: f.first.ID, Line: f.second.Line, Generation: 1})
		}},
		{kind: "retained_release", op: "op:retained-release", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&RetainedReleaseAsk{
				Project:        operationProject,
				HoldRef:        holderRef(t, f.store, "op:loss", "program_loss"),
				UserDecisionID: "decision-10",
			}, &RetainedReleaseOut{AtUTCns: 43})
		}},
		{kind: "reserve_release", op: "op:reserve-release", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&ReserveReleaseAsk{
				Project: operationProject, OwnerOp: "op:obligation", ReservationIDs: []string{"res-1"},
				TerminalRef: holderRef(t, f.store, "op:applied", "applied"),
			}, &ReserveReleaseOut{AtUTCns: 42})
		}},
	}
}

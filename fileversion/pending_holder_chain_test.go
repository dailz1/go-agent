package fileversion

import "testing"

// backupPending appends the pending branch of a backup.
func (f *operationFixture) backupPending(t *testing.T, op string, k NodeID) {
	t.Helper()
	appendRecord(t, f.store, op, &BackupLinePendingAsk{
		Project: operationProject, Obligation: f.obligation, CaptureOp: "op:prepare",
		Copy:      f.copyState(),
		Head:      f.second.ID,
		PreImage:  f.second.ID,
		SpareLine: 901,
		K:         k,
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

// restorePrepared appends the preparation of a switch.
func (f *operationFixture) restorePrepared(t *testing.T, op string, p NodeID) {
	t.Helper()
	source := holderRef(t, f.store, "op:switch", "switch_request")
	appendRecord(t, f.store, op, &RestorePreparedAsk{
		Project:        operationProject,
		SourceRef:      source,
		SourceC:        f.copyState(),
		OldG:           1,
		NewG:           2,
		P:              p,
		TargetV:        VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
		Selection:      Selection{Action: "whole", TargetV: VersionRef{LineID: f.second.Line, NodeID: f.second.ID}, Route: "lineHead"},
		SourceScope:    Scope{RuleVersion: 1},
		TargetScope:    Scope{RuleVersion: 1},
		Seal:           PlanSeal{PlanID: "plan-1", PartCount: 1, RowCount: 1, Digest: "digest-1"},
		SiteBeforeTree: f.treeSecond,
		Consent: Consent{
			Principal: "model", DecisionID: "decision-1", ActorT: f.thread(),
			SourceR: Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"},
			SourceC: f.copyState(), SourceV: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
			SourceTree: f.treeSecond, TargetV: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
			SelectionDigest: "digest-1", ScopeHash: "scope-1", SealDigest: "digest-1", ExpiresUTCns: 1000,
		},
		ReservationIDs: []string{"res-2"},
	}, &RestorePreparedOut{AtUTCns: 7, PrivateNode: p, SpareLine: 902, NewLine: 903})
}

// dirIntent appends the intent that moves a copy to another directory.
func (f *operationFixture) dirIntent(t *testing.T, op string, p NodeID) {
	t.Helper()
	source := holderRef(t, f.store, "op:switch", "switch_request")
	appendRecord(t, f.store, op, &DirIntentAsk{
		Project:   operationProject,
		SourceRef: source,
		// The registration the intent names is the root of the source
		// copy, not the destination.
		Registration: Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"},
		Copy:         f.copyState(),
		P:            p,
		TargetV:      VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
		TargetScope:  Scope{RuleVersion: 1},
		Seal:         PlanSeal{PlanID: "plan-2", PartCount: 1, RowCount: 1, Digest: "digest-2"},
		Consent: Consent{
			Principal: "model", DecisionID: "decision-2", ActorT: f.thread(),
			SourceR: Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"},
			SourceC: f.copyState(), SourceV: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
			SourceTree: f.treeSecond, TargetV: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
			SelectionDigest: "digest-2", ScopeHash: "scope-1", SealDigest: "digest-2", ExpiresUTCns: 1000,
		},
		Destination: Destination{CanonicalPath: "/tmp/other", ExistingAncestorPath: "/tmp"},
		NewCopyID:   "copy-2",
		NewT:        ThreadRef{StoreNamespace: "ns", ThreadID: "th-2"},
		NewLineName: "other",
	}, &DirIntentOut{AtUTCns: 8, IntentID: "intent-1", NewCopyCodes: []uint64{2}, CopyCode: 2, Line: f.second.Line})
}

// redirectFreeze appends the freeze of a thread that changes its target.
func (f *operationFixture) redirectFreeze(t *testing.T, op string, node NodeID) {
	t.Helper()
	appendRecord(t, f.store, op, &RedirectFreezeAsk{
		Project: operationProject, RedirectID: "redirect-1", Obligation: f.obligation,
		HostRunNo: 1, Thread: f.thread(), Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1},
		SourceC: f.copyState(), SourceV: VersionRef{LineID: f.second.Line, NodeID: node},
		OpeningOp: "op:obligation", SaveOp: "op:save", Stage: "W", Frozen: true,
	}, &RedirectFreezeOut{AtUTCns: 9})
}

// programChain appends the attachment, the dirty bump and the save intent
// of a resident program.
//
// The mode of the save is the one the test needs: a private export or a
// qualified in-place replacement.
func (f *operationFixture) programChain(t *testing.T, attachOp, dirtyOp, saveOp, mode string) {
	t.Helper()
	f.reserveStage(t, "res-1")
	appendRecord(t, f.store, "op:boundary", &BoundaryOpenAsk{
		Project: operationProject, Obligation: programObligation,
		ParentO: &f.obligation, Purpose: "manualSave", Copy: f.copyState(),
		Version: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
		Thread:  threadPtr(f.thread()), Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1},
		SaveOp: "op:save", LoadOp: "op:load",
	}, &BoundaryOpenOut{AtUTCns: 10, HostRunNo: 1})
	appendRecord(t, f.store, attachOp, &ProgramAttachAsk{
		Project: operationProject, Obligation: programObligation, Copy: f.copyState(),
		Program: Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
		State:   "unpaired",
	}, &ProgramAttachOut{AtUTCns: 10})
	appendRecord(t, f.store, dirtyOp, &DirtyBumpAsk{
		Project: operationProject, Obligation: f.obligation, CausingOp: "op:cause", Copy: f.copyState(),
		Program:         Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
		PreviousVersion: 1, NewVersion: 2,
	}, &DirtyBumpOut{AtUTCns: 11})
	ask := &SaveIntentAsk{
		Project: operationProject, Obligation: f.obligation, SaveOp: "op:save", AttemptOp: "op:attempt",
		Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, Copy: f.copyState(),
		SourceV:      VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
		Program:      Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
		SavedThrough: 1, High: 2,
		Credential: ProgramCredential{
			CredentialID: "cred-1", Project: operationProject, Copy: f.copyState(), HostRunNo: 1,
			OperationID: "op:attempt", Program: Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
			DirtyVersion: 2, ExportDirID: "stage-1",
		},
		Mode: mode,
		Stage: ProgramStage{
			StageID: "stage-1", ParentRegistration: "reg-1", RelativeEntry: "out",
			FsID: "fs-1", HandleType: "dir", ReservationID: "res-1",
		},
	}
	if mode == "inPlace" {
		ask.PlanSeal = &inPlaceSeal
	}
	appendRecord(t, f.store, saveOp, ask, &SaveIntentOut{AtUTCns: 12})
}

// inPlaceSeal is the seal of the approved plan of an in-place save.
var inPlaceSeal = PlanSeal{PlanID: "plan-3", PartCount: 1, RowCount: 1, Digest: "digest-3"}

// savePrepared appends the preparation of an in-place save.
func (f *operationFixture) savePrepared(t *testing.T, op string, node NodeID) {
	t.Helper()
	blob := contentHash([]byte("one")).String()
	appendRecord(t, f.store, op, &SavePreparedAsk{
		Project: operationProject, Obligation: f.obligation, SaveOp: "op:save", Copy: f.copyState(),
		Path:   "a.txt",
		J:      FileState{Type: "regular", Blob: &blob, Size: 3, Mode: 0o644},
		ImageJ: NodeImage{Kind: "existing", NodeID: node, Tree: f.treeFirst},
		Credential: ProgramCredential{
			CredentialID: "cred-1", Project: operationProject, Copy: f.copyState(), HostRunNo: 1,
			OperationID: "op:attempt", Program: Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
			DirtyVersion: 2,
		},
		PlanSeal:       inPlaceSeal,
		ReservationIDs: []string{"res-3"},
	}, &SavePreparedOut{AtUTCns: 13})
}

// programStopProof appends the stop proof of the writers of a program and
// returns its reference.
func (f *operationFixture) programStopProof(t *testing.T, op string) RecordRef {
	t.Helper()
	appendRecord(t, f.store, op, &StoppedAsk{
		Project: operationProject, OwnerOp: "op:save", Copy: f.copyState(),
		Proof: StopProof{
			Stop: StopEvidence{
				Method: "cgroup", IssuerID: "host", InstanceID: "inst-1",
				ExecutionDomain: "domain-1", ArmID: "arm-1", OperationID: "op:save",
				Copy: f.copyState(),
			},
			Disposition: "joined", SealID: "seal-1", LastWriteOrdinal: 1,
		},
	}, &StoppedOut{AtUTCns: 13})
	return holderRef(t, f.store, op, "stopped")
}

// loadIntent appends the pending load of a program.
func (f *operationFixture) loadIntent(t *testing.T, op string, node NodeID) {
	t.Helper()
	restore := holderRef(t, f.store, "op:restore", "restore_prepared")
	appendRecord(t, f.store, op, &LoadIntentAsk{
		Project: operationProject, Obligation: f.obligation, ParentSwitchOp: "op:switch",
		AttemptOp: "op:attempt", Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, Copy: f.copyState(),
		SourceV:            VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
		SourceProgram:      &Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
		SourceHigh:         2,
		SourceSavedThrough: 1,
		TargetC:            f.copyState(),
		TargetV:            VersionRef{LineID: f.second.Line, NodeID: node},
		TargetProgram:      Program{InstanceID: "prog-2", EngineeringProjectID: "eng-2"},
		ExpectedTree:       f.treeSecond,
		Credential: ProgramCredential{
			CredentialID: "cred-2", Project: operationProject, Copy: f.copyState(), HostRunNo: 1,
			OperationID: "op:attempt", Program: Program{InstanceID: "prog-2", EngineeringProjectID: "eng-2"},
			DirtyVersion: 1, TargetNode: &node, ExpectedHash: f.treeSecond,
		},
		RestoreRef: restore,
	}, &LoadIntentOut{AtUTCns: 14})
}

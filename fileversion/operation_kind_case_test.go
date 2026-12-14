package fileversion

import "testing"

// The cases below cover the kinds of the binding, reserve, capture, run,
// program, redirect and outbox lanes. Every case appends one record of the
// catalog with an ask and a result that the contract allows.

// captureKindCases returns the cases of the capture side of the catalog.
func captureKindCases() []kindCase {
	return []kindCase{
		{kind: "project_open", op: "op:project", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(f.projectOpenAsk())
		}},
		{kind: "copy_register", op: "op:copy", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(f.copyRegisterAsk())
		}},
		{kind: "bind", op: "op:bind", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(f.bindAsk())
		}},
		{kind: "obligation_open", op: "op:obligation", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(f.obligationOpenAsk())
		}},
		{kind: "run_established", op: "op:run-established", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&RunEstablishedAsk{
				Project: operationProject, Obligation: f.obligation,
				StartRef:    holderRef(t, f.store, "op:obligation", "obligation_open"),
				Witness:     "directRequest",
				KernelRunID: "run-1",
			}, &RunEstablishedOut{AtUTCns: 10})
		}},
		{kind: "run_exit", op: "op:run-exit", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&RunExitAsk{
				Project: operationProject, Obligation: f.obligation,
				Owner:         Owner{HolderID: "holder-1", ClaimEpoch: 1},
				LastC:         f.copyState(),
				ExitClass:     "completed",
				FinalSentence: "done",
			}, &RunExitOut{AtUTCns: 11})
		}},
		{kind: "obligation_claim", op: "op:claim", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&ObligationClaimAsk{
				Project: operationProject, Obligation: f.obligation, Copy: f.copyState(),
				PreviousOwner: Owner{HolderID: "holder-1", ClaimEpoch: 1},
				NewOwner:      Owner{HolderID: "holder-1", ClaimEpoch: 2},
			}, &ObligationClaimOut{AtUTCns: 12})
		}},
		{kind: "hold", op: "op:hold", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&HoldAsk{
				Project: operationProject, Obligation: &f.obligation, OwnerOp: "op:obligation",
				Copy: f.copyState(), Phase: "scan",
				Error: ErrDetail{Code: "slow", Phase: "scan"},
			}, &HoldOut{AtUTCns: 13})
		}},
		{kind: "session_expect", op: "op:session-expect", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&SessionExpectAsk{
				Project: operationProject, Obligation: f.obligation, HostRunNo: 1,
				Thread: f.thread(), Role: "tool", KernelRunID: "run-1",
				RecordID: "rec-1", Kind: "tool_call", Schema: 1, PayloadSHA256: "payload-1",
			}, &SessionExpectOut{AtUTCns: 14})
		}},
		{kind: "reserve", op: "op:reserve", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&ReserveAsk{
				Project: operationProject, OwnerOp: "op:obligation", Obligation: &f.obligation,
				Copy:   f.copyState(),
				Limits: CaptureLimits{MaxPaths: 10, MaxWrites: 10, MaxFileBytes: 1024},
				Allocations: []Allocation{{
					ReservationID: "res-1", FsID: "fs-1", Class: "stage",
					ArenaID: "arena-1", AllocatedBytes: 4096, AllocatedInodes: 8,
				}},
			}, &ReserveOut{AtUTCns: 15, ReservationIDs: []string{"res-1"}})
		}},
		{kind: "scan_result", op: "op:scan", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&ScanResultAsk{
				Project: operationProject, Obligation: &f.obligation,
				ScanOp: "op:scan-op", ScanTry: 1, Copy: f.copyState(), Phase: "opening",
				BaseV:        VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
				ExpectedHead: f.second.ID, Status: "ok",
				Image: &NodeImage{Kind: "existing", NodeID: f.first.ID, Tree: f.treeFirst},
				Observation: &Observation{
					BaseTree: f.treeFirst, ResultTree: f.treeSecond, ClassificationTree: f.treeFirst,
					Window: ScanWindow{Attempt: 1, StartUTCns: 10, EndUTCns: 11, ElapsedNS: 1},
				},
				AttemptWindows: []ScanWindow{{Attempt: 1, StartUTCns: 10, EndUTCns: 11, ElapsedNS: 1}},
			}, &ScanResultOut{
				AtUTCns: 16, Node: f.first.ID, Line: f.second.Line,
				Window: ScanWindow{Attempt: 1, StartUTCns: 10, EndUTCns: 11, ElapsedNS: 1},
			})
		}},
		{kind: "head_conflict", op: "op:conflict", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&HeadConflictAsk{
				Project: operationProject, Obligation: f.obligation, ConflictID: "conflict-1",
				Copy: f.copyState(), OriginalV: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
				ObservedHead: f.first.ID, ScanOp: "op:scan-op",
				RetainedImage: &NodeImage{Kind: "existing", NodeID: f.first.ID, Tree: f.treeFirst},
				Observation: &Observation{
					BaseTree: f.treeFirst, ResultTree: f.treeSecond, ClassificationTree: f.treeFirst,
					Window: ScanWindow{Attempt: 1, StartUTCns: 10, EndUTCns: 11, ElapsedNS: 1},
				},
			}, &HeadConflictOut{AtUTCns: 17})
		}},
		{kind: "conflict_decision", op: "op:conflict-decision", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&ConflictDecisionAsk{
				Project: operationProject, Obligation: f.obligation, ConflictID: "conflict-1",
				DecisionID: "decision-1", Copy: f.copyState(), Choice: "adoptObserved",
				TargetV:      VersionRef{LineID: f.first.Line, NodeID: f.first.ID},
				ObservedHead: f.first.ID,
				Extension: ConflictDecisionExt{
					Holder: Owner{HolderID: "holder-1", ClaimEpoch: 2}, SelectionDigest: "digest-1",
				},
			}, &ConflictDecisionOut{AtUTCns: 18})
		}},
		{kind: "source_finished_directory_pending", op: "op:source-finished", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			appendRecord(t, f.store, "op:conflict-decision-dir", &ConflictDecisionAsk{
				Project: operationProject, Obligation: f.obligation, ConflictID: "conflict-1",
				DecisionID: "decision-2", Copy: f.copyState(), Choice: "newDirectory",
				TargetV:      VersionRef{LineID: f.first.Line, NodeID: f.first.ID},
				ObservedHead: f.first.ID, SupersedesDecisionID: "decision-1",
				Extension: ConflictDecisionExt{
					Holder: Owner{HolderID: "holder-1", ClaimEpoch: 2}, SelectionDigest: "digest-2",
				},
			}, &ConflictDecisionOut{AtUTCns: 18})
			return wrap(&SourceFinishedAsk{
				Project: operationProject, Obligation: f.obligation, Copy: f.copyState(),
				Owner:       Owner{HolderID: "holder-1", ClaimEpoch: 2},
				SourceV:     VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
				DecisionRef: holderRef(t, f.store, "op:conflict-decision-dir", "conflict_decision"),
			}, &SourceFinishedOut{AtUTCns: 19})
		}},
		{kind: "prepared", op: "op:prepare", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			ask := f.preparedAskWith(f.first.ID, f.treeFirst)
			// The pre-image is a tree the applied record installs later.
			ask.PreImage = NodeImage{Kind: "new", Parent: f.second.ID, Tree: f.treeFirst}
			return wrap(ask, &PreparedOut{AtUTCns: 19, SpareLine: 900})
		}},
		{kind: "plan_part", op: "op:plan-part", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			rows := f.planRows()
			return wrap(&PlanPartAsk{
				Project: operationProject, OwnerOp: "op:prepare", PlanID: "plan-1", Index: 0, Rows: rows,
			}, &PlanPartOut{AtUTCns: 20, Digest: planPartDigest(rows), RowCount: uint64(len(rows))})
		}},
		{kind: "write_plan", op: "op:write-plan", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&WritePlanAsk{
				Project: operationProject, CaptureOp: "op:prepare", Copy: f.copyState(),
				StageSealID: "stage-seal-1",
				NetPlanSeal: f.planSeal(),
				Grant: Grant{
					GrantID: "grant-1", RegistrationID: "reg-1",
					ArgsByteLength: 2, ArgsSHA256: "args-1",
					SourceC: f.copyState(), SourceV: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
					PlanOrScopeDigest: "digest-1", ExpiryUTCns: 1000,
				},
			}, &WritePlanOut{AtUTCns: 21})
		}},
		{kind: "write_intent", op: "op:write-intent", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&WriteIntentAsk{
				Project: operationProject, OwnerOp: "op:prepare", Copy: f.copyState(),
				Ordinal: 1, Path: "a.txt", Action: "replace",
				Read: ReadCredential{
					ReadID: "read-1", HostRunNo: 1, Copy: f.copyState(), Path: "a.txt",
					State: FileState{Type: "regular", Blob: blobPtr(contentHash([]byte("one")).String()), Size: 3, Mode: 0o644},
				},
				GrantID:        "grant-1",
				ExpectedOld:    FileState{Type: "regular", Blob: blobPtr(contentHash([]byte("one")).String()), Size: 3, Mode: 0o644},
				CandidateNew:   FileState{Type: "regular", Blob: blobPtr(contentHash([]byte("two")).String()), Size: 3, Mode: 0o644},
				ParentIdentity: "parent-1",
			}, &WriteIntentOut{AtUTCns: 22})
		}},
		{kind: "actual_write", op: "op:actual-write", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&ActualWriteAsk{
				Project: operationProject, OwnerOp: "op:prepare", Copy: f.copyState(),
				Ordinal: 1, Path: "a.txt", Action: "replace",
				OldF:     FileState{Type: "regular", Blob: blobPtr(contentHash([]byte("one")).String()), Size: 3, Mode: 0o644},
				NewF:     &FileState{Type: "regular", Blob: blobPtr(contentHash([]byte("two")).String()), Size: 3, Mode: 0o644},
				CheckOld: "matched", MutationResult: "ok", ReadbackResult: "verified", DirSyncResult: "ok",
				Status: "verified",
			}, &ActualWriteOut{AtUTCns: 23})
		}},
		{kind: "stopped", op: "op:stopped", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&StoppedAsk{
				Project: operationProject, OwnerOp: "op:prepare", Copy: f.copyState(),
				Proof: StopProof{
					Stop: StopEvidence{
						Method: "cgroup", IssuerID: "host", InstanceID: "inst-1",
						ExecutionDomain: "domain-1", ArmID: "arm-1", OperationID: "op:prepare",
						Copy: f.copyState(),
					},
					Disposition: "joined", SealID: "seal-1", LastWriteOrdinal: 1,
				},
			}, &StoppedOut{AtUTCns: 24})
		}},
		{kind: "backup_line_pending", op: "op:backup", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&BackupLinePendingAsk{
				Project: operationProject, Obligation: f.obligation, CaptureOp: "op:prepare",
				Copy: f.copyState(), Head: f.second.ID, PreImage: f.second.ID, SpareLine: 901,
				K: f.first.ID,
				Observed: Observation{
					BaseTree: f.treeFirst, ResultTree: f.treeSecond, ClassificationTree: f.treeFirst,
					Window: ScanWindow{Attempt: 2, StartUTCns: 20, EndUTCns: 21, ElapsedNS: 1},
				},
				ToolFactsTree: f.treeSecond, SaveOp: "op:save",
				PostWindow: ScanWindow{Attempt: 2, StartUTCns: 20, EndUTCns: 21, ElapsedNS: 1},
				OwnerKind:  "capture",
			}, &BackupLinePendingOut{AtUTCns: 25})
		}},
		{kind: "applied", op: "op:applied", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			// The chain the record installs: the pre-image and the tool
			// node are new, the visible image reuses the tool node.
			pre, tool := f.second.ID+1, f.second.ID+2
			return wrap(&AppliedAsk{
				Project: operationProject, Obligation: f.obligation, CaptureOp: "op:prepare",
				Copy: f.copyState(), Head: f.second.ID, PreImage: pre,
				ToolImage: NodeImage{Kind: "new", NodeID: tool, Tree: f.treeSecond},
				K:         tool,
				Observed: Observation{
					BaseTree: f.treeFirst, ResultTree: f.treeSecond, ClassificationTree: f.treeFirst,
					Window: ScanWindow{Attempt: 2, StartUTCns: 20, EndUTCns: 21, ElapsedNS: 1},
				},
				ToolFactsTree:    f.treeSecond,
				PostWindow:       ScanWindow{Attempt: 2, StartUTCns: 20, EndUTCns: 21, ElapsedNS: 1},
				ExecutionOutcome: "completed", Route: "normal",
				VisibleImage: NodeImage{Kind: "existing", NodeID: tool, Tree: f.treeSecond},
				BindingEffect: &BindEffect{
					Reason: "apply", CopyID: f.copyID,
					NewR:          Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"},
					NewGeneration: 1,
					NewV:          VersionRef{LineID: f.second.Line, NodeID: tool},
					Thread:        f.thread(),
					ExpectedAfter: Expectation{CopyID: f.copyID, ExpectedLine: f.second.Line, ExpectedGeneration: 1, AnchorNode: tool},
				},
			}, &AppliedOut{AtUTCns: 26, NewNodes: []NodeID{pre, tool}, Node: tool, Line: f.second.Line, Generation: 1})
		}},
	}
}

package fileversion

import "testing"

// The cases below cover the kinds of the switch lane, the directory change,
// the relocation and the redirect and notification lanes.

// switchKindCases returns the cases of the switch side of the catalog.
func switchKindCases() []kindCase {
	return []kindCase{
		{kind: "switch_request", op: "op:switch", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(f.switchRequestAsk("op:switch", f.first.ID))
		}},
		{kind: "restore_prepared", op: "op:restore", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&RestorePreparedAsk{
				Project:   operationProject,
				SourceRef: holderRef(t, f.store, "op:switch", "switch_request"),
				SourceC:   f.copyState(), OldG: 1, NewG: 2,
				P: f.first.ID, TargetV: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
				Selection: Selection{
					Action: "whole", TargetV: VersionRef{LineID: f.second.Line, NodeID: f.second.ID}, Route: "lineHead",
				},
				SourceScope: Scope{RuleVersion: 1}, TargetScope: Scope{RuleVersion: 1},
				Seal:           f.planSeal(),
				SiteBeforeTree: f.treeSecond,
				Consent: Consent{
					Principal: "model", DecisionID: "decision-1", ActorT: f.thread(),
					SourceR:         Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"},
					SourceC:         f.copyState(),
					SourceV:         VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
					SourceTree:      f.treeSecond,
					TargetV:         VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
					SelectionDigest: "digest-1", ScopeHash: "scope-1", SealDigest: "digest-1", ExpiresUTCns: 1000,
				},
				ReservationIDs: []string{"res-2"},
			}, &RestorePreparedOut{AtUTCns: 43, PrivateNode: f.first.ID, SpareLine: 902, NewLine: 903})
		}},
		{kind: "restore_observed", op: "op:restore-observed", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&RestoreObservedAsk{
				Project:  operationProject,
				OwnerRef: holderRef(t, f.store, "op:restore", "restore_prepared"),
				Attempt:  1, Row: 0,
				Registration: Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"},
				Copy:         f.copyState(),
				ObservedF:    &FileState{Type: "regular", Blob: blobPtr(contentHash([]byte("one")).String()), Size: 3, Mode: 0o644},
				Identity:     "id-1", Side: "before",
			}, &RestoreObservedOut{AtUTCns: 44})
		}},
		{kind: "restore_direction", op: "op:restore-direction", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&RestoreDirectionAsk{
				Project:     operationProject,
				PreparedRef: holderRef(t, f.store, "op:restore", "restore_prepared"),
				Owner:       Owner{HolderID: "holder-1", ClaimEpoch: 1},
				DecisionID:  "decision-3", Direction: "forward",
				SiteCheck: EndCheck{
					Direction: "forward", ScopeHash: "scope-1",
					Seal:            f.planSeal(),
					ObservationTree: f.treeSecond,
					Window:          ScanWindow{Attempt: 1, StartUTCns: 10, EndUTCns: 11, ElapsedNS: 1},
				},
				Consent: Consent{
					Principal: "model", DecisionID: "decision-3", ActorT: f.thread(),
					SourceR:         Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"},
					SourceC:         f.copyState(),
					SourceV:         VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
					SourceTree:      f.treeSecond,
					TargetV:         VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
					SelectionDigest: "digest-1", ScopeHash: "scope-1", SealDigest: "digest-1", ExpiresUTCns: 1000,
				},
			}, &RestoreDirectionOut{AtUTCns: 45})
		}},
		{kind: "switch_commit", op: "op:switch-commit", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&SwitchCommitAsk{
				Project:     operationProject,
				PreparedRef: holderRef(t, f.store, "op:restore", "restore_prepared"),
				EndCheck: EndCheck{
					Direction: "forward", ScopeHash: "scope-1",
					Seal:             f.planSeal(),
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
				},
			}, &SwitchCommitOut{AtUTCns: 46, Generation: 2, Node: f.first.ID, Line: f.second.Line})
		}}, {kind: "redirect_freeze", op: "op:redirect", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&RedirectFreezeAsk{
				Project: operationProject, RedirectID: "redirect-1", Obligation: f.obligation,
				HostRunNo: 1, Thread: f.thread(), Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1},
				SourceC: f.copyState(), SourceV: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
				OpeningOp: "op:obligation", SaveOp: "op:save", Stage: "W", Frozen: true,
			}, &RedirectFreezeOut{AtUTCns: 55})
		}},
		{kind: "redirect_token", op: "op:redirect-token", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&RedirectTokenAsk{
				Project: operationProject, RedirectID: "redirect-1", Obligation: f.obligation,
				Thread: f.thread(), HostRunNo: 1,
				StartRef: holderRef(t, f.store, "op:run-established", "run_established"),
				LastC:    f.copyState(), Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1},
				OriginalToken: SessionToken{ThreadID: "th-1", RunID: "run-1", ExpectedHead: int64(f.second.ID)},
				ExitRef:       holderRef(t, f.store, "op:run-exit", "run_exit"),
				Stage:         "P", Frozen: true,
			}, &RedirectTokenOut{AtUTCns: 56})
		}},
		{kind: "redirect_decision", op: "op:redirect-decision", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&RedirectDecisionAsk{
				Project: operationProject, DecisionID: "decision-6", RedirectID: "redirect-1",
				Obligation: f.obligation, Thread: f.thread(), Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1},
				LastC:    f.copyState(),
				StartRef: holderRef(t, f.store, "op:run-established", "run_established"),
				Choice:   "redirect", ExactTarget: "/tmp/other",
			}, &RedirectDecisionOut{AtUTCns: 57})
		}},
		{kind: "redirect_confirmed", op: "op:redirect-confirmed", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&RedirectConfirmedAsk{
				Project: operationProject, RedirectID: "redirect-1", Obligation: f.obligation,
				Thread: f.thread(), HostRunNo: 1, Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1},
				LastC: f.copyState(), Origin: "session", DecisionID: "decision-6",
				StartRef:    refPtr(holderRef(t, f.store, "op:run-established", "run_established")),
				TerminalRef: refPtr(holderRef(t, f.store, "op:run-exit", "run_exit")),
				Stage:       "D", Frozen: true,
			}, &RedirectConfirmedOut{AtUTCns: 58})
		}},
		{kind: "outbox_pause", op: "op:outbox-pause", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&OutboxPauseAsk{
				Project: operationProject, NotificationID: "note-1",
				BindRef: holderRef(t, f.store, "op:bind", "bind"),
				Thread:  f.thread(), CopyID: f.copyID, Generation: 1, AttemptNo: 1,
				Reason: "offline", Error: ErrDetail{Code: "offline", Phase: "notify"},
			}, &OutboxPauseOut{AtUTCns: 59})
		}},
		{kind: "outbox_ack", op: "op:outbox-ack", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&OutboxAckAsk{
				Project: operationProject, NotificationID: "note-1",
				BindRef: holderRef(t, f.store, "op:bind", "bind"),
				Thread:  f.thread(), CopyID: f.copyID, Generation: 1, QueuedID: "queue-1",
				SessionRef: SessionRef{
					Thread: f.thread(), Seq: 1, RecordID: "rec-1", Kind: "tool_call", Schema: 1, PayloadSHA256: "payload-1",
				},
			}, &OutboxAckOut{AtUTCns: 60})
		}},
	}
}

package fileversion

import "testing"

// The cases below cover the kinds of the switch lane, the directory change,
// the relocation and the redirect and notification lanes.

// switchCatalogState reads the binding the copy of the fixture shows, the
// head of its line and the expectation of its thread at this point of the
// chain.
func switchCatalogState(t *testing.T, f *operationFixture) (VersionRef, VersionRef, Expectation) {
	t.Helper()
	var shown, head VersionRef
	var expectation Expectation
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		copy := idx.ext.copies[f.copyID]
		shown = VersionRef{LineID: copy.Line, NodeID: copy.Node}
		head = VersionRef{LineID: copy.Line, NodeID: idx.lines[copy.Line].Head}
		expectation = idx.ext.threads[threadKey(f.thread())]
		return nil
	}))
	return shown, head, expectation
}

// switchCatalogSeal is the seal of the plan part of the switch of the
// catalog chain: the rows of the fixture, sealed under the plan of the
// switch operation.
func switchCatalogSeal(t *testing.T, f *operationFixture) PlanSeal {
	t.Helper()
	seal, err := SealPlanRows(string(switchPlanOp("op:switch")), f.planRows())
	requireOK(t, err)
	return seal
}

// switchKindCases returns the cases of the switch side of the catalog.
func switchKindCases() []kindCase {
	return []kindCase{
		{kind: "switch_request", op: "op:switch", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			// The request records the binding the copy shows at that point
			// of the chain and targets the head of its line: the commit of
			// the head route compares both again.
			shown, head, _ := switchCatalogState(t, f)
			ask, out := f.switchRequestAsk("op:switch", head.NodeID)
			ask.Base.Version, ask.Base.Expectation.AnchorNode = shown, shown.NodeID
			return wrap(ask, out)
		}},
		{kind: "restore_prepared", op: "op:restore", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			// The preparation names the boundary save of the source, and
			// the save names the request it answers.
			shown, head, _ := switchCatalogState(t, f)
			// The plan of the switch is sealed in its part before the
			// preparation names the seal.
			appendRecord(t, f.store, "op:switch:plan", &PlanPartAsk{
				Project: operationProject, OwnerOp: "op:switch", PlanID: string(switchPlanOp("op:switch")),
				Index: 0, Rows: f.planRows(),
			}, &PlanPartOut{AtUTCns: 41, Digest: planPartDigest(f.planRows()), RowCount: uint64(len(f.planRows()))})
			window := ScanWindow{Attempt: 1, StartUTCns: 10, EndUTCns: 11, ElapsedNS: 1}
			appendRecord(t, f.store, "op:switch:source", &BoundarySavedAsk{
				Project: operationProject, Obligation: f.obligation, Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1},
				Copy: f.copyState(), SaveOp: "op:save", Route: "sourceHead",
				SourceV:      shown,
				ExpectedHead: shown.NodeID, ScanWindows: []ScanWindow{window}, Window: window,
				Image:      &NodeImage{Kind: "existing", NodeID: shown.NodeID, Tree: nodeTreeHash(t, f.store, shown.NodeID)},
				RequestRef: refPtr(holderRef(t, f.store, "op:switch", "switch_request")),
			}, &BoundarySavedOut{AtUTCns: 42, Node: shown.NodeID, Line: shown.LineID})
			return wrap(&RestorePreparedAsk{
				Project:   operationProject,
				SourceRef: holderRef(t, f.store, "op:switch:source", "boundary_saved"),
				SourceC:   f.copyState(), OldG: 1, NewG: 2,
				P: shown.NodeID, TargetV: head,
				Selection: Selection{
					Action: "whole", TargetV: head, Route: "lineHead",
				},
				SourceScope: Scope{RuleVersion: 1}, TargetScope: Scope{RuleVersion: 1},
				Seal:           switchCatalogSeal(t, f),
				SiteBeforeTree: f.treeSecond,
				Consent: Consent{
					Principal: "model", DecisionID: "decision-1", ActorT: f.thread(),
					SourceR:         Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"},
					SourceC:         f.copyState(),
					SourceV:         VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
					SourceTree:      f.treeSecond,
					TargetV:         VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
					SelectionDigest: "digest-1", ScopeHash: "scope-1", SealDigest: "digest-1", ExpiresUTCns: 1000,
					ModelGrant: &Grant{GrantID: "grant-1", Request: RequestAttempt{HostRunNo: 1, Thread: f.thread(), Round: 0, Attempt: 1}},
					Call:       &ToolCall{Request: RequestAttempt{HostRunNo: 1, Thread: f.thread(), Round: 0, Attempt: 1}},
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
			// The commit lands the preparation of the head route: the copy
			// moves to the target, which is the head of its line, and the
			// duty of the switch follows the generation.
			shown, head, expectation := switchCatalogState(t, f)
			registration := Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"}
			version := shown
			saveOp := OperationID("op:save")
			oldGeneration := expectation.ExpectedGeneration
			return wrap(&SwitchCommitAsk{
				Project:     operationProject,
				PreparedRef: holderRef(t, f.store, "op:restore", "restore_prepared"),
				EndCheck: EndCheck{
					Direction: "forward", ScopeHash: "scope-1",
					Seal:             switchCatalogSeal(t, f),
					ObservationTree:  f.treeSecond,
					ReceiptSetDigest: switchReceiptSetDigest(nil), ControlSetDigest: "controls-1",
					Window:             ScanWindow{Attempt: 1, StartUTCns: 10, EndUTCns: 11, ElapsedNS: 1},
					RootRegistrationID: "reg-1",
				},
				ResultNode: head.NodeID,
				VisibleI:   NodeImage{Kind: "existing", NodeID: head.NodeID, Tree: nodeTreeHash(t, f.store, head.NodeID), Role: "restoreResult"},
				LineEffect: LineEffect{Kind: "requireHead", Line: head.LineID, Head: head.NodeID},
				Bind: BindPlus{
					Reason: "switch", CopyID: f.copyID,
					OldR: &registration, NewR: registration,
					OldGeneration: &oldGeneration, NewGeneration: oldGeneration + 1,
					OldV: &version, NewV: head,
					Thread:         f.thread(),
					ExpectedBefore: &expectation,
					ExpectedAfter:  Expectation{CopyID: f.copyID, ExpectedLine: head.LineID, ExpectedGeneration: oldGeneration + 1, AnchorNode: head.NodeID},
					DecisionID:     "decision-1", OldAttachment: "lineHead", NewAttachment: "lineHead",
					GuardQ: &RequestAttempt{HostRunNo: 1, Thread: f.thread(), Round: 0, Attempt: 1},
					DutyEffect: &DutyEffect{
						Obligation: f.obligation,
						OldC:       CopyState{CopyID: f.copyID, RegistrationID: "reg-1", Generation: oldGeneration},
						NewC:       CopyState{CopyID: f.copyID, RegistrationID: "reg-1", Generation: oldGeneration + 1},
						OldSaveOp:  &saveOp,
					},
				},
			}, &SwitchCommitOut{AtUTCns: 46, Generation: oldGeneration + 1, Node: head.NodeID, Line: head.LineID})
		}}, {kind: "redirect_freeze", op: "op:redirect", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			// The claim above moved the duty to epoch 2; the freeze names
			// the holder that holds the seat now.
			return wrap(&RedirectFreezeAsk{
				Project: operationProject, RedirectID: "redirect-1", Obligation: f.obligation,
				HostRunNo: 1, Thread: f.thread(), Owner: Owner{HolderID: "holder-1", ClaimEpoch: 2},
				SourceC: f.copyState(), SourceV: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
				OpeningOp: "op:obligation", SaveOp: "op:save", Stage: "W", Frozen: true,
			}, &RedirectFreezeOut{AtUTCns: 55})
		}},
		{kind: "redirect_token", op: "op:redirect-token", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			// The token is the one the exit record of this duty kept: the
			// exit of the chain carries no token, so the duty records a
			// joined exit with the original credential here.
			token := SessionToken{ThreadID: "th-1", RunID: "run-1", ExpectedHead: int64(f.second.ID)}
			appendRecord(t, f.store, "op:redirect-exit", &RunExitAsk{
				Project: operationProject, Obligation: f.obligation,
				Owner: Owner{HolderID: "holder-1", ClaimEpoch: 2},
				LastC: f.currentCopy(t), ExitToken: token.Encode(), ExitClass: "cancelled",
			}, &RunExitOut{AtUTCns: 55})
			start := holderRef(t, f.store, "op:run-established", "run_established")
			return wrap(&RedirectTokenAsk{
				Project: operationProject, RedirectID: "redirect-1", Obligation: f.obligation,
				Thread: f.thread(), HostRunNo: 1,
				StartRef: start,
				LastC:    f.currentCopy(t), Owner: Owner{HolderID: "holder-1", ClaimEpoch: 2},
				OriginalToken: token,
				ExitRef:       holderRef(t, f.store, "op:redirect-exit", "run_exit"),
				Stage:         "P", Frozen: true,
			}, &RedirectTokenOut{AtUTCns: 56})
		}},
		{kind: "redirect_decision", op: "op:redirect-decision", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&RedirectDecisionAsk{
				Project: operationProject, DecisionID: "decision-6", RedirectID: "redirect-1",
				Obligation: f.obligation, Thread: f.thread(), Owner: Owner{HolderID: "holder-1", ClaimEpoch: 2},
				LastC:       f.currentCopy(t),
				StartRef:    holderRef(t, f.store, "op:run-established", "run_established"),
				Choice:      DecisionSettleInspectedRun,
				ExactTarget: SessionToken{ThreadID: "th-1", RunID: "run-1", ExpectedHead: int64(f.second.ID)}.Encode(),
			}, &RedirectDecisionOut{AtUTCns: 57})
		}},
		{kind: "redirect_confirmed", op: "op:redirect-confirmed", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&RedirectConfirmedAsk{
				Project: operationProject, RedirectID: "redirect-1", Obligation: f.obligation,
				Thread: f.thread(), HostRunNo: 1, Owner: Owner{HolderID: "holder-1", ClaimEpoch: 2},
				LastC: f.currentCopy(t), Origin: RedirectOriginalCancel, DecisionID: "decision-6",
				StartRef: refPtr(holderRef(t, f.store, "op:run-established", "run_established")),
				ExitRef:  refPtr(holderRef(t, f.store, "op:redirect-exit", "run_exit")),
				Stage:    RedirectStageS, Frozen: true,
			}, &RedirectConfirmedOut{AtUTCns: 58})
		}},
		{kind: "outbox_pause", op: "op:outbox-pause", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			// The pause names the head of the queue of the copy: the bind that
			// queued the notice is appended here, at the generation the copy
			// is at, and the pause follows it.
			ref, notice := catalogNotice(t, f)
			return wrap(&OutboxPauseAsk{
				Project: operationProject, NotificationID: notice.NotificationID,
				BindRef: ref, Thread: notice.Thread, CopyID: notice.CopyID, Generation: notice.Generation,
				AttemptNo: 1, Reason: PauseConfirmationFailed,
				Error: ErrDetail{Code: PauseConfirmationFailed, Phase: "notify"},
			}, &OutboxPauseOut{AtUTCns: 59})
		}},
		{kind: "outbox_ack", op: "op:outbox-ack", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			ref, notice := catalogNotice(t, f)
			return wrap(&OutboxAckAsk{
				Project: operationProject, NotificationID: notice.NotificationID,
				BindRef: ref, Thread: notice.Thread, CopyID: notice.CopyID, Generation: notice.Generation,
				QueuedID: "queue-1",
				SessionRef: SessionRef{
					Thread: notice.Thread, Seq: 1, RecordID: "queue-1", Kind: "input_queued", Schema: 2,
					PayloadSHA256: queuedPayloadDigest(notice.ExactText),
				},
			}, &OutboxAckOut{AtUTCns: 60})
		}},
	}
}

// catalogNotice appends the bind that queues the notice the outbox cases
// of the catalog deliver, and returns the reference of the bind with the
// notice. The bind adopts the generation the copy is at, because the
// catalog binds the copy more than once; the notice names the generation
// it finds. The second case finds the bind the first one appended.
func catalogNotice(t *testing.T, f *operationFixture) (RecordRef, OutboxItem) {
	t.Helper()
	const op = "op:bind-notice"
	if _, ok := f.store.idx.ext.records[recordKey(op, "bind")]; ok {
		var ask BindAsk
		requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
			return decodeCanonicalShape(idx.receipts[receiptKey{op, "bind"}].ask, &ask)
		}))
		return holderRef(t, f.store, op, "bind"), *ask.Effect.Outbox
	}
	shown, _, expectation := switchCatalogState(t, f)
	generation := f.currentCopy(t).Generation
	id := string(ChildOperationID(OperationID(op), "ui-notice", 0))
	notice := OutboxItem{
		NotificationID: id, OperationID: op, Thread: f.thread(), CopyID: f.copyID, Generation: generation,
		OldLine: shown.LineID, NewLine: shown.LineID, TargetNode: shown.NodeID,
		TemplateVersion: switchNoticeTemplate, IdempotencyKey: switchNoticeKey(operationProject, f.thread(), id),
	}
	text, err := renderSwitchNotice(operationProject, 1, &notice)
	requireOK(t, err)
	notice.ExactText = text
	appendRecord(t, f.store, op, &BindAsk{
		Project: operationProject,
		Effect: BindEffect{
			Reason: BindCauseAdopt, CopyID: f.copyID,
			NewR:          Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"},
			NewGeneration: generation, NewV: shown, Thread: f.thread(), ExpectedAfter: expectation,
			Outbox: &notice,
		},
	}, &BindOut{AtUTCns: 58, Generation: generation})
	return holderRef(t, f.store, op, "bind"), notice
}

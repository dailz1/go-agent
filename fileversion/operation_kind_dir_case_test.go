package fileversion

import "testing"

// The cases below cover the kinds of the directory change and of the
// relocation of a registration.

// dirKindCases returns the cases of the directory change and the relocation.
func dirKindCases() []kindCase {
	return []kindCase{
		{kind: "dir_intent", op: "op:dir-intent", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&DirIntentAsk{
				Project:   operationProject,
				SourceRef: holderRef(t, f.store, "op:switch", "switch_request"),
				// The registration the intent names is the root of the source
				// copy, and the copy is the one the ledger holds now.
				Registration: Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"},
				Copy:         f.currentCopy(t),
				P:            f.first.ID,
				TargetV:      VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
				TargetScope:  Scope{RuleVersion: 1},
				Seal:         PlanSeal{PlanID: "plan-2", PartCount: 1, RowCount: 1, Digest: "digest-2"},
				Consent: Consent{
					Principal: "model", DecisionID: "decision-4", ActorT: f.thread(),
					SourceR:         Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"},
					SourceC:         f.currentCopy(t),
					SourceV:         VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
					SourceTree:      f.treeSecond,
					TargetV:         VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
					SelectionDigest: "digest-2", ScopeHash: "scope-1", SealDigest: "digest-2", ExpiresUTCns: 1000,
				},
				Destination: Destination{CanonicalPath: "/tmp/other", ExistingAncestorPath: "/tmp"},
				NewCopyID:   "copy-2",
				NewT:        ThreadRef{StoreNamespace: "ns", ThreadID: "th-2"},
				NewLineName: "other",
			}, &DirIntentOut{AtUTCns: 47, IntentID: "intent-1", NewCopyCodes: []uint64{2}, CopyCode: 2, Line: f.second.Line})
		}},
		{kind: "dir_handoff", op: "op:dir-handoff", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&DirHandoffAsk{
				Project:   operationProject,
				IntentRef: holderRef(t, f.store, "op:dir-intent", "dir_intent"),
				Owner:     Owner{HolderID: "holder-1", ClaimEpoch: 1},
				SourceC:   f.copyState(),
			}, &DirHandoffOut{AtUTCns: 48})
		}},
		{kind: "dir_prepare", op: "op:dir-prepare", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&DirPrepareAsk{
				Project:        operationProject,
				IntentRef:      holderRef(t, f.store, "op:dir-intent", "dir_intent"),
				HandoffRef:     holderRef(t, f.store, "op:dir-handoff", "dir_handoff"),
				SourceR:        Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"},
				SourceC:        f.copyState(),
				Destination:    Destination{CanonicalPath: "/tmp/other", ExistingAncestorPath: "/tmp"},
				Seal:           PlanSeal{PlanID: "plan-2", PartCount: 1, RowCount: 1, Digest: "digest-2"},
				ReservationIDs: []string{"res-3"},
			}, &DirPrepareOut{AtUTCns: 49})
		}},
		{kind: "dir_identity", op: "op:dir-identity", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			return wrap(&DirIdentityAsk{
				Project:        operationProject,
				PrepareRef:     holderRef(t, f.store, "op:dir-prepare", "dir_prepare"),
				ComponentIndex: 0,
				ParentIdentity: "parent-1",
				CanonicalPath:  "/tmp/other",
				FsID:           "fs-1",
				HandleType:     "dir",
			}, &DirIdentityOut{AtUTCns: 50})
		}},
		{kind: "dir_complete", op: "op:dir-complete", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			// The new copy of the intent is installed before the completion
			// publishes it; the completion binds it at the head of the new
			// line on the new thread of the intent.
			// The catalog commits on the line after the intent; the copy
			// is installed at the node below and the completion pins the
			// head the line has when it lands.
			head := f.store.idx.lines[f.second.Line].Head
			opened := commitNode(t, f.store, "op:dir-line", NodeRequest{NewLine: "other", Parent: head})
			appendRecord(t, f.store, "op:dir-copy", &CopyRegisterAsk{
				Project: operationProject, CopyID: "copy-2", Visibility: "unpublished", ScopeHash: "scope-1",
				Registration:      &Registration{RegistrationID: "reg-2", CanonicalPath: "/tmp/other", FsID: "fs-1", HandleType: "dir"},
				InitialV:          VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
				BaselineImage:     NodeImage{Kind: "existing", NodeID: f.second.ID, Tree: f.treeSecond},
				DirectoryIntentID: "op:dir-intent",
			}, &CopyRegisterOut{AtUTCns: 50, Generation: 1, CopyCode: 2, Node: f.second.ID, Line: f.second.Line})
			return wrap(&DirCompleteAsk{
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
			}, &DirCompleteOut{AtUTCns: 51, CopyCode: 2, Line: opened.Line})
		}},
		{kind: "operation_cancel", op: "op:cancel", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			// A request of its own: the switch of the catalog landed already,
			// and a landed switch is never cancelled.
			shown, head, _ := switchCatalogState(t, f)
			request, requestOut := f.switchRequestAsk("op:withdrawn", head.NodeID)
			request.Base.Version, request.Base.Expectation.AnchorNode = shown, shown.NodeID
			requestOut.RequestID = "req-withdrawn"
			appendRecord(t, f.store, "op:withdrawn", request, requestOut)
			return wrap(&OperationCancelAsk{
				Project:    operationProject,
				OwnerRef:   holderRef(t, f.store, "op:withdrawn", "switch_request"),
				DecisionID: "decision-5",
				Owner:      Owner{HolderID: "holder-1", ClaimEpoch: 1},
				Reason:     "cancelled",
			}, &OperationCancelOut{AtUTCns: 52})
		}},
		{kind: "rehome_prepared", op: "op:rehome", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			// A move of the copy the ledger holds right now: the same copy at
			// the next generation under a fresh registration, the marker kept.
			old := f.currentCopy(t)
			var oldR Registration
			requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
				oldR = idx.ext.copies[f.copyID].Registration
				return nil
			}))
			marker := FileState{Type: "regular", Blob: blobPtr(contentHash([]byte("one")).String()), Size: 3, Mode: 0o644}
			return wrap(&RehomePreparedAsk{
				Project: operationProject, Kind: "move",
				OldR: oldR,
				OldC: old, OldV: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
				ActorT: f.thread(),
				OldE:   Expectation{CopyID: f.copyID, ExpectedLine: f.second.Line, ExpectedGeneration: old.Generation, AnchorNode: f.second.ID},
				CandidateR: Registration{RegistrationID: "reg-3", CanonicalPath: "/tmp/moved", FsID: "fs-1", HandleType: "dir",
					PersistentRootHandle: "1:2", MarkerID: "0123456789abcdef0123456789abcdef"},
				DestCopyID: f.copyID, ScopeHash: "scope-1",
				BaselineI: NodeImage{Kind: "existing", NodeID: f.second.ID, Tree: f.treeSecond},
				Observation: Observation{
					BaseTree: f.treeFirst, ResultTree: f.treeSecond, ClassificationTree: f.treeFirst,
					Window: ScanWindow{Attempt: 1, StartUTCns: 10, EndUTCns: 11, ElapsedNS: 1},
				},
				StopRef:        holderRef(t, f.store, "op:stopped", "stopped"),
				ConfirmationID: "confirm-1",
				OldMarkerF:     marker,
				NewMarkerF:     marker,
			}, &RehomePreparedOut{AtUTCns: 53})
		}},
		{kind: "rehome_commit", op: "op:rehome-commit", build: func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut) {
			old := f.currentCopy(t)
			return wrap(&RehomeCommitAsk{
				Project:    operationProject,
				PrepareRef: holderRef(t, f.store, "op:rehome", "rehome_prepared"),
				CandidateR: Registration{RegistrationID: "reg-3", CanonicalPath: "/tmp/moved", FsID: "fs-1", HandleType: "dir",
					PersistentRootHandle: "1:2", MarkerID: "0123456789abcdef0123456789abcdef"},
				MarkerCheck: EndCheck{
					Direction: "forward", ScopeHash: "scope-1",
					ObservationTree: f.treeSecond,
					Window:          ScanWindow{Attempt: 1, StartUTCns: 10, EndUTCns: 11, ElapsedNS: 1},
				},
				ContentCheckRef: holderRef(t, f.store, "op:applied", "applied"),
				Bind: BindPlus{
					Reason: "relocate", CopyID: f.copyID,
					NewR:          Registration{RegistrationID: "reg-3", CanonicalPath: "/tmp/moved", FsID: "fs-1", HandleType: "dir"},
					NewGeneration: old.Generation + 1,
					NewV:          VersionRef{LineID: f.second.Line, NodeID: f.first.ID},
					Thread:        f.thread(),
					ExpectedAfter: Expectation{CopyID: f.copyID, ExpectedLine: f.second.Line, ExpectedGeneration: old.Generation + 1, AnchorNode: f.first.ID},
				},
				LineEffect: LineEffect{Kind: "compareAdvance", Line: f.second.Line, ExpectedHead: f.second.ID, NewHead: f.first.ID},
			}, &RehomeCommitOut{AtUTCns: 54, Generation: old.Generation + 1})
		}}}
}

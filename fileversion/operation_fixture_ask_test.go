package fileversion

import (
	"testing"
)

// obligationOpenAsk is the ask and the result of the managed obligation.
func (f *operationFixture) obligationOpenAsk() (*ObligationOpenAsk, *ObligationOpenOut) {
	f.obligationAsk = &ObligationOpenAsk{
		Project:          operationProject,
		Obligation:       f.obligation,
		Thread:           f.thread(),
		Copy:             f.copyState(),
		Version:          VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
		Owner:            Owner{HolderID: "holder-1", ClaimEpoch: 1},
		Mode:             "managed",
		ThreadHeadBefore: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
		PrepareOp:        "op:prepare",
		SaveOp:           "op:save",
		InputPrefix:      "hello",
	}
	return f.obligationAsk, &ObligationOpenOut{
		AtUTCns: 3, NewRunNos: []uint64{1}, HostRunNo: 1, Node: f.second.ID,
	}
}

// openObligation opens the managed obligation of the fixture.
func (f *operationFixture) openObligation(t *testing.T) {
	t.Helper()
	ask, out := f.obligationOpenAsk()
	appendRecord(t, f.store, "op:obligation", ask, out)
}

// reserveStage gives the fixture the capacity reservation of a private
// area.
//
// The save intents of the program lane name the reservation of their
// private area, and a stage that names none is no private area.
func (f *operationFixture) reserveStage(t *testing.T, id string) {
	t.Helper()
	found := false
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		_, found = idx.ext.reservations[id]
		return nil
	}))
	if found {
		return
	}
	appendRecord(t, f.store, "op:reserve:"+id, &ReserveAsk{
		Project: operationProject, OwnerOp: "op:obligation",
		Allocations: []Allocation{{
			ReservationID: id, FsID: "fs-1", Class: "stage",
			ArenaID: "arena-1", AllocatedBytes: 4096, AllocatedInodes: 8,
		}},
	}, &ReserveOut{AtUTCns: 9, ReservationIDs: []string{id}})
}

// prepare appends the preparation that admits one tool call. It pins the
// head, the pre-image and the observation of the fixture.
func (f *operationFixture) prepare(t *testing.T, op string) {
	t.Helper()
	f.prepareWith(t, op, f.first.ID)
}

// prepareNew appends the preparation whose pre-image is a tree the applied
// record installs later. The pre-image is not a node yet, so the
// preparation pins the tree and the head alone.
func (f *operationFixture) prepareNew(t *testing.T, op string) {
	t.Helper()
	ask := f.preparedAskWith(f.first.ID, f.treeFirst)
	ask.PreImage = NodeImage{Kind: "new", Parent: f.second.ID, Tree: f.treeFirst}
	appendRecord(t, f.store, op, ask, &PreparedOut{AtUTCns: 4, SpareLine: 900})
}

// prepareWith appends the preparation with the given pre-image.
func (f *operationFixture) prepareWith(t *testing.T, op string, preImage NodeID) {
	t.Helper()
	appendRecord(t, f.store, op, f.preparedAskWith(preImage, f.treeFirst), &PreparedOut{
		AtUTCns: 4, SpareLine: 900, Node: preImage,
	})
}

// preparedAsk returns the ask of a preparation whose observation roots the
// given tree.
func (f *operationFixture) preparedAskWith(preImage NodeID, base string) *PreparedAsk {
	return &PreparedAsk{
		Project:    operationProject,
		Obligation: f.obligation,
		Copy:       f.copyState(),
		Call: ToolCall{
			Request:         RequestAttempt{HostRunNo: 1, Thread: f.thread(), Round: 1, Attempt: 1},
			DispatchOrdinal: 1, CallID: "call-1", RegistrationID: "reg-1",
			ToolName: "edit", ArgsByteLength: 2, ArgsSHA256: "args-1",
		},
		Range:    ScanRange{Kind: "targets", ScopeHash: "scope-1"},
		Window:   ScanWindow{Attempt: 1, StartUTCns: 10, EndUTCns: 11, ElapsedNS: 1},
		SourceV:  VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
		Head:     f.second.ID,
		PreImage: NodeImage{Kind: "existing", NodeID: preImage, Tree: f.treeFirst},
		PreObservation: Observation{
			BaseTree: base, ResultTree: f.treeFirst, ClassificationTree: f.treeFirst,
			Window: ScanWindow{Attempt: 1, StartUTCns: 10, EndUTCns: 11, ElapsedNS: 1},
		},
		Grant: Grant{
			GrantID: "grant-1", Request: RequestAttempt{HostRunNo: 1, Thread: f.thread(), Round: 1, Attempt: 1},
			RegistrationID: "reg-1", ArgsByteLength: 2, ArgsSHA256: "args-1",
			SourceC: f.copyState(), SourceV: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
			PlanOrScopeDigest: "scope-1", ExpiryUTCns: 1000,
		},
		Stop: StopEvidence{
			Method: "cgroup", IssuerID: "host", InstanceID: "inst-1", ExecutionDomain: "domain-1",
			ArmID: "arm-1", OperationID: "op:prepare", Copy: f.copyState(),
		},
		Limits:         CaptureLimits{MaxPaths: 10, MaxWrites: 10, MaxFileBytes: 1024},
		ReservationIDs: []string{"res-1"},
	}
}

// preparedAsk returns the ask of a preparation of the fixture.
func (f *operationFixture) preparedAsk() *PreparedAsk {
	return f.preparedAskWith(f.first.ID, f.treeFirst)
}

// switchRequestAsk is the ask and the result of the switch request.
func (f *operationFixture) switchRequestAsk(op string, target NodeID) (*SwitchRequestAsk, *SwitchRequestOut) {
	return &SwitchRequestAsk{
		Project: operationProject,
		Base: SwitchBase{
			Registration: Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"},
			Copy:         f.copyState(),
			Thread:       f.thread(),
			Expectation:  Expectation{CopyID: f.copyID, ExpectedLine: f.second.Line, ExpectedGeneration: 1, AnchorNode: f.second.ID},
			Version:      VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
			Attachment:   "lineHead",
			Owner:        Owner{HolderID: "holder-1", ClaimEpoch: 1},
			ScopeHash:    "scope-1",
		},
		Selection: Selection{Action: "whole", TargetV: VersionRef{LineID: f.second.Line, NodeID: target}, Route: "lineHead"},
		FrontEnd:  "model",
	}, &SwitchRequestOut{AtUTCns: 5, RequestID: "req-1"}
}

// switchRequest appends the request that starts a switch.
func (f *operationFixture) switchRequest(t *testing.T, op string, target NodeID) {
	t.Helper()
	ask, out := f.switchRequestAsk(op, target)
	appendRecord(t, f.store, op, ask, out)
}

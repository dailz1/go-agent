package fileversion

import (
	"errors"
	"math"
	"testing"
)

// The dirty version of a resident program: the bump that precedes a
// possible change of the resident state, the counter of the versions, the
// versions a paired commit clears and the versions it leaves.

// programDirty returns the dirty state of one program out of the ledger.
func programDirty(t *testing.T, s *Store, instance string) ProgramDirtyState {
	t.Helper()
	var out ProgramDirtyState
	requireOK(t, s.withReadIndex(t.Context(), func(idx *index) error {
		for _, summary := range programSummariesOf(idx) {
			if summary.InstanceID == instance {
				out = summary.Dirty
				return nil
			}
		}
		return errors.New("the program is not in the ledger")
	}))
	return out
}

// bumpDirty commits the dirty bump of one edit of the program.
func bumpDirty(t *testing.T, f *operationFixture, op string, previous, next uint64) {
	t.Helper()
	appendRecord(t, f.store, op, &DirtyBumpAsk{
		Project: operationProject, Obligation: f.obligation, CausingOp: "op:cause", Copy: f.copyState(),
		Program:         programInstance,
		PreviousVersion: previous, NewVersion: next,
	}, &DirtyBumpOut{AtUTCns: 12})
}

// finishRun closes the run of the fixture's obligation and pairs the
// ordinary files. It clears the versions the caller names.
func finishRun(t *testing.T, f *operationFixture, cleared []uint64) {
	t.Helper()
	appendRecord(t, f.store, "op:run-established", &RunEstablishedAsk{
		Project: operationProject, Obligation: f.obligation,
		StartRef:    holderRef(t, f.store, "op:obligation", "obligation_open"),
		Witness:     "directRequest",
		KernelRunID: "run-1",
	}, &RunEstablishedOut{AtUTCns: 20})
	appendRecord(t, f.store, "op:run-exit", &RunExitAsk{
		Project: operationProject, Obligation: f.obligation,
		Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, LastC: f.copyState(),
		ExitClass: "completed", FinalSentence: "done",
	}, &RunExitOut{AtUTCns: 21})
	appendRecord(t, f.store, "op:obligation-finish", &ObligationFinishAsk{
		Project: operationProject, Obligation: f.obligation,
		Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, LastC: f.copyState(),
		SaveOp: "op:save", Reason: "saved",
		OpeningRef: refPtr(holderRef(t, f.store, "op:run-established", "run_established")),
		EndObservation: &Observation{
			BaseTree: f.treeFirst, ResultTree: f.treeSecond, ClassificationTree: f.treeFirst,
			Window: ScanWindow{Attempt: 2, StartUTCns: 20, EndUTCns: 21, ElapsedNS: 1},
		},
		PairedImage:     &NodeImage{Kind: "existing", NodeID: f.first.ID, Tree: f.treeFirst},
		ClearedVersions: cleared,
	}, &ObligationFinishOut{AtUTCns: 22, Node: f.first.ID, Line: f.second.Line, Generation: 1})
}

// TestDirtyBeforeMutationAndExactPairedClear checks the dirty version of a
// resident program.
//
// The bump of a version is committed before the mutation that may change
// the resident state, a failed mutation leaves the version outstanding, a
// save does not reset the counter, and a paired commit clears only the
// versions it names.
func TestDirtyBeforeMutationAndExactPairedClear(t *testing.T) {
	f := newOperationFixture(t)
	openProgramBoundary(t, f)
	attachProgram(t, f, "op:attach", programInstance, programStateClean)
	state := programDirty(t, f.store, "prog-1")
	if !state.Clean || len(state.Outstanding) != 0 || state.High != 1 {
		t.Fatalf("the clean program is %v", state)
	}
	// The bump of the first edit is committed before the edit runs.
	bumpDirty(t, f, "op:dirty-1", 1, 2)
	bumpDirty(t, f, "op:dirty-2", 2, 3)
	state = programDirty(t, f.store, "prog-1")
	if state.Clean || state.High != 3 || len(state.Outstanding) != 2 {
		t.Fatalf("the dirty program is %v", state)
	}
	if state.Outstanding[0] != 2 || state.Outstanding[1] != 3 {
		t.Fatalf("the outstanding versions are %v", state.Outstanding)
	}
	// A save does not reset the counter: the high water stays where the
	// last bump left it.
	credential := ProgramCredential{
		CredentialID: "cred-1", Project: operationProject, Copy: f.copyState(),
		HostRunNo: 1, OperationID: "op:attempt", Program: programInstance,
		DirtyVersion: 3, ExportDirID: "stage-1",
	}
	ask := saveIntentAsk(t, f, credential)
	ask.High = 3
	appendRecord(t, f.store, "op:save", ask, &SaveIntentOut{AtUTCns: 13})
	state = programDirty(t, f.store, "prog-1")
	if state.High != 3 || len(state.Outstanding) != 2 {
		t.Fatalf("the saved program is %v", state)
	}
	// The paired commit clears only the versions it names.
	finishRun(t, f, []uint64{2})
	state = programDirty(t, f.store, "prog-1")
	if state.High != 3 || state.SavedThrough != 2 {
		t.Fatalf("the paired program is %v", state)
	}
	if len(state.Outstanding) != 1 || state.Outstanding[0] != 3 {
		t.Fatalf("the outstanding versions are %v", state.Outstanding)
	}
	if state.Clean {
		t.Fatal("a program with an outstanding version was served as clean")
	}
}

// TestDirtyVersionOverflowIsRefused checks that the counter of the versions
// cannot wrap.
func TestDirtyVersionOverflowIsRefused(t *testing.T) {
	if _, err := nextDirtyVersion(math.MaxUint64); err == nil {
		t.Fatal("the version after the highest one was accepted")
	}
	next, err := nextDirtyVersion(41)
	if err != nil || next != 42 {
		t.Fatalf("the version after 41 is %d (%v)", next, err)
	}
}

// TestUnpairedProgramOpensTheBaselineDuty checks the attach of a program
// without a paired point.
//
// The baseline duty holds the high water at one and the saved through mark
// at zero, so the version is outstanding until the first save pairs it.
func TestUnpairedProgramOpensTheBaselineDuty(t *testing.T) {
	f := newOperationFixture(t)
	openProgramBoundary(t, f)
	attachProgram(t, f, "op:attach", programInstance, programStateUnpaired)
	state := programDirty(t, f.store, "prog-1")
	if state.Clean || state.High != 1 || state.SavedThrough != 0 {
		t.Fatalf("the unpaired program is %v", state)
	}
	if len(state.Outstanding) != 1 || state.Outstanding[0] != 1 {
		t.Fatalf("the outstanding versions are %v", state.Outstanding)
	}
	// An independent directory is bound unloaded and holds no duty.
	attachProgram(t, f, "op:attach-empty", Program{InstanceID: "prog-2", EngineeringProjectID: "eng-2"}, programStateUnloaded)
	state = programDirty(t, f.store, "prog-2")
	if state.Clean || state.High != 0 || len(state.Outstanding) != 0 {
		t.Fatalf("the unloaded program is %v", state)
	}
}

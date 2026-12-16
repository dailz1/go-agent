package fileversion

import (
	"errors"
	"reflect"
	"testing"
)

// The program lane's contract: the adapter surface, the states it answers
// in, the identity of an instance and the credentials of an attempt.

// programInstance is the resident program of the tests.
var programInstance = Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"}

// openProgramBoundary opens the boundary duty of the program lane.
func openProgramBoundary(t *testing.T, f *operationFixture) {
	t.Helper()
	appendRecord(t, f.store, "op:boundary", &BoundaryOpenAsk{
		Project: operationProject, Obligation: programObligation, ParentO: &f.obligation,
		Purpose: "manualSave", Copy: f.copyState(),
		Version: VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
		Thread:  threadPtr(f.thread()), Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1},
		SaveOp: "op:save", LoadOp: "op:load",
	}, &BoundaryOpenOut{AtUTCns: 10, HostRunNo: 1})
}

// attachProgram attaches a resident program to the boundary duty.
func attachProgram(t *testing.T, f *operationFixture, op string, program Program, state string) {
	t.Helper()
	ask := &ProgramAttachAsk{
		Project: operationProject, Obligation: programObligation, Copy: f.copyState(),
		Program: program, State: state,
	}
	if state == programStateClean {
		ask.PairedNode = &f.first.ID
		ask.PairedTree = f.treeSecond
	}
	appendRecord(t, f.store, op, ask, &ProgramAttachOut{AtUTCns: 11})
}

// appendFailure appends a record that has to be refused and returns the
// error of the append.
func appendFailure(t *testing.T, s *Store, op string, ask RecordAsk, out RecordOut) error {
	t.Helper()
	_, _, err := s.AppendOperation(t.Context(), op, ask, out)
	return err
}

// TestProgramAdapterHasExactlyThreeMethods checks the shape of the adapter
// contract.
//
// The contract is Status, Save and Load. A fourth method would let an
// adapter change the resident state behind the managed path.
func TestProgramAdapterHasExactlyThreeMethods(t *testing.T) {
	contract := reflect.TypeOf((*ProgramAdapter)(nil)).Elem()
	if contract.NumMethod() != 3 {
		t.Fatalf("the adapter contract has %d methods, not 3", contract.NumMethod())
	}
	for _, name := range []string{"Status", "Save", "Load"} {
		if _, ok := contract.MethodByName(name); !ok {
			t.Errorf("the adapter contract has no %s method", name)
		}
	}
}

// TestStatusDistinguishesAttemptStates checks that the states of an
// instance or an attempt are told apart.
//
// The six states are the answers the contract defines. A state outside
// them is refused, and so is a status that answers for another instance,
// another engineering project, another operation or another dirty
// version.
func TestStatusDistinguishesAttemptStates(t *testing.T) {
	states := []string{
		ProgramStateUnused,
		ProgramStateRunning,
		ProgramStateQueued,
		ProgramStateSealedComplete,
		ProgramStateSealedFailed,
		ProgramStateUnknown,
	}
	query := ProgramQuery{
		InstanceID: "prog-1", EngineeringProjectID: "eng-1",
		AttemptOp: "op:attempt", DirtyVersion: 3,
	}
	seen := map[string]bool{}
	for _, state := range states {
		if seen[state] {
			t.Fatalf("the state %q is used twice", state)
		}
		seen[state] = true
		status := ProgramStatus{
			InstanceID: "prog-1", EngineeringProjectID: "eng-1", State: state,
			OperationID: "op:attempt", DirtyVersion: 3,
		}
		if err := CheckProgramStatus(status, query); err != nil {
			t.Fatalf("the state %q was refused: %v", state, err)
		}
	}
	status := ProgramStatus{
		InstanceID: "prog-1", EngineeringProjectID: "eng-1", State: "finished",
		OperationID: "op:attempt", DirtyVersion: 3,
	}
	if err := CheckProgramStatus(status, query); err == nil {
		t.Fatal("a state outside the six was accepted")
	}
	refusals := []struct {
		name   string
		status ProgramStatus
		want   error
	}{
		{
			name:   "another instance",
			status: ProgramStatus{InstanceID: "prog-2", State: ProgramStateRunning},
			want:   ErrProgramIdentityMismatch,
		},
		{
			name: "another engineering project",
			status: ProgramStatus{
				InstanceID: "prog-1", EngineeringProjectID: "eng-2", State: ProgramStateRunning,
			},
			want: ErrProgramIdentityMismatch,
		},
		{
			name: "another operation",
			status: ProgramStatus{
				InstanceID: "prog-1", EngineeringProjectID: "eng-1",
				State: ProgramStateRunning, OperationID: "op:other",
			},
			want: ErrProgramReceiptMismatch,
		},
		{
			name: "another dirty version",
			status: ProgramStatus{
				InstanceID: "prog-1", EngineeringProjectID: "eng-1",
				State: ProgramStateRunning, OperationID: "op:attempt", DirtyVersion: 4,
			},
			want: ErrDirtyVersionChanged,
		},
	}
	for _, refusal := range refusals {
		t.Run(refusal.name, func(t *testing.T) {
			err := CheckProgramStatus(refusal.status, query)
			if err == nil {
				t.Fatalf("the status of %s was accepted", refusal.name)
			}
			if !errors.Is(err, refusal.want) {
				t.Fatalf("the status of %s returned %v, not %v", refusal.name, err, refusal.want)
			}
		})
	}
}

// TestProgramIdentityNonReused checks that an instance identity is never
// handed out twice.
//
// The instance identity names one resident program. An attach that reuses
// it is refused, and so is an attach that names an instance no credential
// may drive.
func TestProgramIdentityNonReused(t *testing.T) {
	f := newOperationFixture(t)
	openProgramBoundary(t, f)
	attachProgram(t, f, "op:attach", programInstance, programStateClean)
	again := &ProgramAttachAsk{
		Project: operationProject, Obligation: programObligation, Copy: f.copyState(),
		Program: programInstance, State: programStateClean,
		PairedNode: &f.first.ID, PairedTree: f.treeSecond,
	}
	if err := appendFailure(t, f.store, "op:attach-again", again, &ProgramAttachOut{AtUTCns: 12}); err == nil {
		t.Fatal("the same instance was attached twice")
	}
	other := &ProgramAttachAsk{
		Project: operationProject, Obligation: programObligation, Copy: f.copyState(),
		Program: Program{InstanceID: "prog-1", EngineeringProjectID: "eng-2"},
		State:   programStateClean, PairedNode: &f.first.ID, PairedTree: f.treeSecond,
	}
	if err := appendFailure(t, f.store, "op:attach-other", other, &ProgramAttachOut{AtUTCns: 13}); err == nil {
		t.Fatal("the instance identity was reused for another engineering project")
	}
	// A credential of an instance that is not attached names no attempt.
	ask := saveIntentAsk(t, f, ProgramCredential{
		CredentialID: "cred-9", Project: operationProject, Copy: f.copyState(),
		HostRunNo: 1, OperationID: "op:attempt",
		Program:      Program{InstanceID: "prog-9", EngineeringProjectID: "eng-9"},
		DirtyVersion: 2, ExportDirID: "stage-1",
	})
	ask.Program = Program{InstanceID: "prog-9", EngineeringProjectID: "eng-9"}
	if err := appendFailure(t, f.store, "op:save-unknown", ask, &SaveIntentOut{AtUTCns: 14}); err == nil {
		t.Fatal("a save intent of an instance that is not attached was accepted")
	}
}

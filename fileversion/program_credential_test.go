package fileversion

import (
	"strings"
	"testing"
)

// The credentials of the program lane: the fields a credential binds and
// the rule that one credential is issued once.

// TestProgramCredentialBindsItsAttempt checks the credential of an attempt.
//
// The credential names the project, the copy, the program, the attempt and
// the dirty version, and a save adds the exclusive export directory. A
// credential that names another attempt is refused, and a credential is
// never issued twice.
func TestProgramCredentialBindsItsAttempt(t *testing.T) {
	f := newOperationFixture(t)
	openProgramBoundary(t, f)
	attachProgram(t, f, "op:attach", programInstance, programStateClean)
	base := ProgramCredential{
		CredentialID: "cred-1", Project: operationProject, Copy: f.copyState(),
		HostRunNo: 1, OperationID: "op:attempt", Program: programInstance,
		DirtyVersion: 2, ExportDirID: "stage-1",
	}
	expect := ProgramExpectation{
		Project: operationProject, Copy: f.copyState(), Program: programInstance,
		OperationID: "op:attempt", DirtyVersion: 2, Action: "save", ExportDirID: "stage-1",
	}
	if err := CheckProgramCredential(base, expect); err != nil {
		t.Fatalf("the credential was refused: %v", err)
	}
	cases := []struct {
		name string
		cred ProgramCredential
	}{
		{name: "another project", cred: withCredential(base, func(c *ProgramCredential) {
			c.Project = "other"
		})},
		{name: "another copy", cred: withCredential(base, func(c *ProgramCredential) {
			c.Copy = CopyState{CopyID: "copy-2", RegistrationID: "reg-1", Generation: 1}
		})},
		{name: "another program", cred: withCredential(base, func(c *ProgramCredential) {
			c.Program = Program{InstanceID: "prog-2", EngineeringProjectID: "eng-1"}
		})},
		{name: "another attempt", cred: withCredential(base, func(c *ProgramCredential) {
			c.OperationID = "op:other"
		})},
		{name: "another dirty version", cred: withCredential(base, func(c *ProgramCredential) {
			c.DirtyVersion = 3
		})},
		{name: "another export directory", cred: withCredential(base, func(c *ProgramCredential) {
			c.ExportDirID = "stage-2"
		})},
		{name: "no export directory", cred: withCredential(base, func(c *ProgramCredential) {
			c.ExportDirID = ""
		})},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := CheckProgramCredential(c.cred, expect); err == nil {
				t.Fatalf("the credential of %s was accepted", c.name)
			}
		})
	}
	// A credential of a load names the target node and the expected hash.
	load := ProgramCredential{
		CredentialID: "cred-2", Project: operationProject, Copy: f.copyState(),
		HostRunNo: 1, OperationID: "op:load", Program: programInstance,
		DirtyVersion: 2, TargetNode: &f.first.ID, ExpectedHash: f.treeSecond,
	}
	loadExpect := ProgramExpectation{
		Project: operationProject, Copy: f.copyState(), Program: programInstance,
		OperationID: "op:load", Action: "load",
		TargetNode: &f.first.ID, ExpectedHash: f.treeSecond,
	}
	if err := CheckProgramCredential(load, loadExpect); err != nil {
		t.Fatalf("the load credential was refused: %v", err)
	}
	withoutTarget := withCredential(load, func(c *ProgramCredential) { c.TargetNode = nil })
	if err := CheckProgramCredential(withoutTarget, loadExpect); err == nil {
		t.Fatal("a load credential without a target node was accepted")
	}
	withoutHash := withCredential(load, func(c *ProgramCredential) { c.ExpectedHash = "" })
	if err := CheckProgramCredential(withoutHash, loadExpect); err == nil {
		t.Fatal("a load credential without an expected hash was accepted")
	}
	// The same credential is never issued twice.
	appendRecord(t, f.store, "op:save", saveIntentAsk(t, f, base), &SaveIntentOut{AtUTCns: 15})
	reused := saveIntentAsk(t, f, base)
	reused.AttemptOp = "op:attempt-2"
	reused.Credential.OperationID = "op:attempt-2"
	err := appendFailure(t, f.store, "op:save-again", reused, &SaveIntentOut{AtUTCns: 16})
	if err == nil {
		t.Fatal("the credential was issued twice")
	}
	if !strings.Contains(err.Error(), "already issued") {
		t.Fatalf("the second issue returned %v", err)
	}
}

// withCredential returns the credential with the change applied.
func withCredential(cred ProgramCredential, change func(*ProgramCredential)) ProgramCredential {
	change(&cred)
	return cred
}

// saveIntentAsk returns the ask of a save intent of the program lane.
func saveIntentAsk(t *testing.T, f *operationFixture, cred ProgramCredential) *SaveIntentAsk {
	t.Helper()
	f.reserveStage(t, "res-1")
	return &SaveIntentAsk{
		Project: operationProject, Obligation: f.obligation,
		SaveOp: "op:save", AttemptOp: "op:attempt",
		Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, Copy: f.copyState(),
		SourceV:      VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
		Program:      cred.Program,
		SavedThrough: 1, High: 2,
		Credential: cred,
		Mode:       "export",
		Stage: ProgramStage{
			StageID: "stage-1", ParentRegistration: "reg-1", RelativeEntry: "out",
			FsID: "fs-1", HandleType: "dir", ReservationID: "res-1",
		},
	}
}

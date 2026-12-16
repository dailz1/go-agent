package main

// The states of the attempts of the fake program and the failures it
// injects.

import (
	"context"
	"testing"
	"time"

	"github.com/dailz1/go-agent/fileversion"
)

// TestFakeProgramReportsEveryState checks the states of the attempts.
//
// The program tells an attempt that never started from one that waits for
// the program, one that runs, one that ended and one the program lost.
func TestFakeProgramReportsEveryState(t *testing.T) {
	release := make(chan struct{})
	seen := make(chan Barrier, 1)
	registered := make(chan fileversion.OperationID, 4)
	f := newProgramFixtureWith(t, BarrierAfterExport, FaultNone, programHooks{
		Barrier: func(at Barrier) {
			seen <- at
			<-release
		},
		Attempt: func(op fileversion.OperationID, state string) {
			registered <- op
		},
	}, 2*time.Second)
	ctx := t.Context()
	// An attempt the program never started is unused.
	status, err := f.program.Status(ctx, fileversion.ProgramQuery{
		InstanceID: "prog-1", AttemptOp: "op:unknown",
	})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.State != fileversion.ProgramStateUnused {
		t.Fatalf("the state of an unknown attempt is %q", status.State)
	}
	// The first attempt runs and waits at the barrier.
	first := make(chan error, 1)
	go func() {
		_, err := f.program.Save(ctx, fileversion.SaveRequest{
			Credential: saveCredential("op:first"), Mode: "export", ExportDir: f.export,
		})
		first <- err
	}()
	waitAttempt(t, registered, "op:first")
	<-seen
	status, err = f.program.Status(ctx, fileversion.ProgramQuery{AttemptOp: "op:first"})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.State != fileversion.ProgramStateRunning {
		t.Fatalf("the state of the running attempt is %q", status.State)
	}
	// The second attempt waits for the first one: the program serializes
	// the resident mutations.
	second := make(chan error, 1)
	go func() {
		_, err := f.program.Save(ctx, fileversion.SaveRequest{
			Credential: saveCredential("op:second"), Mode: "export", ExportDir: f.export,
		})
		second <- err
	}()
	waitAttempt(t, registered, "op:second")
	status, err = f.program.Status(ctx, fileversion.ProgramQuery{AttemptOp: "op:second"})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.State != fileversion.ProgramStateQueued {
		t.Fatalf("the state of the queued attempt is %q", status.State)
	}
	close(release)
	for _, done := range []chan error{first, second} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("the attempt failed: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the attempt did not finish")
		}
	}
	// The ended attempt is sealed.
	status, err = f.program.Status(ctx, fileversion.ProgramQuery{AttemptOp: "op:first"})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.State != fileversion.ProgramStateSealedComplete {
		t.Fatalf("the state of the ended attempt is %q", status.State)
	}
	// A program that is gone answers unknown.
	if err := f.program.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	status, err = f.program.Status(ctx, fileversion.ProgramQuery{AttemptOp: "op:first"})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.State != fileversion.ProgramStateUnknown {
		t.Fatalf("the state of a lost program is %q", status.State)
	}
}

// waitAttempt waits for the registration of one attempt.
func waitAttempt(t *testing.T, registered chan fileversion.OperationID, want fileversion.OperationID) {
	t.Helper()
	for {
		select {
		case op := <-registered:
			if op == want {
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("the attempt %q was never registered", want)
		}
	}
}

// TestFakeProgramFaults checks the failures the fake program injects.
//
// A report that names another identity, another hash or another dirty
// version is what the host has to refuse, and a program that is lost
// leaves the attempt without an answer.
func TestFakeProgramFaults(t *testing.T) {
	cases := []struct {
		fault Fault
		check func(t *testing.T, receipt fileversion.SaveReceipt)
	}{
		{fault: FaultWrongInstance, check: func(t *testing.T, receipt fileversion.SaveReceipt) {
			if receipt.ActualInstanceID == "prog-1" {
				t.Fatal("the receipt names the right instance")
			}
		}},
		{fault: FaultWrongProject, check: func(t *testing.T, receipt fileversion.SaveReceipt) {
			if receipt.ActualEngineeringProjectID == "eng-1" {
				t.Fatal("the receipt names the right engineering project")
			}
		}},
		{fault: FaultWrongRoot, check: func(t *testing.T, receipt fileversion.SaveReceipt) {
			if receipt.Credential.Copy.RegistrationID == "reg-1" {
				t.Fatal("the receipt names the right root")
			}
		}},
		{fault: FaultWrongHash, check: func(t *testing.T, receipt fileversion.SaveReceipt) {
			if receipt.ActualHash == receipt.FilesTree {
				t.Fatal("the receipt names the right hash")
			}
		}},
		{fault: FaultWrongDirtyVersion, check: func(t *testing.T, receipt fileversion.SaveReceipt) {
			if receipt.ActualDirtyVersion == 2 {
				t.Fatal("the receipt names the right dirty version")
			}
		}},
	}
	for _, c := range cases {
		t.Run(string(c.fault), func(t *testing.T) {
			f := newProgramFixture(t, "", c.fault, nil)
			receipt, err := f.program.Save(t.Context(), fileversion.SaveRequest{
				Credential: saveCredential("op:save"), Mode: "export", ExportDir: f.export,
			})
			if err != nil {
				t.Fatalf("Save: %v", err)
			}
			c.check(t, receipt)
		})
	}
	t.Run("the program is lost", func(t *testing.T) {
		f := newProgramFixture(t, "", FaultProcessLost, nil)
		if _, err := f.program.Save(t.Context(), fileversion.SaveRequest{
			Credential: saveCredential("op:save"), Mode: "export", ExportDir: f.export,
		}); err == nil {
			t.Fatal("a lost program answered the save")
		}
	})
	t.Run("the receipt comes late", func(t *testing.T) {
		f := newProgramFixtureWith(t, "", FaultLateReceipt, programHooks{}, 200*time.Millisecond)
		if _, err := f.program.Save(context.Background(), fileversion.SaveRequest{
			Credential: saveCredential("op:save"), Mode: "export", ExportDir: f.export,
		}); err == nil {
			t.Fatal("a late receipt was accepted")
		}
	})
	t.Run("another instance", func(t *testing.T) {
		f := newProgramFixture(t, "", FaultNone, nil)
		credential := saveCredential("op:save")
		credential.Program = fileversion.Program{InstanceID: "prog-2", EngineeringProjectID: "eng-2"}
		if _, err := f.program.Save(t.Context(), fileversion.SaveRequest{
			Credential: credential, Mode: "export", ExportDir: f.export,
		}); err == nil {
			t.Fatal("the credential of another program was accepted")
		}
	})
}

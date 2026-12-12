package fileversion

import (
	"testing"
)

func TestPreimageAndPlanBindToTheirScope(t *testing.T) {
	scope := StageScope{
		Operation: OperationID("test-operation"),
		Copy:      CopyState{CopyID: "copy-1", RegistrationID: "registration-1", Generation: 1},
		Root:      "/tmp/workspace",
	}
	preimage, err := NewPreimage(scope, 7, "tree-digest")
	if err != nil {
		t.Fatalf("NewPreimage: %v", err)
	}
	if err := preimage.Validate(scope); err != nil {
		t.Fatalf("a pre-image of its own scope was refused: %v", err)
	}
	other := scope
	other.Operation = OperationID("other-operation")
	if err := preimage.Validate(other); err == nil {
		t.Fatal("a pre-image of another operation was accepted")
	}
	if err := (Preimage{}).Validate(scope); err == nil {
		t.Fatal("the zero pre-image was accepted")
	}

	rows := []PlanRow{{Path: "a.txt", AllowedActions: []string{"create"}}}
	plan, err := NewPlan(scope, rows)
	if err != nil {
		t.Fatalf("NewPlan: %v", err)
	}
	if plan.Digest() == "" {
		t.Fatal("the plan carries no digest")
	}
	if err := plan.Validate(scope); err != nil {
		t.Fatalf("a plan of its own scope was refused: %v", err)
	}
	moved := scope
	moved.Copy.Generation = 2
	if err := plan.Validate(moved); err == nil {
		t.Fatal("a plan of another generation was accepted")
	}
	if err := (Plan{}).Validate(scope); err == nil {
		t.Fatal("the zero plan was accepted")
	}
	if _, err := NewPlan(scope, nil); err == nil {
		t.Fatal("a plan without rows was accepted")
	}
}

func TestTheTwoStopProofsStaySeparate(t *testing.T) {
	scope := StageScope{
		Operation: OperationID("test-operation"),
		Copy:      CopyState{CopyID: "copy-1", RegistrationID: "registration-1", Generation: 1},
		Root:      "/tmp/workspace",
	}
	seal, err := NewProducerSeal(scope, ProducerResultClean, "seal-1")
	if err != nil {
		t.Fatalf("NewProducerSeal: %v", err)
	}
	if seal.Result() != ProducerResultClean {
		t.Fatalf("the producer seal reports %q", seal.Result())
	}
	if err := seal.Validate(scope); err != nil {
		t.Fatalf("a producer seal of its own scope was refused: %v", err)
	}
	if err := (ProducerSeal{}).Validate(scope); err == nil {
		t.Fatal("the zero producer seal was accepted")
	}

	stop, err := NewOperationStop(scope, StopProof{
		Stop:             StopEvidence{OperationID: scope.Operation, Copy: scope.Copy},
		Disposition:      DispositionJoined,
		SealID:           "seal-1",
		LastWriteOrdinal: 3,
		ReceiptBlob:      "blob-1",
	})
	if err != nil {
		t.Fatalf("NewOperationStop: %v", err)
	}
	if stop.Disposition() != DispositionJoined || stop.LastWriteOrdinal() != 3 {
		t.Fatalf("the operation stop reports %q at ordinal %d", stop.Disposition(), stop.LastWriteOrdinal())
	}
	if err := stop.Validate(scope); err != nil {
		t.Fatalf("an operation stop of its own scope was refused: %v", err)
	}
	if err := (OperationStop{}).Validate(scope); err == nil {
		t.Fatal("the zero operation stop was accepted")
	}
	if _, err := NewOperationStop(scope, StopProof{
		Stop:        StopEvidence{OperationID: scope.Operation, Copy: scope.Copy},
		Disposition: DispositionJoined,
		SealID:      "seal-1",
	}); err == nil {
		t.Fatal("a joined operation without a write ordinal was accepted")
	}
	if _, err := NewOperationStop(scope, StopProof{
		Stop:        StopEvidence{OperationID: scope.Operation, Copy: scope.Copy},
		Disposition: "something else",
		SealID:      "seal-1",
	}); err == nil {
		t.Fatal("an unknown disposition was accepted")
	}
}

func TestDispositionNeedsItsScope(t *testing.T) {
	scope := StageScope{
		Operation: OperationID("test-operation"),
		Copy:      CopyState{CopyID: "copy-1", RegistrationID: "registration-1", Generation: 1},
		Root:      "/tmp/workspace",
	}
	disposition, err := NewDisposition(scope, DispositionJoined, "seal-1", 4)
	if err != nil {
		t.Fatalf("NewDisposition: %v", err)
	}
	if err := disposition.Validate(scope); err != nil {
		t.Fatalf("a disposition of its own scope was refused: %v", err)
	}
	if err := (Disposition{}).Validate(scope); err == nil {
		t.Fatal("the zero disposition was accepted")
	}
	if _, err := NewDisposition(scope, DispositionNeverStarted, "seal-1", 4); err == nil {
		t.Fatal("an operation that never started was given a write ordinal")
	}
}

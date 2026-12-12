package fileversion

import (
	"errors"
	"os"
	"reflect"
	"testing"
)

func TestCapabilityModeIsClosedSet(t *testing.T) {
	for _, name := range []string{"Writable", "ReadOnly", "Neither"} {
		mode, err := ParseMode(name)
		if err != nil {
			t.Fatalf("ParseMode(%q): %v", name, err)
		}
		if string(mode) != name {
			t.Fatalf("ParseMode(%q) returned %q", name, mode)
		}
		if !mode.Valid() {
			t.Fatalf("ParseMode(%q) returned a mode that is not valid", name)
		}
	}
	for _, name := range []string{"", "Full", "writable", "READONLY", "Writable "} {
		mode, err := ParseMode(name)
		if err == nil {
			t.Fatalf("ParseMode(%q) returned %q, want an error", name, mode)
		}
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("ParseMode(%q) returned %v, want ErrInvalid", name, err)
		}
	}
	if err := (Capability{Mode: Mode("Full")}).Validate(); err == nil {
		t.Fatal("a capability with a mode outside the closed set was accepted")
	}
	if err := (Capability{Mode: ModeReadOnly}).Validate(); err != nil {
		t.Fatalf("a capability with a known mode was refused: %v", err)
	}
}

func TestCommandExposesNoLiveRoot(t *testing.T) {
	fileType := reflect.TypeOf(os.File{})
	var walk func(typ reflect.Type, path string)
	walk = func(typ reflect.Type, path string) {
		for i := range typ.NumField() {
			field := typ.Field(i)
			fieldPath := path + "." + field.Name
			switch {
			case field.Type == fileType:
				t.Errorf("%s is an os.File: the command must not carry a live-root descriptor", fieldPath)
				continue
			case field.Type.Kind() == reflect.Pointer && field.Type.Elem() == fileType:
				t.Errorf("%s points at an os.File: the command must not carry a live-root descriptor", fieldPath)
				continue
			}
			switch field.Type.Kind() {
			case reflect.Uintptr:
				t.Errorf("%s is a uintptr: the command must not carry a descriptor", fieldPath)
			case reflect.Func:
				t.Errorf("%s is a func: the command must not carry an unrestricted host callback", fieldPath)
			case reflect.UnsafePointer:
				t.Errorf("%s is an unsafe.Pointer: the command must not carry a raw pointer", fieldPath)
			case reflect.Struct:
				walk(field.Type, fieldPath)
			}
		}
	}
	walk(reflect.TypeOf(Command{}), "Command")
}

func TestStageScopeRejectsZeroValues(t *testing.T) {
	if err := (StageScope{}).Validate(); err == nil {
		t.Fatal("a zero scope was accepted")
	}
	scope := StageScope{
		Operation: OperationID("test-operation"),
		Copy:      CopyState{CopyID: "copy-1", RegistrationID: "registration-1", Generation: 1},
		Root:      "/tmp/workspace",
	}
	if err := scope.Validate(); err != nil {
		t.Fatalf("a complete scope was refused: %v", err)
	}
	missing := scope
	missing.Operation = ""
	if err := missing.Validate(); err == nil {
		t.Fatal("a scope without an operation was accepted")
	}
	relative := scope
	relative.Root = "workspace"
	if err := relative.Validate(); err == nil {
		t.Fatal("a scope with a relative root was accepted")
	}
}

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

func TestRoleControlRecordAuthorizesOneRole(t *testing.T) {
	record, err := RoleControlRecord(RoleWrapper)
	if err != nil {
		t.Fatalf("RoleControlRecord: %v", err)
	}
	if err := VerifyRoleControlRecord(record, RoleWrapper); err != nil {
		t.Fatalf("a record for its own role was refused: %v", err)
	}
	if err := VerifyRoleControlRecord(record, RoleLauncher); err == nil {
		t.Fatal("a record for another role was accepted")
	}
	if err := VerifyRoleControlRecord(record[:len(record)-1], RoleWrapper); err == nil {
		t.Fatal("a short record was accepted")
	}
	malformed := make([]byte, len(record))
	copy(malformed, record)
	malformed[0] = 'x'
	if err := VerifyRoleControlRecord(malformed, RoleWrapper); err == nil {
		t.Fatal("a malformed record was accepted")
	}
	if _, err := RoleControlRecord(Role("scribe")); err == nil {
		t.Fatal("an unknown role produced a control record")
	}
	if _, err := ParseRole("scribe"); err == nil {
		t.Fatal("an unknown role was parsed")
	}
}

//go:build linux && amd64

package fileversion

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// testStaging returns a staging service for a scope whose root and
// machine configuration hold, plus the scope itself.
func testStaging(t *testing.T, visible ...string) (*Stager, StageScope) {
	t.Helper()
	root := t.TempDir()
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("the test root cannot be resolved: %v", err)
	}
	scope := StageScope{
		Operation: OperationID("test-operation"),
		Copy:      CopyState{CopyID: "copy-1", RegistrationID: "registration-1", Generation: 1},
		Root:      resolved,
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("the test executable cannot be named: %v", err)
	}
	stager, err := NewStager(scope, Config{
		Executable:   executable,
		ServiceUID:   os.Getuid(),
		ServiceGID:   os.Getgid(),
		Root:         resolved,
		VisiblePaths: visible,
	})
	if err != nil {
		t.Fatalf("NewStager: %v", err)
	}
	return stager, scope
}

// groupWritableDir returns a directory the process's own groups may
// write.
func groupWritableDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o770); err != nil {
		t.Fatalf("the test directory cannot be made group-writable: %v", err)
	}
	return dir
}

// hasReason reports whether the reasons carry the given code.
func hasReason(reasons []Reason, code string) bool {
	for _, reason := range reasons {
		if reason.Code == code {
			return true
		}
	}
	return false
}

// skipForMachineReasons skips the test when the probe answered Neither
// only because of the machine it runs on: its own confinement policy, a
// kernel without unprivileged user namespaces, or a platform the stage
// does not confine. Outside a certified run such a machine proves
// nothing about the probe; a certified run turns the skip into a failure.
func skipForMachineReasons(t *testing.T, reasons []Reason) {
	t.Helper()
	for _, reason := range reasons {
		switch reason.Code {
		case ReasonCoreDumpUnverified, ReasonCoreDumpWriteChannel,
			ReasonUntrustedExecutable, ReasonRootUnverified,
			ReasonIsolationUnproven, ReasonUnsupportedPlatform:
			if os.Getenv("FILEVERSION_CERTIFY") == "1" {
				t.Fatalf("the certified deployment cannot confine: %s: %s", reason.Code, reason.Detail)
			}
			t.Skipf("this machine cannot confine (%s): %s", reason.Code, reason.Detail)
		}
	}
}

func TestProbeIdentityByReachability(t *testing.T) {
	visible := groupWritableDir(t)
	stager, scope := testStaging(t, visible)
	capability := stager.Probe(context.Background(), Requirements{Tool: "test", Target: scope.Root})
	if capability.Mode != ModeNeither {
		t.Fatalf("the probe answered %s for a group-writable visible path, want Neither", capability.Mode)
	}
	if !hasReason(capability.Reasons, ReasonUnsafeGroups) {
		t.Fatalf("the probe gave no UnsafeGroups reason: %v", capability.Reasons)
	}
}

func TestProbeOffersReadOnlyWhenNothingBlocks(t *testing.T) {
	stager, scope := testMeasuredStaging(t)
	capability := stager.Probe(context.Background(), Requirements{Tool: "test", Target: scope.Root})
	if capability.Mode == ModeNeither {
		skipForMachineReasons(t, capability.Reasons)
		t.Fatalf("the probe answered Neither without a machine reason: %v", capability.Reasons)
	}
	if capability.Mode != ModeReadOnly {
		t.Fatalf("the probe answered %s, want ReadOnly", capability.Mode)
	}
	if !hasReason(capability.Reasons, ReasonWritableNotEstablished) {
		t.Fatalf("the probe gave no reason for the missing writable profile: %v", capability.Reasons)
	}
}

func TestProbeRefusesWhatTheStageCannotGive(t *testing.T) {
	stager, scope := testStaging(t)
	network := stager.Probe(context.Background(), Requirements{Tool: "test", Target: scope.Root, Network: true})
	if network.Mode != ModeNeither || !hasReason(network.Reasons, ReasonNetworkRequired) {
		t.Fatalf("a tool that needs the network was answered %s: %v", network.Mode, network.Reasons)
	}
	remote := stager.Probe(context.Background(), Requirements{Tool: "test", Target: scope.Root, RemoteWriter: true})
	if remote.Mode != ModeNeither || !hasReason(remote.Reasons, ReasonRemoteWriterUnproven) {
		t.Fatalf("a tool with a remote writer was answered %s: %v", remote.Mode, remote.Reasons)
	}
	outside := stager.Probe(context.Background(), Requirements{Tool: "test", Target: "/etc"})
	if outside.Mode != ModeNeither || !hasReason(outside.Reasons, ReasonPathConflict) {
		t.Fatalf("a target outside the registered root was answered %s: %v", outside.Mode, outside.Reasons)
	}
}

func TestStageRefusesWhenNeither(t *testing.T) {
	visible := groupWritableDir(t)
	stager, scope := testStaging(t, visible)
	preimage, err := NewPreimage(scope, 1, "tree-digest")
	if err != nil {
		t.Fatalf("NewPreimage: %v", err)
	}
	stage, err := stager.Create(context.Background(), preimage, ModeReadOnly)
	if stage != nil {
		t.Fatal("a staging area was created for an unavailable confinement")
	}
	if !errors.Is(err, ErrConfinementUnavailable) {
		t.Fatalf("Create returned %v, want ErrConfinementUnavailable", err)
	}
	var refusal *ConfinementError
	if !errors.As(err, &refusal) {
		t.Fatalf("Create returned %v, want a *ConfinementError", err)
	}
	if refusal.Mode != ModeNeither {
		t.Fatalf("the refusal reports mode %s", refusal.Mode)
	}
	if len(refusal.Reasons) == 0 {
		t.Fatal("the refusal carries no reason")
	}
	if !hasReason(refusal.Reasons, ReasonUnsafeGroups) {
		t.Fatalf("the refusal carries no UnsafeGroups reason: %v", refusal.Reasons)
	}
}

func TestStageNeverDowngradesAWritableRequest(t *testing.T) {
	stager, scope := testStaging(t)
	preimage, err := NewPreimage(scope, 1, "tree-digest")
	if err != nil {
		t.Fatalf("NewPreimage: %v", err)
	}
	stage, err := stager.Create(context.Background(), preimage, ModeWritable)
	if stage != nil {
		t.Fatal("a writable staging area was created without a writable profile")
	}
	if !errors.Is(err, ErrConfinementUnavailable) {
		t.Fatalf("Create returned %v, want ErrConfinementUnavailable", err)
	}
	var refusal *ConfinementError
	if !errors.As(err, &refusal) {
		t.Fatalf("Create returned %v, want a *ConfinementError", err)
	}
	if !hasReason(refusal.Reasons, ReasonWritableNotEstablished) {
		t.Fatalf("the refusal carries no reason for the missing writable profile: %v", refusal.Reasons)
	}
}

func TestStageAdmitsOneCommandAndFencesAfterTheStop(t *testing.T) {
	_, scope := testStaging(t)
	manifest, err := NewRuntimeManifest([]RuntimeFile{{Source: "/bin/sh", Target: "/bin/sh", Mode: 0o755}})
	if err != nil {
		t.Fatalf("the runtime manifest cannot be built: %v", err)
	}
	stage := &Stage{scope: scope, mode: ModeReadOnly, control: t.TempDir(),
		cfg: Config{Runtime: manifest}}
	command := Command{Path: "/bin/sh", Args: []string{"sh"}}
	if _, err := stage.Run(context.Background(), Command{Path: "/bin/other", Args: []string{"other"}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Run admitted a command outside the runtime manifest: %v", err)
	}
	if _, err := stage.Run(context.Background(), command); err == nil {
		t.Fatal("the run of a stage without a launcher was answered")
	}
	if _, err := stage.Run(context.Background(), command); !errors.Is(err, ErrAlreadyAdmitted) {
		t.Fatalf("the second Run returned %v, want ErrAlreadyAdmitted", err)
	}
	if _, err := stage.ProveStopped(context.Background()); !errors.Is(err, ErrStopPending) {
		t.Fatalf("ProveStopped returned %v, want ErrStopPending", err)
	}
	if !stage.Fenced() {
		t.Fatal("the stage is not fenced after the stop was asked for")
	}
	if _, err := stage.Run(context.Background(), command); !errors.Is(err, ErrStageFenced) {
		t.Fatalf("a fenced stage admitted a command: %v", err)
	}
}

func TestStageChecksTheProofsBeforeItActs(t *testing.T) {
	_, scope := testStaging(t)
	stage := &Stage{scope: scope, mode: ModeReadOnly}

	other := scope
	other.Operation = OperationID("other-operation")
	foreign, err := NewProducerSeal(other, ProducerResultClean, "seal-1")
	if err != nil {
		t.Fatalf("NewProducerSeal: %v", err)
	}
	if _, err := stage.ExtractPlan(context.Background(), foreign); !errors.Is(err, ErrOperationMismatch) {
		t.Fatalf("ExtractPlan accepted a seal of another operation: %v", err)
	}
	if _, err := stage.ExtractPlan(context.Background(), ProducerSeal{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ExtractPlan accepted the zero seal: %v", err)
	}

	disposition, err := NewDisposition(scope, DispositionJoined, "seal-1", 2)
	if err != nil {
		t.Fatalf("NewDisposition: %v", err)
	}
	if err := stage.Cleanup(context.Background(), OperationStop{}, disposition); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Cleanup accepted the zero stop: %v", err)
	}
	stop, err := NewOperationStop(scope, StopProof{
		Stop:             StopEvidence{OperationID: scope.Operation, Copy: scope.Copy},
		Disposition:      DispositionJoined,
		SealID:           "seal-1",
		LastWriteOrdinal: 2,
		ReceiptBlob:      "blob-1",
	})
	if err != nil {
		t.Fatalf("NewOperationStop: %v", err)
	}
	if err := stage.Cleanup(context.Background(), stop, disposition); err != nil {
		t.Fatalf("Cleanup returned %v, want no error", err)
	}
}

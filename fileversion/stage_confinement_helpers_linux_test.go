//go:build linux && amd64

package fileversion

import (
	"context"
	"encoding/json"
	"os"
	"syscall"
	"testing"
)

// stageOpenBait opens a descriptor the run must not let through.
func stageOpenBait(t *testing.T, path string) stageBait {
	t.Helper()
	descriptor, err := syscall.Open(path, syscall.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("the bait descriptor %s cannot be opened: %v", path, err)
	}
	t.Cleanup(func() { syscall.Close(descriptor) })
	var stat syscall.Stat_t
	if err := syscall.Fstat(descriptor, &stat); err != nil {
		t.Fatalf("the bait descriptor %s cannot be examined: %v", path, err)
	}
	return stageBait{fd: descriptor, dev: uint64(stat.Dev), ino: stat.Ino, path: path}
}

// stageRequireConfinement skips the confinement tests on a machine that
// cannot confine, and fails them in the certified mode.
func stageRequireConfinement(t *testing.T, root string) {
	t.Helper()
	capability := stageProbeCapability(t, root)
	if capability.Mode != ModeNeither {
		return
	}
	if os.Getenv("FILEVERSION_CERTIFY") == "1" {
		t.Fatalf("the certified run cannot confine on this machine: %v", capability.Reasons)
	}
	t.Skipf("this machine cannot confine: %v", capability.Reasons)
}

// stageProbeCapability asks the probe what this machine can give.
func stageProbeCapability(t *testing.T, root string) Capability {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("the test executable cannot be named: %v", err)
	}
	scope := StageScope{
		Operation: OperationID("stage-test"),
		Copy:      CopyState{CopyID: "copy-1", RegistrationID: "registration-1", Generation: 1},
		Root:      root,
	}
	stager, err := NewStager(scope, Config{
		Executable: executable,
		ServiceUID: os.Getuid(),
		ServiceGID: os.Getgid(),
		Root:       root,
		Runtime:    stageRuntimeFor(t, executable),
		ProbeCommand: Command{
			Path: "/payload/stage.test",
			Args: []string{"/payload/stage.test", stageMeasureArgument},
		},
	})
	if err != nil {
		t.Fatalf("NewStager: %v", err)
	}
	return stager.Probe(context.Background(), Requirements{Tool: "stage-test", Target: root})
}

// stageRun runs the command inside the stage and returns what the
// payload saw.
func stageRun(t *testing.T, fixture *stageFixture, ops []stageProbeOp) (Outcome, stageProbeResult) {
	t.Helper()
	return stageRunWithArgs(t, fixture, ops)
}

// stageRunWithArgs runs the command inside the stage with extra
// arguments for the host program.
func stageRunWithArgs(t *testing.T, fixture *stageFixture, ops []stageProbeOp, extra ...string) (Outcome, stageProbeResult) {
	t.Helper()
	probe, err := json.Marshal(stageProbe{Ops: ops})
	if err != nil {
		t.Fatalf("the probe cannot be written: %v", err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("the test executable cannot be named: %v", err)
	}
	outcome, err := LaunchConfined(context.Background(), ConfineRequest{
		HostProgram: executable,
		HostArgs:    append([]string{"-test.run=^TestStageNoSuchTest$"}, extra...),
		Workspace:   fixture.live,
		SlotTree:    fixture.copyTree,
		Runtime:     fixture.manifest,
		Command: Command{
			Path:  "/payload/stage.test",
			Args:  []string{"/payload/stage.test", stagePayloadArgument},
			Env:   []string{"PATH=/bin:/usr/bin", "FILEVERSION_BAIT=secret"},
			Dir:   fixture.live,
			Stdin: probe,
		},
		ServiceUID: os.Getuid(),
		ServiceGID: os.Getgid(),
	})
	if err != nil {
		t.Fatalf("LaunchConfined: %v", err)
	}
	var result stageProbeResult
	if err := json.Unmarshal(outcome.Stdout, &result); err != nil {
		t.Fatalf("the payload result cannot be read: %v (exit %d, stdout %q, stderr %q)", err, outcome.ExitCode, outcome.Stdout, outcome.Stderr)
	}
	return outcome, result
}

// stageAttempt returns the errno of one attempted call.
func stageAttempt(t *testing.T, result stageProbeResult, name string) int {
	t.Helper()
	for _, op := range result.Ops {
		if op.Kind == "attempt" && op.Name == name {
			return op.Num
		}
	}
	t.Fatalf("the probe makes no attempt of %s: %+v", name, result.Ops)
	return 0
}

// stageOp returns the result of one step of the probe.
func stageOp(t *testing.T, result stageProbeResult, kind, path string) stageProbeOpResult {
	t.Helper()
	for _, op := range result.Ops {
		if op.Kind == kind && op.Path == path {
			return op
		}
	}
	t.Fatalf("the probe reports no %s of %s: %+v", kind, path, result.Ops)
	return stageProbeOpResult{}
}

// stageOpenControlSocket opens a unix socket on the host that the
// command inside the stage must not reach.
func stageOpenControlSocket(t *testing.T, path string) int {
	t.Helper()
	descriptor, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("the control socket cannot be created: %v", err)
	}
	if err := syscall.Bind(descriptor, &syscall.SockaddrUnix{Name: path}); err != nil {
		syscall.Close(descriptor)
		t.Fatalf("the control socket cannot be bound: %v", err)
	}
	if err := syscall.Listen(descriptor, 1); err != nil {
		syscall.Close(descriptor)
		t.Fatalf("the control socket cannot listen: %v", err)
	}
	return descriptor
}

// stageContains reports whether the list carries the entry.
func stageContains(list []string, entry string) bool {
	for _, item := range list {
		if item == entry {
			return true
		}
	}
	return false
}

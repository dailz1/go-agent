//go:build linux && amd64

package fileversion

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestPayloadGroupsJudgedByReachability(t *testing.T) {
	fixture := stageFixtureFor(t)
	stageRequireConfinement(t, fixture.base)
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatalf("the groups of the process cannot be read: %v", err)
	}
	if len(groups) == 0 {
		if os.Getenv("FILEVERSION_CERTIFY") == "1" {
			t.Fatal("the certified run has no group to judge the reachability with")
		}
		t.Skip("this process holds no supplementary group, so the reachability cannot be judged")
	}
	_, result := stageRun(t, fixture, []stageProbeOp{
		{Kind: "read", Path: filepath.Join(fixture.live, "data.txt")},
	})
	if got := stageOp(t, result, "read", filepath.Join(fixture.live, "data.txt")); got.Text != "staged bytes" {
		t.Fatalf("the workspace path holds %q (err %q), want the staged bytes", got.Text, got.Err)
	}

	reachable := filepath.Join(fixture.copyTree, "reachable.txt")
	stageWriteFile(t, reachable, "reachable")
	if err := os.Chown(reachable, -1, groups[0]); err != nil {
		t.Fatalf("the reachable fixture cannot be given to the group: %v", err)
	}
	if err := os.Chmod(reachable, 0o660); err != nil {
		t.Fatalf("the reachable fixture cannot be made group-writable: %v", err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("the test executable cannot be named: %v", err)
	}
	_, err = LaunchConfined(context.Background(), ConfineRequest{
		HostProgram: executable,
		HostArgs:    []string{"-test.run=^TestStageNoSuchTest$"},
		Workspace:   fixture.live,
		SlotTree:    fixture.copyTree,
		Runtime:     fixture.manifest,
		Command: Command{
			Path: "/payload/stage.test",
			Args: []string{"/payload/stage.test", stagePayloadArgument},
		},
		ServiceUID: os.Getuid(),
		ServiceGID: os.Getgid(),
	})
	if err == nil {
		t.Fatal("a copy that a held group may write was accepted")
	}
	if !errors.Is(err, ErrConfinementUnavailable) {
		t.Fatalf("the refusal is %v, want ErrConfinementUnavailable", err)
	}
	if !strings.Contains(err.Error(), "writable through group") {
		t.Fatalf("the refusal does not name the group: %v", err)
	}
}

func TestSeccompDeniesMountNamespaceAndSockets(t *testing.T) {
	fixture := stageFixtureFor(t)
	stageRequireConfinement(t, fixture.base)
	_, result := stageRun(t, fixture, []stageProbeOp{
		{Kind: "attempt", Name: "mount"},
		{Kind: "attempt", Name: "unshare"},
		{Kind: "attempt", Name: "socket"},
		{Kind: "attempt", Name: "ptrace"},
		{Kind: "attempt", Name: "clone3"},
		{Kind: "attempt", Name: "opendirect", Path: filepath.Join(fixture.live, "data.txt")},
		{Kind: "attempt", Name: "iouring"},
	})
	for _, name := range []string{"mount", "unshare", "socket", "ptrace"} {
		if errno := stageAttempt(t, result, name); errno != int(syscall.EPERM) {
			t.Fatalf("the call %s returned %d, want %d", name, errno, syscall.EPERM)
		}
	}
	if errno := stageAttempt(t, result, "clone3"); errno != int(syscall.ENOSYS) {
		t.Fatalf("the call clone3 returned %d, want %d", errno, syscall.ENOSYS)
	}
	for _, name := range []string{"opendirect", "iouring"} {
		if errno := stageAttempt(t, result, name); errno != int(syscall.EPERM) {
			t.Fatalf("the call %s returned %d, want %d", name, errno, syscall.EPERM)
		}
	}
}

func TestOutputOverflowStopsRun(t *testing.T) {
	fixture := stageFixtureFor(t)
	stageRequireConfinement(t, fixture.base)
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("the test executable cannot be named: %v", err)
	}
	probe, err := json.Marshal(stageProbe{Ops: []stageProbeOp{{Kind: "flood"}}})
	if err != nil {
		t.Fatalf("the probe cannot be written: %v", err)
	}
	outcome, err := LaunchConfined(context.Background(), ConfineRequest{
		HostProgram: executable,
		HostArgs:    []string{"-test.run=^TestStageNoSuchTest$"},
		Workspace:   fixture.live,
		SlotTree:    fixture.copyTree,
		Runtime:     fixture.manifest,
		Command: Command{
			Path:  "/payload/stage.test",
			Args:  []string{"/payload/stage.test", stagePayloadArgument},
			Stdin: probe,
		},
		ServiceUID: os.Getuid(),
		ServiceGID: os.Getgid(),
	})
	if err == nil {
		t.Fatalf("the run of an overflowing command ended with %d", outcome.ExitCode)
	}
	if !errors.Is(err, ErrStageOutputOverflow) {
		t.Fatalf("the run returned %v, want ErrStageOutputOverflow", err)
	}
	if len(outcome.Stdout)+len(outcome.Stderr) > stageOutputCap {
		t.Fatalf("the run kept %d bytes of output, over the %d byte cap",
			len(outcome.Stdout)+len(outcome.Stderr), stageOutputCap)
	}
}

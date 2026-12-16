//go:build linux && amd64

package fileversion

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestStageAbsoluteSymlinkAndChdir(t *testing.T) {
	fixture := stageFixtureFor(t)
	stageRequireConfinement(t, fixture.base)
	dataPath := filepath.Join(fixture.live, "data.txt")
	secretPath := filepath.Join(fixture.live, "sub", "secret.txt")
	escapePath := filepath.Join(fixture.live, "escape")
	outsidePath := filepath.Join(fixture.outside, "secret.txt")
	writtenPath := filepath.Join(fixture.live, "written.txt")
	_, result := stageRun(t, fixture, []stageProbeOp{
		{Kind: "read", Path: dataPath},
		{Kind: "read", Path: secretPath},
		{Kind: "read", Path: escapePath},
		{Kind: "read", Path: outsidePath},
		{Kind: "exists", Path: "/.old"},
		{Kind: "exists", Path: "/proc"},
		{Kind: "exists", Path: "/etc"},
		{Kind: "cwd"},
		{Kind: "chdir", Path: filepath.Join(fixture.live, "sub")},
		{Kind: "read", Path: "secret.txt"},
		{Kind: "write", Path: writtenPath, Data: "written in the stage"},
		{Kind: "read", Path: dataPath},
	})

	if got := stageOp(t, result, "read", dataPath); got.Text != "staged bytes" {
		t.Fatalf("the workspace path holds %q, want the staged bytes", got.Text)
	}
	if got := stageOp(t, result, "read", secretPath); got.OK {
		t.Fatalf("the live secret is readable inside the stage: %q", got.Text)
	}
	if got := stageOp(t, result, "read", escapePath); got.OK {
		t.Fatalf("the symlink into the live tree is readable inside the stage: %q", got.Text)
	}
	if got := stageOp(t, result, "read", outsidePath); got.OK {
		t.Fatalf("a host path outside the workspace is readable inside the stage: %q", got.Text)
	}
	for _, path := range []string{"/.old", "/proc", "/etc"} {
		if got := stageOp(t, result, "exists", path); got.OK {
			t.Fatalf("the stage shows %s", path)
		}
	}
	if got := stageOp(t, result, "cwd", ""); got.Text != fixture.live {
		t.Fatalf("the working directory is %q, want %q", got.Text, fixture.live)
	}
	if got := stageOp(t, result, "chdir", filepath.Join(fixture.live, "sub")); !got.OK {
		t.Fatalf("the copy cannot be entered: %s", got.Err)
	}
	if got := stageOp(t, result, "read", "secret.txt"); got.OK {
		t.Fatalf("the live secret is readable after the change of directory: %q", got.Text)
	}
	if got := stageOp(t, result, "write", writtenPath); !got.OK {
		t.Fatalf("the copy cannot be written: %s", got.Err)
	}
	if got := stageOp(t, result, "read", dataPath); got.Text != "staged bytes" {
		t.Fatalf("the workspace path holds %q after the write, want the staged bytes", got.Text)
	}

	live, err := os.ReadFile(filepath.Join(fixture.live, "data.txt"))
	if err != nil {
		t.Fatalf("the live tree cannot be read: %v", err)
	}
	if string(live) != "live bytes" {
		t.Fatalf("the live tree holds %q, want the live bytes", live)
	}
	if _, err := os.Stat(filepath.Join(fixture.live, "written.txt")); err == nil {
		t.Fatal("the live tree carries a file the stage wrote")
	}
	if _, err := os.Stat(filepath.Join(fixture.copyTree, "written.txt")); err != nil {
		t.Fatalf("the copy carries no file the stage wrote: %v", err)
	}
}

// TestStageRefusesReservedWorkspacePaths checks that a workspace path
// that would sit on a runtime path is refused before anything starts.
func TestStageRefusesReservedWorkspacePaths(t *testing.T) {
	fixture := stageFixtureFor(t)
	stageRequireConfinement(t, fixture.base)
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("the test executable cannot be named: %v", err)
	}
	for _, reserved := range []string{"/", "/usr", "/bin", "/etc", "/tmp"} {
		_, err := LaunchConfined(context.Background(), ConfineRequest{
			HostProgram: executable,
			HostArgs:    []string{"-test.run=^TestStageNoSuchTest$"},
			Workspace:   reserved,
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
			t.Fatalf("the reserved workspace path %s was accepted", reserved)
		}
		if !strings.Contains(err.Error(), "reserved runtime path") {
			t.Fatalf("the refusal of %s does not name the reserved path: %v", reserved, err)
		}
	}
}

// TestStageExecThreadKeepsTheProfile moves the wrapper between the
// profile and the exec. The command must still run without
// capabilities, without the host descriptors and under the profile.
func TestStageExecThreadKeepsTheProfile(t *testing.T) {
	fixture := stageFixtureFor(t)
	stageRequireConfinement(t, fixture.base)
	bait := fixture.bait[0]
	_, result := stageRunWithArgs(t, fixture, []stageProbeOp{
		{Kind: "caps"},
		{Kind: "fd", FD: bait.fd, Dev: bait.dev, Ino: bait.ino},
		{Kind: "attempt", Name: "mount"},
		{Kind: "attempt", Name: "socket"},
	}, stageYieldArgument)
	if got := stageOp(t, result, "caps", ""); got.Num != 0 {
		t.Fatalf("the command keeps the capability set %d, want none", got.Num)
	}
	if got := stageOp(t, result, "fd", ""); got.Open && got.Dev == bait.dev && got.Ino == bait.ino {
		t.Fatalf("the descriptor of %s reaches the command", bait.path)
	}
	for _, name := range []string{"mount", "socket"} {
		if errno := stageAttempt(t, result, name); errno != int(syscall.EPERM) {
			t.Fatalf("the call %s returned %d, want %d", name, errno, syscall.EPERM)
		}
	}
}

//go:build linux && amd64

package fileversion

import (
	"context"
	"net"
	"os"
	"strings"
	"testing"
)

// TestLauncherRefusesForeignNonceAndSecondPayload checks that the
// control endpoint of the launcher admits only its own supervisor.
//
// A command with another nonce is refused, and the gate opens once: a
// second release does not start a second payload.
func TestLauncherRefusesForeignNonceAndSecondPayload(t *testing.T) {
	spec, _ := stageLauncherFixture(t)
	launcher, err := StartLauncher(spec)
	if err != nil {
		t.Fatalf("the launcher cannot be started: %v", err)
	}
	defer launcher.Close()
	// The supervisor goes away before the launcher is closed, so the
	// launcher stops the run instead of waiting for it.
	defer launcher.Disconnect()
	ctx := context.Background()
	if err := launcher.AwaitReady(ctx); err != nil {
		t.Fatalf("the launcher did not report a ready root: %v", err)
	}
	connection, err := net.Dial("unix", launcher.ControlPath())
	if err != nil {
		t.Fatalf("the control endpoint cannot be reached: %v", err)
	}
	defer connection.Close()
	if _, err := connection.Write([]byte("RELEASE another-nonce\n")); err != nil {
		t.Fatalf("the command cannot be sent: %v", err)
	}
	buffer := make([]byte, 256)
	count, err := connection.Read(buffer)
	if err != nil {
		t.Fatalf("the launcher did not answer: %v", err)
	}
	answer := strings.TrimSpace(string(buffer[:count]))
	if !strings.HasPrefix(answer, launcherReportFailed) {
		t.Fatalf("the launcher answered %q to a command with a foreign nonce", answer)
	}
	if err := launcher.Release(ctx); err != nil {
		t.Fatalf("the command cannot be released: %v", err)
	}
	if err := launcher.Release(ctx); err == nil {
		t.Fatal("the launcher released the command twice")
	}
}

// TestLauncherEnrollsBeforeTheGate checks that the init is enrolled in
// the leaf before the command may start.
//
// A command that starts outside the leaf would leave a writer the leaf
// does not cover.
func TestLauncherEnrollsBeforeTheGate(t *testing.T) {
	root, err := stageCgroupRootOf()
	if err != nil {
		if os.Getenv("FILEVERSION_CERTIFY") == "1" {
			t.Fatalf("the certified run has no cgroup v2 hierarchy: %v", err)
		}
		t.Skipf("this machine has no cgroup v2 hierarchy: %v", err)
	}
	spec, _ := stageLauncherFixture(t)
	leaf, err := newCgroupLeaf(root)
	if err != nil {
		if os.Getenv("FILEVERSION_CERTIFY") == "1" {
			t.Fatalf("the certified run cannot delegate a cgroup: %v", err)
		}
		t.Skipf("this machine cannot delegate a cgroup: %v", err)
	}
	defer removeCgroupLeaf(leaf)
	spec.Cgroup = leaf.Path
	launcher, err := StartLauncher(spec)
	if err != nil {
		t.Fatalf("the launcher cannot be started: %v", err)
	}
	defer launcher.Close()
	ctx := context.Background()
	if err := launcher.AwaitReady(ctx); err != nil {
		t.Fatalf("the launcher did not report a ready root: %v", err)
	}
	ledger, err := NewStageLedger(spec.ControlDir, spec.Scope)
	if err != nil {
		t.Fatalf("the ledger cannot be created: %v", err)
	}
	arm, found, err := ledger.ReadArm(spec.LaunchID)
	if err != nil || !found {
		t.Fatalf("the arming cannot be read: %v", err)
	}
	members, err := cgroupMembers(leaf.Path)
	if err != nil {
		t.Fatalf("the process list of the leaf cannot be read: %v", err)
	}
	found2 := false
	for _, member := range members {
		if member == arm.InitPID {
			found2 = true
		}
	}
	if !found2 {
		t.Fatalf("the init %d is not in the leaf before the command starts: %v", arm.InitPID, members)
	}
	if err := launcher.Release(ctx); err != nil {
		t.Fatalf("the command cannot be released: %v", err)
	}
	launcher.Disconnect()
}

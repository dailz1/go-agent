//go:build linux && amd64

package fileversion

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestCgroupEnrollmentAndFallback checks the rules of the cgroup
// evidence.
//
// The gate may not be opened before the init is enrolled, the process
// list is no evidence, a leaf that was never enrolled proves nothing,
// and the core events need no enabled controller. When the delegation
// is refused the proof falls back to the reap of the init alone.
func TestCgroupEnrollmentAndFallback(t *testing.T) {
	root, err := stageCgroupRootOf()
	if err != nil {
		if os.Getenv("FILEVERSION_CERTIFY") == "1" {
			t.Fatalf("the certified run has no cgroup v2 hierarchy: %v", err)
		}
		t.Skipf("this machine has no cgroup v2 hierarchy: %v", err)
	}
	if err := probeCgroupDelegation(); err != nil {
		if os.Getenv("FILEVERSION_CERTIFY") == "1" {
			t.Fatalf("the certified run cannot delegate a cgroup: %v", err)
		}
		t.Skipf("this machine cannot delegate a cgroup: %v", err)
	}

	t.Run("the leaf carries the population", func(t *testing.T) {
		leaf, err := newCgroupLeaf(root)
		if err != nil {
			t.Fatalf("the leaf cannot be created: %v", err)
		}
		defer removeCgroupLeaf(leaf)
		helper, err := startStageGatedHelper()
		if err != nil {
			t.Fatalf("the helper cannot be started: %v", err)
		}
		defer helper.kill()
		enrolled, err := cgroupEnroll(leaf.Path, helper.pid())
		if err != nil {
			t.Fatalf("the helper cannot be enrolled: %v", err)
		}
		if !enrolled.Enrolled {
			t.Fatal("the leaf carries no enrollment after the helper arrived")
		}
		populated, frozen, err := cgroupEvents(leaf.Path)
		if err != nil {
			t.Fatalf("the events of the leaf cannot be read: %v", err)
		}
		if !populated {
			t.Fatal("the leaf is not populated although the helper is in it")
		}
		if frozen {
			t.Fatal("the leaf is frozen")
		}
		empty, err := waitCgroupEmpty(leaf.Path, time.Now().Add(300*time.Millisecond))
		if err == nil && empty {
			t.Fatal("the leaf is empty although the helper is in it")
		}
		helper.kill()
		helper.wait()
		empty, err = waitCgroupEmpty(leaf.Path, time.Now().Add(5*time.Second))
		if err != nil {
			t.Fatalf("the leaf cannot be watched: %v", err)
		}
		if !empty {
			t.Fatal("the leaf is not empty after the helper was reaped")
		}
	})

	t.Run("an empty process list is no evidence", func(t *testing.T) {
		leaf, err := newCgroupLeaf(root)
		if err != nil {
			t.Fatalf("the leaf cannot be created: %v", err)
		}
		defer removeCgroupLeaf(leaf)
		child, err := newCgroupLeaf(leaf.Path)
		if err != nil {
			t.Fatalf("the child leaf cannot be created: %v", err)
		}
		defer removeCgroupLeaf(child)
		helper, err := startStageGatedHelper()
		if err != nil {
			t.Fatalf("the helper cannot be started: %v", err)
		}
		defer helper.kill()
		if _, err := cgroupEnroll(child.Path, helper.pid()); err != nil {
			t.Fatalf("the helper cannot be enrolled: %v", err)
		}
		members, err := cgroupMembers(leaf.Path)
		if err != nil {
			t.Fatalf("the process list of the leaf cannot be read: %v", err)
		}
		if len(members) != 0 {
			t.Fatalf("the leaf holds the process list %v, want none", members)
		}
		empty, err := waitCgroupEmpty(leaf.Path, time.Now().Add(300*time.Millisecond))
		if err == nil && empty {
			t.Fatal("the leaf with a populated child was reported as empty")
		}
	})

	t.Run("a leaf that was never enrolled proves nothing", func(t *testing.T) {
		leaf, err := newCgroupLeaf(root)
		if err != nil {
			t.Fatalf("the leaf cannot be created: %v", err)
		}
		defer removeCgroupLeaf(leaf)
		populated, _, err := cgroupEvents(leaf.Path)
		if err != nil {
			t.Fatalf("the events of the leaf cannot be read: %v", err)
		}
		if populated {
			t.Fatal("the fresh leaf is populated")
		}
		scope := stageStopScope(t)
		child := stageSleepChild(t)
		init, err := readInitIdentity(child.Process.Pid)
		if err != nil {
			t.Fatalf("the identity of the child cannot be read: %v", err)
		}
		if _, err := NewStageRun(scope, "launch-leaf", "nonce-leaf", init, CgroupIdentity{Path: leaf.Path}, newCommandWaiter(child)); err == nil {
			t.Fatal("a leaf that was never enrolled was accepted as the evidence of a stop")
		}
	})

	t.Run("the core events need no controller", func(t *testing.T) {
		leaf, err := newCgroupLeaf(root)
		if err != nil {
			t.Fatalf("the leaf cannot be created: %v", err)
		}
		defer removeCgroupLeaf(leaf)
		control, err := os.ReadFile(filepath.Join(leaf.Path, "cgroup.subtree_control"))
		if err != nil {
			t.Fatalf("the subtree control of the leaf cannot be read: %v", err)
		}
		if len(strings.TrimSpace(string(control))) != 0 {
			t.Skipf("the leaf enables the controllers %q", strings.TrimSpace(string(control)))
		}
		helper, err := startStageGatedHelper()
		if err != nil {
			t.Fatalf("the helper cannot be started: %v", err)
		}
		defer helper.kill()
		if _, err := cgroupEnroll(leaf.Path, helper.pid()); err != nil {
			t.Fatalf("the helper cannot be enrolled: %v", err)
		}
		populated, _, err := cgroupEvents(leaf.Path)
		if err != nil {
			t.Fatalf("the events of the leaf cannot be read: %v", err)
		}
		if !populated {
			t.Fatal("the population of the leaf is not reported without an enabled controller")
		}
	})

	t.Run("the delegation is refused", func(t *testing.T) {
		previous := stageCgroupRootOf
		stageCgroupRootOf = func() (string, error) {
			return "", fmt.Errorf("%w: the delegation is refused", ErrConfinementUnavailable)
		}
		defer func() { stageCgroupRootOf = previous }()
		if err := probeCgroupDelegation(); err == nil {
			t.Fatal("the measurement of a refused delegation succeeded")
		}
		scope := stageStopScope(t)
		child := exec.Command("/bin/true")
		if err := child.Start(); err != nil {
			t.Fatalf("the child cannot be started: %v", err)
		}
		init, err := readInitIdentity(child.Process.Pid)
		if err != nil {
			t.Fatalf("the identity of the child cannot be read: %v", err)
		}
		run, err := NewStageRun(scope, "launch-fallback", "nonce-fallback", init, CgroupIdentity{}, newCommandWaiter(child))
		if err != nil {
			t.Fatalf("the run cannot be bound: %v", err)
		}
		seal, err := run.ProveStopped(context.Background())
		if err != nil {
			t.Fatalf("the proof failed without a cgroup: %v", err)
		}
		if seal.Result() != ProducerResultClean {
			t.Fatalf("the seal carries the result %q, want %q", seal.Result(), ProducerResultClean)
		}
	})
}

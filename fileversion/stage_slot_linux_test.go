//go:build linux && amd64

package fileversion

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stageSlotEnv names the environment variable the host uses to point
// at the prepared slot. The library never reads the environment: the
// host puts the path into the configuration, and the certification
// harness takes it from here.
const stageSlotEnv = "FILEVERSION_TEST_SLOT"

// stageCertified reports whether the run is a certified one. In a
// certified run an unavailable prerequisite is a failure, never a skip.
func stageCertified() bool {
	return os.Getenv("FILEVERSION_CERTIFY") == "1"
}

// TestSlotRejectsSharedDirectory checks that an ordinary directory on
// a shared filesystem is not a writable slot.
func TestSlotRejectsSharedDirectory(t *testing.T) {
	directories := []string{t.TempDir()}
	persistent, err := os.MkdirTemp(".", "slot-probe-")
	if err != nil {
		t.Fatalf("the probe directory cannot be created: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(persistent) })
	directories = append(directories, persistent)

	for _, directory := range directories {
		identity, err := observeStageSlot(directory)
		if err != nil {
			t.Fatalf("the slot %s cannot be observed: %v", directory, err)
		}
		if identity.OwnMount && !identity.Shared {
			continue
		}
		err = verifyStageSlot(identity, os.Getuid())
		if err == nil {
			t.Fatalf("the ordinary directory %s was accepted as a writable slot: %+v", directory, identity)
		}
		if identity.Shared && !strings.Contains(err.Error(), "shared") {
			t.Fatalf("the refusal of %s does not name the shared filesystem: %v", directory, err)
		}
	}
}

// TestSlotIdentityRechecked checks that the identity of the slot is
// read again before it is used. A slot whose mount source was swapped
// between the admission and the run is not the slot that was admitted.
func TestSlotIdentityRechecked(t *testing.T) {
	admitted := stageSlotIdentity{
		Path:        "/srv/fileversion-slot",
		Device:      "8:1",
		Source:      "/dev/fileversion-slot",
		FSType:      "ext4",
		MountPoint:  "/srv/fileversion-slot",
		VolumeID:    "00000001:00000002",
		TotalBytes:  1 << 29,
		TotalInodes: 4096,
		OwnerUID:    uint32(os.Getuid()),
		OwnMount:    true,
	}
	original := stageSlotObserver
	t.Cleanup(func() { stageSlotObserver = original })

	stageSlotObserver = func(path string) (stageSlotIdentity, error) {
		return admitted, nil
	}
	if err := admitStageSlot(admitted, os.Getuid()); err != nil {
		t.Fatalf("the slot that was admitted cannot be admitted again: %v", err)
	}

	stageSlotObserver = func(path string) (stageSlotIdentity, error) {
		swapped := admitted
		swapped.Source = "/dev/swapped"
		return swapped, nil
	}
	err := admitStageSlot(admitted, os.Getuid())
	if err == nil {
		t.Fatal("a slot whose mount source was swapped was admitted")
	}
	if !strings.Contains(err.Error(), "mounted from") {
		t.Fatalf("the refusal does not name the mount source: %v", err)
	}
}

// TestSlotCertifiedAdmission checks the slot the host prepared. In a
// certified run a missing or unverifiable slot is a failure with the
// reason, never a skip.
func TestSlotCertifiedAdmission(t *testing.T) {
	stager, scope := testStaging(t)
	path := os.Getenv(stageSlotEnv)
	if path == "" {
		capability := stager.Probe(context.Background(), Requirements{Tool: "test", Target: scope.Root})
		if !hasReason(capability.Reasons, ReasonNoBoundedSlot) {
			t.Fatalf("the probe gave no %s reason for a missing slot: %v", ReasonNoBoundedSlot, capability.Reasons)
		}
		if stageCertified() {
			t.Fatalf("the certified deployment has no bounded stage slot: %s is not set, and the probe reports %s", stageSlotEnv, ReasonNoBoundedSlot)
		}
		t.Skipf("this machine has no bounded stage slot: %s is not set", stageSlotEnv)
	}
	stager.cfg.StageSlot = path
	identity, err := observeStageSlot(path)
	if err != nil {
		if stageCertified() {
			t.Fatalf("the certified slot %s cannot be verified: %v", path, err)
		}
		t.Skipf("the slot %s cannot be verified on this machine: %v", path, err)
	}
	if err := verifyStageSlot(identity, stager.cfg.ServiceUID); err != nil {
		if stageCertified() {
			t.Fatalf("the certified slot %s is refused: %v", path, err)
		}
		t.Skipf("the slot %s is refused on this machine: %v", path, err)
	}
	if err := admitStageSlot(identity, stager.cfg.ServiceUID); err != nil {
		t.Fatalf("the slot %s cannot be admitted: %v", path, err)
	}
	slot := filepath.Join(path, "copy")
	if err := os.MkdirAll(slot, 0o700); err != nil {
		t.Fatalf("the slot copy cannot be created: %v", err)
	}
	if err := syncStageSlot(slot); err != nil {
		t.Fatalf("the slot cannot be synced: %v", err)
	}
}

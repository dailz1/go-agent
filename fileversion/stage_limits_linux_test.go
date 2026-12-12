//go:build linux && amd64

package fileversion

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestLimitsShortSparseAndInodes checks that every limit of the stage
// holds on its own.
//
// The file size limit stops one file from growing, the logical cap
// stops the stage from growing, and the inode cap stops it from
// filling up with names. A stage that counted the allocated blocks
// would let a sparse file pass every one of them.
func TestLimitsShortSparseAndInodes(t *testing.T) {
	directory := t.TempDir()

	t.Run("the file size limit", func(t *testing.T) {
		path := filepath.Join(directory, "oversized")
		observation, err := observeStageRun(stageHelperCommand(t, "bounded-write", path, strconv.Itoa(stageFileCap+(8<<20))), 0)
		if err != nil {
			t.Fatalf("the observer cannot follow the helper: %v", err)
		}
		if !observation.Invalidated {
			t.Fatalf("a file over the size limit did not invalidate the run: %+v", observation)
		}
		if observation.permitsPlan() {
			t.Fatalf("a run that broke the file size limit may still produce a plan: %+v", observation)
		}
	})

	t.Run("the logical total", func(t *testing.T) {
		observation, err := observeStageRun(stageHelperCommand(t, "sparse-many", directory, "3", strconv.Itoa(1<<30)), 0)
		if err != nil {
			t.Fatalf("the observer cannot follow the helper: %v", err)
		}
		if !observation.LimitTouched {
			t.Fatalf("the stage grew over the logical cap without being stopped: %+v", observation)
		}
		if observation.permitsPlan() {
			t.Fatalf("a run that touched the logical cap may still produce a plan: %+v", observation)
		}
	})

	t.Run("the sparse length", func(t *testing.T) {
		path := filepath.Join(directory, "sparse")
		observation, err := observeStageRun(stageHelperCommand(t, "sparse-truncate", path, strconv.Itoa(3<<30)), 0)
		if err != nil {
			t.Fatalf("the observer cannot follow the helper: %v", err)
		}
		if !observation.LimitTouched {
			t.Fatalf("a sparse file was not counted: %+v", observation)
		}
	})

	t.Run("the inode cap", func(t *testing.T) {
		identity := stageSlotIdentity{
			Path:        "/srv/fileversion-slot",
			Device:      "8:1",
			Source:      "/dev/fileversion-slot",
			FSType:      "ext4",
			MountPoint:  "/srv/fileversion-slot",
			VolumeID:    "00000001:00000002",
			TotalBytes:  1 << 29,
			TotalInodes: stageEntriesCap + 1,
			OwnerUID:    uint32(os.Getuid()),
			OwnMount:    true,
		}
		err := verifyStageSlot(identity, os.Getuid())
		if err == nil {
			t.Fatal("a filesystem with too many inodes was accepted as a slot")
		}
		if !strings.Contains(err.Error(), "inodes") {
			t.Fatalf("the refusal does not name the inode cap: %v", err)
		}
	})

	t.Run("the short write and the exit code", func(t *testing.T) {
		report, err := os.Create(filepath.Join(directory, "report"))
		if err != nil {
			t.Fatalf("the report cannot be created: %v", err)
		}
		defer report.Close()
		command := stageHelperCommand(t, "short-write", filepath.Join(directory, "short"))
		command.Stdout = report
		observation, err := observeStageRun(command, 0)
		if err != nil {
			t.Fatalf("the observer cannot follow the helper: %v", err)
		}
		if !observation.Invalidated {
			t.Fatalf("a short write did not invalidate the run: %+v", observation)
		}
		if observation.permitsPlan() {
			t.Fatalf("a run with a short write may still produce a plan: %+v", observation)
		}
	})

	t.Run("the pre-image over the cap", func(t *testing.T) {
		if err := stageAdmitPreImage(stageLogicalCap + 1); err == nil {
			t.Fatal("a pre-image over the logical cap was admitted")
		}
		if err := stageAdmitPreImage(stageLogicalCap); err != nil {
			t.Fatalf("a pre-image at the cap was refused: %v", err)
		}
	})
}

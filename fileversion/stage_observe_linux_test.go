//go:build linux && amd64

package fileversion

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// stageHelperCommand builds the command that runs the helper the
// observer watches.
func stageHelperCommand(t *testing.T, arguments ...string) *exec.Cmd {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("the test executable cannot be named: %v", err)
	}
	return exec.Command(executable, append([]string{stageHelperArgument}, arguments...)...)
}

// TestObserverTracksLogicalLength checks that the observer counts the
// logical length of the files, not the blocks they occupy.
//
// A sparse file grows without occupying anything: a truncation and a
// write past the end of the file both make the file longer than the
// storage it uses. An observer that counted the allocated blocks would
// see nothing at all.
func TestObserverTracksLogicalLength(t *testing.T) {
	directory := t.TempDir()
	cases := []struct {
		name      string
		arguments []string
	}{
		{
			name: "a truncation",
			arguments: []string{
				"sparse-truncate",
				filepath.Join(directory, "truncated"),
				strconv.Itoa(3 << 30),
			},
		},
		{
			name: "a write past the end",
			arguments: []string{
				"sparse-pwrite",
				filepath.Join(directory, "written"),
				strconv.Itoa(3 << 30),
				"4096",
			},
		},
		{
			name: "several files",
			arguments: []string{
				"sparse-many",
				directory,
				"3",
				strconv.Itoa(1 << 30),
			},
		},
		{
			name: "a forked writer",
			arguments: []string{
				"fork-write",
				filepath.Join(directory, "forked"),
				strconv.Itoa(3 << 30),
			},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			observation, err := observeStageRun(stageHelperCommand(t, testCase.arguments...), 0)
			if err != nil {
				t.Fatalf("the observer cannot follow the helper: %v", err)
			}
			t.Logf("the observer saw %+v", observation)
			if !observation.LimitTouched {
				t.Fatalf("the run was not stopped at the logical cap: %+v", observation)
			}
			if observation.LogicalBytes <= stageLogicalCap {
				t.Fatalf("the observer counted %d logical bytes, want more than %d", observation.LogicalBytes, int64(stageLogicalCap))
			}
			if observation.permitsPlan() {
				t.Fatalf("a run that touched the limit may still produce a plan: %+v", observation)
			}
			if observation.ExitCode != -1 {
				t.Fatalf("the run ended with the code %d, want the termination of the observer", observation.ExitCode)
			}
		})
	}
}

// TestShortWriteInvalidatesRun checks that a short write ends the run
// as a fault, even when the run itself reports success.
func TestShortWriteInvalidatesRun(t *testing.T) {
	directory := t.TempDir()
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
	if !strings.Contains(observation.Detail, "wrote") {
		t.Fatalf("the verdict does not name the short write: %q", observation.Detail)
	}
	written, err := os.ReadFile(filepath.Join(directory, "report"))
	if err != nil {
		t.Fatalf("the report cannot be read: %v", err)
	}
	if !strings.Contains(string(written), "reports success") {
		t.Fatalf("the helper did not report success: %q", written)
	}
}

// TestNoWritableProfileWithoutObserver checks that the writable
// profile is not offered without the observer that enforces the
// logical byte cap.
func TestNoWritableProfileWithoutObserver(t *testing.T) {
	stager, scope := testStaging(t)
	stager.cfg.StageSlot = "/srv/fileversion-slot"
	originalSlot := stageSlotObserver
	originalObserver := stageObserverMeasurement
	t.Cleanup(func() {
		stageSlotObserver = originalSlot
		stageObserverMeasurement = originalObserver
	})
	stageSlotObserver = func(path string) (stageSlotIdentity, error) {
		return stageSlotIdentity{
			Path:            path,
			Device:          "8:1",
			Source:          "/dev/fileversion-slot",
			FSType:          "ext4",
			MountPoint:      path,
			VolumeID:        "00000001:00000002",
			TotalBytes:      1 << 29,
			TotalInodes:     4096,
			DirectoryDevice: 8,
			DirectoryInode:  16,
			OwnerUID:        uint32(os.Getuid()),
			OwnMount:        true,
		}, nil
	}

	stageObserverMeasurement = func() error { return nil }
	offered, reasons := stager.probeWritableProfile()
	if !offered {
		t.Fatalf("the writable profile was refused although the slot and the observer are there: %v", reasons)
	}

	stageObserverMeasurement = func() error {
		return fmt.Errorf("%w: the observer cannot start a trace", ErrConfinementUnavailable)
	}
	offered, reasons = stager.probeWritableProfile()
	if offered {
		t.Fatal("the writable profile was offered without an observer")
	}
	if !hasReason(reasons, ReasonObserverUnavailable) {
		t.Fatalf("the probe gave no observer reason: %v", reasons)
	}
	capability := stager.Probe(context.Background(), Requirements{Tool: "test", Target: scope.Root})
	if capability.Mode == ModeWritable {
		t.Fatalf("the probe offered a writable stage without an observer: %+v", capability)
	}
	if !hasReason(capability.Reasons, ReasonObserverUnavailable) {
		t.Fatalf("the probe gave no observer reason: %v", capability.Reasons)
	}
}

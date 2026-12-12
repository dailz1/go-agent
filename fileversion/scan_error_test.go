package fileversion

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestScanErrorsAreNotAbsence holds that an error is never read as a
// deletion: a permission error, an I/O error and a path that is no longer
// an ordinary file all block the commit.
func TestScanErrorsAreNotAbsence(t *testing.T) {
	t.Run("a permission error", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "two")
		f.tree.faults["a.txt"] = os.ErrPermission
		result, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
			Occasion: ScanOpening,
			Base:     f.base(),
		})
		if err == nil {
			t.Fatal("the scan read a file it may not read as an absence")
		}
		if len(result.Removed) != 0 {
			t.Fatalf("the scan reported %v as removed", result.Removed)
		}
	})

	t.Run("a path that may not be stat'ed", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "two")
		f.tree.statFaults["a.txt"] = os.ErrPermission
		result, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
			Occasion: ScanOpening,
			Base:     f.base(),
		})
		if err == nil {
			t.Fatal("the scan read a path it may not stat as an absence")
		}
		if len(result.Removed) != 0 {
			t.Fatalf("the scan reported %v as removed", result.Removed)
		}
	})

	t.Run("a path whose stat fails with an input error", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "two")
		f.tree.statFaults["a.txt"] = syscall.EIO
		result, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
			Occasion: ScanOpening,
			Base:     f.base(),
		})
		if err == nil {
			t.Fatal("the scan read a path whose stat failed as an absence")
		}
		if len(result.Removed) != 0 {
			t.Fatalf("the scan reported %v as removed", result.Removed)
		}
	})

	t.Run("an input error", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "two")
		f.tree.faults["a.txt"] = syscall.EIO
		result, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
			Occasion: ScanOpening,
			Base:     f.base(),
		})
		if err == nil {
			t.Fatal("the scan read a file that failed as an absence")
		}
		if len(result.Removed) != 0 {
			t.Fatalf("the scan reported %v as removed", result.Removed)
		}
	})

	t.Run("a path that is no longer an ordinary file", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "two")
		requireOK(t, os.Remove(filepath.Join(f.root, "a.txt")))
		requireOK(t, os.Symlink("elsewhere", filepath.Join(f.root, "a.txt")))
		result, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
			Occasion: ScanOpening,
			Base:     f.base(),
		})
		if err == nil {
			t.Fatal("the scan read a link as an absence")
		}
		if len(result.Removed) != 0 {
			t.Fatalf("the scan reported %v as removed", result.Removed)
		}
	})
}

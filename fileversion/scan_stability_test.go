package fileversion

import (
	"fmt"
	"testing"
	"time"
)

// TestFullScanStabilityAndThreeAttemptBudget holds the four properties of
// the stable scan: the bytes are read even when the length and the
// modification time match, the tree is read again at the end of an attempt,
// the attempts share one deadline and there are three of them at most.
func TestFullScanStabilityAndThreeAttemptBudget(t *testing.T) {
	t.Run("the bytes are read although the length and the time match", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "two")
		// The first attempt is thrown away: a file appears while it runs.
		f.tree.onDir = func(dir string, count int) {
			if dir == "" && count == 2 {
				writeFile(t, f.root, "b.txt", "new")
			}
		}
		// The second attempt reads a file whose length and modification
		// time are the ones of the first attempt and whose content is not.
		f.tree.onOpen = func(path string, count int) {
			if path == "a.txt" && count == 2 {
				rewrite(t, f.root, "a.txt", "six")
			}
		}
		result, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
			Occasion: ScanOpening,
			Base:     f.base(),
		})
		requireOK(t, err)
		if got := result.Files["a.txt"].Hash; got != contentHash([]byte("six")) {
			t.Fatalf("the scan reported the hash %s, want the hash of the bytes it read", got)
		}
		if len(result.Attempts) < 2 {
			t.Fatalf("the scan settled in %d attempts, want the first one to be thrown away", len(result.Attempts))
		}
		if result.Window.Attempt < 2 {
			t.Fatalf("the scan settled in attempt %d, want the first one to be thrown away", result.Window.Attempt)
		}
		if result.Window.ElapsedNS == 0 {
			t.Fatal("the scan recorded no window")
		}
	})

	t.Run("the tree is read again at the end of the attempt", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "two")
		f.tree.onDir = func(dir string, count int) {
			if dir == "" && count == 2 {
				writeFile(t, f.root, "b.txt", "new")
			}
		}
		result, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
			Occasion: ScanOpening,
			Base:     f.base(),
		})
		requireOK(t, err)
		if _, ok := result.Files["b.txt"]; !ok {
			t.Fatal("the file that appeared while the attempt ran was not scanned")
		}
	})

	t.Run("the entries are stat'ed again at the end of the attempt", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "two")
		// The file changes between the listing of the tree and the last
		// stat of the entry.
		f.tree.onStat = func(path string, count int) {
			if path == "a.txt" && count == 2 {
				rewrite(t, f.root, "a.txt", "six")
			}
		}
		result, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
			Occasion: ScanOpening,
			Base:     f.base(),
		})
		requireOK(t, err)
		if got := result.Files["a.txt"].Hash; got != contentHash([]byte("six")) {
			t.Fatalf("the scan reported the hash %s, want the hash of the bytes it read", got)
		}
	})

	t.Run("the attempts share one deadline", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "two")
		// Every attempt sees a file that was not there before, so the
		// first attempt is thrown away and the second one would start.
		counter := 0
		f.tree.onDir = func(dir string, count int) {
			if dir != "" {
				return
			}
			counter++
			writeFile(t, f.root, fmt.Sprintf("new-%d.txt", counter), "x")
		}
		// The clock runs a quarter of the budget with every call, so the
		// first attempt spends the whole of it.
		base := time.Now()
		calls := 0
		scanClock = func() time.Time {
			calls++
			return base.Add(time.Duration(calls-1) * 25 * time.Millisecond)
		}
		t.Cleanup(func() { scanClock = time.Now })
		_, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
			Occasion: ScanOpening,
			Base:     f.base(),
			Timeout:  100 * time.Millisecond,
		})
		if err == nil {
			t.Fatal("the scan settled although the budget was spent")
		}
		if got := f.tree.openCount("a.txt"); got != 1 {
			t.Fatalf("the scan made %d attempts, want the budget to stop the second one", got)
		}
	})

	t.Run("there are three attempts at most", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "two")
		// Every attempt sees a file that was not there before, so no
		// attempt settles.
		counter := 0
		f.tree.onDir = func(dir string, count int) {
			if dir != "" {
				return
			}
			counter++
			writeFile(t, f.root, fmt.Sprintf("new-%d.txt", counter), "x")
		}
		_, err := f.workspace.FullScan(t.Context(), f.seat(t), ScanRequest{
			Occasion: ScanOpening,
			Base:     f.base(),
			Timeout:  time.Minute,
		})
		if err == nil {
			t.Fatal("the scan settled although the tree kept moving")
		}
		if got := f.tree.openCount("a.txt"); got != 3 {
			t.Fatalf("the scan made %d attempts, want three at most", got)
		}
		if got := countRecords(t, f.store, "scan_result"); got != 0 {
			t.Fatalf("the exhausted scan wrote %d scan results, want none", got)
		}
	})
}

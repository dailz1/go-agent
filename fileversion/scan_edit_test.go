package fileversion

import (
	"os"
	"path/filepath"
	"testing"
)

// TestEditOnEitherSideOfLastStat holds the two sides of the last check: an
// edit before it throws the attempt away, an edit after it belongs to the
// next scan and never to this one.
func TestEditOnEitherSideOfLastStat(t *testing.T) {
	t.Run("an edit before the last check throws the attempt away", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "two")
		// The file changes after its bytes were read and before the stat
		// that follows them.
		f.tree.afterRead = func(path string) {
			rewrite(t, f.root, "a.txt", "six")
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
	})

	t.Run("an edit after the last check belongs to the next scan", func(t *testing.T) {
		f := newScanFixture(t)
		writeFile(t, f.root, "a.txt", "six")
		// The file changes after the last stat of the entry.
		f.tree.onStat = func(path string, count int) {
			if path == "a.txt" && count == 3 {
				rewrite(t, f.root, "a.txt", "nine")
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
		// The commit of that result refuses the file: the bytes it read
		// are not the bytes on the disk any more.
		_, err = f.workspace.CommitScan(t.Context(), ScanCommitRequest{
			Seat:         f.seat(t),
			Occasion:     ScanOpening,
			ScanOp:       "op:scan-stale",
			NodeOp:       "op:scan-stale-node",
			Phase:        "manual",
			Copy:         CopyState{CopyID: "copy-1", RegistrationID: f.workspace.Registration().RegistrationID, Generation: 1},
			Base:         f.base(),
			ExpectedHead: f.node,
			Generation:   1,
			Scope:        result.Scope,
			Result:       result,
		})
		if err == nil {
			t.Fatal("the commit published a result whose bytes are not on the disk")
		}
		data, err := os.ReadFile(filepath.Join(f.root, "a.txt"))
		requireOK(t, err)
		if string(data) != "nine" {
			t.Fatalf("the commit overwrote the edit: the file holds %q", data)
		}
	})
}

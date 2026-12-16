package fileversion

import (
	"os"
	"testing"
)

// TestWriteServiceKeepsZeroLengthFiles: an empty regular file is a file,
// distinct from an absent one; its creation and its replacement as empty
// both install zero bytes with the mode the write names.
func TestWriteServiceKeepsZeroLengthFiles(t *testing.T) {
	f := newWriteFixture(t)
	ctx := t.Context()
	read := f.readForUpdate(t, "zero.dat")
	row := f.row("zero.dat", []string{"create"}, read.State, read.ReadID)
	if _, err := f.workspace.Create(ctx, f.seat, f.request(1, row, read, "", 0o640)); err != nil {
		t.Fatalf("the zero-length creation was refused: %v", err)
	}
	info, err := os.Stat(f.root + "/zero.dat")
	if err != nil {
		t.Fatalf("the zero-length file was not installed: %v", err)
	}
	if info.Size() != 0 || info.Mode().Perm() != 0o640 {
		t.Errorf("the zero-length file is %d bytes with mode %o, want 0 bytes with mode 640", info.Size(), info.Mode().Perm())
	}
	first := f.readForUpdate(t, "a.txt")
	createRow := f.row("a.txt", []string{"create"}, first.State, first.ReadID)
	if _, err := f.workspace.Create(ctx, f.seat, f.request(2, createRow, first, "three", 0o600)); err != nil {
		t.Fatalf("the creation of the file to empty out was refused: %v", err)
	}
	live := f.readForUpdate(t, "a.txt")
	replaceRow := f.row("a.txt", []string{"replace"}, live.State, live.ReadID)
	if _, err := f.workspace.Replace(ctx, f.seat, f.request(3, replaceRow, live, "", 0o600)); err != nil {
		t.Fatalf("the zero-length replacement was refused: %v", err)
	}
	if got := f.read(t, "a.txt"); got != "" {
		t.Errorf("the replaced file holds %q, want no bytes", got)
	}
}

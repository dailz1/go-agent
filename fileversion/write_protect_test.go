package fileversion

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestProtectedOriginalIsNeverCreateOrDelete holds the entries the write
// service never treats as absent and never removes: a link, a special
// file, an unreadable file and an ancestor that is not a directory.
func TestProtectedOriginalIsNeverCreateOrDelete(t *testing.T) {
	f := newWriteFixture(t)
	// A link is not an absent file.
	requireOK(t, os.Symlink("/etc/passwd", filepath.Join(f.root, "link.txt")))
	_, err := f.workspace.ReadForUpdate(t.Context(), f.seat, UpdateRequest{
		Path: "link.txt", Copy: f.copyState(),
	})
	if !errors.Is(err, ErrUnsupportedPathType) {
		t.Fatalf("the link was read as a file: %v", err)
	}
	if !f.exists(t, "link.txt") {
		t.Fatal("the link was removed")
	}
	// A create over a link is refused and the link stays.
	linkRow := f.row("link.txt", []string{"create"}, FileState{Type: fileTypeAbsent}, "read-absent")
	_, err = f.workspace.Create(t.Context(), f.seat, f.request(1, linkRow, f.absentCredential("link.txt"), "new", 0o644))
	if !errors.Is(err, ErrUnsupportedPathType) {
		t.Fatalf("the create over the link was not refused: %v", err)
	}
	if !f.exists(t, "link.txt") {
		t.Fatal("the link was removed")
	}
	// A directory is not an ordinary file.
	requireOK(t, os.Mkdir(filepath.Join(f.root, "dir.txt"), 0o755))
	_, err = f.workspace.ReadForUpdate(t.Context(), f.seat, UpdateRequest{
		Path: "dir.txt", Copy: f.copyState(),
	})
	if !errors.Is(err, ErrUnsupportedPathType) {
		t.Fatalf("the directory was read as a file: %v", err)
	}
	// An unreadable file is not an absent file.
	f.put(t, "secret.txt", "two", 0o000)
	_, err = f.workspace.ReadForUpdate(t.Context(), f.seat, UpdateRequest{
		Path: "secret.txt", Copy: f.copyState(),
	})
	if err == nil {
		t.Fatal("the unreadable file was read")
	}
	if !errors.Is(err, ErrUnsupportedPathType) && !errors.Is(err, os.ErrPermission) {
		t.Fatalf("the unreadable file was reported as %v", err)
	}
	// An ancestor that is not a directory is refused.
	f.put(t, "plain.txt", "two", 0o644)
	_, err = f.workspace.ReadForUpdate(t.Context(), f.seat, UpdateRequest{
		Path: "plain.txt/child.txt", Copy: f.copyState(),
	})
	if err == nil {
		t.Fatal("the write into a file was accepted")
	}
	// None of them was deleted.
	for _, name := range []string{"link.txt", "dir.txt", "secret.txt", "plain.txt"} {
		if !f.exists(t, name) {
			t.Fatalf("the entry %q is gone", name)
		}
	}
}

// TestModeOnlyChangeIsAWrite holds a change of the permission bits: it is
// a write of its own and it is imported through the write service.
func TestModeOnlyChangeIsAWrite(t *testing.T) {
	f := newWriteFixture(t)
	f.put(t, "a.txt", "two", 0o644)
	read := f.readForUpdate(t, "a.txt")
	row := f.row("a.txt", []string{"replace"}, read.State, read.ReadID)
	receipt, err := f.workspace.Replace(t.Context(), f.seat, f.request(1, row, read, "two", 0o600))
	if err != nil {
		t.Fatalf("the change of the mode failed: %v", err)
	}
	if !receipt.Verified() {
		t.Fatalf("the change of the mode was not verified: %+v", receipt)
	}
	if receipt.New == nil || receipt.New.Mode != 0o600 {
		t.Fatalf("the receipt holds %+v, want the new mode", receipt.New)
	}
	info, err := os.Stat(filepath.Join(f.root, "a.txt"))
	requireOK(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("the live file has the mode %o, want 600", info.Mode().Perm())
	}
}

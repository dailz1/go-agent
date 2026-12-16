package fileversion

import (
	"errors"
	"path/filepath"
	"testing"
)

// The named tests of the write service.
//
// Every test here holds one property of the write lane. The mutations that
// break the property are listed in the evidence of this task: each of them
// has to turn the named assertion red.

// TestWritePointBytesAndReadFence holds the comparison at the mutation
// point. The live bytes are compared with the committed object byte for
// byte, and a credential that no longer stands for the path is refused.
func TestWritePointBytesAndReadFence(t *testing.T) {
	f := newWriteFixture(t)
	f.put(t, "a.txt", "two", 0o644)
	read := f.readForUpdate(t, "a.txt")
	if read.State.Blob == nil {
		t.Fatal("the committed object of the live bytes was not found")
	}
	// The bytes change under the writer. The length and the time stay the
	// same, so a comparison of the metadata would let the write pass.
	rewrite(t, f.root, "a.txt", "TWO")
	row := f.row("a.txt", []string{"replace"}, read.State, read.ReadID)
	_, err := f.workspace.Replace(t.Context(), f.seat, f.request(1, row, read, "three", 0o644))
	if !errors.Is(err, ErrWriteConflict) {
		t.Fatalf("the write over changed bytes was not refused: %v", err)
	}
	if got := f.read(t, "a.txt"); got != "TWO" {
		t.Fatalf("the live file holds %q, want the bytes it had", got)
	}
	// A credential of an older generation is refused.
	stale := read
	stale.Copy.Generation = 0
	_, err = f.workspace.Replace(t.Context(), f.seat, f.request(2, row, stale, "three", 0o644))
	if !errors.Is(err, ErrStaleRead) {
		t.Fatalf("the write with an old generation was not refused: %v", err)
	}
	// An expired grant is refused.
	expired := f.request(3, row, read, "three", 0o644)
	expired.Grant.ExpiryUTCns = 1
	_, err = f.workspace.Replace(t.Context(), f.seat, expired)
	if !errors.Is(err, ErrApprovalStale) {
		t.Fatalf("the write with an expired grant was not refused: %v", err)
	}
}

// TestCreateCollisionAndAdjacentCheckedMutation holds the create collision
// and the checked mutation next to it: a create never overwrites a file,
// and a refused comparison never touches the live tree.
func TestCreateCollisionAndAdjacentCheckedMutation(t *testing.T) {
	f := newWriteFixture(t)
	// The read saw no file and the file appeared before the write.
	read := f.readForUpdate(t, "b.txt")
	row := f.row("b.txt", []string{"create"}, read.State, read.ReadID)
	f.put(t, "b.txt", "other", 0o644)
	_, err := f.workspace.Create(t.Context(), f.seat, f.request(1, row, read, "new", 0o644))
	if !errors.Is(err, ErrWriteConflict) {
		t.Fatalf("the create over an existing file was not refused: %v", err)
	}
	if got := f.read(t, "b.txt"); got != "other" {
		t.Fatalf("the live file holds %q, want the bytes it had", got)
	}
	// A refused comparison leaves the live tree alone.
	f.put(t, "a.txt", "two", 0o644)
	live := f.readForUpdate(t, "a.txt")
	rewrite(t, f.root, "a.txt", "TWO")
	replaceRow := f.row("a.txt", []string{"replace"}, live.State, live.ReadID)
	_, err = f.workspace.Replace(t.Context(), f.seat, f.request(2, replaceRow, live, "three", 0o644))
	if !errors.Is(err, ErrWriteConflict) {
		t.Fatalf("the write over changed bytes was not refused: %v", err)
	}
	if got := f.read(t, "a.txt"); got != "TWO" {
		t.Fatalf("the live file holds %q, want the bytes it had", got)
	}
	// A writer that creates the file between the comparison and the
	// installation is not overwritten.
	raced := f.readForUpdate(t, "raced.txt")
	raceRow := f.row("raced.txt", []string{"create"}, raced.State, raced.ReadID)
	f.events.armRace()
	_, err = f.workspace.Create(t.Context(), f.seat, f.request(3, raceRow, raced, "new", 0o644))
	if !errors.Is(err, ErrWriteConflict) {
		t.Fatalf("the create over the racing file was not refused: %v", err)
	}
	if got := f.read(t, "raced.txt"); got != "raced" {
		t.Fatalf("the racing file holds %q, want the bytes of the other writer", got)
	}
	// A write that succeeds is verified before the call returns.
	fresh := f.readForUpdate(t, "c.txt")
	createRow := f.row("c.txt", []string{"create"}, fresh.State, fresh.ReadID)
	receipt, err := f.workspace.Create(t.Context(), f.seat, f.request(4, createRow, fresh, "new", 0o644))
	if err != nil {
		t.Fatalf("the create failed: %v", err)
	}
	if !receipt.Verified() {
		t.Fatalf("the create was not verified: %+v", receipt)
	}
	if got := f.read(t, "c.txt"); got != "new" {
		t.Fatalf("the live file holds %q, want the written bytes", got)
	}
}

// TestWriteCrashCutsDataNamesAndInstalledFD holds the durability of one
// write: the candidate is synced before the installation, the object is
// published and synced, the directory chain is synced and the receipt
// reaches the log.
func TestWriteCrashCutsDataNamesAndInstalledFD(t *testing.T) {
	f := newWriteFixture(t)
	f.put(t, "x/y/keep.txt", "two", 0o644)
	// The name of the installed file is taken over by another file right
	// after the installation: only the descriptor of the installation
	// still holds the written bytes.
	f.events.armSwap()
	read := f.readForUpdate(t, "x/y/written.txt")
	row := f.row("x/y/written.txt", []string{"create"}, read.State, read.ReadID)
	receipt, err := f.workspace.Create(t.Context(), f.seat, f.request(1, row, read, "new", 0o644))
	if err != nil {
		t.Fatalf("the create failed: %v", err)
	}
	if !receipt.Verified() {
		t.Fatalf("the create was not verified: %+v", receipt)
	}
	if !f.events.hasPrefix("filesync:.fv-write-") {
		t.Fatal("the candidate was not synced")
	}
	if !f.events.beforePrefix("filesync:.fv-write-", "link:written.txt") {
		t.Fatal("the candidate was synced after the installation")
	}
	if !f.events.has("reposync:dir:objects") {
		t.Fatal("the object directory was not synced")
	}
	if !f.events.has("dirsync:" + filepath.Join(f.root, "x/y")) {
		t.Fatal("the directory of the target was not synced")
	}
	if !f.events.has("dirsync:" + filepath.Join(f.root, "x")) {
		t.Fatal("the ancestor directory was not synced")
	}
	if !f.events.has("reposync:log") {
		t.Fatal("the log was not synced")
	}
	if !f.events.beforeLast("link:written.txt", "reposync:log") {
		t.Fatal("the receipt was written before the installation")
	}
}

// TestUnreceiptedInstallRemainsIndeterminate holds the answer of a write
// whose installation reached the disk but whose receipt did not. Nothing
// else may stand in for the receipt.
func TestUnreceiptedInstallRemainsIndeterminate(t *testing.T) {
	f := newWriteFixture(t)
	f.put(t, "a.txt", "two", 0o644)
	read := f.readForUpdate(t, "a.txt")
	row := f.row("a.txt", []string{"replace"}, read.State, read.ReadID)
	// The frame of the receipt never reaches the log.
	previous := writeApply
	writeApply = func(apply func() error) error {
		f.events.armLogWrite()
		return previous(apply)
	}
	t.Cleanup(func() { writeApply = previous })
	_, err := f.workspace.Replace(t.Context(), f.seat, f.request(1, row, read, "three", 0o644))
	if !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("the write without a receipt did not report an indeterminate outcome: %v", err)
	}
	if got := f.read(t, "a.txt"); got != "three" {
		t.Fatalf("the live file holds %q, want the installed bytes", got)
	}
	if _, found, err := f.workspace.WriteReceiptAt(t.Context(), f.operation, 1); err != nil || found {
		t.Fatalf("the receipt of an unreceipted install was found: %v", found)
	}
	// A later call does not infer the success from the state of the path.
	again := f.readForUpdate(t, "a.txt")
	row2 := f.row("a.txt", []string{"replace"}, again.State, again.ReadID)
	receipt, err := f.workspace.Replace(t.Context(), f.seat, f.request(1, row2, again, "four", 0o644))
	if err == nil && receipt.Verified() {
		t.Fatal("the write inferred the success from the state of the path")
	}
}

// TestPartialBatchAndRepeatedPathNet holds the outcome of a batch: a
// refused write does not undo the writes before it, and a path written
// twice ends in the state of the second write.
func TestPartialBatchAndRepeatedPathNet(t *testing.T) {
	f := newWriteFixture(t)
	f.put(t, "a.txt", "two", 0o644)
	read := f.readForUpdate(t, "a.txt")
	row := f.row("a.txt", []string{"replace"}, read.State, read.ReadID)
	receipt, err := f.workspace.Replace(t.Context(), f.seat, f.request(1, row, read, "three", 0o644))
	if err != nil {
		t.Fatalf("the first write of the batch failed: %v", err)
	}
	if !receipt.Verified() {
		t.Fatalf("the first write of the batch was not verified: %+v", receipt)
	}
	// The second write of the batch is refused: the file it wanted to
	// create is already there.
	absent := f.readForUpdate(t, "b.txt")
	createRow := f.row("b.txt", []string{"create"}, absent.State, absent.ReadID)
	f.put(t, "b.txt", "other", 0o644)
	_, err = f.workspace.Create(t.Context(), f.seat, f.request(2, createRow, absent, "new", 0o644))
	if !errors.Is(err, ErrWriteConflict) {
		t.Fatalf("the second write of the batch was not refused: %v", err)
	}
	stored, found, err := f.workspace.WriteReceiptAt(t.Context(), f.operation, 1)
	if err != nil || !found {
		t.Fatalf("the receipt of the first write is gone: %v", err)
	}
	if !stored.Verified() {
		t.Fatalf("the receipt of the first write says %q", stored.Status)
	}
	// The same path written twice: the second write expects the state the
	// first one verified, and the path ends in the second content.
	first := f.readForUpdate(t, "c.txt")
	firstRow := f.row("c.txt", []string{"create", "replace"}, first.State, first.ReadID)
	if _, err := f.workspace.Create(t.Context(), f.seat, f.request(3, firstRow, first, "one", 0o644)); err != nil {
		t.Fatalf("the first write of the path failed: %v", err)
	}
	second := f.readForUpdate(t, "c.txt")
	receipt, err = f.workspace.Replace(t.Context(), f.seat, f.request(4, firstRow, second, "two", 0o644))
	if err != nil {
		t.Fatalf("the second write of the path failed: %v", err)
	}
	if !receipt.Verified() {
		t.Fatalf("the second write of the path was not verified: %+v", receipt)
	}
	if got := f.read(t, "c.txt"); got != "two" {
		t.Fatalf("the path holds %q, want the bytes of the second write", got)
	}
}

package host

// The tests of the frozen policy of a nested registration.
//
// The nested call runs under the operation of the parent, and the gate of
// the parent decides which paths the nested call may write. The frozen
// policy of the nested registration decides whether the nested call may
// write at all: a registration that touches no path of the workspace, or
// one that only reads, is refused every write whatever the grant of the
// parent covers.
//
// The nested registration that names a path outside the rows the parent
// approved is refused before its tool runs: the grant of the parent
// covers the rows of the parent only.

import (
	"errors"
	"testing"

	"github.com/dailz1/go-agent/fileversion"
)

// TestNestedNoWorkspacePolicyNeverWrites checks that a nested
// registration whose frozen policy touches no path of the workspace
// writes nothing.
//
// The parent approved the paths of the nested call and holds a live write
// gate, so the write of the nested call would land if it carried the gate
// of the parent. The frozen policy of the nested registration grants no
// write, so the write is refused and the file keeps the bytes it had.
func TestNestedNoWorkspacePolicyNeverWrites(t *testing.T) {
	f := newNestedFixtureWithChild(t, func(Stopper) Policy { return noWorkspacePolicy() })
	run := f.startRun(t, t.Context())
	if _, err := run.Run(t.Context()); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	if err := f.parent.nestedFailure(); err != nil {
		t.Fatalf("the nested call failed: %v", err)
	}
	err := f.child.writeFailure()
	if err == nil {
		t.Fatal("the nested call wrote although its policy touches no path of the workspace")
	}
	if !errors.Is(err, ErrWriteNotGranted) {
		t.Fatalf("the write of the nested call returned %v, want ErrWriteNotGranted", err)
	}
	if f.child.nestedWrote() {
		t.Fatal("the nested call wrote its path although its policy touches no path of the workspace")
	}
	if content := f.content(t, "b.txt"); content != "two" {
		t.Fatalf("b.txt holds %q, want the untouched %q", content, "two")
	}
	assertNoVersionCarries(t, f, "b.txt", qaBlobHash([]byte("nested")))
}

// TestNestedReadOnlyPolicyNeverWrites checks that a nested registration
// whose frozen policy only reads the workspace writes nothing.
//
// The parent approved the paths of the nested call and holds a live write
// gate, so the write of the nested call would land if it carried the gate
// of the parent. The frozen policy of the nested registration grants no
// write, so the write is refused and the file keeps the bytes it had.
func TestNestedReadOnlyPolicyNeverWrites(t *testing.T) {
	f := newNestedFixtureWithChild(t, func(Stopper) Policy { return readOnlyPolicy() })
	run := f.startRun(t, t.Context())
	if _, err := run.Run(t.Context()); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	if err := f.parent.nestedFailure(); err != nil {
		t.Fatalf("the nested call failed: %v", err)
	}
	err := f.child.writeFailure()
	if err == nil {
		t.Fatal("the nested call wrote although its policy only reads the workspace")
	}
	if !errors.Is(err, ErrWriteNotGranted) {
		t.Fatalf("the write of the nested call returned %v, want ErrWriteNotGranted", err)
	}
	if f.child.nestedWrote() {
		t.Fatal("the nested call wrote its path although its policy only reads the workspace")
	}
	if content := f.content(t, "b.txt"); content != "two" {
		t.Fatalf("b.txt holds %q, want the untouched %q", content, "two")
	}
	assertNoVersionCarries(t, f, "b.txt", qaBlobHash([]byte("nested")))
}

// TestNestedPathOutsideParentRowsIsRefused checks that a nested
// registration naming a path the parent did not approve is refused before
// its tool runs.
//
// The grant of the parent covers the rows of the parent only, so a nested
// call that names another path never reaches its tool.
func TestNestedPathOutsideParentRowsIsRefused(t *testing.T) {
	f := newNestedFixtureWithChild(t, knownTargetsChildPolicy("c.txt"))
	run := f.startRun(t, t.Context())
	if _, err := run.Run(t.Context()); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	err := f.parent.nestedFailure()
	if err == nil {
		t.Fatal("the nested call named a path the parent did not approve and ran anyway")
	}
	if !errors.Is(err, ErrGrantMismatch) {
		t.Fatalf("the nested call returned %v, want ErrGrantMismatch", err)
	}
	if f.counter.executed() != 1 {
		t.Fatalf("the tools ran %d times, want 1: the nested tool ran although the call was refused",
			f.counter.executed())
	}
	if f.child.nestedWrote() {
		t.Fatal("the nested call wrote its path although it was refused")
	}
	if content := f.content(t, "b.txt"); content != "two" {
		t.Fatalf("b.txt holds %q, want the untouched %q", content, "two")
	}
}

// assertNoVersionCarries fails when a version of the line carries the
// given content hash under the given path.
func assertNoVersionCarries(t *testing.T, f *nestedFixture, path string, hash fileversion.Hash) {
	t.Helper()
	for _, version := range f.timeline(t) {
		entries := f.manifest(t, version.Node)
		if hashOf(entries, path) == hash {
			t.Fatalf("the version %v carries the write under %q", version.Node, path)
		}
	}
}

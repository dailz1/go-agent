//go:build linux && amd64

package fileversion

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// The tests of the materialization.
//
// The stage is materialized from the committed pre-image and never from a
// second read of the live tree. Every entry of the pre-image becomes a
// new inode, the bytes are verified as they are written, and the objects
// of the store are never linked into the copy.

// stageMaterialized is one materialized stage: the pinned pre-image, the
// copy and the scope it serves.
type stageMaterialized struct {
	f        *captureFixture
	scope    StageScope
	preimage Preimage
	tree     string
}

// newStageMaterialized materializes the pre-image of the fixture into a
// fresh tree.
func newStageMaterialized(t *testing.T, f *captureFixture, tree string) *stageMaterialized {
	t.Helper()
	scope := f.scopeOf()
	preimage, err := NewPreimage(scope, f.node, f.tree)
	requireOK(t, err)
	_, err = materializePreimage(t.Context(), materializeRequest{
		scope: scope, preimage: preimage, tree: tree, repo: f.workspace,
	})
	requireOK(t, err)
	return &stageMaterialized{f: f, scope: scope, preimage: preimage, tree: tree}
}

// stageIdentityOf returns the device and inode of a path.
func stageIdentityOf(t *testing.T, path string) (uint64, uint64) {
	t.Helper()
	info, err := os.Stat(path)
	requireOK(t, err)
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("the path %s has no stat", path)
	}
	return uint64(stat.Dev), stat.Ino
}

// TestStageMaterializesPinnedNode covers the materialization of the
// pinned pre-image.
//
// The live tree changes after the pre-image was taken: the staged bytes
// are still the bytes of the pre-image. The objects of the store are
// untouched, and the staged file is a new inode, not a link to the
// object. Two names of one hard-linked inode become two independent
// files.
func TestStageMaterializesPinnedNode(t *testing.T) {
	f := newCaptureFixture(t)
	blob := contentHash([]byte("two")).String()
	hash, err := parseHash(blob)
	requireOK(t, err)
	objectPath := f.store.objectPath(hash)
	before, err := os.ReadFile(objectPath)
	requireOK(t, err)

	tree := filepath.Join(t.TempDir(), "tree")
	made := newStageMaterialized(t, f, tree)

	staged, err := os.ReadFile(filepath.Join(tree, "a.txt"))
	requireOK(t, err)
	if string(staged) != "two" {
		t.Fatalf("the staged file holds %q, want the bytes of the pre-image", staged)
	}
	after, err := os.ReadFile(objectPath)
	requireOK(t, err)
	if string(after) != string(before) {
		t.Fatalf("the object of the store changed: %q -> %q", before, after)
	}
	objectDevice, objectInode := stageIdentityOf(t, objectPath)
	stagedDevice, stagedInode := stageIdentityOf(t, filepath.Join(tree, "a.txt"))
	if objectDevice == stagedDevice && objectInode == stagedInode {
		t.Fatal("the staged file is the object of the store, want a new inode")
	}

	// The live tree changes after the pre-image: the staged bytes do not.
	requireOK(t, os.WriteFile(filepath.Join(f.root, "a.txt"), []byte("three"), 0o644))
	staged, err = os.ReadFile(filepath.Join(tree, "a.txt"))
	requireOK(t, err)
	if string(staged) != "two" {
		t.Fatalf("the staged file holds %q after the live tree changed, want the bytes of the pre-image", staged)
	}
	if got := f.read(t, "a.txt"); got != "three" {
		t.Fatalf("the live file holds %q, want the hand edit", got)
	}

	// Two names of one hard-linked inode become two independent files.
	linked := commitNode(t, f.store, "op:node-linked", NodeRequest{
		Line: f.line, Parent: f.node,
		Changes: []Change{
			blobChange("one.txt", "linked", 0o644),
			blobChange("two.txt", "linked", 0o644),
		},
	})
	linkedTree := nodeTreeHash(t, f.store, linked.ID)
	linkedScope := f.scopeOf()
	linkedPreimage, err := NewPreimage(linkedScope, linked.ID, linkedTree)
	requireOK(t, err)
	linkedCopy := filepath.Join(t.TempDir(), "tree")
	_, err = materializePreimage(t.Context(), materializeRequest{
		scope: linkedScope, preimage: linkedPreimage, tree: linkedCopy, repo: f.workspace,
	})
	requireOK(t, err)
	firstDevice, firstInode := stageIdentityOf(t, filepath.Join(linkedCopy, "one.txt"))
	secondDevice, secondInode := stageIdentityOf(t, filepath.Join(linkedCopy, "two.txt"))
	if firstDevice == secondDevice && firstInode == secondInode {
		t.Fatal("the two names of one inode are one file in the stage, want two independent files")
	}
	for _, name := range []string{"one.txt", "two.txt"} {
		content, err := os.ReadFile(filepath.Join(linkedCopy, name))
		requireOK(t, err)
		if string(content) != "linked" {
			t.Fatalf("the staged file %s holds %q, want the bytes of the pre-image", name, content)
		}
	}
	_ = made
}

// TestStageMaterializationRefusesWhatItCannotCopy covers the refusals of
// the copy.
//
// A pre-image of another scope, a tree that is already there and a
// missing object are refused, and a refused copy leaves no tree behind.
func TestStageMaterializationRefusesWhatItCannotCopy(t *testing.T) {
	f := newCaptureFixture(t)
	scope := f.scopeOf()
	preimage, err := NewPreimage(scope, f.node, f.tree)
	requireOK(t, err)
	other := scope
	other.Operation = OperationID("other-operation")
	foreign, err := NewPreimage(other, f.node, f.tree)
	requireOK(t, err)
	tree := filepath.Join(t.TempDir(), "tree")
	if _, err := materializePreimage(t.Context(), materializeRequest{
		scope: scope, preimage: foreign, tree: tree, repo: f.workspace,
	}); err == nil {
		t.Fatal("a pre-image of another scope was materialized")
	}
	if _, err := os.Stat(tree); !os.IsNotExist(err) {
		t.Fatal("the refused copy left a tree behind")
	}
	made := newStageMaterialized(t, f, tree)
	if _, err := materializePreimage(t.Context(), materializeRequest{
		scope: scope, preimage: made.preimage, tree: tree, repo: f.workspace,
	}); err == nil {
		t.Fatal("a tree that is already there was materialized again")
	}
	// A pre-image whose content object is gone is refused, and no
	// copy is left behind.
	hash, err := parseHash(contentHash([]byte("two")).String())
	requireOK(t, err)
	requireOK(t, os.Remove(f.store.objectPath(hash)))
	gone := filepath.Join(t.TempDir(), "tree")
	if _, err := materializePreimage(t.Context(), materializeRequest{
		scope: scope, preimage: preimage, tree: gone, repo: f.workspace,
	}); err == nil {
		t.Fatal("a pre-image with a missing object was materialized")
	}
	if _, err := os.Stat(gone); !os.IsNotExist(err) {
		t.Fatal("the refused copy left a tree behind")
	}
}

// TestStageExtractionRefusesSpecialEntries covers the entries the
// extraction may not touch.
//
// A symbolic link in the stage is never followed and a fifo is never
// opened: both make the extraction refuse, and a refusal yields no plan.
func TestStageExtractionRefusesSpecialEntries(t *testing.T) {
	f := newCaptureFixture(t)
	tree := filepath.Join(t.TempDir(), "tree")
	made := newStageMaterialized(t, f, tree)
	link := filepath.Join(tree, "escape")
	requireOK(t, os.Symlink(filepath.Join(f.root, "a.txt"), link))
	_, err := extractStagePlan(t.Context(), extractRequest{
		scope: made.scope, preimage: made.preimage, tree: tree, repo: f.workspace,
	})
	if err == nil {
		t.Fatal("the extraction followed a symbolic link in the stage")
	}
	if !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("the extraction refused the link for the wrong reason: %v", err)
	}
	requireOK(t, os.Remove(link))
	fifo := filepath.Join(tree, "pipe")
	requireOK(t, syscall.Mkfifo(fifo, 0o600))
	if _, err := extractStagePlan(t.Context(), extractRequest{
		scope: made.scope, preimage: made.preimage, tree: tree, repo: f.workspace,
	}); err == nil {
		t.Fatal("the extraction opened a fifo in the stage")
	}
}

// TestStageExtractionComparesTheWholeStage covers the comparison of the
// stage with the pre-image.
//
// A path only the stage holds is a creation, a path only the pre-image
// holds is a deletion, and a path both hold with the same bytes is no
// action at all.
func TestStageExtractionComparesTheWholeStage(t *testing.T) {
	f := newCaptureFixture(t)
	tree := filepath.Join(t.TempDir(), "tree")
	made := newStageMaterialized(t, f, tree)
	plan, err := extractStagePlan(t.Context(), extractRequest{
		scope: made.scope, preimage: made.preimage, tree: tree, repo: f.workspace,
	})
	if !isNoNetChange(err) {
		t.Fatalf("the extraction of an unchanged stage answered %v, want no net change", err)
	}
	requireOK(t, os.WriteFile(filepath.Join(tree, "a.txt"), []byte("three"), 0o644))
	requireOK(t, os.WriteFile(filepath.Join(tree, "new.txt"), []byte("new"), 0o644))
	plan, err = extractStagePlan(t.Context(), extractRequest{
		scope: made.scope, preimage: made.preimage, tree: tree, repo: f.workspace,
	})
	requireOK(t, err)
	rows := plan.Rows()
	if len(rows) != 2 {
		t.Fatalf("the plan holds %d rows, want two: %+v", len(rows), rows)
	}
	if rows[0].Path != "a.txt" || rows[0].AllowedActions[0] != "replace" {
		t.Fatalf("the first row is %+v, want a replacement of a.txt", rows[0])
	}
	if rows[1].Path != "new.txt" || rows[1].AllowedActions[0] != "create" {
		t.Fatalf("the second row is %+v, want a creation of new.txt", rows[1])
	}
	if rows[0].ExpectedF.Blob == nil || rows[1].DesiredF == nil || rows[1].DesiredF.Blob == nil {
		t.Fatal("the rows name no content objects")
	}
}

// isNoNetChange reports whether the error says the stage holds no change.
func isNoNetChange(err error) bool {
	return err != nil && err == ErrNoNetChange
}

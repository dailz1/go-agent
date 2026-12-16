//go:build linux

package fileversion

// The real-environment acceptance of the storage core: a repository on a
// persistent filesystem, with the locks, the physical identity, the
// hard-link publication and the sync order observed on the real disk; a
// second process reading what the first one made durable; and the
// certification gate of the confined shell.
//
// The sync order is observed through the package's filesystem seam over
// the real disk: the seam is the only window the storage core has onto
// fsync, and here it passes every call through and only records it. A
// certified run (FILEVERSION_CERTIFY=1) requires every prerequisite; a
// plain run skips the part a machine cannot give and prints the reason.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

// memoryFilesystems are the filesystem types that lose their content when
// the last reference goes away; a repository on them is not on a disk.
var memoryFilesystems = []int64{0x01021994, 0x858458f6, 0x794c7630}

// persistentDirectory creates a directory for a real-filesystem test
// beside the package, outside the temporary tree, and refuses a memory
// filesystem in a certified run.
func persistentDirectory(t *testing.T, prefix string) string {
	t.Helper()
	base, err := os.MkdirTemp(".", prefix)
	if err != nil {
		t.Fatalf("create the directory beside the package: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	if absolute, err := filepath.Abs(base); err == nil {
		base = absolute
	}
	var filesystem syscall.Statfs_t
	if err := syscall.Statfs(base, &filesystem); err != nil {
		t.Fatalf("statfs %s: %v", base, err)
	}
	if slices.Contains(memoryFilesystems, int64(filesystem.Type)) {
		if stageCertified() {
			t.Fatalf("the certified deployment keeps its repository on a memory filesystem (type %#x)", filesystem.Type)
		}
		t.Skipf("the directory beside the package is on a memory filesystem (type %#x); the real-disk evidence needs a persistent one", filesystem.Type)
	}
	return base
}

// TestCertifRealFilesystemLocksIdentityHardlinksSyncs creates a
// repository on a persistent filesystem and checks on the real disk: the
// meta pins the device and inode of both lock files; a second handle is
// refused the project lock while the first one holds it; an object is
// published by a hard link, stored once for the same bytes, with the
// staging directory empty afterwards; the staged file is synced before
// its shard directory, the objects directory and the log; and a second
// process reads the committed manifest.
func TestCertifRealFilesystemLocksIdentityHardlinksSyncs(t *testing.T) {
	base := persistentDirectory(t, "real-fs-")
	repo := filepath.Join(base, "repo")
	record := &wpRecordFS{fsys: osFS{}}
	ctx := context.Background()
	s, err := Create(ctx, repo, withFS(record))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer func() { _ = s.Close() }()

	// Identity: the meta pins the device and inode of both lock files.
	for path, pinned := range map[string]devInode{filepath.Join(repo, lockName): s.info.lock, filepath.Join(repo, readersName): s.info.readers} {
		var st syscall.Stat_t
		if err := syscall.Stat(path, &st); err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if got := (devInode{Dev: uint64(st.Dev), Ino: st.Ino}); got != pinned {
			t.Fatalf("the meta pins %v for %s; the file is %v", pinned, path, got)
		}
	}
	if s.holderExited(s.holderID()) {
		t.Fatal("the holder of a live handle reads as exited")
	}

	// Locks: a second handle on the real disk is refused the project lock
	// while the first one holds it.
	other, err := Open(ctx, repo)
	if err != nil {
		t.Fatalf("second open: %v", err)
	}
	defer func() { _ = other.Close() }()
	release, err := s.lockExclusive(ctx)
	if err != nil {
		t.Fatalf("take the project lock: %v", err)
	}
	if _, err := other.lockExclusiveNB(); !errors.Is(err, ErrBusy) {
		t.Fatalf("the second handle took the project lock the first one holds: %v", err)
	}
	if other.holderExited(other.holderID()) {
		t.Fatal("the holder of the second live handle reads as exited")
	}
	release()
	if free, err := other.lockExclusiveNB(); err != nil {
		t.Fatalf("the project lock stayed taken after the release: %v", err)
	} else {
		free()
	}

	// Publication by hard link: the staged file is synced before its
	// shard directory, the objects directory and the log; the staging
	// directory is empty afterwards and the object is stored once.
	syncsBefore := len(record.syncs())
	first, err := s.CommitNode(ctx, "op:real-1", NodeRequest{
		NewLine: "main", Changes: []Change{blobChange("a.txt", "one", 0o644), blobChange("b.txt", "two", 0o644)},
	})
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	syncs := record.syncs()[syncsBefore:]
	objectPath := s.objectPath(contentHash([]byte("one")))
	shard := filepath.Dir(objectPath)
	if !wpSyncOrder(syncs, filepath.Join(repo, objectsName, "tmp"), shard, filepath.Join(repo, objectsName), filepath.Join(repo, logName)) {
		t.Fatalf("the syncs of the commit came as %v; want the staged file, its shard %s, the objects directory and the log in that order", syncs, shard)
	}
	entries, err := os.ReadDir(filepath.Join(repo, objectsName, "tmp"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("the staging directory holds %v after the commit: %v", entries, err)
	}
	var before syscall.Stat_t
	if err := syscall.Stat(objectPath, &before); err != nil {
		t.Fatalf("stat the object: %v", err)
	}
	if before.Nlink != 1 {
		t.Fatalf("the published object has %d links, want one name", before.Nlink)
	}
	if _, err := s.CommitNode(ctx, "op:real-2", NodeRequest{Line: first.Line, Parent: first.ID, Changes: []Change{blobChange("a.txt", "one", 0o644)}}); err != nil {
		t.Fatalf("commit the same bytes: %v", err)
	}
	var after syscall.Stat_t
	if err := syscall.Stat(objectPath, &after); err != nil {
		t.Fatalf("stat the object again: %v", err)
	}
	if after.Ino != before.Ino || after.Nlink != 1 {
		t.Fatalf("the same bytes were stored again: inode %d became %d with %d links", before.Ino, after.Ino, after.Nlink)
	}

	// A second process reads what the first one made durable.
	reader := startWPChild(t, wpBrief{Repo: repo})
	reader.do(t, wpCmd{Cmd: "open-store"})
	reader.expect(t, "opened")
	reader.do(t, wpCmd{Cmd: "manifest", Node: uint64(first.ID)})
	manifest := reader.expect(t, "manifest")
	if manifest.Tag != "a.txt,b.txt" {
		t.Fatalf("the second process read the manifest %q", manifest.Tag)
	}
	reader.do(t, wpCmd{Cmd: "quit"})
	reader.expect(t, "bye")
	assertInvariants(t, s)
	assertUsageMatchesTraversal(t, s)
}

// wpSyncOrder reports whether each path was synced, each after the one
// before.
func wpSyncOrder(syncs []string, paths ...string) bool {
	position := 0
	for _, path := range paths {
		found := -1
		for i := position; i < len(syncs); i++ {
			if syncs[i] == path {
				found = i
				break
			}
		}
		if found < 0 {
			return false
		}
		position = found + 1
	}
	return true
}

// TestCertifRealConfinedShell is the certification gate of the confined
// shell. A plain run pins the refusal this machine gives for a writable
// shell and prints the reasons, then skips the demonstration; a certified
// run fails on the same reasons, because on a certified deployment an
// unavailable prerequisite is a failure. The demonstration itself needs a
// writable profile and a shell in the runtime of the stage, which the
// staging fixture of this build does not carry.
func TestCertifRealConfinedShell(t *testing.T) {
	base := persistentDirectory(t, "shell-probe-")
	capability := stageProbeCapability(t, base)
	if capability.Mode != ModeWritable {
		if !hasReason(capability.Reasons, ReasonWritableNotEstablished) && !hasReason(capability.Reasons, ReasonNoBoundedSlot) &&
			!hasReason(capability.Reasons, ReasonIsolationUnproven) {
			t.Fatalf("the probe offered no writable shell without naming why: %+v", capability)
		}
		if stageCertified() {
			t.Fatalf("the certified deployment cannot confine a writable shell on this machine (strongest mode %s): %v", capability.Mode, capability.Reasons)
		}
		t.Skipf("this machine offers no writable stage (strongest mode %s); the real confined shell is demonstrated on a certified deployment only: %v",
			capability.Mode, capability.Reasons)
	}
	if stageCertified() {
		t.Fatalf("the machine offers a writable stage (%s) but this build carries no shell in the stage runtime; the writable certification of a real shell is not implemented here", capability.Mode)
	}
	t.Skipf("this machine offers a writable stage (%s) outside a certified run; the demonstration runs under FILEVERSION_CERTIFY=1 only", capability.Mode)
}

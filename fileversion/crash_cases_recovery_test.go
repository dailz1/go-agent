package fileversion

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// TestCrashMatrix_HardLinkAliasEqualLengthOverwrite pins the alias case: an
// unpromoted overwrite of the same length through one of two names of one
// inode is undone for both names, and a promoted one reaches both.
func TestCrashMatrix_HardLinkAliasEqualLengthOverwrite(t *testing.T) {
	for _, synced := range []bool{false, true} {
		t.Run(map[bool]string{false: "unsynced", true: "synced"}[synced], func(t *testing.T) {
			root, m := modelRoot(t)
			if err := m.Mkdir(root, 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			syncModelDir(t, m, filepath.Dir(root))
			syncModelDir(t, m, root)
			original := filepath.Join(root, "final")
			alias := filepath.Join(root, "alias")
			modelWrite(t, m, original, "aaaa", true)
			if err := m.Link(original, alias); err != nil {
				t.Fatalf("link: %v", err)
			}
			syncModelDir(t, m, root)

			f, err := m.OpenFile(alias, os.O_WRONLY, 0)
			if err != nil {
				t.Fatalf("open alias: %v", err)
			}
			if _, err := f.WriteAt([]byte("bbbb"), 0); err != nil {
				t.Fatalf("overwrite: %v", err)
			}
			if synced {
				if err := f.Sync(); err != nil {
					t.Fatalf("sync: %v", err)
				}
			}
			if err := f.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}
			m.crash()

			want := "aaaa"
			if synced {
				want = "bbbb"
			}
			for _, path := range []string{original, alias} {
				if got := modelRead(t, path); got != want {
					t.Fatalf("%s after the cut = %q, want %q", path, got, want)
				}
			}
		})
	}
}

// TestCrashMatrix_CrossDirectoryRenameWithNewAncestors pins the rename case:
// a file moved into a directory chain that was created but never synced is
// back at its durable name after the cut, and the chain is gone.
func TestCrashMatrix_CrossDirectoryRenameWithNewAncestors(t *testing.T) {
	root, m := modelRoot(t)
	if err := m.Mkdir(root, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	old := filepath.Join(root, "old")
	if err := m.Mkdir(old, 0o700); err != nil {
		t.Fatalf("mkdir old: %v", err)
	}
	syncModelDir(t, m, filepath.Dir(root))
	syncModelDir(t, m, root)
	syncModelDir(t, m, old)
	source := filepath.Join(old, "f")
	modelWrite(t, m, source, "payload", true)
	syncModelDir(t, m, old)

	deep := filepath.Join(root, "new", "deep")
	if err := m.Mkdir(filepath.Join(root, "new"), 0o700); err != nil {
		t.Fatalf("mkdir new: %v", err)
	}
	if err := m.Mkdir(deep, 0o700); err != nil {
		t.Fatalf("mkdir deep: %v", err)
	}
	if err := m.Rename(source, filepath.Join(deep, "f")); err != nil {
		t.Fatalf("rename: %v", err)
	}
	m.crash()

	if got := modelRead(t, source); got != "payload" {
		t.Fatalf("durable name after the cut = %q", got)
	}
	modelGone(t, filepath.Join(root, "new"))
}

// TestCrashMatrix_ForeignFrameSurvivesThenSecondCut pins the takeover case:
// a complete frame another holder wrote without syncing survives one cut,
// the next open must make it durable, and a second cut that loses every
// unpromoted byte must still find it.
func TestCrashMatrix_ForeignFrameSurvivesThenSecondCut(t *testing.T) {
	if !platformSupported() {
		t.Skip("repository locking unavailable")
	}
	env := newMatrixEnv(t, true)
	s := env.createRepo(t)
	frame := frames(t, firstNode(t, s))
	requireOK(t, s.withProject(t.Context(), func() error {
		n, err := s.logFile.WriteAt(frame, 0)
		if n != len(frame) {
			t.Fatalf("wrote %d of %d bytes", n, len(frame))
		}
		return err
	}))
	requireOK(t, s.Close())
	before := snapshotFDs(t, env.set)
	endIncarnation(t, env.set, before)

	after, err := Open(t.Context(), env.repo, withFS(env.set))
	requireOK(t, err)
	if _, err := after.Node(t.Context(), 1); err != nil {
		t.Fatalf("the surviving foreign frame was not adopted: %v", err)
	}
	requireOK(t, after.Close())

	for _, m := range env.set.models {
		m.survive = false
	}
	second := snapshotFDs(t, env.set)
	endIncarnation(t, env.set, second)

	reopened := reopenAfterCut(t, env)
	if reopened == nil {
		t.Fatal("the repository stopped being initialized")
	}
	defer func() { _ = reopened.Close() }()
	assertInvariants(t, reopened)
	if _, err := reopened.Node(t.Context(), 1); err != nil {
		t.Fatalf("the takeover did not make the foreign frame durable: %v", err)
	}
	if got := logBytes(t, reopened); !bytes.Equal(got, frame) {
		t.Fatalf("log after the second cut = %d bytes, want the %d-byte frame", len(got), len(frame))
	}
}

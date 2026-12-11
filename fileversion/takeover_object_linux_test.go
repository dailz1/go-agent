//go:build linux

package fileversion

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTakeover_BadObjectStopsBeforeCleanup(t *testing.T) {
	for _, state := range []string{"symlink", "tree payload", "blob header"} {
		t.Run(state, func(t *testing.T) {
			s := logRepo(t, osFS{})
			h := fixtureObject(t, s, blobKind, []byte("live"))
			root := fixtureTree(t, s, treeEntry{Name: "a", Entry: Entry{Hash: h, Size: 4}})
			r := rooted(t, indexNode(t, 1, 1, 0, 1, "main", false, 0), root)
			injectLog(t, s, frames(t, r))
			_, temp := mustStage(t, s, "private")
			requireOK(t, s.Close())
			path := s.objectPath(root)
			switch state {
			case "symlink":
				target := filepath.Join(t.TempDir(), "linked")
				requireOK(t, os.Rename(path, target))
				requireOK(t, os.Symlink(target, path))
			case "tree payload":
				corruptObjectFixture(t, s, path, 22)
			case "blob header":
				corruptObjectFixture(t, s, s.objectPath(h), 0)
			}
			a, err := Open(t.Context(), s.root)
			if a != nil {
				a.Close()
				t.Fatal("accepted invalid object")
			}
			requireError(t, err, ErrCorruptObject)
			mustStatObject(t, s, temp)
		})
	}
}

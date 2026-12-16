package fileversion

import "testing"

// The paths the write service never touches.

// TestWriteServiceRefusesUnusablePaths holds the paths the write service
// never touches.
func TestWriteServiceRefusesUnusablePaths(t *testing.T) {
	f := newWriteFixture(t)
	for _, path := range []string{"/etc/passwd", "", ".", "..", "a/../b", "a//b"} {
		read, err := f.workspace.ReadForUpdate(t.Context(), f.seat, UpdateRequest{
			Path: path, Copy: f.copyState(),
		})
		if err == nil {
			t.Fatalf("the path %q was read: %+v", path, read)
		}
	}
}

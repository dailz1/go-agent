package fileversion

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestObjectWalk_IgnoresTempAndMalformed(t *testing.T) {
	s := objectTestStore(t, false, 4096)
	h, tmp := mustStage(t, s, "good")
	mustPublish(t, s, tmp, h)
	suffix := strings.Repeat("a", 62)
	objects := filepath.Join(s.root, "objects")
	for _, rel := range []string{
		"tmp/" + suffix, "xy/" + suffix, "AB/" + suffix,
		"ab/" + strings.ToUpper(suffix), "ab/" + suffix[:61],
		"ab/" + suffix + "0", "ab/repair-" + suffix,
	} {
		path := filepath.Join(objects, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("ignored"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(objects, "ab", suffix), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(objectFixturePath(s, h), filepath.Join(objects, "ab", strings.Repeat("b", 62))); err != nil {
		t.Fatal(err)
	}
	got := make(map[string]int64)
	err := s.walkObjects(func(name string, size int64) error {
		if _, exists := got[name]; exists {
			t.Fatalf("duplicate object %q", name)
		}
		got[name] = size
		return nil
	})
	want := map[string]int64{h.String(): 26}
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("walk yielded %v, %v; want %v", got, err, want)
	}
}

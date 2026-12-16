package fileversion

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"
)

// Share decoded slices between reads to expose accidental in-place edits.
type treeTestStore map[Hash][]treeEntry

func (s treeTestStore) read(h Hash) ([]treeEntry, error) {
	if dir, ok := s[h]; ok {
		return dir, nil
	}
	return nil, fmt.Errorf("unexpected read of %s", h)
}

func (s treeTestStore) add(t testing.TB, objects treeObjects) {
	t.Helper()
	for h, raw := range objects {
		dir, err := decodeTree(raw)
		if err != nil || hashTree(raw) != h {
			t.Fatalf("invalid produced object %s: %v", h, err)
		}
		if _, ok := s[h]; !ok {
			s[h] = dir
		}
	}
}

func buildTestTree(t testing.TB, files map[string]Entry) (Hash, treeTestStore) {
	t.Helper()
	root, objs, err := newTreeFromMap(files)
	if err != nil {
		t.Fatal(err)
	}
	store := make(treeTestStore)
	store.add(t, objs)
	return root, store
}

func walkTestTree(t *testing.T, read treeReader, root Hash) ([]string, map[string]Entry) {
	t.Helper()
	var paths []string
	files := make(map[string]Entry)
	err := read.walk(root, func(path string, e Entry) error {
		if _, ok := files[path]; ok {
			t.Fatalf("walk produced duplicate %q", path)
		}
		paths = append(paths, path)
		files[path] = e
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return paths, files
}

func TestTree_MatchesMapOracle(t *testing.T) {
	const steps = 2000
	rng := rand.New(rand.NewPCG(41, 8))
	dirs := []string{"", "foo/", "foo.bar/", "x/y/", "a/", "b/c/d/"}
	model := make(map[string]map[string]Entry)
	root, store := buildTestTree(t, nil)
	for step := range steps {
		dir := dirs[rng.IntN(len(dirs))]
		name := fmt.Sprintf("f%02d", rng.IntN(8))
		path := dir + name
		if model[dir] == nil {
			model[dir] = make(map[string]Entry)
		}
		oldRoot := root
		old, existed := model[dir][name]
		var objs treeObjects
		var err error
		var wantChange bool
		if rng.IntN(3) == 0 {
			root, objs, err = treeReader(store.read).remove(root, path)
			delete(model[dir], name)
			wantChange = existed
		} else {
			e := Entry{Hash: Hash{byte(step)}, Size: uint64(step), Mode: 0644}
			root, objs, err = treeReader(store.read).set(root, path, e)
			model[dir][name] = e
			wantChange = !existed || e != old
		}
		if err != nil {
			t.Fatalf("step %d at %s: %v", step, path, err)
		}
		store.add(t, objs)
		read := treeReader(store.read)
		paths, got := walkTestTree(t, read, root)
		want := make(map[string]Entry)
		for prefix, entries := range model {
			for leaf, e := range entries {
				want[prefix+leaf] = e
			}
		}
		if !maps.Equal(got, want) || !slices.IsSorted(paths) {
			t.Fatalf("step %d: got %v, want %v (and ordered walk)", step, got, want)
		}
		e, ok, err := read.lookup(root, path)
		if v, present := want[path]; err != nil || ok != present || e != v {
			t.Fatalf("step %d lookup %s: %v, %v, %v; want %v, %v", step, path, e, ok, err, v, present)
		}
		changes, err := read.diff(oldRoot, root)
		if err != nil || wantChange && !slices.Equal(changes, []string{path}) || !wantChange && len(changes) != 0 {
			t.Fatalf("step %d diff: %v, %v; path = %q, change = %v", step, changes, err, path, wantChange)
		}
	}
	t.Logf("seed PCG(41, 8): %d insert/replace/delete steps matched map, lookup, and diff", steps)
}

func TestTree_SetKeepsOldObjectsReadable(t *testing.T) {
	old := map[string]Entry{"a/f": {Size: 1}, "a/g": {Size: 2}}
	root, store := buildTestTree(t, old)
	read := treeReader(store.read)
	newRoot, objs, err := read.set(root, "a/f", Entry{Size: 3})
	if err != nil || newRoot == root {
		t.Fatalf("set: root = %s, err = %v", newRoot, err)
	}
	store.add(t, objs)
	_, got := walkTestTree(t, read, root)
	if !maps.Equal(got, old) {
		t.Fatalf("old root changed: got %v, want %v", got, old)
	}
}

func TestTree_DiffSkipsSharedSubtrees(t *testing.T) {
	root, store := buildTestTree(t, map[string]Entry{
		"x/deep/keep": {Size: 1}, "foo/old": {Size: 2}, "foo.bar": {Mode: 0644},
	})
	after, objs, err := newTreeFromMap(map[string]Entry{
		"x/deep/keep": {Size: 1}, "foo": {Size: 3}, "foo.bar": {Mode: 0600}, "new/nested/f": {},
	})
	if err != nil {
		t.Fatal(err)
	}
	store.add(t, objs)
	calls := 0
	read := treeReader(func(h Hash) ([]treeEntry, error) {
		calls++
		return store.read(h)
	})
	changes, err := read.diff(root, after)
	if want := []string{"foo", "foo.bar", "foo/old", "new/nested/f"}; err != nil || !slices.Equal(changes, want) {
		t.Fatalf("diff = %v, %v; want %v", changes, err, want)
	}
	if calls != 5 {
		t.Fatalf("directory reads = %d; want 5 (two roots and three changed directories)", calls)
	}
}

func TestTree_WalkIsNameOrdered(t *testing.T) {
	root, store := buildTestTree(t, nil)
	read := treeReader(store.read)
	for _, path := range []string{"z", "foo/z", "foo0", "foo.bar", "foo/a", "a"} {
		next, objs, err := read.set(root, path, Entry{})
		if err != nil {
			t.Fatal(err)
		}
		root = next
		store.add(t, objs)
	}
	got, _ := walkTestTree(t, read, root)
	want := []string{"a", "foo.bar", "foo/a", "foo/z", "foo0", "z"}
	if !slices.Equal(got, want) {
		t.Fatalf("walk = %v, want %v", got, want)
	}
}

func TestTree_NewObjectsPerChange(t *testing.T) {
	root, store := buildTestTree(t, map[string]Entry{"a/b/f": {}, "a/side/f": {}, "other/f": {}})
	next, objs, err := treeReader(store.read).set(root, "a/b/f", Entry{Mode: 0644})
	if err != nil || len(objs) != 3 {
		t.Fatalf("got %d objects, %v; want exactly 3", len(objs), err)
	}
	for h := range objs {
		if _, ok := store[h]; ok {
			t.Fatalf("re-emitted old object %s", h)
		}
	}
	store.add(t, objs)
	got, ok, err := treeReader(store.read).lookup(next, "a/b/f")
	if err != nil || !ok || got.Mode != 0644 {
		t.Fatalf("updated file: %+v, %v, %v", got, ok, err)
	}
}

func TestTree_RemovePrunesEmptyDirectories(t *testing.T) {
	root, store := buildTestTree(t, map[string]Entry{"a/b/f": {}, "a/keep": {}})
	read := treeReader(store.read)
	next, objs, err := read.remove(root, "a/b/f")
	if err != nil || len(objs) != 2 {
		t.Fatalf("remove got %d objects, %v; want 2", len(objs), err)
	}
	want, _ := buildTestTree(t, map[string]Entry{"a/keep": {}})
	if next != want {
		t.Fatalf("pruned root %s, want %s", next, want)
	}
	store.add(t, objs)
	last, objs, err := read.remove(next, "a/keep")
	if err != nil || last != emptyTreeHash || len(objs) != 1 {
		t.Fatalf("remove last: root %s, %d objects, %v", last, len(objs), err)
	}
	store.add(t, objs)
}

func TestTree_CanonicalHashIndependentOfInsertOrder(t *testing.T) {
	build := func(order []string) Hash {
		root := emptyTreeHash
		raw := make(treeObjects)
		read := treeReader(func(h Hash) ([]treeEntry, error) { return decodeTree(raw[h]) })
		for _, path := range order {
			next, objs, err := read.set(root, path, Entry{Size: uint64(len(path))})
			if err != nil {
				t.Fatal(err)
			}
			root = next
			maps.Copy(raw, objs)
		}
		return root
	}
	a := build([]string{"foo/a", "foo.bar", "foo/z", "a"})
	b := build([]string{"a", "foo/z", "foo.bar", "foo/a"})
	if a != b {
		t.Fatalf("same files produced different roots: %s and %s", a, b)
	}
}

func TestTree_PathConflicts(t *testing.T) {
	root, store := buildTestTree(t, map[string]Entry{"a/b": {}, "file": {}})
	read := treeReader(store.read)
	for _, path := range []string{"file/f", "a", "a//f", "a/../f", "/f"} {
		if _, _, err := read.set(root, path, Entry{}); !errors.Is(err, ErrInvalid) {
			t.Errorf("set %q returned %v, want ErrInvalid", path, err)
		}
	}
}

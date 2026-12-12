package fileversion

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

// Example walks one repository through the whole storage core: create it,
// commit two versions of one file, list the second version, diff the two
// versions of the path, and delete the older version.
func Example() {
	ctx := context.Background()
	dir, err := os.MkdirTemp("", "fileversion-example")
	if err != nil {
		fmt.Println("temp dir:", err)
		return
	}
	defer os.RemoveAll(dir)

	store, err := Create(ctx, filepath.Join(dir, "repo"))
	if err != nil {
		fmt.Println("create:", err)
		return
	}
	defer store.Close()

	// A change announces the hash of its content, and the store refuses a
	// mismatch before it publishes anything.
	change := func(path, content string) Change {
		digest := newObjectDigest(blobKind)
		digest.Write([]byte(content))
		var hash Hash
		digest.Sum(hash[:0])
		return Change{Path: path, Src: Source{Data: []byte(content)}, Hash: hash, Mode: 0o644}
	}

	first, err := store.CommitNode(ctx, "example-commit-1", NodeRequest{
		NewLine: "main",
		Changes: []Change{change("main.go", "package main\n\nfunc main() {}\n")},
	})
	if err != nil {
		fmt.Println("commit:", err)
		return
	}
	fmt.Printf("committed %s on line %s\n", first.ID, first.Line)

	second, err := store.CommitNode(ctx, "example-commit-2", NodeRequest{
		Line:    first.Line,
		Parent:  first.ID,
		Changes: []Change{change("main.go", "package main\n\nfunc main() { println(\"hi\") }\n")},
	})
	if err != nil {
		fmt.Println("commit:", err)
		return
	}
	fmt.Printf("committed %s on line %s\n", second.ID, second.Line)

	entries, err := store.Manifest(ctx, second.ID)
	if err != nil {
		fmt.Println("manifest:", err)
		return
	}
	for _, entry := range entries {
		fmt.Printf("manifest: %s (%d bytes)\n", entry.Path, entry.Size)
	}

	diff, err := store.Diff(ctx, first.ID, second.ID, "main.go")
	if err != nil {
		fmt.Println("diff:", err)
		return
	}
	fmt.Printf("diff %s..%s: +%d -%d\n", first.ID, second.ID, diff.Added, diff.Deleted)

	deleted, err := store.Delete(ctx, "example-delete-1", DeleteRequest{Nodes: []NodeID{first.ID}})
	if err != nil {
		fmt.Println("delete:", err)
		return
	}
	fmt.Printf("deleted %s, %d bytes reclaimable\n", deleted.Deleted[0], deleted.Reclaimable)

	// Output:
	// committed v1 on line 1
	// committed v2 on line 1
	// manifest: main.go (44 bytes)
	// diff v1..v2: +1 -1
	// deleted v1, 135 bytes reclaimable
}

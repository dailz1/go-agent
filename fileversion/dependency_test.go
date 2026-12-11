package fileversion

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// TestDependencies_StdlibOnly pins the storage core's dependency shape:
// every import in every non-test file of this package must be a
// standard-library path (no dot in the first path element). An import of
// the go-agent module itself is equally forbidden — the kernel must never
// be reachable from here, in either direction.
func TestDependencies_StdlibOnly(t *testing.T) {
	const root = "."
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imp := range file.Imports {
			p := strings.Trim(imp.Path.Value, `"`)
			if !strings.Contains(p, ".") {
				continue // standard library
			}
			t.Errorf("%s: import %q: only standard-library imports are allowed here; module imports (github.com/dailz1/go-agent/...) are forbidden in this package",
				path, p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk package sources: %v", err)
	}
}

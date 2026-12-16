package fileversion

import (
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// TestDependencies_StdlibOnly pins the storage core's dependency shape:
// every import in every non-test file of this package must be a
// standard-library path (no dot in the first path element). An import of
// the go-agent module itself is equally forbidden — the kernel must never
// be reachable from here, in either direction.
//
// Only this package's own files are checked. A subdirectory is a separate
// package with its own contract: fileversion/host is the agent-facing
// satellite and is allowed to import the kernel.
func TestDependencies_StdlibOnly(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package directory: %v", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		path := entry.Name()
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, imp := range file.Imports {
			p := strings.Trim(imp.Path.Value, `"`)
			if !strings.Contains(p, ".") {
				continue // standard library
			}
			t.Errorf("%s: import %q: only standard-library imports are allowed here; module imports (github.com/dailz1/go-agent/...) are forbidden in this package",
				path, p)
		}
	}
}

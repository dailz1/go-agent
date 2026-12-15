package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestBootstrapProjectRegistersOnce checks the bootstrap of a project:
// the first call commits the live regular files as the first version,
// opens the project, registers the copy and binds the thread; the second
// call writes nothing and answers the same registration.
func TestBootstrapProjectRegistersOnce(t *testing.T) {
	root := t.TempDir()
	settings := projectSettings{
		RepositoryPath: filepath.Join(root, "repo"), RootRegistryPath: filepath.Join(root, "roots.json"),
		WorkspacePath: filepath.Join(root, "work"), Project: "proj", CopyID: "copy",
		StoreNamespace: "ns", ThreadID: "th", Quota: 1 << 20,
	}
	for name, content := range map[string]string{"a.txt": "one", "dir/b.txt": "two"} {
		if err := os.MkdirAll(filepath.Join(settings.WorkspacePath, filepath.Dir(name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(settings.WorkspacePath, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("a.txt", filepath.Join(settings.WorkspacePath, "link")); err != nil {
		t.Skipf("the symbolic link could not be created: %v", err)
	}
	registration, err := bootstrapProject(t.Context(), settings)
	if err != nil {
		t.Fatalf("bootstrapProject: %v", err)
	}
	handle, err := openRepository(t, settings.RepositoryPath)
	if err != nil {
		t.Fatalf("open the repository: %v", err)
	}
	defer handle.Close()
	if got := versions(t, handle); len(got) != 1 || got[0] != "v1" {
		t.Fatalf("the first version is not alone on its line: %v", got)
	}
	manifest, err := handle.Manifest(t.Context(), 1)
	if err != nil {
		t.Fatalf("Manifest: %v", err)
	}
	var paths []string
	for _, entry := range manifest {
		paths = append(paths, entry.Path)
	}
	if strings.Join(paths, ",") != "a.txt,dir/b.txt" {
		t.Fatalf("the first version holds %v; want the regular files alone in path order", paths)
	}
	workspace, err := openWorkspace(t, settings)
	if err != nil {
		t.Fatalf("open the workspace: %v", err)
	}
	defer workspace.Close()
	ledger, err := workspace.ReadLedger(t.Context())
	if err != nil {
		t.Fatalf("ReadLedger: %v", err)
	}
	if len(ledger.Copies) != 1 || ledger.Copies[0].CopyID != "copy" {
		t.Fatalf("the copy is not registered: %+v", ledger.Copies)
	}
	again, err := bootstrapProject(t.Context(), settings)
	if err != nil {
		t.Fatalf("bootstrapProject again: %v", err)
	}
	if again != registration || len(versions(t, handle)) != 1 {
		t.Fatalf("the second bootstrap wrote something: %v, %v", again, versions(t, handle))
	}
	if _, err := handle.Node(t.Context(), 1); err != nil {
		t.Fatalf("Node: %v", err)
	}
}

// TestBootstrapProjectRefusesAWorkspaceWithoutARepository checks that a
// managed directory whose repository cannot be created is refused.
func TestBootstrapProjectRefusesAWorkspaceWithoutARepository(t *testing.T) {
	root := t.TempDir()
	settings := projectSettings{
		RepositoryPath: filepath.Join(root, "file"), RootRegistryPath: filepath.Join(root, "roots.json"),
		WorkspacePath: filepath.Join(root, "work"), Project: "proj", CopyID: "copy", StoreNamespace: "ns", ThreadID: "th",
	}
	if err := os.WriteFile(settings.RepositoryPath, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := bootstrapProject(t.Context(), settings); err == nil {
		t.Fatal("a repository that is a file was bootstrapped")
	}
}

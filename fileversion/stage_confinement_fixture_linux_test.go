//go:build linux && amd64

package fileversion

import (
	"debug/elf"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// stageFixture is one prepared confined run: the live tree, the private
// copy that is bound onto it, a host path outside the tree and the
// approved runtime.
type stageFixture struct {
	base     string
	live     string
	copyTree string
	outside  string
	manifest RuntimeManifest
	bait     []stageBait
}

// stageBait is a descriptor the test opens before the run. It is opened
// without the close-on-exec flag on purpose, so the run has to prove
// that it does not reach the command.
type stageBait struct {
	fd   int
	dev  uint64
	ino  uint64
	path string
}

// stageTestBase returns the directory the fixtures live in. It is
// outside the temporary directory of the system, because the synthetic
// root mounts its own temporary directory over that path.
func stageTestBase(t *testing.T) string {
	t.Helper()
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("the source of the test cannot be named")
	}
	root := filepath.Join(filepath.Dir(filepath.Dir(source)), ".tmp", "fileversion-stage-test")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("the test base cannot be created: %v", err)
	}
	base, err := os.MkdirTemp(root, "run-")
	if err != nil {
		t.Fatalf("the test base cannot be created: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	return base
}

// stageFixtureFor prepares one confined run.
func stageFixtureFor(t *testing.T) *stageFixture {
	t.Helper()
	base := stageTestBase(t)
	fixture := &stageFixture{
		base:     base,
		live:     filepath.Join(base, "live"),
		copyTree: filepath.Join(base, "copy"),
		outside:  filepath.Join(base, "outside"),
	}
	for _, directory := range []string{
		filepath.Join(fixture.live, "sub"),
		filepath.Join(fixture.copyTree, "sub"),
		fixture.outside,
	} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatalf("the fixture directory %s cannot be created: %v", directory, err)
		}
	}
	stageWriteFile(t, filepath.Join(fixture.live, "data.txt"), "live bytes")
	stageWriteFile(t, filepath.Join(fixture.live, "sub", "secret.txt"), "live secret")
	stageWriteFile(t, filepath.Join(fixture.outside, "secret.txt"), "host secret")
	stageWriteFile(t, filepath.Join(fixture.copyTree, "data.txt"), "staged bytes")
	stageWriteFile(t, filepath.Join(fixture.copyTree, "sub", "nested.txt"), "staged nested")
	if err := os.Symlink(filepath.Join(fixture.live, "sub", "secret.txt"), filepath.Join(fixture.copyTree, "escape")); err != nil {
		t.Fatalf("the fixture symlink cannot be created: %v", err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("the test executable cannot be named: %v", err)
	}
	fixture.manifest = stageRuntimeFor(t, executable)
	fixture.bait = []stageBait{
		stageOpenBait(t, fixture.live),
		stageOpenBait(t, fixture.outside),
		stageOpenBait(t, fixture.copyTree),
	}
	session := filepath.Join(base, "session.store")
	log := filepath.Join(base, "run.log")
	stageWriteFile(t, session, "session")
	stageWriteFile(t, log, "log")
	fixture.bait = append(fixture.bait, stageOpenBait(t, session), stageOpenBait(t, log))
	// A harmless bait: an empty file that no writer can use. It is
	// opened without the close-on-exec flag on purpose, so the run has
	// to prove at the final exec boundary that it does not reach the
	// command even though it could have.
	harmless := filepath.Join(base, "harmless.txt")
	stageWriteFile(t, harmless, "")
	fixture.bait = append(fixture.bait, stageOpenBait(t, harmless))
	return fixture
}

// stageRuntimeFor names the files the payload needs: the program itself
// and, when it is linked dynamically, the loader and the libraries it
// asks for. The synthetic root carries no host filesystem, so a payload
// that needs a loader has to bring it.
func stageRuntimeFor(t *testing.T, binary string) RuntimeManifest {
	t.Helper()
	files := []RuntimeFile{{Source: binary, Target: "/payload/stage.test", Mode: 0o755}}
	program, err := elf.Open(binary)
	if err != nil {
		t.Fatalf("the payload cannot be read: %v", err)
	}
	defer program.Close()
	for _, segment := range program.Progs {
		if segment.Type != elf.PT_INTERP {
			continue
		}
		data := make([]byte, segment.Filesz)
		if _, err := segment.ReadAt(data, 0); err != nil {
			t.Fatalf("the loader of the payload cannot be read: %v", err)
		}
		interpreter := strings.TrimRight(string(data), "\x00")
		resolved, err := filepath.EvalSymlinks(interpreter)
		if err != nil {
			t.Fatalf("the loader %s cannot be resolved: %v", interpreter, err)
		}
		files = append(files, RuntimeFile{Source: resolved, Target: interpreter, Mode: 0o755})
		break
	}
	libraries, err := program.ImportedLibraries()
	if err != nil {
		t.Fatalf("the libraries of the payload cannot be read: %v", err)
	}
	for _, name := range libraries {
		path := stageFindLibrary(name)
		if path == "" {
			t.Fatalf("the library %s of the payload cannot be found", name)
		}
		files = append(files, RuntimeFile{Source: path, Target: path, Mode: 0o755})
	}
	manifest, err := NewRuntimeManifest(files)
	if err != nil {
		t.Fatalf("the runtime manifest cannot be built: %v", err)
	}
	return manifest
}

// stageFindLibrary looks for a shared library in the directories the
// loader searches.
func stageFindLibrary(name string) string {
	for _, directory := range []string{"/lib64", "/usr/lib64", "/lib", "/usr/lib", "/lib/x86_64-linux-gnu", "/usr/lib/x86_64-linux-gnu"} {
		candidate := filepath.Join(directory, name)
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return ""
}

// stageWriteFile writes a file of the fixture.
func stageWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("the fixture file %s cannot be written: %v", path, err)
	}
}

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/fileversion"
)

// stageHostProgram builds the example as a small static host program
// under the artifacts directory of the worktree: the sandbox's root is a
// bounded memory disk, and the host program has to fit it with its
// loader and libraries. A static program needs none.
func stageHostProgram(t *testing.T) string {
	t.Helper()
	root := moduleRoot(t)
	out := filepath.Join(root, ".tmp", "t52-stage", "fileversion-stage-host")
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-ldflags=-s -w", "-o", out, "./examples/fileversion")
	build.Dir = root
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the host program: %v\n%s", err, output)
	}
	t.Cleanup(func() { _ = os.Remove(out) })
	return out
}

// moduleRoot is the root of the module the test runs in: the nearest
// directory above the working directory that holds the go.mod.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("the root of the module cannot be found")
		}
		dir = parent
	}
}

// TestRunRoleMapsTheStageRoles checks the dispatch of a re-executed host
// program: the launcher and the wrapper have the bodies the library owns
// with the exit codes their failure asks for, and the payload, which is
// the command itself, has no body and fails closed. The bodies own the
// descriptors of a re-executed process, so the test runs none of them.
func TestRunRoleMapsTheStageRoles(t *testing.T) {
	for role, want := range map[fileversion.Role]int{fileversion.RoleLauncher: 71, fileversion.RoleWrapper: 70} {
		serve, exit, ok := stageRoleBody(role)
		if !ok || serve == nil || exit != want {
			t.Fatalf("the %s role has body %v, exit %d, ok %v; want the library body with exit %d", role, serve != nil, exit, ok, want)
		}
	}
	if code := runRole(fileversion.RolePayload, nil); code != 2 {
		t.Fatalf("the payload role answered %d, want the closed 2", code)
	}
}

// TestStageRoleReadsTheMarkerAlone checks the first-line dispatch: a
// process without the role marker is an ordinary host, and a marker
// names its role.
func TestStageRoleReadsTheMarkerAlone(t *testing.T) {
	t.Setenv(fileversion.EnvRoleMarker, "")
	if role, err := stageRole(); err != nil || role != "" {
		t.Fatalf("an ordinary process read the role %q, %v", role, err)
	}
	t.Setenv(fileversion.EnvRoleMarker, string(fileversion.RoleLauncher))
	if role, err := stageRole(); err != nil || role != fileversion.RoleLauncher {
		t.Fatalf("the launcher marker read the role %q, %v", role, err)
	}
	t.Setenv(fileversion.EnvRoleMarker, "payload")
	if role, err := stageRole(); err != nil || role != fileversion.RolePayload {
		t.Fatalf("the payload marker read the role %q, %v", role, err)
	}
}

// TestRunStageArgsDispatchesTheMeasurePayload checks the first-line
// dispatch of the measure payload: the argument runs the payload, which
// refuses an empty request, and any other argument is no payload.
func TestRunStageArgsDispatchesTheMeasurePayload(t *testing.T) {
	if handled, code := runStageArgs([]string{"probe"}); handled || code != 0 {
		t.Fatalf("an ordinary command was taken for the measure payload: %v, %d", handled, code)
	}
	if handled, code := runStageArgs([]string{stageMeasureArgument}); !handled || code != 72 {
		// The standard input of the test holds no request: the payload
		// fails, and the dispatch is what the test pins.
		t.Fatalf("the measure argument was not dispatched: %v, %d", handled, code)
	}
}

// TestProbeReportMeasuresTheConfinement checks that the probe runs the
// measurement on this machine with the example as the host program: the
// reasons carry the outcome of a real confined run, never the omission
// of a host that provided nothing to measure with.
func TestProbeReportMeasuresTheConfinement(t *testing.T) {
	report, err := probeReportOf(stageHostProgram(t), false)
	if err != nil {
		t.Fatalf("probeReportOf: %v", err)
	}
	for _, omission := range []string{"provides no command to measure the confinement with", "provides no runtime manifest"} {
		if strings.Contains(report, omission) {
			t.Fatalf("the probe still reports the omission %q:\n%s", omission, report)
		}
	}
	if !strings.Contains(report, "Mode: ") || !strings.Contains(report, "Reasons:") {
		t.Fatalf("the report names no mode or no reasons:\n%s", report)
	}
	// On a machine the measurement clears, the read-only profile is
	// offered and its stop method is named; the writable profile stays
	// refused by this build for the reasons the library names.
	if strings.Contains(report, "Mode: "+string(fileversion.ModeReadOnly)) {
		if strings.Contains(report, "StopMethod: (not measured)") {
			t.Fatalf("a read-only stage is offered without its stop method:\n%s", report)
		}
		if !strings.Contains(report, "WritableNotEstablished") {
			t.Fatalf("a writable stage is offered on a build that measures none of its proofs:\n%s", report)
		}
	}
	t.Logf("probe over the small static host program:\n%s", report)
}

// TestStageRuntimeCarriesTheLoaderAndLibraries checks the runtime
// manifest over this test binary: the program, its loader and every
// imported library are in it, so a dynamically linked host program can
// run inside the synthetic root.
func TestStageRuntimeCarriesTheLoaderAndLibraries(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Skipf("the executable cannot be named: %v", err)
	}
	runtime, err := stageRuntime(executable)
	if err != nil {
		t.Fatalf("stageRuntime: %v", err)
	}
	program := -1
	for index, file := range runtime.Files {
		if file.Target == stagePayloadTarget {
			program = index
		}
		if file.Digest == "" {
			t.Fatalf("the runtime file %s carries no digest", file.Target)
		}
	}
	if program < 0 || len(runtime.Files) < 2 {
		t.Fatalf("the runtime manifest holds %d files; want the program, its loader and its libraries", len(runtime.Files))
	}
	t.Logf("runtime files: %v", runtime.Files)
	if _, err := stageRuntime(""); err == nil {
		t.Fatal("a staging area without a host program was configured")
	}
}

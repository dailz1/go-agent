//go:build linux && amd64

package fileversion

import (
	"os"
	"path/filepath"
	"testing"
)

// The staging service that can measure the confinement.
//
// The measurement needs a runtime manifest and a command to run inside
// the stage, so the service carries both.

// testMeasuredStaging returns a staging service that can measure the
// confinement: it carries the runtime manifest of the test program and
// the command the measurement runs.
func testMeasuredStaging(t *testing.T, visible ...string) (*Stager, StageScope) {
	t.Helper()
	stager, scope := testStaging(t, visible...)
	// The synthetic root mounts its own temporary area over the path of
	// the temporary directory of the system, so a root inside it is
	// shadowed and the confinement cannot be measured there.
	base := stageTestBase(t)
	root := filepath.Join(base, "root")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("the test root cannot be created: %v", err)
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("the test root cannot be resolved: %v", err)
	}
	scope.Root = resolved
	stager.scope = scope
	stager.cfg.Root = resolved
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("the test executable cannot be named: %v", err)
	}
	stager.cfg.Runtime = stageRuntimeFor(t, executable)
	stager.cfg.ProbeCommand = Command{
		Path: "/payload/stage.test",
		Args: []string{"/payload/stage.test", stageMeasureArgument},
	}
	return stager, scope
}

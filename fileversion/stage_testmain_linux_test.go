//go:build linux && amd64

package fileversion

import (
	"flag"
	"fmt"
	"os"
	"testing"
)

// stagePayloadArgument is the argument that tells a re-executed test
// binary that it runs as the command inside the stage, not as the host.
const stagePayloadArgument = "--fileversion-stage-payload"

// stageYieldArgument is the argument that arms the seam between the
// profile and the exec, so a test can move the wrapper off the thread
// that installed the profile.
const stageYieldArgument = "--fileversion-stage-yield"

// stageHelperArgument is the argument that tells a re-executed test
// binary that it runs as the helper the observer watches.
const stageHelperArgument = "--fileversion-observer-helper"

// stageCommandArgument is the argument that tells a re-executed test
// binary that it runs as the command the init of the stage holds.
const stageCommandArgument = "--fileversion-stage-command"

// stageWriterArgument is the argument that tells a re-executed test
// binary that it runs as the detached writer of the stage.
const stageWriterArgument = "--fileversion-stage-writer"

// stageHolderProgram is the path the detached writer runs itself as.
// It is the approved runtime file of the payload.
const stageHolderProgram = "/payload/stage.test"

// stageMeasureArgument is the argument that tells a re-executed test
// binary that it runs as the payload of the capability probe.
const stageMeasureArgument = "--fileversion-stage-measure"

// TestMain dispatches the two roles the test binary can take. The
// wrapper role is the host's early startup inside the namespaces; the
// payload role is the command itself, which the wrapper execs as the
// init process of the namespace.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == stagePayloadArgument {
		os.Exit(runStagePayload())
	}
	if len(os.Args) > 1 && os.Args[1] == stageHelperArgument {
		os.Exit(runObserverHelper(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == stageCommandArgument {
		os.Exit(runStageCommand(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == stageWriterArgument {
		os.Exit(runStageWriter(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == stageMeasureArgument {
		if err := ServeStageMeasureRole(); err != nil {
			fmt.Fprintf(os.Stderr, "fileversion: the measure role failed: %v\n", err)
			os.Exit(72)
		}
		os.Exit(0)
	}
	if os.Getenv(EnvRoleMarker) == string(RoleWrapper) {
		for _, argument := range os.Args {
			if argument == stageYieldArgument {
				stageExecYield = stageYieldUntilTheThreadChanges
				break
			}
		}
		if err := ServeWrapperRole(); err != nil {
			fmt.Fprintf(os.Stderr, "fileversion: the wrapper role failed: %v\n", err)
			os.Exit(70)
		}
		os.Exit(0)
	}
	if os.Getenv(EnvRoleMarker) == string(RoleLauncher) {
		if err := ServeLauncherRole(); err != nil {
			fmt.Fprintf(os.Stderr, "fileversion: the launcher role failed: %v\n", err)
			os.Exit(71)
		}
		os.Exit(0)
	}
	flag.Parse()
	os.Exit(m.Run())
}

//go:build linux && amd64

package fileversion

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"
)

// The descriptors the wrapper receives. The launcher hands them over
// numbered: the standard streams are 0, 1 and 2, the role control pipe
// is 3, the request pipe is 4, the readiness pipe is 5 and the go gate
// is 6. Nothing else reaches the wrapper.
const (
	stageControlFD = 3
	stageRequestFD = 4
	stageReadyFD   = 5
	stageGoFD      = 6
)

// The bounds of one confined run.
const (
	stageOutputCap = 1 << 20
	stageInputCap  = 1 << 20
	stageStartWait = 60 * time.Second
)

// ErrStageOutputOverflow is returned when a command writes more output
// than the cap. The run is terminated and the overflow is reported; the
// output is data, never a command of the host.
var ErrStageOutputOverflow = errors.New("fileversion: the command wrote more output than the cap")

// ConfineRequest is one request to run a command inside a confined
// staging area.
// LaunchConfined runs one command inside a confined staging area. The
// launcher stays outside the sandbox: it creates the namespaces, checks
// what the wrapper built and only then lets the command start.
func LaunchConfined(ctx context.Context, req ConfineRequest) (Outcome, error) {
	if err := req.validate(); err != nil {
		return Outcome{}, err
	}
	if req.Network {
		return Outcome{}, &ConfinementError{
			Mode: ModeNeither,
			Reasons: []Reason{{
				Code:   ReasonNetworkRequired,
				Step:   ProbeStepPreconditions,
				Detail: "the confined profile has no network namespace to reach",
			}},
		}
	}
	if err := stageTreeReachability(req.SlotTree); err != nil {
		return Outcome{}, err
	}
	if err := verifyCoreDumpPolicy([]string{req.Workspace, req.SlotTree}); err != nil {
		return Outcome{}, err
	}
	mountpoint, err := os.MkdirTemp("", "fileversion-stage-")
	if err != nil {
		return Outcome{}, fmt.Errorf("stage mountpoint: %w", err)
	}
	defer os.RemoveAll(mountpoint)

	launcher := &stageLauncher{request: req, mountpoint: mountpoint}
	if err := launcher.start(); err != nil {
		return Outcome{}, err
	}
	return launcher.finish(ctx)
}

// validate checks the request before anything is started.
// stageLauncher holds the pipes of one confined run.
type stageLauncher struct {
	request    ConfineRequest
	mountpoint string
	command    *exec.Cmd
	ready      *os.File
	gate       *os.File
	output     *stageOutput
	drains     sync.WaitGroup
	killOnce   sync.Once
}

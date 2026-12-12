//go:build linux && amd64

package fileversion

import (
	"time"
)

// This file holds the one-operation trusted launcher.
//
// The launcher is a process of its own. It lives outside the command's
// PID namespace and outside the payload's cgroup, and it owns the wait
// and the pidfd of the run. It holds two things and nothing else: the
// host-side control endpoint and the wait receipt. Both survive the loss
// of the calling supervisor, and a reconnection is authenticated with
// the service peer credential and the operation nonce.
//
// The launcher cannot apply a plan and it cannot start a second
// payload. The gate opens once, the nonce is the only key, and the
// launcher is gone when the run is over.
//
// The supervisor drives it over a unix socket that the supervisor
// itself created and handed over, so there is no window in which the
// endpoint belongs to nobody. The launcher accepts the connection,
// checks the peer credential of the caller and checks the nonce of
// every command. A command without the nonce is refused, and a lost
// receipt leaves both sides with the same reading: the command may have
// run, and the gate is never opened twice.

// The descriptors the launcher receives from the supervisor: the
// one-shot control pipe, the request pipe and the listening socket of
// the control endpoint.
const (
	stageLauncherControlFD = 3
	stageLauncherRequestFD = 4
	stageLauncherListenFD  = 5
)

// The commands the supervisor sends and the reports the launcher sends
// back. Every command carries the launch nonce.
const (
	launcherCommandRelease = "RELEASE"
	launcherCommandStop    = "STOP"

	launcherReportReady   = "READY"
	launcherReportGoSent  = "GO-SENT"
	launcherReportStopped = "STOPPED"
	launcherReportFailed  = "ERR"
	launcherReportDone    = "FINISHED"
)

// launcherDialTimeout is the time the supervisor waits for the control
// endpoint to answer.
const launcherDialTimeout = 10 * time.Second

// launcherRequest is what the supervisor hands to the launcher.
type launcherRequest struct {
	// Spec is the specification of the launcher.
	Spec LauncherSpec `json:"spec"`

	// Control is the path of the host-side control endpoint.
	Control string `json:"control"`
}

// launcherFinished is what the launcher reports when the run is over.
type launcherFinished struct {
	// Receipt is the durable receipt of the wait.
	Receipt WaitReceipt `json:"receipt"`

	// Outcome is what the run produced.
	Outcome Outcome `json:"outcome"`
}

// ServeLauncherRole runs the launcher role. The host program calls it
// early, before its ordinary startup: it reads the request the
// supervisor sent, makes the confined run and owns its wait.
func ServeLauncherRole() error {
	request, err := readLauncherRequest()
	if err != nil {
		return err
	}
	return runLauncher(request)
}

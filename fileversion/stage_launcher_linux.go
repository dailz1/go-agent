//go:build linux && amd64

package fileversion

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

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
)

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

// readLauncherRequest reads the one-shot authorization and the request
// of the launcher.
func readLauncherRequest() (launcherRequest, error) {
	control := os.NewFile(uintptr(stageLauncherControlFD), "stage-control")
	if control == nil {
		return launcherRequest{}, fmt.Errorf("%w: the control descriptor is gone", ErrInvalid)
	}
	defer control.Close()
	record := make([]byte, roleControlRecordLen)
	if _, err := io.ReadFull(control, record); err != nil {
		return launcherRequest{}, fmt.Errorf("%w: the control pipe delivered no authorization: %v", ErrInvalid, err)
	}
	if err := VerifyRoleControlRecord(record, RoleLauncher); err != nil {
		return launcherRequest{}, err
	}
	pipe := os.NewFile(uintptr(stageLauncherRequestFD), "stage-request")
	if pipe == nil {
		return launcherRequest{}, fmt.Errorf("%w: the request descriptor is gone", ErrInvalid)
	}
	defer pipe.Close()
	var request launcherRequest
	if err := json.NewDecoder(pipe).Decode(&request); err != nil {
		return launcherRequest{}, fmt.Errorf("%w: the request pipe delivered no request: %v", ErrInvalid, err)
	}
	return request, nil
}

// runLauncher makes the confined run and owns its wait.
func runLauncher(request launcherRequest) error {
	spec := request.Spec
	if err := spec.validate(); err != nil {
		return err
	}
	listener, err := launcherListener(request.Control)
	if err != nil {
		return err
	}
	defer listener.Close()
	connection, err := listener.Accept()
	if err != nil {
		return fmt.Errorf("the supervisor did not connect: %w", err)
	}
	defer connection.Close()
	if err := launcherCheckPeer(connection, spec.ServiceUID); err != nil {
		return err
	}
	ledger, err := NewStageLedger(spec.ControlDir, spec.Scope)
	if err != nil {
		return err
	}
	mountpoint, err := os.MkdirTemp("", "fileversion-stage-")
	if err != nil {
		return fmt.Errorf("the stage mountpoint cannot be created: %w", err)
	}
	defer os.RemoveAll(mountpoint)
	launcher := &stageLauncher{request: spec.Confine, mountpoint: mountpoint}
	if err := launcher.start(); err != nil {
		return err
	}
	if err := launcher.awaitReady(context.Background()); err != nil {
		return err
	}
	if err := launcher.verifyMounts(); err != nil {
		return err
	}
	init, err := readInitIdentity(launcher.command.Process.Pid)
	if err != nil {
		return err
	}
	cgroup := CgroupIdentity{}
	if spec.Cgroup != "" {
		// The init is enrolled before the gate is opened, so a command
		// that starts is always inside the leaf.
		enrolled, err := cgroupEnroll(spec.Cgroup, init.PID)
		if err != nil {
			return err
		}
		cgroup = enrolled
	}
	waiter := newCommandWaiter(launcher.command)
	run, err := NewStageRun(spec.Scope, spec.LaunchID, spec.Nonce, init, cgroup, waiter)
	if err != nil {
		return err
	}
	arm := ArmRecord{
		LaunchID:    spec.LaunchID,
		Operation:   spec.Scope.Operation,
		Seat:        spec.Seat,
		Generation:  spec.Scope.Copy.Generation,
		Nonce:       spec.Nonce,
		HostTGID:    syscall.Getpid(),
		InitPID:     init.PID,
		LaunchTick:  init.StartTicks,
		BootID:      init.BootID,
		NamespaceID: init.NamespaceID,
		SlotPath:    spec.SlotPath,
		SlotDevice:  spec.SlotDevice,
		SlotInode:   spec.SlotInode,
		CgroupPath:  spec.Cgroup,
		ControlName: request.Control,
		WrittenUnix: stageNow().UnixNano(),
	}
	if err := ledger.WriteArm(arm); err != nil {
		return err
	}
	released := make(chan struct{})
	gone := make(chan struct{})
	once := &sync.Once{}
	go launcherServe(connection, spec, run, launcher, released, gone, once, true)
	go launcherAccept(listener, spec, run, launcher, released, gone, once)
	if _, err := connection.Write([]byte(launcherReportReady + " " + spec.LaunchID + "\n")); err != nil {
		return fmt.Errorf("the readiness cannot be reported: %w", err)
	}
	select {
	case <-released:
	case <-gone:
	}
	select {
	case <-waiter.done:
	case <-gone:
		run.Kill("the supervisor disconnected")
		select {
		case <-waiter.done:
		case <-time.After(stopProofDeadline):
			return fmt.Errorf("%w: the run did not end within %s of the kill", ErrStopPending, stopProofDeadline)
		}
	}
	seal, err := run.ProveStopped(context.Background())
	if err != nil {
		return err
	}
	exit := run.Exit()
	receipt := WaitReceipt{
		LaunchID:    spec.LaunchID,
		Operation:   spec.Scope.Operation,
		Nonce:       spec.Nonce,
		InitPID:     init.PID,
		LaunchTick:  init.StartTicks,
		ExitCode:    exit.Code,
		Signaled:    exit.Signal != 0,
		Signal:      int(exit.Signal),
		Result:      seal.Result(),
		WrittenUnix: stageNow().UnixNano(),
	}
	if err := ledger.WriteReceipt(receipt); err != nil {
		return err
	}
	finished, err := json.Marshal(launcherFinished{Receipt: receipt, Outcome: launcher.outcome()})
	if err != nil {
		return fmt.Errorf("the receipt cannot be encoded: %w", err)
	}
	_, _ = connection.Write([]byte(launcherReportDone + " " + string(finished) + "\n"))
	return nil
}

// launcherAccept takes the connections that come after the supervisor's.
//
// A successor that lost its handle reconnects to the endpoint, and the
// nonce is what tells the two apart.
func launcherAccept(listener net.Listener, spec LauncherSpec, run *StageRun, launcher *stageLauncher, released chan struct{}, gone chan struct{}, once *sync.Once) {
	for {
		connection, err := listener.Accept()
		if err != nil {
			return
		}
		go launcherServe(connection, spec, run, launcher, released, gone, once, false)
	}
}

// launcherServe handles the commands of one connection.
//
// A command without the nonce is refused. When the supervisor
// disconnects the launcher closes the admission, kills the run if it is
// still there and lets the proof be made.
func launcherServe(connection net.Conn, spec LauncherSpec, run *StageRun, launcher *stageLauncher, released chan struct{}, gone chan struct{}, once *sync.Once, supervisor bool) {
	reader := bufio.NewReader(connection)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if supervisor {
				close(gone)
			}
			return
		}
		command, nonce, _ := strings.Cut(strings.TrimSpace(line), " ")
		if nonce != spec.Nonce {
			_, _ = connection.Write([]byte(launcherReportFailed + " the command carries no launch nonce\n"))
			continue
		}
		switch command {
		case launcherCommandRelease:
			if err := run.ReleaseGO(spec.Nonce); err != nil {
				_, _ = connection.Write([]byte(launcherReportFailed + " " + err.Error() + "\n"))
				continue
			}
			if err := launcher.releaseGo(); err != nil {
				_, _ = connection.Write([]byte(launcherReportFailed + " " + err.Error() + "\n"))
				continue
			}
			once.Do(func() { close(released) })
			_, _ = connection.Write([]byte(launcherReportGoSent + "\n"))
		case launcherCommandStop:
			run.Kill("the supervisor asked the run to stop")
			_, _ = connection.Write([]byte(launcherReportStopped + "\n"))
		default:
			_, _ = connection.Write([]byte(launcherReportFailed + " unknown command\n"))
		}
	}
}

// launcherListener turns the inherited descriptor into the listener of
// the control endpoint.
func launcherListener(path string) (net.Listener, error) {
	file := os.NewFile(uintptr(stageLauncherListenFD), "stage-control-listener")
	if file == nil {
		return nil, fmt.Errorf("%w: the control listener is gone", ErrInvalid)
	}
	defer file.Close()
	listener, err := net.FileListener(file)
	if err != nil {
		return nil, fmt.Errorf("the control endpoint cannot be opened: %w", err)
	}
	return listener, nil
}

// launcherCheckPeer checks the identity of the caller of the control
// endpoint.
func launcherCheckPeer(connection net.Conn, serviceUID int) error {
	unix, ok := connection.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("%w: the control connection is not a unix socket", ErrInvalid)
	}
	raw, err := unix.SyscallConn()
	if err != nil {
		return fmt.Errorf("the control connection has no descriptor: %w", err)
	}
	var uid uint32
	var failure error
	if err := raw.Control(func(fd uintptr) {
		credential, err := syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
		if err != nil {
			failure = err
			return
		}
		uid = credential.Uid
	}); err != nil {
		return err
	}
	if failure != nil {
		return fmt.Errorf("the peer credential cannot be read: %w", failure)
	}
	if serviceUID > 0 && int(uid) != serviceUID {
		return fmt.Errorf("%w: the control connection comes from uid %d, not from %d", ErrConfinementUnavailable, uid, serviceUID)
	}
	return nil
}

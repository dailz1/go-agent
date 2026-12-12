//go:build linux && amd64

package fileversion

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"syscall"
	"time"
)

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

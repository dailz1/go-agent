//go:build linux && amd64

package fileversion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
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

// stageOutput collects the output of a run under its cap.

// start creates the namespaces and starts the wrapper.
func (l *stageLauncher) start() error {
	pipes, err := stagePipes(8)
	if err != nil {
		return err
	}
	controlRead, controlWrite := pipes[0][0], pipes[0][1]
	requestRead, requestWrite := pipes[1][0], pipes[1][1]
	readyRead, readyWrite := pipes[2][0], pipes[2][1]
	goRead, goWrite := pipes[3][0], pipes[3][1]
	inputRead, inputWrite := pipes[4][0], pipes[4][1]
	outputRead, outputWrite := pipes[5][0], pipes[5][1]
	errorRead, errorWrite := pipes[6][0], pipes[6][1]

	command := exec.Command(l.request.HostProgram, l.request.HostArgs...)
	command.Dir = "/"
	command.Env = []string{
		EnvRoleMarker + "=" + string(RoleWrapper),
		fmt.Sprintf("%s=%d", EnvControlFD, stageControlFD),
		"PATH=/usr/bin:/bin",
		"HOME=/tmp",
		"TMPDIR=/tmp",
		"LANG=C",
	}
	var pidfd int
	command.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:                 cloneNewNS | cloneNewUser | cloneNewPID | cloneNewNetwork | cloneNewIPC | cloneNewUTS,
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: l.request.ServiceUID, Size: 1}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: l.request.ServiceGID, Size: 1}},
		GidMappingsEnableSetgroups: false,
		Setsid:                     true,
		Pdeathsig:                  0,
		AmbientCaps:                nil,
		PidFD:                      &pidfd,
	}
	command.ExtraFiles = []*os.File{controlRead, requestRead, readyWrite, goRead}
	command.Stdin = inputRead
	command.Stdout = outputWrite
	command.Stderr = errorWrite

	if err := command.Start(); err != nil {
		return fmt.Errorf("start the wrapper: %w", err)
	}
	l.command = command
	l.ready = readyRead
	l.gate = goWrite
	for _, file := range []*os.File{controlRead, requestRead, readyWrite, goRead, inputRead, outputWrite, errorWrite} {
		file.Close()
	}
	l.output = &stageOutput{}
	l.drains.Add(2)
	go l.drain(outputRead, true)
	go l.drain(errorRead, false)
	go func() {
		if len(l.request.Command.Stdin) > 0 {
			inputWrite.Write(l.request.Command.Stdin)
		}
		inputWrite.Close()
	}()

	if err := l.writeRequest(controlWrite, requestWrite); err != nil {
		l.kill()
		return err
	}
	return nil
}

// stagePipes creates the pipes of one run. Every pipe is a pair of a
// read end and a write end.
func stagePipes(count int) ([][2]*os.File, error) {
	pipes := make([][2]*os.File, 0, count)
	for index := 0; index < count; index++ {
		read, write, err := os.Pipe()
		if err != nil {
			return nil, fmt.Errorf("stage pipe: %w", err)
		}
		pipes = append(pipes, [2]*os.File{read, write})
	}
	return pipes, nil
}

// writeRequest writes the one-shot authorization and the request the
// wrapper reads.
func (l *stageLauncher) writeRequest(controlWrite, requestWrite *os.File) error {
	record, err := RoleControlRecord(RoleWrapper)
	if err != nil {
		return err
	}
	if _, err := controlWrite.Write(record); err != nil {
		return fmt.Errorf("control record: %w", err)
	}
	controlWrite.Close()
	payload, err := json.Marshal(stageRequest{
		Workspace:     l.request.Workspace,
		SlotTree:      l.request.SlotTree,
		Mountpoint:    l.mountpoint,
		Command:       l.request.Command,
		Runtime:       l.request.Runtime,
		ReadOnly:      l.request.ReadOnly,
		ProfileDigest: SeccompProfileDigest(),
	})
	if err != nil {
		return fmt.Errorf("stage request: %w", err)
	}
	if _, err := requestWrite.Write(record); err != nil {
		return fmt.Errorf("stage request: %w", err)
	}
	if _, err := requestWrite.Write(payload); err != nil {
		return fmt.Errorf("stage request: %w", err)
	}
	return requestWrite.Close()
}

// drain reads one output stream into the capped collector.
func (l *stageLauncher) drain(reader *os.File, stdout bool) {
	defer l.drains.Done()
	defer reader.Close()
	buffer := make([]byte, 32*1024)
	for {
		count, err := reader.Read(buffer)
		if count > 0 && l.output.add(stdout, buffer[:count]) {
			l.kill()
			return
		}
		if err != nil {
			return
		}
	}
}

// kill stops the run when the output cap is broken.
func (l *stageLauncher) kill() {
	l.killOnce.Do(func() {
		if l.command != nil && l.command.Process != nil {
			l.command.Process.Kill()
		}
	})
}

// finish waits for the wrapper, checks what it built and lets the
// command start.
func (l *stageLauncher) finish(ctx context.Context) (Outcome, error) {
	if err := l.awaitReady(ctx); err != nil {
		return Outcome{}, l.failure(err)
	}
	if err := l.verifyMounts(); err != nil {
		return Outcome{}, l.failure(err)
	}
	if err := l.releaseGo(); err != nil {
		return Outcome{}, l.failure(err)
	}
	return l.awaitExit()
}

// awaitReady waits for the wrapper's report that its root is built.
func (l *stageLauncher) awaitReady(ctx context.Context) error {
	ready := make(chan error, 1)
	go func() {
		buffer := make([]byte, 1)
		_, err := io.ReadFull(l.ready, buffer)
		ready <- err
	}()
	select {
	case err := <-ready:
		l.ready.Close()
		if err != nil {
			return fmt.Errorf("the wrapper did not report a ready root: %w", err)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(stageStartWait):
		return fmt.Errorf("%w: the wrapper did not report a ready root in time", ErrConfinementUnavailable)
	}
}

// verifyMounts checks the mount table of the wrapper from the trusted
// side.
func (l *stageLauncher) verifyMounts() error {
	return verifyStageMounts(l.command.Process.Pid, stageRequest{
		Workspace: l.request.Workspace,
		SlotTree:  l.request.SlotTree,
	})
}

// awaitExit waits for the command to end and reports what it produced.
func (l *stageLauncher) awaitExit() (Outcome, error) {
	if err := l.command.Wait(); err != nil {
		l.drains.Wait()
		if l.output.overflow {
			return Outcome{ExitCode: -1}, fmt.Errorf("%w: more than %d bytes", ErrStageOutputOverflow, stageOutputCap)
		}
		return l.outcome(), nil
	}
	l.drains.Wait()
	return l.outcome(), nil
}

// outcome returns what the run produced.
func (l *stageLauncher) outcome() Outcome {
	outcome := Outcome{Stdout: l.output.stdout.Bytes(), Stderr: l.output.stderr.Bytes()}
	if l.command.ProcessState != nil {
		outcome.ExitCode = l.command.ProcessState.ExitCode()
	} else {
		outcome.ExitCode = -1
	}
	return outcome
}

// failure stops the run and reports what the wrapper said on its way
// out.
func (l *stageLauncher) failure(err error) error {
	l.kill()
	l.command.Wait()
	l.drains.Wait()
	message := strings.TrimSpace(l.output.stderr.String())
	if message == "" {
		return err
	}
	return fmt.Errorf("%w: %s", err, message)
}

// releaseGo lets the wrapper start the command.
func (l *stageLauncher) releaseGo() error {
	if _, err := l.gate.Write([]byte{1}); err != nil {
		return fmt.Errorf("release the wrapper: %w", err)
	}
	return l.gate.Close()
}

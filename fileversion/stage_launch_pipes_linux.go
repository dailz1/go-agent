//go:build linux && amd64

package fileversion

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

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

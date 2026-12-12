//go:build linux && amd64

package fileversion

// This file holds the supervisor's handle on the trusted launcher.
//
// The handle owns the control endpoint of one operation. Every command
// carries the launch nonce, and the reply of the release is the receipt
// of the gate: a lost receipt means the command may have run, so the
// release is never sent again.
//
// The handle does not wait for the launcher while the project lock is
// held. The launcher needs that lock to sync its receipt, so waiting
// under the lock waits for itself.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// LauncherSpec describes the trusted launcher of one operation.
type LauncherSpec struct {
	// HostProgram is the absolute path of the program the launcher is.
	HostProgram string `json:"hostProgram"`

	// HostArgs are the arguments of that program.
	HostArgs []string `json:"hostArgs"`

	// Scope is the scope the run serves.
	Scope StageScope `json:"scope"`

	// Confine is the confined run the launcher makes.
	Confine ConfineRequest `json:"confine"`

	// ControlDir is the directory of the control endpoint and of the
	// durable records of the operation.
	ControlDir string `json:"controlDir"`

	// LaunchID names the launch.
	LaunchID string `json:"launchID"`

	// Seat names the seat the run belongs to.
	Seat string `json:"seat"`

	// Nonce is the launch nonce. It opens the gate and it
	// authenticates every command.
	Nonce string `json:"nonce"`

	// ServiceUID is the identity the launcher and the supervisor run as.
	ServiceUID int `json:"serviceUID"`

	// SlotPath, SlotDevice and SlotInode are the identity of the slot
	// the run serves.
	SlotPath   string `json:"slotPath"`
	SlotDevice uint64 `json:"slotDevice"`
	SlotInode  uint64 `json:"slotInode"`

	// Cgroup is the exclusive leaf the init is enrolled in, when the
	// run has one.
	Cgroup string `json:"cgroup"`
}

// validate checks the specification before anything is started.
func (s LauncherSpec) validate() error {
	if err := s.Scope.Validate(); err != nil {
		return err
	}
	if s.HostProgram == "" || !filepath.IsAbs(s.HostProgram) {
		return fmt.Errorf("%w: the launcher needs an absolute host program", ErrInvalid)
	}
	if s.ControlDir == "" || !filepath.IsAbs(s.ControlDir) {
		return fmt.Errorf("%w: the launcher needs an absolute control directory", ErrInvalid)
	}
	if s.LaunchID == "" || s.Nonce == "" {
		return fmt.Errorf("%w: the launcher names no launch", ErrInvalid)
	}
	if s.SlotPath == "" || s.SlotDevice == 0 || s.SlotInode == 0 {
		return fmt.Errorf("%w: the launcher carries no identity of the slot", ErrInvalid)
	}
	return nil
}

// Launcher is the supervisor's handle on the trusted launcher of one
// operation.
type Launcher struct {
	spec       LauncherSpec
	command    *exec.Cmd
	connection net.Conn
	control    string
	directory  string
	reader     *bufio.Reader
	mutex      sync.Mutex
	finished   launcherFinished
	receipt    WaitReceipt
	done       bool
}

// StartLauncher starts the trusted launcher of one operation and
// connects to its control endpoint.
func StartLauncher(spec LauncherSpec) (*Launcher, error) {
	if err := spec.validate(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(spec.ControlDir, 0o700); err != nil {
		return nil, fmt.Errorf("the control directory %s cannot be created: %w", spec.ControlDir, err)
	}
	// The socket lives in a private directory of its own, because a
	// unix socket path is short and the control directory of an
	// operation may be long.
	directory, err := os.MkdirTemp("", "fileversion-control-")
	if err != nil {
		return nil, fmt.Errorf("the control directory cannot be created: %w", err)
	}
	control := filepath.Join(directory, spec.LaunchID+".sock")
	listener, err := net.Listen("unix", control)
	if err != nil {
		return nil, fmt.Errorf("the control endpoint cannot be created: %w", err)
	}
	// The endpoint belongs to the launcher from here on, so the file of
	// the socket stays when the supervisor lets go of its listener.
	if unix, ok := listener.(*net.UnixListener); ok {
		unix.SetUnlinkOnClose(false)
	}
	defer listener.Close()
	unix, ok := listener.(*net.UnixListener)
	if !ok {
		return nil, fmt.Errorf("%w: the control endpoint is not a unix socket", ErrInvalid)
	}
	listenerFile, err := unix.File()
	if err != nil {
		return nil, fmt.Errorf("the control endpoint cannot be handed over: %w", err)
	}
	defer listenerFile.Close()
	controlRead, controlWrite, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("the control pipe cannot be created: %w", err)
	}
	requestRead, requestWrite, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("the request pipe cannot be created: %w", err)
	}
	command := exec.Command(spec.HostProgram, spec.HostArgs...)
	command.Env = []string{
		EnvRoleMarker + "=" + string(RoleLauncher),
		fmt.Sprintf("%s=%d", EnvControlFD, stageLauncherControlFD),
		"PATH=/usr/bin:/bin",
		"HOME=/tmp",
		"TMPDIR=/tmp",
		"LANG=C",
	}
	command.ExtraFiles = []*os.File{controlRead, requestRead, listenerFile}
	if err := command.Start(); err != nil {
		return nil, fmt.Errorf("the launcher cannot be started: %w", err)
	}
	controlRead.Close()
	requestRead.Close()
	listenerFile.Close()
	record, err := RoleControlRecord(RoleLauncher)
	if err != nil {
		return nil, err
	}
	if _, err := controlWrite.Write(record); err != nil {
		return nil, fmt.Errorf("the control record cannot be written: %w", err)
	}
	controlWrite.Close()
	payload, err := json.Marshal(launcherRequest{Spec: spec, Control: control})
	if err != nil {
		return nil, fmt.Errorf("the launcher request cannot be encoded: %w", err)
	}
	if _, err := requestWrite.Write(payload); err != nil {
		return nil, fmt.Errorf("the launcher request cannot be written: %w", err)
	}
	requestWrite.Close()
	connection, err := net.DialTimeout("unix", control, launcherDialTimeout)
	if err != nil {
		return nil, fmt.Errorf("the control endpoint cannot be reached: %w", err)
	}
	return &Launcher{
		spec:       spec,
		command:    command,
		connection: connection,
		control:    control,
		directory:  directory,
		reader:     bufio.NewReader(connection),
	}, nil
}

// ControlPath returns the path of the control endpoint of the launcher.
// A successor that lost its handle reconnects there.
func (l *Launcher) ControlPath() string { return l.control }

// AwaitReady waits for the launcher to report that the root is built,
// the mounts are checked and the arming is synced.
func (l *Launcher) AwaitReady(ctx context.Context) error {
	line, err := l.readLine(ctx)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(line, launcherReportReady+" ") {
		return fmt.Errorf("%w: the launcher reported %q", ErrConfinementUnavailable, line)
	}
	return nil
}

// Release lets the command start.
//
// The reply is the receipt of the gate. A lost receipt means the
// command may have run: the gate is never opened twice, and neither
// side sends the release again.
func (l *Launcher) Release(ctx context.Context) error {
	if err := l.writeLine(ctx, launcherCommandRelease+" "+l.spec.Nonce); err != nil {
		return err
	}
	line, err := l.readLine(ctx)
	if err != nil {
		return err
	}
	if line != launcherReportGoSent {
		return fmt.Errorf("%w: the launcher refused the release: %s", ErrConfinementUnavailable, line)
	}
	return nil
}

// Stop asks the launcher to stop the run.
func (l *Launcher) Stop(ctx context.Context) error {
	if err := l.writeLine(ctx, launcherCommandStop+" "+l.spec.Nonce); err != nil {
		return err
	}
	line, err := l.readLine(ctx)
	if err != nil {
		return err
	}
	if line != launcherReportStopped {
		return fmt.Errorf("%w: the launcher refused the stop: %s", ErrConfinementUnavailable, line)
	}
	return nil
}

// Wait waits for the receipt of the wait.
func (l *Launcher) Wait(ctx context.Context) (WaitReceipt, Outcome, error) {
	line, err := l.readLine(ctx)
	if err != nil {
		return WaitReceipt{}, Outcome{}, err
	}
	if !strings.HasPrefix(line, launcherReportDone+" ") {
		return WaitReceipt{}, Outcome{}, fmt.Errorf("%w: the launcher reported %q", ErrConfinementUnavailable, line)
	}
	var finished launcherFinished
	if err := json.Unmarshal([]byte(strings.TrimPrefix(line, launcherReportDone+" ")), &finished); err != nil {
		return WaitReceipt{}, Outcome{}, fmt.Errorf("%w: the receipt cannot be decoded: %v", ErrInvalid, err)
	}
	l.mutex.Lock()
	l.finished = finished
	l.receipt = finished.Receipt
	l.done = true
	l.mutex.Unlock()
	return finished.Receipt, finished.Outcome, nil
}

// Receipt returns the receipt the launcher reported.
func (l *Launcher) Receipt() (WaitReceipt, bool) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	return l.receipt, l.done
}

// Disconnect closes the control endpoint. The launcher treats it as the
// loss of its supervisor: it closes the admission, kills the run if it
// is still there and syncs a bound receipt.
func (l *Launcher) Disconnect() error {
	return l.connection.Close()
}

// Close waits for the launcher and removes its control endpoint.
func (l *Launcher) Close() error {
	if l.command != nil {
		_ = l.command.Wait()
	}
	if l.directory != "" {
		_ = os.RemoveAll(l.directory)
	}
	return nil
}

// readLine reads one line of the control endpoint.
func (l *Launcher) readLine(ctx context.Context) (string, error) {
	type result struct {
		line string
		err  error
	}
	results := make(chan result, 1)
	go func() {
		line, err := l.reader.ReadString('\n')
		results <- result{line: strings.TrimSpace(line), err: err}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(launcherDialTimeout):
		return "", fmt.Errorf("%w: the launcher did not answer in time", ErrConfinementUnavailable)
	case answer := <-results:
		if answer.err != nil {
			return "", fmt.Errorf("the launcher closed the control endpoint: %w", answer.err)
		}
		return answer.line, nil
	}
}

// writeLine writes one command to the control endpoint.
func (l *Launcher) writeLine(ctx context.Context, line string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := l.connection.Write([]byte(line + "\n")); err != nil {
		return fmt.Errorf("the command cannot be sent to the launcher: %w", err)
	}
	return nil
}

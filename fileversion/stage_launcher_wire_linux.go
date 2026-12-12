//go:build linux && amd64

package fileversion

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
)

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

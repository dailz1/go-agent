//go:build linux && amd64

package fileversion

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
)

// ConfineRequest is one request to run a command inside a confined
// staging area.
type ConfineRequest struct {
	// HostProgram is the absolute path of the host program the launcher
	// re-executes inside the namespaces. It is the program itself, not
	// a helper: the wrapper role is the host's own early startup.
	HostProgram string

	// HostArgs are the arguments of that program.
	HostArgs []string

	// Workspace is the absolute path the command sees as its workspace.
	// Inside the stage that path names the private copy, never the live
	// tree.
	Workspace string

	// SlotTree is the absolute path of the private copy of the
	// workspace that is bound onto the workspace path.
	SlotTree string

	// Runtime names the approved files the command may run against.
	Runtime RuntimeManifest

	// Command is the command to run inside the stage.
	Command Command

	// ReadOnly makes the copy read-only.
	ReadOnly bool

	// ServiceUID and ServiceGID are the unprivileged identity the
	// command runs as. They must not be root.
	ServiceUID int
	ServiceGID int

	// Network asks for network access. The confined profile has no
	// network, so such a request is refused.
	Network bool
}

// validate checks the request before anything is started.
func (r ConfineRequest) validate() error {
	if !filepath.IsAbs(r.HostProgram) {
		return fmt.Errorf("%w: the host program must be an absolute path", ErrInvalid)
	}
	info, err := os.Stat(r.HostProgram)
	if err != nil {
		return fmt.Errorf("host program %s: %w", r.HostProgram, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: the host program %s is not a regular file", ErrInvalid, r.HostProgram)
	}
	if !filepath.IsAbs(r.Workspace) || !filepath.IsAbs(r.SlotTree) {
		return fmt.Errorf("%w: the workspace and the copy must be absolute paths", ErrInvalid)
	}
	if reservedRuntimePaths[filepath.Clean(r.Workspace)] {
		return fmt.Errorf("%w: the workspace path %s is a reserved runtime path", ErrInvalid, r.Workspace)
	}
	if err := r.Command.validate(); err != nil {
		return err
	}
	if len(r.Command.Stdin) > stageInputCap {
		return fmt.Errorf("%w: the input is %d bytes, over the %d byte cap", ErrInvalid, len(r.Command.Stdin), stageInputCap)
	}
	if r.ServiceUID <= 0 || r.ServiceGID <= 0 {
		return fmt.Errorf("%w: the service identity must be an unprivileged user", ErrInvalid)
	}
	if r.ServiceUID != os.Geteuid() {
		return fmt.Errorf("%w: the service identity %d is not the launching identity %d", ErrInvalid, r.ServiceUID, os.Geteuid())
	}
	if !r.Runtime.Allows(r.Command.Path) {
		return fmt.Errorf("%w: the command %s is not an approved runtime file", ErrInvalid, r.Command.Path)
	}
	return nil
}

// stageOutput collects the output of a run under its cap.
type stageOutput struct {
	mutex    sync.Mutex
	stdout   bytes.Buffer
	stderr   bytes.Buffer
	total    int
	overflow bool
}

// add stores one chunk of output and reports whether the cap is broken.
func (o *stageOutput) add(stdout bool, chunk []byte) bool {
	o.mutex.Lock()
	defer o.mutex.Unlock()
	if o.overflow {
		return true
	}
	o.total += len(chunk)
	if o.total > stageOutputCap {
		o.overflow = true
		return true
	}
	if stdout {
		o.stdout.Write(chunk)
	} else {
		o.stderr.Write(chunk)
	}
	return false
}

// stageRequest is what the launcher sends to the wrapper over the
// request pipe: the paths the synthetic root is built from, the
// approved runtime, the command to run and the profile the wrapper has
// to install.
type stageRequest struct {
	Workspace     string          `json:"workspace"`
	SlotTree      string          `json:"slot_tree"`
	Mountpoint    string          `json:"mountpoint"`
	Command       Command         `json:"command"`
	Runtime       RuntimeManifest `json:"runtime"`
	ReadOnly      bool            `json:"read_only"`
	ProfileDigest string          `json:"profile_digest"`
}

// ServeWrapperRole runs the wrapper role. The host program calls it
// early, before its ordinary startup: it reads the request the launcher
// sent, builds the synthetic root, waits for the launcher's verdict and
// then execs the command, which becomes the init process of the
// namespace.
func ServeWrapperRole() error {
	request, err := readStageRequest()
	if err != nil {
		return err
	}
	if err := buildStageRoot(request); err != nil {
		return err
	}
	if err := stageSignalReady(); err != nil {
		return err
	}
	if err := stageAwaitGo(); err != nil {
		return err
	}
	// From here on the wrapper stays on one thread. The descriptor
	// sweep, the identity drop and the profile are per thread, and the
	// thread that execs the command has to be the one that carries
	// them.
	runtime.LockOSThread()
	if err := stageCloseDescriptors(); err != nil {
		return err
	}
	if err := applyStageIdentity(); err != nil {
		return err
	}
	if err := applyStageLimits(); err != nil {
		return err
	}
	if err := stageVerifyProfile(request.ProfileDigest); err != nil {
		return err
	}
	if err := installStageSeccomp(); err != nil {
		return err
	}
	stageExecYield()
	return execStageCommand(request)
}

// stageExecYield is the seam the tests use to move the wrapper off the
// thread that installed the profile. It does nothing in a run.
var stageExecYield = func() {}

// readStageRequest reads the one-shot authorization and the request from
// the request pipe. The pipe carries the record first and the request
// after it, and nothing else.
func readStageRequest() (stageRequest, error) {
	pipe := os.NewFile(uintptr(stageRequestFD), "stage-request")
	if pipe == nil {
		return stageRequest{}, fmt.Errorf("%w: the request descriptor is gone", ErrInvalid)
	}
	defer pipe.Close()
	record := make([]byte, roleControlRecordLen)
	if _, err := pipe.Read(record); err != nil {
		return stageRequest{}, fmt.Errorf("%w: the request pipe delivered no authorization: %v", ErrInvalid, err)
	}
	if err := VerifyRoleControlRecord(record, RoleWrapper); err != nil {
		return stageRequest{}, err
	}
	var request stageRequest
	if err := json.NewDecoder(pipe).Decode(&request); err != nil {
		return stageRequest{}, fmt.Errorf("%w: the request pipe delivered no request: %v", ErrInvalid, err)
	}
	if !filepath.IsAbs(request.Workspace) || !filepath.IsAbs(request.SlotTree) {
		return stageRequest{}, fmt.Errorf("%w: the workspace and the copy must be absolute paths", ErrInvalid)
	}
	return request, nil
}

// stageSignalReady tells the launcher that the synthetic root is built.
func stageSignalReady() error {
	pipe := os.NewFile(uintptr(stageReadyFD), "stage-ready")
	if pipe == nil {
		return fmt.Errorf("%w: the readiness descriptor is gone", ErrInvalid)
	}
	defer pipe.Close()
	if _, err := pipe.Write([]byte{1}); err != nil {
		return fmt.Errorf("report the ready root: %w", err)
	}
	return nil
}

// stageAwaitGo waits for the launcher's verdict. The launcher checks
// the mount table from the trusted side before it lets the command
// start, so a wrapper that built the wrong root never runs user code.
func stageAwaitGo() error {
	pipe := os.NewFile(uintptr(stageGoFD), "stage-go")
	if pipe == nil {
		return fmt.Errorf("%w: the go descriptor is gone", ErrInvalid)
	}
	defer pipe.Close()
	buffer := make([]byte, 1)
	if _, err := pipe.Read(buffer); err != nil {
		return fmt.Errorf("%w: the launcher refused the stage: %v", ErrConfinementUnavailable, err)
	}
	return nil
}

// execStageCommand starts the command. It is the last step: the
// descriptors above the standard streams are marked close-on-exec
// first, so only 0, 1 and 2 survive into the command.
func execStageCommand(request stageRequest) error {
	if !request.Runtime.Allows(request.Command.Path) {
		return fmt.Errorf("%w: the command %s is not an approved runtime file", ErrInvalid, request.Command.Path)
	}
	arguments := request.Command.Args
	if len(arguments) == 0 {
		arguments = []string{request.Command.Path}
	}
	if err := syscall.Exec(request.Command.Path, arguments, stageFrozenEnv(request.Workspace)); err != nil {
		return fmt.Errorf("exec the command: %w", err)
	}
	return nil
}

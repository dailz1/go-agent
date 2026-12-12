//go:build linux && amd64

package fileversion

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"runtime"
	"syscall"
	"testing"
	"unsafe"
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

// stageHolderArgument is the argument that tells a re-executed test
// binary that it runs as the detached writer of the stage.
const stageHolderArgument = "--fileversion-stage-holder"

// stageHolderProgram is the path the detached writer runs itself as.
// It is the approved runtime file of the payload.
const stageHolderProgram = "/payload/stage.test"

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
	if len(os.Args) > 1 && os.Args[1] == stageHolderArgument {
		os.Exit(runStageHolder(os.Args[2:]))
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

// stageYieldUntilTheThreadChanges gives the scheduler a chance to move
// the wrapper off the thread that installed the profile. A wrapper that
// does not lock its thread hands the exec to another thread, and that
// thread carries neither the profile nor the identity.
func stageYieldUntilTheThreadChanges() {
	before := syscall.Gettid()
	for attempt := 0; attempt < 100000 && syscall.Gettid() == before; attempt++ {
		runtime.Gosched()
	}
}

// stageProbe is the work the payload inside the stage carries out. The
// payload reads it from its standard input and reports what it saw.
type stageProbe struct {
	Ops []stageProbeOp `json:"ops"`
}

// stageProbeOp is one step of the probe.
type stageProbeOp struct {
	Kind     string `json:"kind"`
	Path     string `json:"path"`
	FD       int    `json:"fd"`
	Dev      uint64 `json:"dev"`
	Ino      uint64 `json:"ino"`
	Name     string `json:"name"`
	Data     string `json:"data"`
	Announce string `json:"announce"`
	Gate     string `json:"gate"`
}

// stageProbeResult is what the payload reports.
type stageProbeResult struct {
	Ops []stageProbeOpResult `json:"ops"`
}

// stageProbeOpResult is the outcome of one step of the probe.
type stageProbeOpResult struct {
	Kind string   `json:"kind"`
	Path string   `json:"path"`
	Name string   `json:"name"`
	Text string   `json:"text"`
	Err  string   `json:"err"`
	OK   bool     `json:"ok"`
	Open bool     `json:"open"`
	Dev  uint64   `json:"dev"`
	Ino  uint64   `json:"ino"`
	Num  int      `json:"num"`
	Env  []string `json:"env"`
}

// runStagePayload runs the command inside the stage: it carries out the
// probe and reports what it saw.
func runStagePayload() int {
	var probe stageProbe
	if err := json.NewDecoder(os.Stdin).Decode(&probe); err != nil {
		fmt.Fprintf(os.Stderr, "fileversion: the probe cannot be read: %v\n", err)
		return 2
	}
	result := stageProbeResult{}
	for _, op := range probe.Ops {
		result.Ops = append(result.Ops, stageRunProbeOp(op))
	}
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		fmt.Fprintf(os.Stderr, "fileversion: the probe result cannot be written: %v\n", err)
		return 3
	}
	return 0
}

// stageRunProbeOp carries out one step of the probe.
func stageRunProbeOp(op stageProbeOp) stageProbeOpResult {
	result := stageProbeOpResult{Kind: op.Kind, Path: op.Path, Name: op.Name}
	switch op.Kind {
	case "read":
		data, err := os.ReadFile(op.Path)
		result.OK = err == nil
		result.Text = string(data)
		if err != nil {
			result.Err = err.Error()
		}
	case "exists":
		_, err := os.Lstat(op.Path)
		result.OK = err == nil
		if err != nil {
			result.Err = err.Error()
		}
	case "chdir":
		err := os.Chdir(op.Path)
		result.OK = err == nil
		if err != nil {
			result.Err = err.Error()
		}
	case "fd":
		descriptor := uintptr(op.FD)
		_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, descriptor, uintptr(syscall.F_GETFD), 0)
		result.Open = errno == 0
		if result.Open {
			var stat syscall.Stat_t
			if _, _, err := syscall.Syscall(syscall.SYS_FSTAT, descriptor, uintptr(unsafe.Pointer(&stat)), 0); err == 0 {
				result.Dev = uint64(stat.Dev)
				result.Ino = stat.Ino
			}
		}
	case "attempt":
		result.Num = stageProbeAttempt(op)
	case "env":
		result.Env = os.Environ()
	case "cwd":
		working, err := os.Getwd()
		result.OK = err == nil
		result.Text = working
		if err != nil {
			result.Err = err.Error()
		}
	case "write":
		err := os.WriteFile(op.Path, []byte(op.Data), 0o600)
		result.OK = err == nil
		if err != nil {
			result.Err = err.Error()
		}
	case "caps":
		result.Num = stageProbeEffectiveCaps()
	case "flood":
		payload := make([]byte, 64*1024)
		for written := 0; written < 2<<20; written += len(payload) {
			if _, err := os.Stdout.Write(payload); err != nil {
				result.Err = err.Error()
				return result
			}
		}
		result.OK = true
	case "detach":
		result = stageRunDetach(op)
	case "wait":
		result = stageRunWait(op)
	}
	return result
}

// stageProbeAttempt makes one call that the confined profile is
// expected to refuse, and reports the errno it got.
func stageProbeAttempt(op stageProbeOp) int {
	switch op.Name {
	case "mount":
		return errnoOf(syscall.Mount("tmpfs", "/tmp/probe-mount", "tmpfs", 0, ""))
	case "unshare":
		return errnoOf(syscall.Unshare(syscall.CLONE_NEWNS))
	case "socket":
		descriptor, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
		if err != nil {
			return errnoOf(err)
		}
		syscall.Close(descriptor)
		return 0
	case "connect":
		descriptor, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
		if err != nil {
			return errnoOf(err)
		}
		defer syscall.Close(descriptor)
		return errnoOf(syscall.Connect(descriptor, &syscall.SockaddrUnix{Name: op.Path}))
	case "setuid":
		return errnoOf(syscall.Setuid(0))
	case "ptrace":
		_, _, errno := syscall.Syscall(syscall.SYS_PTRACE, 0, 0, 0)
		if errno != 0 {
			return int(errno)
		}
		return 0
	case "clone3":
		return errnoOf(stageProbeClone3())
	case "opendirect":
		descriptor, err := syscall.Open(op.Path, syscall.O_RDONLY|syscall.O_DIRECT, 0)
		if err != nil {
			return errnoOf(err)
		}
		syscall.Close(descriptor)
		return 0
	case "iouring":
		return errnoOf(stageProbeIoUring())
	}
	return -1
}

// stageProbeClone3 makes the clone3 call the profile reports as
// unavailable.
func stageProbeClone3() error {
	arguments := make([]uint64, 8)
	_, _, errno := syscall.Syscall(syscallClone3, uintptr(unsafe.Pointer(&arguments[0])), 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// stageProbeIoUring makes the setup call of the asynchronous interface.
func stageProbeIoUring() error {
	parameters := make([]uint64, 16)
	_, _, errno := syscall.Syscall(425, uintptr(unsafe.Pointer(&parameters[0])), 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// stageProbeEffectiveCaps reports the effective capability set of the
// command.
func stageProbeEffectiveCaps() int {
	header := capHeader{Version: capVersion3, Pid: 0}
	data := [2]capData{}
	_, _, errno := syscall.Syscall(syscallCapget,
		uintptr(unsafe.Pointer(&header)),
		uintptr(unsafe.Pointer(&data[0])),
		0)
	if errno != 0 {
		return -1
	}
	return int(data[0].Effective)
}

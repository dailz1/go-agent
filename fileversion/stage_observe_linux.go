//go:build linux && amd64

package fileversion

// This file holds the trusted syscall-result observer: the component
// that watches a confined run's writes and decides whether the run may
// produce a plan.
//
// The observer is the runtime half of the logical byte cap. The slot's
// filesystem bounds the bytes that are allocated; nothing else bounds
// the bytes that are apparent. A sparse file can grow to any length
// without occupying a single block, so the length is counted from the
// system calls themselves (R46): the observer tracks the logical length
// of every open file, a successful ftruncate takes its length
// argument, and a successful write or pwrite takes the larger of the
// file's length and the offset plus the count.
//
// Three things end a run as a fault rather than as a result:
//
//   - a short write of a positive length, a storage error (ENOSPC,
//     EDQUOT, EFBIG, EIO), the file size limit (SIGXFSZ) or a lost
//     observation: the run is invalidated and the termination starts;
//   - the accumulated logical length over the cap: the run is
//     terminated as limit-touched;
//   - an exit code of zero: nothing. The exit code is reported, never
//     read as a verdict.
//
// The materialized pre-image counts toward the total, and a pre-image
// that is already over the cap is refused admission.

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"syscall"
)

// stageObservation is what the observer saw of one run.
type stageObservation struct {
	// Clean says the run was observed from its first exec stop to its
	// end and nothing invalidated it.
	Clean bool

	// Invalidated says a write or a storage error made the run's
	// result untrustworthy.
	Invalidated bool

	// LimitTouched says the run was terminated because the logical
	// length of the stage went over the cap.
	LimitTouched bool

	// ObservationLost says the observer could not follow the run to its
	// end.
	ObservationLost bool

	// MainGone says the init's thread group reached a terminal state.
	// It is the fact the stop proof needs, and it is not the same as
	// the run having succeeded.
	MainGone bool

	// LogicalBytes is the logical length the run accounted for,
	// including the materialized pre-image.
	LogicalBytes int64

	// Syscalls is the number of system calls the observer paired.
	Syscalls int

	// ExitCode is the code the run ended with.
	ExitCode int

	// Detail explains the verdict in one sentence.
	Detail string
}

// permitsPlan reports whether the observation allows a plan to be
// produced from the run. A run whose writes were not fully observed
// never produces one, whatever its exit code says.
func (o stageObservation) permitsPlan() bool {
	return o.Clean && !o.Invalidated && !o.LimitTouched && !o.ObservationLost
}

// stageFileKey identifies a file by the device and the inode it lives
// on. Two names of the same file share the key, so its logical length
// is counted once.
type stageFileKey struct {
	device uint64
	inode  uint64
}

// stageObserver watches one traced run.
type stageObserver struct {
	command    *exec.Cmd
	pid        int
	total      int64
	files      map[stageFileKey]int64
	pending    map[int]stagePendingCall
	live       map[int]bool
	configured map[int]bool
	invalid    bool
	limit      bool
	lost       bool
	terminated bool
	detail     string
	mainGone   bool
	calls      int
	exitCode   int
}

// stagePendingCall is the entry side of a system call, waiting for its
// result.
type stagePendingCall struct {
	// number is the system call number.
	number uint64

	// arguments are the arguments the call was made with.
	arguments [6]uint64
}

// stageStartObserver starts the command under the observer's trace.
//
// The thread that starts the child is locked, the child is started with
// tracing on, and the observer sets the fork, vfork, clone, exec,
// syscall-good and exit-kill options at the first exec stop.
func stageStartObserver(command *exec.Cmd, preImageLogical int64) (*stageObserver, error) {
	if command == nil {
		return nil, fmt.Errorf("%w: the observer has no command to watch", ErrInvalid)
	}
	if err := stageAdmitPreImage(preImageLogical); err != nil {
		return nil, err
	}
	runtime.LockOSThread()
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.Ptrace = true
	if err := command.Start(); err != nil {
		runtime.UnlockOSThread()
		return nil, fmt.Errorf("start the traced command: %w", err)
	}
	return &stageObserver{
		command:    command,
		pid:        command.Process.Pid,
		total:      preImageLogical,
		files:      map[stageFileKey]int64{},
		pending:    map[int]stagePendingCall{},
		live:       map[int]bool{command.Process.Pid: true},
		configured: map[int]bool{},
	}, nil
}

// observeStageRun runs the command under the observer and reports what
// the observer saw.
func observeStageRun(command *exec.Cmd, preImageLogical int64) (stageObservation, error) {
	observer, err := stageStartObserver(command, preImageLogical)
	if err != nil {
		return stageObservation{}, err
	}
	return observer.Wait()
}

// stageStorageErrno reports whether the errno is a storage fault. Such
// a fault means the slot was full or the file grew past its limit.
func stageStorageErrno(errno int) bool {
	switch errno {
	case int(syscall.ENOSPC), int(syscall.EDQUOT), int(syscall.EFBIG), int(syscall.EIO):
		return true
	}
	return false
}

// account counts the logical length a write left behind.
//
// The length is read from the file itself: after a successful write or
// truncation the file's size is its logical length, whether the bytes
// were allocated or not. Only growth is counted, and the largest length
// a file ever had is kept, so a file that shrinks and grows again is
// not counted twice.
func (o *stageObserver) account(pid int, descriptor int) {
	length, key, ok := stageFileLength(pid, descriptor)
	if !ok {
		return
	}
	if length > o.files[key] {
		o.total += length - o.files[key]
		o.files[key] = length
	}
	if o.total > stageLogicalCap {
		o.limit = true
		o.setDetail(fmt.Sprintf("the stage reached %d logical bytes, over the %d byte cap", o.total, int64(stageLogicalCap)))
		o.terminate()
	}
}

// stageFileLength reads the logical length of the file behind a
// descriptor. A descriptor that is not an ordinary file has no length
// to count.
func stageFileLength(pid, descriptor int) (int64, stageFileKey, bool) {
	path := fmt.Sprintf("/proc/%d/fd/%d", pid, descriptor)
	info, err := os.Stat(path)
	if err != nil {
		return 0, stageFileKey{}, false
	}
	if !info.Mode().IsRegular() {
		return 0, stageFileKey{}, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, stageFileKey{}, false
	}
	return stat.Size, stageFileKey{device: uint64(stat.Dev), inode: stat.Ino}, true
}

// invalidate marks the run as untrustworthy and starts the
// termination.
func (o *stageObserver) invalidate(detail string) {
	if !o.invalid {
		o.invalid = true
		o.setDetail(detail)
	}
	o.terminate()
}

// lose marks the observation as incomplete and starts the termination.
func (o *stageObserver) lose(detail string) {
	if !o.lost {
		o.lost = true
		o.setDetail(detail)
	}
	o.terminate()
}

// setDetail keeps the first reason the run failed.
func (o *stageObserver) setDetail(detail string) {
	if o.detail == "" {
		o.detail = detail
	}
}

// terminate stops the run. Every tracee is killed, so a run that
// forked cannot leave a writer behind.
func (o *stageObserver) terminate() {
	o.terminated = true
	for tid := range o.live {
		syscall.Kill(tid, syscall.SIGKILL)
	}
}

// probeStageObserver measures whether this machine can observe a run
// at all.
//
// The measurement is a real one: a short-lived command is started
// under the trace, and the observer has to see its exec stop and pair
// at least one system call. A machine that cannot do that offers no
// writable profile, because the logical byte cap has nothing to
// enforce it.
func probeStageObserver() error {
	program := stageObserverProbeProgram()
	if program == "" {
		return fmt.Errorf("%w: no trivial program can measure the observer", ErrConfinementUnavailable)
	}
	observation, err := observeStageRun(exec.Command(program), 0)
	if err != nil {
		return fmt.Errorf("%w: the observer cannot follow a run: %v", ErrConfinementUnavailable, err)
	}
	if observation.Syscalls == 0 {
		return fmt.Errorf("%w: the observer paired no system call", ErrConfinementUnavailable)
	}
	return nil
}

// stageObserverProbeProgram names a program that ends at once, so the
// measurement of the observer costs one exec.
func stageObserverProbeProgram() string {
	for _, candidate := range []string{"/bin/true", "/usr/bin/true", "/bin/echo"} {
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate
		}
	}
	return ""
}

// probeStageObserverMeasurement is the seam the tests replace.
var stageObserverMeasurement = probeStageObserver

// probeWritableProfile measures the two things the writable profile
// needs: a bounded persistent slot and a working syscall observer.
// Without the observer the logical byte cap cannot be enforced, so
// there is no writable profile without it (R36).
func (s *Stager) probeWritableProfile() (bool, []Reason) {
	reasons := s.probeStageSlot()
	if err := stageObserverMeasurement(); err != nil {
		reasons = append(reasons, Reason{
			Code:   ReasonObserverUnavailable,
			Step:   ProbeStepWritable,
			Detail: err.Error(),
		})
	}
	return len(reasons) == 0, reasons
}

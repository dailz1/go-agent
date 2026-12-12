//go:build linux && amd64

package fileversion

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

// The kernel interfaces the identity drop needs and the frozen syscall
// package does not carry.
const (
	prctlSetSecbits      = 28
	prctlGetNoNewPrivs   = 39
	prctlCapAmbient      = 47
	prctlCapAmbientClear = 4

	secbitNoRoot           = 1
	secbitNoSetuidFixup    = 2
	secbitNoRootLocked     = 4
	secbitNoSetuidFixupLck = 8

	capLastCap    = 40
	capVersion3   = 0x20080522
	syscallCapget = 125
	syscallCapset = 126
)

// capHeader is the kernel's struct __user_cap_header_struct.
type capHeader struct {
	Version uint32
	Pid     int32
}

// capData is the kernel's struct __user_cap_data_struct.
type capData struct {
	Effective   uint32
	Permitted   uint32
	Inheritable uint32
}

// stageFrozenEnv builds the environment of a confined command. It is
// built from nothing: the host's environment never reaches the command,
// and the only names are the ones the stage contract lists.
func stageFrozenEnv(workspace string) []string {
	return []string{
		"PATH=/bin:/usr/bin",
		"HOME=/tmp",
		"TMPDIR=/tmp",
		"LANG=C",
		"LC_ALL=C",
		"TZ=UTC",
		"PWD=" + workspace,
	}
}

// stageTreeReachability judges a whole tree that the stage binds into
// the sandbox. Every entry the command can see is judged, because the
// command can reach every one of them.
func stageTreeReachability(root string) error {
	groups := heldGroups()
	return filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().Perm()&0o020 == 0 {
			return nil
		}
		_, gid, ok := fileOwner(info)
		if !ok || !groups[gid] {
			return nil
		}
		return fmt.Errorf("%w: the visible path %s is writable through group %d", ErrConfinementUnavailable, path, gid)
	})
}

// applyStageIdentity drops everything the command does not need. It
// runs after the synthetic root is built and before the payload starts:
// a failure here ends the run before any user code runs.
func applyStageIdentity() error {
	syscall.Umask(0o077)
	securebits := uintptr(secbitNoRoot | secbitNoSetuidFixup | secbitNoRootLocked | secbitNoSetuidFixupLck)
	if err := sysPrctl(prctlSetSecbits, securebits, 0, 0, 0); err != nil {
		return fmt.Errorf("securebits: %w", err)
	}
	if err := sysPrctl(prctlCapAmbient, prctlCapAmbientClear, 0, 0, 0); err != nil {
		return fmt.Errorf("ambient capabilities: %w", err)
	}
	for capability := 0; capability <= capLastCap; capability++ {
		if err := sysPrctl(prctlCapBsetDrop, uintptr(capability), 0, 0, 0); err != nil {
			return fmt.Errorf("bounding capability %d: %w", capability, err)
		}
	}
	if err := stageClearCapabilitySets(); err != nil {
		return err
	}
	if err := sysPrctl(prctlSetNoNewPrivs, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("no_new_privs: %w", err)
	}
	noNewPrivs, err := stagePrctl(prctlGetNoNewPrivs, 0, 0, 0, 0)
	if err != nil {
		return fmt.Errorf("no_new_privs: %w", err)
	}
	if noNewPrivs != 1 {
		return fmt.Errorf("%w: no_new_privs is %d after it was set", ErrConfinementUnavailable, noNewPrivs)
	}
	return stageSetCoreLimit()
}

// stageClearCapabilitySets clears the permitted, effective and
// inheritable sets. The process keeps no capability at all.
func stageClearCapabilitySets() error {
	header := capHeader{Version: capVersion3, Pid: 0}
	data := [2]capData{}
	_, _, errno := syscall.Syscall(syscallCapset,
		uintptr(unsafe.Pointer(&header)),
		uintptr(unsafe.Pointer(&data[0])),
		0)
	if errno != 0 {
		return fmt.Errorf("capability sets: %w", errno)
	}
	return nil
}

// stageSetCoreLimit sets the core dump limit to zero.
func stageSetCoreLimit() error {
	limit := syscall.Rlimit{Cur: 0, Max: 0}
	if err := syscall.Setrlimit(syscall.RLIMIT_CORE, &limit); err != nil {
		return fmt.Errorf("core limit: %w", err)
	}
	return nil
}

// verifyCoreDumpPolicy checks the host's own crash handler policy. A
// piped collector runs outside the namespaces and the kernel does not
// enforce the core limit for it, so the collector has to be one the
// command cannot write through.
func verifyCoreDumpPolicy(managed []string) error {
	pattern, err := os.ReadFile("/proc/sys/kernel/core_pattern")
	if err != nil {
		return fmt.Errorf("%w: the host crash handler policy cannot be read: %v", ErrConfinementUnavailable, err)
	}
	text := strings.TrimSpace(string(pattern))
	switch {
	case text == "":
		return nil
	case strings.HasPrefix(text, "|"):
		fields := strings.Fields(strings.TrimPrefix(text, "|"))
		if len(fields) == 0 {
			return fmt.Errorf("%w: the host crash handler names no program", ErrConfinementUnavailable)
		}
		return verifyCoreCollector(fields[0])
	default:
		if !filepath.IsAbs(text) {
			return nil
		}
		for _, root := range managed {
			if root != "" && withinRoot(text, root) {
				return fmt.Errorf("%w: the host crash handler writes into %s", ErrConfinementUnavailable, root)
			}
		}
		return nil
	}
}

// verifyCoreCollector checks the piped crash collector.
func verifyCoreCollector(program string) error {
	if !filepath.IsAbs(program) {
		return fmt.Errorf("%w: the host crash collector %q is not an absolute path", ErrConfinementUnavailable, program)
	}
	info, err := os.Stat(program)
	if err != nil {
		return fmt.Errorf("%w: the host crash collector %s cannot be examined: %v", ErrConfinementUnavailable, program, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: the host crash collector %s is not a regular file", ErrConfinementUnavailable, program)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%w: the host crash collector %s is writable by others", ErrConfinementUnavailable, program)
	}
	uid, _, ok := fileOwner(info)
	if !ok || uid != 0 {
		return fmt.Errorf("%w: the host crash collector %s is not owned by root", ErrConfinementUnavailable, program)
	}
	return nil
}

// stageCloseDescriptors marks every descriptor above the standard
// streams close-on-exec. It runs on the thread that execs the payload
// and leaves only 0, 1 and 2 to survive that boundary. The unshared
// flag needs the capability the identity drop takes away afterwards, so
// the sweep runs before the drop.
func stageCloseDescriptors() error {
	if err := sysCloseRange(3, ^uint(0), closeRangeUnshare|closeRangeCloexec); err != nil {
		return fmt.Errorf("close_range: %w", err)
	}
	return nil
}

// stagePrctl calls prctl and returns the value it produced.
func stagePrctl(option int, arg2, arg3, arg4, arg5 uintptr) (uintptr, error) {
	value, _, errno := syscall.Syscall6(syscallPrctl,
		uintptr(option),
		arg2,
		arg3,
		arg4,
		arg5,
		0)
	if errno != 0 {
		return 0, errno
	}
	return value, nil
}

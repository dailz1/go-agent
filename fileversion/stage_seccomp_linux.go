//go:build linux && amd64

package fileversion

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"syscall"
	"unsafe"
)

// The version of the confined syscall profile. It changes whenever the
// allowed set changes, so a recorded profile digest names the exact set
// a run was held to.
const stageSeccompVersion = 2

// The kernel interfaces of the seccomp filter that the frozen syscall
// package does not carry.
const (
	syscallGetrandom  = 318
	syscallMembarrier = 324
	syscallRseq       = 334
	syscallRenameat2  = 316
	syscallStatx      = 332
	syscallClone3     = 435
)

// The BPF instruction classes the profile uses.
const (
	bpfLDWAbs  = 0x20
	bpfJmpJEQ  = 0x15
	bpfJmpJSet = 0x45
	bpfJmpJA   = 0x05
	bpfRetK    = 0x06
)

// The offsets into the kernel's struct seccomp_data.
const (
	seccompOffsetNr   = 0
	seccompOffsetArch = 4
	seccompOffsetArgs = 16
	seccompOffsetArg2 = seccompOffsetArgs + 2*8
	seccompOffsetArg3 = seccompOffsetArgs + 3*8
)

// The audit architecture of the profile and the bit that marks the x32
// number space. Both are refused: the profile is written for the native
// number space of one architecture only.
const (
	auditArchX8664 = 0xc000003e
	syscallX32Bit  = 0x40000000
)

// The clone flags the payload may not use: a namespace flag, the parent
// flag and the untraced flag all break out of the confined profile.
const (
	cloneParent    = 0x00008000
	cloneUntraced  = 0x00000008
	cloneForbidden = cloneNewNS | cloneNewCgroup | cloneNewUTS | cloneNewIPC |
		cloneNewUser | cloneNewPID | cloneNewNetwork | cloneParent | cloneUntraced
)

// The memory mapping flags the payload may not use together: a shared
// mapping that is also writable would let one process change another's
// memory.
const (
	protWrite = 0x2
	mapShared = 0x1
)

// The flags the payload may not use on an open: the direct access flag
// reaches the block layer around the stage's filesystems.
const openDirect = 0x4000

// The offsets of the arguments the profile judges.
const (
	seccompOffsetArg1 = seccompOffsetArgs + 1*8
)

// stageSeccompProgram builds the default-deny program. Every syscall
// that is not named is refused with EPERM; the named ones are the
// ordinary file, memory, process and clock calls a command needs, plus
// the calls the measured runtime startup makes.
func stageSeccompProgram() []sockFilter {
	builder := &bpfBuilder{}
	archOK := builder.newLabel()
	archBad := builder.newLabel()
	x32Bad := builder.newLabel()
	checks := builder.newLabel()
	cloneBlock := builder.newLabel()
	clone3Block := builder.newLabel()
	mmapBlock := builder.newLabel()
	prlimitBlock := builder.newLabel()
	openBlock := builder.newLabel()
	openatBlock := builder.newLabel()
	growthBlock := builder.newLabel()
	chain := builder.newLabel()

	builder.emit(bpfLDWAbs, seccompOffsetArch)
	builder.jumpBoth(bpfJmpJEQ, auditArchX8664, archOK, archBad)
	builder.mark(archBad)
	builder.emit(bpfRetK, seccompRetErrno|uint32(syscall.EPERM))

	builder.mark(archOK)
	builder.emit(bpfLDWAbs, seccompOffsetNr)
	builder.jumpBoth(bpfJmpJSet, syscallX32Bit, x32Bad, checks)
	builder.mark(x32Bad)
	builder.emit(bpfRetK, seccompRetErrno|uint32(syscall.EPERM))

	builder.mark(checks)
	builder.jumpBoth(bpfJmpJEQ, syscall.SYS_CLONE, cloneBlock, builder.newLabel())
	builder.mark(builder.lastLabel())
	builder.jumpBoth(bpfJmpJEQ, syscallClone3, clone3Block, builder.newLabel())
	builder.mark(builder.lastLabel())
	builder.jumpBoth(bpfJmpJEQ, syscall.SYS_MMAP, mmapBlock, builder.newLabel())
	builder.mark(builder.lastLabel())
	builder.jumpBoth(bpfJmpJEQ, syscall.SYS_PRLIMIT64, prlimitBlock, builder.newLabel())
	builder.mark(builder.lastLabel())
	builder.jumpBoth(bpfJmpJEQ, syscall.SYS_OPEN, openBlock, builder.newLabel())
	builder.mark(builder.lastLabel())
	builder.jumpBoth(bpfJmpJEQ, syscall.SYS_OPENAT, openatBlock, chain)

	builder.mark(cloneBlock)
	builder.cloneRule()
	builder.mark(clone3Block)
	builder.clone3Rule()
	builder.mark(mmapBlock)
	builder.mmapRule()
	builder.mark(prlimitBlock)
	builder.prlimitRule()
	builder.mark(openBlock)
	builder.openRule(seccompOffsetArg1)
	builder.mark(openatBlock)
	builder.openRule(seccompOffsetArg2)
	builder.mark(chain)
	builder.jumpSet(stageForbiddenGrowthCalls, growthBlock)
	builder.allowList()
	builder.mark(growthBlock)
	builder.emit(bpfRetK, seccompRetErrno|uint32(syscall.EPERM))
	return builder.resolve()
}

// openRule refuses a direct open of a file. The flags sit in the
// second argument of open and in the third of openat.
func (b *bpfBuilder) openRule(flags int) {
	b.emit(bpfLDWAbs, uint32(flags))
	b.jump(bpfJmpJSet, openDirect, 0, 1)
	b.emit(bpfRetK, seccompRetErrno|uint32(syscall.EPERM))
	b.emit(bpfRetK, seccompRetAllow)
}

// cloneRule allows a thread or a child process and refuses a clone
// that would make a namespace or escape the parent.
func (b *bpfBuilder) cloneRule() {
	b.emit(bpfLDWAbs, seccompOffsetArgs)
	b.jump(bpfJmpJSet, cloneForbidden, 0, 1)
	b.emit(bpfRetK, seccompRetErrno|uint32(syscall.EPERM))
	b.emit(bpfRetK, seccompRetAllow)
}

// clone3Rule makes clone3 report that it is not available, so a runtime
// falls back to clone.
func (b *bpfBuilder) clone3Rule() {
	b.emit(bpfRetK, seccompRetErrno|uint32(syscall.ENOSYS))
}

// mmapRule refuses a shared mapping that is also writable.
func (b *bpfBuilder) mmapRule() {
	b.emit(bpfLDWAbs, seccompOffsetArg2)
	b.jump(bpfJmpJSet, protWrite, 0, 3)
	b.emit(bpfLDWAbs, seccompOffsetArg3)
	b.jump(bpfJmpJSet, mapShared, 0, 1)
	b.emit(bpfRetK, seccompRetErrno|uint32(syscall.EPERM))
	b.emit(bpfRetK, seccompRetAllow)
}

// prlimitRule refuses a change of a limit and allows a read of one.
func (b *bpfBuilder) prlimitRule() {
	b.emit(bpfLDWAbs, seccompOffsetArg2)
	b.jump(bpfJmpJEQ, 0, 0, 1)
	b.emit(bpfRetK, seccompRetAllow)
	b.emit(bpfRetK, seccompRetErrno|uint32(syscall.EPERM))
}

// allowList names every syscall the profile permits.
func (b *bpfBuilder) allowList() {
	for _, number := range stageAllowedSyscalls {
		b.jump(bpfJmpJEQ, number, 0, 1)
		b.emit(bpfRetK, seccompRetAllow)
	}
	b.emit(bpfRetK, seccompRetErrno|uint32(syscall.EPERM))
}

// stageAllowedSyscalls is the permitted set of the profile: ordinary
// synchronous file reads and scalar writes, seek, stat, directory
// enumeration, mkdir, unlink, rename, symlink, truncate, sync, pipes
// and dup, waiting, signals, clocks, private memory, the measured
// runtime startup calls, fork and vfork, and a clone that stays inside
// the namespace.
var stageAllowedSyscalls = []uint32{
	syscall.SYS_READ, syscall.SYS_WRITE, syscall.SYS_OPEN, syscall.SYS_CLOSE,
	syscall.SYS_STAT, syscall.SYS_FSTAT, syscall.SYS_LSTAT, syscall.SYS_POLL,
	syscall.SYS_LSEEK, syscall.SYS_PREAD64, syscall.SYS_PWRITE64, syscall.SYS_READV,
	syscall.SYS_WRITEV, syscall.SYS_ACCESS, syscall.SYS_PIPE, syscall.SYS_PIPE2,
	syscall.SYS_DUP, syscall.SYS_DUP2, syscall.SYS_DUP3, syscall.SYS_FCNTL,
	syscall.SYS_FSYNC, syscall.SYS_FDATASYNC, syscall.SYS_TRUNCATE, syscall.SYS_FTRUNCATE,
	syscall.SYS_GETDENTS, syscall.SYS_GETDENTS64, syscall.SYS_READLINK, syscall.SYS_READLINKAT,
	syscall.SYS_STATFS, syscall.SYS_FSTATFS, syscall.SYS_CHMOD, syscall.SYS_FCHMOD,
	syscall.SYS_FCHMODAT, syscall.SYS_FACCESSAT, syscall.SYS_OPENAT, syscall.SYS_NEWFSTATAT,
	syscall.SYS_UNLINK, syscall.SYS_UNLINKAT, syscall.SYS_MKDIR, syscall.SYS_MKDIRAT,
	syscall.SYS_RMDIR, syscall.SYS_RENAME, syscall.SYS_RENAMEAT, syscall.SYS_SYMLINK,
	syscall.SYS_SYMLINKAT, syscall.SYS_CHDIR, syscall.SYS_FCHDIR, syscall.SYS_GETCWD,
	syscall.SYS_UMASK, syscall.SYS_UTIMENSAT, syscall.SYS_MMAP, syscall.SYS_MPROTECT,
	syscall.SYS_MUNMAP, syscall.SYS_BRK, syscall.SYS_MREMAP, syscall.SYS_MADVISE,
	syscall.SYS_MSYNC, syscall.SYS_MINCORE, syscall.SYS_FORK, syscall.SYS_VFORK,
	syscall.SYS_EXECVE, syscall.SYS_EXIT, syscall.SYS_EXIT_GROUP, syscall.SYS_WAIT4,
	syscall.SYS_KILL, syscall.SYS_TGKILL, syscall.SYS_UNAME, syscall.SYS_GETPID,
	syscall.SYS_GETPPID, syscall.SYS_GETTID, syscall.SYS_GETUID, syscall.SYS_GETGID,
	syscall.SYS_GETEUID, syscall.SYS_GETEGID, syscall.SYS_GETPGRP, syscall.SYS_SETPGID,
	syscall.SYS_SETSID, syscall.SYS_SCHED_YIELD, syscall.SYS_SCHED_GETAFFINITY,
	syscall.SYS_RT_SIGACTION, syscall.SYS_RT_SIGPROCMASK, syscall.SYS_RT_SIGRETURN,
	syscall.SYS_SIGALTSTACK, syscall.SYS_FUTEX, syscall.SYS_SET_TID_ADDRESS,
	syscall.SYS_SET_ROBUST_LIST, syscall.SYS_GET_ROBUST_LIST, syscall.SYS_PRCTL,
	syscall.SYS_ARCH_PRCTL, syscall.SYS_GETRLIMIT, syscall.SYS_GETRUSAGE,
	syscallCapget,
	syscall.SYS_SYSINFO, syscall.SYS_TIMES, syscall.SYS_TIME, syscall.SYS_SELECT,
	syscall.SYS_PSELECT6, syscall.SYS_PPOLL, syscall.SYS_IOCTL, syscall.SYS_PREADV,
	syscall.SYS_PWRITEV, syscall.SYS_EPOLL_CREATE1, syscall.SYS_EPOLL_CTL,
	syscall.SYS_EPOLL_WAIT, syscall.SYS_EPOLL_PWAIT, syscall.SYS_EVENTFD2,
	syscall.SYS_CLOCK_GETTIME, syscall.SYS_CLOCK_GETRES, syscall.SYS_CLOCK_NANOSLEEP,
	syscall.SYS_GETTIMEOFDAY, syscall.SYS_NANOSLEEP,
	syscallGetrandom, syscallMembarrier, syscallRseq, syscallRenameat2, syscallStatx,
}

// installStageSeccomp installs the profile. The filter is applied to
// every thread of the process, so a thread that later execs cannot
// escape it, and it survives the exec, so the command runs under it
// from its first instruction.
func installStageSeccomp() error {
	program := stageSeccompProgram()
	filter := sockFprog{Len: uint16(len(program)), Filter: &program[0]}
	if err := stageSeccompSetModeFilter(&filter, seccompFilterFlagTSync); err != nil {
		return fmt.Errorf("seccomp: %w", err)
	}
	return nil
}

// stageSeccompSetModeFilter installs a filter program with the given
// flags.
func stageSeccompSetModeFilter(program *sockFprog, flags uintptr) error {
	_, _, errno := syscall.Syscall(syscallSeccomp,
		uintptr(seccompSetModeFilter),
		flags,
		uintptr(unsafe.Pointer(program)))
	if errno != 0 {
		return errno
	}
	return nil
}

// stageVerifyProfile refuses a run whose profile is not the one the
// launcher pinned.
func stageVerifyProfile(expected string) error {
	if expected == "" {
		return fmt.Errorf("%w: the request names no syscall profile", ErrInvalid)
	}
	if expected != SeccompProfileDigest() {
		return fmt.Errorf("%w: the syscall profile of the request is not the one this build carries", ErrInvalid)
	}
	return nil
}

// SeccompProfileDigest names the exact profile a run was held to. The
// version and the program itself are part of it, so a recorded digest
// names the allowed set exactly.
func SeccompProfileDigest() string {
	program := stageSeccompProgram()
	digest := sha256.New()
	fmt.Fprintf(digest, "version=%d\n", stageSeccompVersion)
	for _, instruction := range program {
		fmt.Fprintf(digest, "%04x%02x%02x%08x", instruction.Code, instruction.Jt, instruction.Jf, instruction.K)
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// bpfBuilder assembles a classic BPF program with labels.
type bpfBuilder struct {
	program []sockFilter
	fixups  []bpfFixup
	labels  []int
}

// bpfFixup is one jump whose target is known only later.
type bpfFixup struct {
	index    int
	equal    int
	notEqual int
}

// emit appends one instruction.
func (b *bpfBuilder) emit(code uint16, k uint32) int {
	b.program = append(b.program, sockFilter{Code: code, K: k})
	return len(b.program) - 1
}

// jump appends a conditional jump with fixed distances.
func (b *bpfBuilder) jump(code uint16, k uint32, jt, jf uint8) {
	index := b.emit(code, k)
	b.program[index].Jt = jt
	b.program[index].Jf = jf
}

// newLabel names a place in the program that a jump can target.
func (b *bpfBuilder) newLabel() int {
	b.labels = append(b.labels, -1)
	return len(b.labels) - 1
}

// mark puts the label at the position the next instruction takes.
func (b *bpfBuilder) mark(label int) {
	b.labels[label] = len(b.program)
}

// jumpBoth appends a conditional jump with two labelled targets.
func (b *bpfBuilder) jumpBoth(code uint16, k uint32, equal, notEqual int) {
	index := b.emit(code, k)
	b.fixups = append(b.fixups, bpfFixup{index: index, equal: equal, notEqual: notEqual})
}

// lastLabel returns the label of the last one that was made.
func (b *bpfBuilder) lastLabel() int {
	return len(b.labels) - 1
}

// jumpSet appends a conditional jump to a label for every number of a
// set. The chain ends in the label that follows it.
func (b *bpfBuilder) jumpSet(numbers []uint32, target int) {
	for _, number := range numbers {
		next := b.newLabel()
		b.jumpBoth(bpfJmpJEQ, number, target, next)
		b.mark(next)
	}
}

// resolve fills the jumps that point at a label.
func (b *bpfBuilder) resolve() []sockFilter {
	for index := range b.fixups {
		fixup := &b.fixups[index]
		equal := b.labels[fixup.equal] - fixup.index - 1
		notEqual := b.labels[fixup.notEqual] - fixup.index - 1
		if equal < 0 || equal > 255 || notEqual < 0 || notEqual > 255 {
			panic("fileversion: the seccomp program jumps out of range")
		}
		b.program[fixup.index].Jt = uint8(equal)
		b.program[fixup.index].Jf = uint8(notEqual)
	}
	return b.program
}

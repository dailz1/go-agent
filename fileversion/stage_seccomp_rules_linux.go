//go:build linux && amd64

package fileversion

import (
	"syscall"
)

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

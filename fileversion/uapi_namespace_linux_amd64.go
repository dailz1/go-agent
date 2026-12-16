//go:build linux && amd64

package fileversion

// The namespace clone flags of the confined profile.
const (
	cloneNewNS      = 0x00020000
	cloneNewCgroup  = 0x02000000
	cloneNewUTS     = 0x04000000
	cloneNewIPC     = 0x08000000
	cloneNewUser    = 0x10000000
	cloneNewPID     = 0x20000000
	cloneNewNetwork = 0x40000000
)

// The mount flags of the confined profile.
const (
	mountReadOnly   = 1
	mountNoSUID     = 2
	mountNoDEV      = 4
	mountNoExec     = 8
	mountRemount    = 32
	mountBind       = 4096
	mountRecursive  = 16384
	mountUnbindable = 1 << 17
	mountPrivate    = 1 << 18
	mountSlave      = 1 << 19
	mountShared     = 1 << 20
)

// The umount2 flags.
const (
	mntForce  = 1
	mntDetach = 2
)

// The close_range flags.
const (
	closeRangeUnshare = 1 << 1
	closeRangeCloexec = 1 << 2
)

// The pidfd_send_signal flags.
const (
	pidfdSignalThread       = 1 << 0
	pidfdSignalThreadGroup  = 1 << 1
	pidfdSignalProcessGroup = 1 << 2
)

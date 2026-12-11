//go:build linux

package fileversion

import (
	"fmt"
	"os"
	"syscall"
)

// fallocateKeepSize is FALLOC_FL_KEEP_SIZE from linux/falloc.h: reserve
// backing blocks without changing the apparent file size.
const fallocateKeepSize = 0x1

func (osFS) Fallocate(f file, off, length int64) error {
	fo, ok := f.(*os.File)
	if !ok {
		return fmt.Errorf("fileversion: fallocate: %w", ErrUnsupported)
	}
	if err := syscall.Fallocate(int(fo.Fd()), fallocateKeepSize, off, length); err != nil {
		return os.NewSyscallError("fallocate", err)
	}
	return nil
}

// platformSupported reports whether the storage core runs on this platform.
func platformSupported() bool { return true }

// devInoOf extracts a FileInfo's device and inode identity.
func devInoOf(info os.FileInfo) (devInode, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return devInode{}, false
	}
	return devInode{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}, true
}

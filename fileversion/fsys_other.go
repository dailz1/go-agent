//go:build !linux

package fileversion

import (
	"fmt"
	"os"
)

func (osFS) Fallocate(f file, off, length int64) error {
	return fmt.Errorf("fileversion: fallocate: %w", ErrUnsupported)
}

// platformSupported reports whether the storage core runs on this platform.
// Only Linux is supported; Create and Open refuse everywhere else.
func platformSupported() bool { return false }

// devInoOf is unreachable while platformSupported is false.
func devInoOf(info os.FileInfo) (devInode, bool) {
	return devInode{}, false
}

// changeStamp is unreachable while platformSupported is false: no
// platform outside Linux offers the indicator.
func changeStamp(info os.FileInfo) (int64, bool) {
	return 0, false
}

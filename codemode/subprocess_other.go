//go:build !linux

package codemode

// platformCheck refuses the isolated backend on platforms without
// cgroup v2; the in-process goja backend remains available.
func platformCheck(SubprocessConfig) error { return ErrUnsupported }

func startGuest(SubprocessConfig, uint64, <-chan struct{}, spawnExtras) (guestProcess, error) {
	return nil, ErrUnsupported
}

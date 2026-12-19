package threadlog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

func lock(ctx context.Context, path string, wait bool) (func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fd, err := syscall.Open(
		path,
		syscall.O_RDWR|syscall.O_CREAT|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK,
		0o600,
	)
	if err != nil {
		return nil, fmt.Errorf("open writer lock %q: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	if err := localLockFile(fd); err != nil {
		return nil, errors.Join(fmt.Errorf("check lock %q: %w", path, err), f.Close())
	}
	for {
		err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() error {
				// A concurrent fork can briefly retain an inherited descriptor
				// before exec closes it. Unlock explicitly for timely handover.
				var unlockErr error
				for {
					unlockErr = syscall.Flock(fd, syscall.LOCK_UN)
					if unlockErr != syscall.EINTR {
						break
					}
				}
				return errors.Join(unlockErr, f.Close())
			}, nil
		}
		if err == syscall.EINTR {
			if ctx.Err() == nil {
				continue
			}
			return nil, errors.Join(ctx.Err(), f.Close())
		}
		if err != syscall.EWOULDBLOCK {
			return nil, errors.Join(fmt.Errorf("lock %q: %w: %w", path, ErrUnsupported, err), f.Close())
		}
		if !wait {
			return nil, errors.Join(ErrBusy, f.Close())
		}
		t := time.NewTimer(5 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, errors.Join(ctx.Err(), f.Close())
		case <-t.C:
		}
	}
}

func localLockFile(fd int) error {
	var file syscall.Stat_t
	if err := syscall.Fstat(fd, &file); err != nil {
		return err
	}
	if file.Mode&syscall.S_IFMT != syscall.S_IFREG {
		return ErrUnsupported
	}
	var fs syscall.Statfs_t
	if err := syscall.Fstatfs(fd, &fs); err != nil {
		return err
	}
	switch uint32(fs.Type) {
	// ext, XFS, Btrfs, tmpfs, overlayfs, F2FS, ZFS, ramfs: Linux-local flock.
	case 0xef53, 0x58465342, 0x9123683e, 0x01021994, 0x794c7630, 0xf2f52010, 0x2fc12fc1, 0x858458f6:
		return nil
	default:
		return fmt.Errorf("filesystem type %#x: %w", fs.Type, ErrUnsupported)
	}
}

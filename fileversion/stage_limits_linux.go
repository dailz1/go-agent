//go:build linux && amd64

package fileversion

// This file holds the limits table of the confined stage: one place
// with every number the stage enforces, so the slot, the profile, the
// observer and the extraction cannot disagree about them.
//
// The table is the unified one (R19):
//
//	allocated bytes of the slot   1 GiB     the slot's filesystem
//	logical bytes of the slot     2 GiB     the observer, at run time
//	entries of the stage tree      16384     the slot's inodes
//	one ordinary file              64 MiB    RLIMIT_FSIZE
//	depth of the stage tree        64
//	length of a relative path      4095
//	synthetic root                 32 MiB    stageRootSize
//	temp area                      8 MiB     stageTempSize
//
// The dimensions are independent. The entry count and the file size
// each govern their own dimension; neither stands in for the other,
// and neither stands in for the logical total (R36).

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// The limits of the writable stage.
const (
	// stageAllocatedCap is the size of the whole slot. The
	// filesystem the slot lives on enforces it.
	stageAllocatedCap = 1 << 30

	// stageLogicalCap is the total of the logical lengths of the files
	// in the slot. The observer enforces it while the run lasts.
	stageLogicalCap = 2 << 30

	// stageEntriesCap is the number of entries the stage tree may hold.
	stageEntriesCap = 16384

	// stageFileCap is the size of one ordinary file.
	stageFileCap = 64 << 20

	// stageDepthCap is the depth of the stage tree.
	stageDepthCap = 64

	// stagePathCap is the length in bytes of one relative path.
	stagePathCap = 4095
)

// stageForbiddenGrowthCalls are the calls the payload may not make.
//
// A hard link would give the payload a second name for a file outside
// the tree the plan is computed from. A path truncation, a vectored
// write, a preallocation and the copy and splice calls all grow a
// file without the scalar write and pwrite64 the observer counts, so
// they are growth the cap cannot see. The payload may not raise a
// limit either: the profile refuses every prlimit64 that carries a
// new limit.
var stageForbiddenGrowthCalls = []uint32{
	syscall.SYS_LINK,
	syscall.SYS_LINKAT,
	syscall.SYS_TRUNCATE,
	syscall.SYS_WRITEV,
	syscall.SYS_PWRITEV,
	syscall.SYS_FALLOCATE,
	syscall.SYS_SENDFILE,
	syscall.SYS_SPLICE,
	syscall.SYS_VMSPLICE,
	syscallCopyFileRange,
	syscallIOUringSetup,
}

// stageGrowthCallRefused reports whether the payload may not make the
// call.
func stageGrowthCallRefused(number uint32) bool {
	for _, forbidden := range stageForbiddenGrowthCalls {
		if forbidden == number {
			return true
		}
	}
	return false
}

// applyStageLimits sets the limits the payload runs under.
//
// It runs on the thread that execs the payload, before the exec, so
// the payload starts with the file size limit already in place. The
// hard limit is lowered with it, because an unprivileged process may
// lower a hard limit but never raise it.
func applyStageLimits() error {
	var current syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &current); err != nil {
		return fmt.Errorf("the file size limit cannot be read: %w", err)
	}
	limit := syscall.Rlimit{Cur: uint64(stageFileCap), Max: uint64(stageFileCap)}
	if current.Max < limit.Max {
		limit = current
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
		return fmt.Errorf("the file size limit cannot be set: %w", err)
	}
	return nil
}

// stageAdmitInputFile refuses an input file that is larger than one
// ordinary file may be.
func stageAdmitInputFile(size int64) error {
	if size > stageFileCap {
		return fmt.Errorf("%w: the input file is %d bytes, over the %d byte cap", ErrInvalid, size, int64(stageFileCap))
	}
	return nil
}

// stageAdmitPreImage refuses a materialized pre-image whose logical
// length is already over the cap. A pre-image over the cap is not
// admitted, because no run can bring it back under.
func stageAdmitPreImage(logical int64) error {
	if logical > stageLogicalCap {
		return fmt.Errorf("%w: the pre-image holds %d logical bytes, over the %d byte cap", ErrInvalid, logical, int64(stageLogicalCap))
	}
	return nil
}

// stageTreeUsage measures a stage tree against the entries, depth and
// path limits.
type stageTreeUsage struct {
	// Entries is the number of entries the tree holds.
	Entries int

	// Depth is the depth of the deepest entry.
	Depth int

	// LongestPath is the length in bytes of the longest relative path.
	LongestPath int
}

// stageMeasureTree measures the tree the stage holds.
func stageMeasureTree(root string) (stageTreeUsage, error) {
	usage := stageTreeUsage{}
	base := filepath.Clean(root)
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(base, path)
		if err != nil {
			return err
		}
		if relative == "." {
			return nil
		}
		usage.Entries++
		if entry.IsDir() {
			usage.Depth++
		}
		if len(relative) > usage.LongestPath {
			usage.LongestPath = len(relative)
		}
		return nil
	})
	if err != nil {
		return stageTreeUsage{}, err
	}
	return usage, nil
}

// stageAdmitTree refuses a stage tree that is over one of the limits.
func stageAdmitTree(usage stageTreeUsage) error {
	if usage.Entries > stageEntriesCap {
		return fmt.Errorf("%w: the stage holds %d entries, over the %d cap", ErrInvalid, usage.Entries, stageEntriesCap)
	}
	if usage.Depth > stageDepthCap {
		return fmt.Errorf("%w: the stage is %d levels deep, over the %d cap", ErrInvalid, usage.Depth, stageDepthCap)
	}
	if usage.LongestPath > stagePathCap {
		return fmt.Errorf("%w: a path in the stage is %d bytes, over the %d byte cap", ErrInvalid, usage.LongestPath, stagePathCap)
	}
	return nil
}

// stageRegularFile reports whether the entry is an ordinary file. The
// stage admits no device, no fifo and no socket.
func stageRegularFile(entry fs.DirEntry) bool {
	return entry.Type().IsRegular()
}

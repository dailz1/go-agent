//go:build linux && amd64

package fileversion

// This file holds the measurement of the pre-image.
//
// The measurement walks the committed tree before the first byte is
// written, so the bounds of the copy are known before it is made: the
// logical bytes, the entries, the depth and the path bytes.

import (
	"fmt"
)

// stageTreePlan is what the pre-image holds, measured before anything is
// written.
type stageTreePlan struct {
	// entries is the number of entries the pre-image holds.
	entries int

	// logical is the total of the logical lengths of its files.
	logical int64

	// pathBytes is the total of the lengths of its relative paths.
	pathBytes int

	// depth is the depth of its deepest entry.
	depth int
}

// measureStageTree measures the tree of the pre-image.
//
// The measurement is a walk over the committed tree, so the bounds are
// known before the first file is created.
func measureStageTree(read treeReader, root Hash, links map[string]stageLink) (stageTreePlan, error) {
	plan := stageTreePlan{}
	var walk func(hash Hash, prefix string, depth int) error
	walk = func(hash Hash, prefix string, depth int) error {
		entries, err := read.load(hash)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name
			if prefix != "" {
				name = prefix + "/" + entry.Name
			}
			plan.entries++
			plan.pathBytes += len(name)
			if len(name) > stagePathCap {
				return fmt.Errorf("%w: the path %q is %d bytes, over the %d byte cap",
					ErrInvalid, name, len(name), stagePathCap)
			}
			if entry.Dir {
				if depth+1 > plan.depth {
					plan.depth = depth + 1
				}
				if depth+1 > stageDepthCap {
					return fmt.Errorf("%w: the pre-image is %d levels deep, over the %d cap",
						ErrInvalid, depth+1, stageDepthCap)
				}
				if err := walk(entry.Hash, name, depth+1); err != nil {
					return err
				}
				continue
			}
			plan.logical += int64(entry.Size)
			if int64(entry.Size) > stageFileCap {
				return fmt.Errorf("%w: the file %q is %d bytes, over the %d byte cap",
					ErrInvalid, name, entry.Size, int64(stageFileCap))
			}
		}
		return nil
	}
	if err := walk(root, "", 0); err != nil {
		return stageTreePlan{}, err
	}
	for path := range links {
		plan.entries++
		plan.pathBytes += len(path)
	}
	return plan, nil
}

// admitStagePlan refuses a pre-image that is over the bounds of the
// stage. A pre-image over the bounds is not admitted: no run can bring it
// back under.
func admitStagePlan(plan stageTreePlan) error {
	if err := stageAdmitPreImage(plan.logical); err != nil {
		return err
	}
	if plan.entries > stageEntriesCap {
		return fmt.Errorf("%w: the pre-image holds %d entries, over the %d cap",
			ErrInvalid, plan.entries, stageEntriesCap)
	}
	if plan.depth > stageDepthCap {
		return fmt.Errorf("%w: the pre-image is %d levels deep, over the %d cap",
			ErrInvalid, plan.depth, stageDepthCap)
	}
	if plan.pathBytes > stagePathBytesCap {
		return fmt.Errorf("%w: the paths of the pre-image hold %d bytes, over the %d byte cap",
			ErrInvalid, plan.pathBytes, stagePathBytesCap)
	}
	return nil
}

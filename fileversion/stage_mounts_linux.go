//go:build linux && amd64

package fileversion

import (
	"fmt"
	"os"
	"strings"
)

// The sizes of the two filesystems the synthetic root is built from.
const (
	stageRootSize    = "size=32m,nr_inodes=2048,mode=0755"
	stageTempSize    = "size=8m,nr_inodes=128,mode=0700"
	stageRootPoint   = "/"
	stageTempPoint   = "/tmp"
	stageOldRootPath = "/.old"
)

// buildStageRoot builds the synthetic root in a fixed order. Every step
// is checked, and the order never changes: the root is made private
// first, the filesystems are mounted next, the copy is bound last, and
// the old root is detached before the payload is started.

// verifyStageMountpoint checks the mountpoint the launcher prepared. It
// must be an empty directory that only the launching identity may use.

// stagePrepareDirectories creates the directories the synthetic root
// needs: the ancestors of the workspace path, the temp directory and
// the place the old root is moved to.

// stageBindCopy binds the private copy of the workspace onto the
// workspace path inside the synthetic root. The bind is not recursive,
// the flags are tightened right after it, and a copy that carries a
// mount of its own is refused.

// stageRejectSubmounts refuses a copy that carries a mount of its own.
// Such a mount would reach into the host tree from inside the stage.

// stagePivotRoot makes the synthetic root the root of the namespace and
// detaches the host tree from it.

// stageMount is one line of a mount table.
type stageMount struct {
	Device  string
	Root    string
	Point   string
	Options map[string]bool
	Shared  bool
	Master  bool
	FSType  string
	Source  string
}

// verifyStageMounts checks the mount table of a running wrapper from
// the trusted side.
func verifyStageMounts(pid int, req stageRequest) error {
	table, err := processMounts(pid)
	if err != nil {
		return err
	}
	return verifyStageMountTable(table, req.Workspace, req.SlotTree, req.ReadOnly)
}

// VerifyStageMountTableText checks a mount table in the kernel's own
// format against the shape a confined stage must have: the synthetic
// root, the copy of the workspace and the temp directory, and nothing
// else. The sources must be the ones the launcher asked for, no mount
// may be shared, and the flags must be the tightened ones.
func VerifyStageMountTableText(table, workspace, slotTree string, readOnly bool) error {
	mounts, err := parseMountInfo(table)
	if err != nil {
		return err
	}
	return verifyStageMountTable(mounts, workspace, slotTree, readOnly)
}

// verifyStageMountTable checks a parsed mount table.
func verifyStageMountTable(table []stageMount, workspace, slotTree string, readOnly bool) error {
	expected := []string{stageRootPoint, workspace, stageTempPoint}
	if len(table) != len(expected) {
		return stageRefusal("the stage holds %d mounts, want %d", len(table), len(expected))
	}
	byPoint := map[string]stageMount{}
	for _, mount := range table {
		if mount.Shared || mount.Master {
			return stageRefusal("the mount %s is still shared", mount.Point)
		}
		byPoint[mount.Point] = mount
	}
	for _, point := range expected {
		if _, ok := byPoint[point]; !ok {
			return stageRefusal("the stage has no mount at %s", point)
		}
	}
	root := byPoint[stageRootPoint]
	if root.FSType != "tmpfs" {
		return stageRefusal("the root is a %s, want a tmpfs", root.FSType)
	}
	if err := stageRequireFlags(root, "the root", "ro", "nosuid", "nodev"); err != nil {
		return err
	}
	temporary := byPoint[stageTempPoint]
	if temporary.FSType != "tmpfs" {
		return stageRefusal("the temp directory is a %s, want a tmpfs", temporary.FSType)
	}
	if err := stageRequireFlags(temporary, "the temp directory", "nosuid", "nodev", "noexec"); err != nil {
		return err
	}
	if temporary.Options["ro"] {
		return stageRefusal("the temp directory is read-only")
	}
	copyMount := byPoint[workspace]
	if err := stageRequireFlags(copyMount, "the copy", "nosuid", "nodev", "noexec"); err != nil {
		return err
	}
	if readOnly != copyMount.Options["ro"] {
		return stageRefusal("the copy is read-only=%v, want %v", copyMount.Options["ro"], readOnly)
	}
	return stageVerifyCopySource(copyMount, slotTree)
}

// stageRequireFlags checks that a mount carries every named flag.
func stageRequireFlags(mount stageMount, name string, flags ...string) error {
	for _, flag := range flags {
		if !mount.Options[flag] {
			return stageRefusal("%s is not %s", name, flag)
		}
	}
	return nil
}

// stageRefusal reports that the stage does not have the shape the
// contract demands.
func stageRefusal(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrConfinementUnavailable, fmt.Sprintf(format, args...))
}

// stageVerifyCopySource checks that the copy is bound from the tree the
// launcher named.
func stageVerifyCopySource(bound stageMount, slotTree string) error {
	host, err := hostMountFor(slotTree)
	if err != nil {
		return err
	}
	if bound.FSType != host.FSType || bound.Source != host.Source || bound.Device != host.Device {
		return stageRefusal("the copy is bound from %s %s, want %s %s",
			bound.FSType, bound.Source, host.FSType, host.Source)
	}
	relative := strings.TrimPrefix(slotTree, host.Point)
	if host.Root != "/" {
		relative = host.Root + relative
	}
	if bound.Root != relative {
		return stageRefusal("the copy is bound from %s, want %s", bound.Root, relative)
	}
	return nil
}

// hostMounts reads the mount table of this process.
func hostMounts() ([]stageMount, error) {
	text, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, fmt.Errorf("mount table: %w", err)
	}
	return parseMountInfo(string(text))
}

// processMounts reads the mount table of another process.
func processMounts(pid int) ([]stageMount, error) {
	text, err := os.ReadFile(fmt.Sprintf("/proc/%d/mountinfo", pid))
	if err != nil {
		return nil, fmt.Errorf("mount table of %d: %w", pid, err)
	}
	return parseMountInfo(string(text))
}

// hostMountFor returns the mount the path lives on.
func hostMountFor(path string) (stageMount, error) {
	mounts, err := hostMounts()
	if err != nil {
		return stageMount{}, err
	}
	best := stageMount{}
	length := -1
	for _, mount := range mounts {
		if mount.Point == "/" || path == mount.Point || strings.HasPrefix(path, mount.Point+"/") {
			if len(mount.Point) > length {
				best, length = mount, len(mount.Point)
			}
		}
	}
	if length < 0 {
		return stageMount{}, fmt.Errorf("%w: no mount holds %s", ErrInvalid, path)
	}
	return best, nil
}

// parseMountInfo reads the kernel's mount table format.
func parseMountInfo(text string) ([]stageMount, error) {
	var mounts []stageMount
	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 10 {
			return nil, fmt.Errorf("%w: the mount table line is malformed", ErrInvalid)
		}
		mount := stageMount{
			Device:  fields[2],
			Root:    fields[3],
			Point:   fields[4],
			Options: parseMountOptions(fields[5]),
		}
		index := 6
		for index < len(fields) && fields[index] != "-" {
			if strings.HasPrefix(fields[index], "shared:") {
				mount.Shared = true
			}
			if strings.HasPrefix(fields[index], "master:") {
				mount.Master = true
			}
			index++
		}
		if index+2 >= len(fields) {
			return nil, fmt.Errorf("%w: the mount table line has no filesystem", ErrInvalid)
		}
		mount.FSType = fields[index+1]
		mount.Source = fields[index+2]
		mounts = append(mounts, mount)
	}
	return mounts, nil
}

// parseMountOptions reads the option list of a mount.
func parseMountOptions(field string) map[string]bool {
	options := map[string]bool{}
	for _, option := range strings.Split(field, ",") {
		if option != "" {
			options[option] = true
		}
	}
	return options
}

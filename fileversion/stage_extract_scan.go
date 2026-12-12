//go:build linux && amd64

package fileversion

// This file holds the enumeration of the stage tree.
//
// The traversal runs on the host side with pinned directory descriptors:
// every name is resolved beneath the directory that holds it, no symbolic
// link is followed, no magic link is followed and no mount is crossed.
// Every entry is inspected through a descriptor of its own, so a fifo or
// a device is never opened to find out what it holds.

import (
	"fmt"
	"io"
	"os"
	"slices"
	"syscall"
)

// scanStageTree enumerates the stage tree.
//
// The traversal never follows a symbolic link and never crosses a mount:
// every name is opened beneath the directory that holds it, under the
// resolution rules of the kernel.
func scanStageTree(root string) (map[string]stageEntry, error) {
	directory, err := openStageDirectory(root)
	if err != nil {
		return nil, err
	}
	defer directory.Close()
	entries := map[string]stageEntry{}
	if err := walkStageDirectory(directory, "", entries, 0); err != nil {
		return nil, err
	}
	return entries, nil
}

// openStageDirectory opens the root of the stage as a descriptor.
func openStageDirectory(root string) (*os.File, error) {
	descriptor, err := stageOpenRelative(atFDCWD, root, openDirectory|openCloexec|openNoFollow,
		resolveNoSymlinks|resolveNoMagicLinks)
	if err != nil {
		return nil, fmt.Errorf("the stage tree %s cannot be opened: %w", root, err)
	}
	return os.NewFile(uintptr(descriptor), root), nil
}

// stageOpenRelative opens one name relative to a pinned directory.
//
// The kernel's openat2 is used when it offers the resolution rules. A
// kernel that refuses it is served by openat with the same rules: the
// name is resolved beneath the directory that holds it, the final
// component is never followed, and the filesystem of the entry is
// compared with the filesystem of the stage, so no mount is crossed.
func stageOpenRelative(dirfd int, name string, flags, resolve uint64) (int, error) {
	descriptor, err := sysOpenat2(dirfd, name, &openHow{Flags: flags, Resolve: resolve})
	if err == nil {
		return descriptor, nil
	}
	if !stageOpenat2Refused(err) {
		return -1, err
	}
	return syscall.Openat(dirfd, name, int(flags|syscall.O_NOFOLLOW), 0)
}

// stageOpenat2Refused reports whether the kernel refused the call of
// openat2 itself, so the traversal may use the plain openat.
func stageOpenat2Refused(err error) bool {
	errno, ok := err.(syscall.Errno)
	if !ok {
		return false
	}
	switch errno {
	case syscall.EINVAL, syscall.ENOSYS, syscall.EPERM, syscall.EOPNOTSUPP:
		return true
	}
	return false
}

// stageSameFilesystem reports whether an entry lives on the filesystem of
// the stage. An entry on another filesystem is a mount, and a mount is
// never crossed.
func stageSameFilesystem(info syscall.Stat_t, device uint64) bool {
	return uint64(info.Dev) == device
}

// walkStageDirectory reads one directory of the stage and the directories
// below it.
func walkStageDirectory(directory *os.File, prefix string, entries map[string]stageEntry, depth int) error {
	if depth > stageDepthCap {
		return fmt.Errorf("%w: the stage is %d levels deep, over the %d cap", ErrInvalid, depth, stageDepthCap)
	}
	names, err := directory.Readdirnames(-1)
	if err != nil {
		return fmt.Errorf("the stage directory %q cannot be read: %w", prefix, err)
	}
	slices.Sort(names)
	for _, name := range names {
		if name == "." || name == ".." {
			continue
		}
		relative := name
		if prefix != "" {
			relative = prefix + "/" + name
		}
		entry, err := readStageEntry(directory, name, relative)
		if err != nil {
			return err
		}
		entries[relative] = entry
		if !entry.Dir {
			continue
		}
		child, err := openStageChild(directory, name)
		if err != nil {
			return err
		}
		err = walkStageDirectory(child, relative, entries, depth+1)
		child.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// readStageEntry inspects one entry of the stage.
//
// The entry is opened through a descriptor of its own, so its kind is
// known before anything is read from it. A fifo and a device are never
// opened, and a symbolic link is never followed.
func readStageEntry(directory *os.File, name, relative string) (stageEntry, error) {
	descriptor, err := stageOpenRelative(int(directory.Fd()), name, openPath|openCloexec|openNoFollow,
		resolveBeneath|resolveNoMagicLinks|resolveNoXDev)
	if err != nil {
		return stageEntry{}, fmt.Errorf("the stage entry %q cannot be inspected: %w", relative, err)
	}
	defer syscall.Close(descriptor)
	var stat syscall.Stat_t
	if err := syscall.Fstat(descriptor, &stat); err != nil {
		return stageEntry{}, fmt.Errorf("the stage entry %q cannot be examined: %w", relative, err)
	}
	switch stat.Mode & syscall.S_IFMT {
	case syscall.S_IFLNK:
		return stageEntry{}, fmt.Errorf(
			"%w: the stage holds a symbolic link at %q; a changed link is not published in this profile",
			ErrUnsupportedPathType, relative)
	case syscall.S_IFDIR:
		return stageEntry{Path: relative, Dir: true, Mode: uint32(stat.Mode & 0o777)}, nil
	case syscall.S_IFREG:
		if stat.Nlink > 1 {
			return stageEntry{}, fmt.Errorf(
				"%w: the stage entry %q has %d links; the stage holds one name per file",
				ErrInvalid, relative, stat.Nlink)
		}
		hash, size, err := hashStageFile(directory, name, relative)
		if err != nil {
			return stageEntry{}, err
		}
		return stageEntry{
			Path: relative,
			Mode: uint32(stat.Mode & 0o777),
			Size: size,
			Hash: hash,
		}, nil
	default:
		return stageEntry{}, fmt.Errorf(
			"%w: the stage holds a special entry at %q; a special entry is never opened",
			ErrUnsupportedPathType, relative)
	}
}

// hashStageFile reads one file of the stage and returns its content hash.
//
// The file is read through a descriptor of its own and read to its end,
// so the hash is the hash of the bytes the stage really holds.
func hashStageFile(directory *os.File, name, relative string) (Hash, int64, error) {
	descriptor, err := stageOpenRelative(int(directory.Fd()), name, openCloexec|openNoFollow,
		resolveBeneath|resolveNoSymlinks|resolveNoMagicLinks|resolveNoXDev)
	if err != nil {
		return Hash{}, 0, fmt.Errorf("the stage file %q cannot be opened: %w", relative, err)
	}
	file := os.NewFile(uintptr(descriptor), relative)
	defer file.Close()
	digest := newObjectDigest(blobKind)
	size, err := io.CopyBuffer(digest, io.LimitReader(file, stageLogicalCap+1), make([]byte, 64*1024))
	if err != nil {
		return Hash{}, 0, fmt.Errorf("the stage file %q cannot be read: %w", relative, err)
	}
	if size > stageLogicalCap {
		return Hash{}, 0, fmt.Errorf("%w: the stage file %q is over the %d byte cap",
			ErrInvalid, relative, int64(stageLogicalCap))
	}
	var hash Hash
	digest.Sum(hash[:0])
	return hash, size, nil
}

// openStageChild opens one directory of the stage for reading.
func openStageChild(directory *os.File, name string) (*os.File, error) {
	descriptor, err := stageOpenRelative(int(directory.Fd()), name, openDirectory|openCloexec,
		resolveBeneath|resolveNoSymlinks|resolveNoMagicLinks|resolveNoXDev)
	if err != nil {
		return nil, fmt.Errorf("the stage directory %q cannot be opened: %w", name, err)
	}
	return os.NewFile(uintptr(descriptor), name), nil
}

// readStageFile reads one file of the stage.
//
// Every component of the path is opened beneath the directory that holds
// it, so a name that leaves the stage cannot be reached and a symbolic
// link in the path is not followed.
func readStageFile(root, relative string) ([]byte, error) {
	file, err := openStageFile(root, relative)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, stageLogicalCap+1))
	if err != nil {
		return nil, fmt.Errorf("the stage file %q cannot be read: %w", relative, err)
	}
	if int64(len(data)) > stageLogicalCap {
		return nil, fmt.Errorf("%w: the stage file %q is over the %d byte cap",
			ErrInvalid, relative, int64(stageLogicalCap))
	}
	return data, nil
}

// openStageFile opens one file of the stage through pinned descriptors.
func openStageFile(root, relative string) (*os.File, error) {
	current, err := openStageDirectory(root)
	if err != nil {
		return nil, err
	}
	parts := splitStagePath(relative)
	for index, part := range parts {
		if index == len(parts)-1 {
			descriptor, err := stageOpenRelative(int(current.Fd()), part, openCloexec|openNoFollow,
				resolveBeneath|resolveNoSymlinks|resolveNoMagicLinks|resolveNoXDev)
			current.Close()
			if err != nil {
				return nil, fmt.Errorf("the stage file %q cannot be opened: %w", relative, err)
			}
			return os.NewFile(uintptr(descriptor), relative), nil
		}
		child, err := openStageChild(current, part)
		current.Close()
		if err != nil {
			return nil, err
		}
		current = child
	}
	return nil, fmt.Errorf("%w: the stage file %q has no name", ErrInvalid, relative)
}

// splitStagePath splits a relative path into its components.
func splitStagePath(path string) []string {
	parts := []string{}
	current := ""
	for _, character := range path {
		if character == '/' {
			if current != "" {
				parts = append(parts, current)
				current = ""
			}
			continue
		}
		current += string(character)
	}
	if current != "" {
		parts = append(parts, current)
	}
	return parts
}

// joinStagePath joins the components of a relative path.
func joinStagePath(parts []string) string {
	joined := ""
	for _, part := range parts {
		if joined == "" {
			joined = part
			continue
		}
		joined += "/" + part
	}
	return joined
}

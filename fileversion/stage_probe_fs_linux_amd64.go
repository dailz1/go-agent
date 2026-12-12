//go:build linux && amd64

package fileversion

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// heldGroups returns the groups the process holds: its supplementary
// groups and its effective group.
func heldGroups() map[uint32]bool {
	groups := map[uint32]bool{uint32(os.Getgid()): true}
	supplementary, err := os.Getgroups()
	if err != nil {
		return groups
	}
	for _, gid := range supplementary {
		groups[uint32(gid)] = true
	}
	return groups
}

// fileOwner returns the owner of a file.
func fileOwner(info os.FileInfo) (uid, gid uint32, ok bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return stat.Uid, stat.Gid, true
}

// errnoOf returns the errno an error carries, 0 when it carries none.
func errnoOf(err error) int {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return int(errno)
	}
	return 0
}

// withinRoot reports whether a path is the root or lies inside it.
func withinRoot(path, root string) bool {
	if root == "" {
		return false
	}
	cleanRoot := filepath.Clean(root)
	cleanPath := filepath.Clean(path)
	if cleanPath == cleanRoot {
		return true
	}
	return strings.HasPrefix(cleanPath, cleanRoot+string(filepath.Separator))
}

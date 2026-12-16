package fileversion

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
)

// The file list of a program export: the normalized relative regular
// files the program wrote, the content ID of their bytes and the root of
// the tree they form.

// ProgramFile is one normalized relative regular file of a program's file
// list.
type ProgramFile struct {
	// Path is the normalized relative path of the file.
	Path string

	// Size is the length of the file in bytes.
	Size uint64

	// Mode is the permission bits of the file.
	Mode uint32

	// ContentID is the content ID of the bytes of the file.
	ContentID string
}

// ProgramFiles is the file list of one program export: the normalized
// relative regular files it holds and the root of the tree they form.
type ProgramFiles struct {
	// Files are the normalized relative regular files, in path order.
	Files []ProgramFile

	// Tree is the root of the tree the files form. It is the expected
	// hash of the export.
	Tree string
}

// ContentID returns the content ID of the bytes of one file.
//
// The content ID is the digest the storage core stores a blob under. The
// program lane needs it because a program's file list names the content
// ID of every file it exports, and the host compares that list with the
// bytes it reads back.
func ContentID(data []byte) string {
	digest := sha256.New()
	digest.Write([]byte{blobKind})
	digest.Write(data)
	return hex.EncodeToString(digest.Sum(nil))
}

// ProgramFileTree returns the root of the tree a program's file list
// forms.
//
// The list holds the normalized relative regular files of one export:
// every file names its length, its permission bits and the content ID of
// its bytes. The result is the root of the tree, and it is the expected
// hash of the export. The intermediate directory trees are computed here
// and not published: publishing them belongs to the save that stores the
// tree.
func ProgramFileTree(files []ProgramFile) (string, error) {
	objects, err := programTreeObjects(files)
	if err != nil {
		return "", err
	}
	return objects[0].Hash.String(), nil
}

// programTreeObject is one tree object of a program export.
//
// The root of the export is the first object; the others are the
// subtrees it refers to. A published tree needs all of them.
type programTreeObject struct {
	// Hash is the name of the object.
	Hash Hash

	// Raw is the bytes of the object.
	Raw []byte
}

// programTreeObjects builds the tree of a file list and returns every
// object of it, the root first.
//
// The tree is the tree the storage core builds for a node: the entries
// are ordered by name, a directory is compared as if its name ended with
// a slash, and a directory holds the root of its own subtree.
func programTreeObjects(files []ProgramFile) ([]programTreeObject, error) {
	type directory struct {
		files    map[string]Entry
		children map[string]*directory
	}
	root := &directory{files: map[string]Entry{}, children: map[string]*directory{}}
	for _, file := range files {
		parts, err := treePath(file.Path)
		if err != nil {
			return nil, err
		}
		if len(parts) == 0 {
			return nil, fmt.Errorf("the program file %q names no path: %w", file.Path, ErrInvalid)
		}
		content, err := parseContentID(file.ContentID)
		if err != nil {
			return nil, err
		}
		current := root
		for _, name := range parts[:len(parts)-1] {
			next, ok := current.children[name]
			if !ok {
				next = &directory{files: map[string]Entry{}, children: map[string]*directory{}}
				current.children[name] = next
			}
			current = next
		}
		name := parts[len(parts)-1]
		if _, ok := current.files[name]; ok {
			return nil, fmt.Errorf("the program file %q is listed twice: %w", file.Path, ErrInvalid)
		}
		current.files[name] = Entry{Hash: content, Size: file.Size, Mode: file.Mode}
	}
	var build func(*directory) (programTreeObject, []programTreeObject, error)
	build = func(dir *directory) (programTreeObject, []programTreeObject, error) {
		entries := make([]treeEntry, 0, len(dir.files)+len(dir.children))
		for name, entry := range dir.files {
			entries = append(entries, treeEntry{Name: name, Entry: entry})
		}
		var nested []programTreeObject
		for name, child := range dir.children {
			sub, children, err := build(child)
			if err != nil {
				return programTreeObject{}, nil, err
			}
			nested = append(nested, children...)
			entries = append(entries, treeEntry{Name: name, Dir: true, Entry: Entry{Hash: sub.Hash}})
		}
		slices.SortFunc(entries, compareTreeEntries)
		if err := checkTreeEntries(entries); err != nil {
			return programTreeObject{}, nil, err
		}
		raw, err := encodeOrderedTree(entries)
		if err != nil {
			return programTreeObject{}, nil, err
		}
		return programTreeObject{Hash: hashTree(raw), Raw: raw}, nested, nil
	}
	object, nested, err := build(root)
	if err != nil {
		return nil, err
	}
	return append([]programTreeObject{object}, nested...), nil
}

// sortProgramFiles orders a file list by path.
func sortProgramFiles(files []ProgramFile) {
	slices.SortFunc(files, func(a, b ProgramFile) int {
		return strings.Compare(a.Path, b.Path)
	})
}

// parseContentID reads a content ID back into the digest it names.
func parseContentID(id string) (Hash, error) {
	var out Hash
	raw, err := hex.DecodeString(id)
	if err != nil || len(raw) != len(out) {
		return Hash{}, fmt.Errorf("the content ID %q is not a digest: %w", id, ErrInvalid)
	}
	copy(out[:], raw)
	return out, nil
}

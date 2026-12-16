package fileversion

import (
	"fmt"
	"slices"
)

// edit interprets nil as removal. A file cannot replace a directory or
// vice versa without first removing the conflicting file(s).
func (read treeReader) edit(root Hash, path string, entry *Entry) (Hash, treeObjects, error) {
	parts, err := treePath(path)
	if err != nil {
		return Hash{}, nil, err
	}
	objects := make(treeObjects)
	var rewrite func(Hash, int) (Hash, error)
	rewrite = func(old Hash, depth int) (Hash, error) {
		dir, err := read.load(old)
		if err != nil {
			return Hash{}, err
		}
		name := parts[depth]
		isDir := depth < len(parts)-1
		at, found := searchTree(dir, name, isDir)
		if !found {
			if entry == nil {
				return old, nil
			}
			if _, conflict := searchTree(dir, name, !isDir); conflict {
				return Hash{}, fmt.Errorf("tree path %q conflicts at %q: %w", path, name, ErrInvalid)
			}
		}
		next := treeEntry{Name: name, Dir: isDir}
		drop := entry == nil
		if isDir {
			child := emptyTreeHash
			if found {
				child = dir[at].Hash
			}
			next.Hash, err = rewrite(child, depth+1)
			if err != nil {
				return Hash{}, err
			}
			if next.Hash == child {
				return old, nil
			}
			drop = next.Hash == emptyTreeHash
		} else if entry != nil {
			next.Entry = *entry
			if found && dir[at] == next {
				return old, nil
			}
		}
		switch {
		case drop:
			dir = slices.Delete(slices.Clone(dir), at, at+1)
		case found:
			dir = slices.Clone(dir)
			dir[at] = next
		default:
			dir = slices.Insert(slices.Clone(dir), at, next)
		}
		if len(dir) == 0 && depth != 0 {
			return emptyTreeHash, nil
		}
		raw, err := encodeOrderedTree(dir)
		if err != nil {
			return Hash{}, err
		}
		h := hashTree(raw)
		objects[h] = raw
		return h, nil
	}
	next, err := rewrite(root, 0)
	if err != nil {
		return Hash{}, nil, err
	}
	return next, objects, nil
}

func (read treeReader) walk(root Hash, visit func(string, Entry) error) error {
	return read.walkDir(root, "", visit)
}

func (read treeReader) walkDir(root Hash, prefix string, visit func(string, Entry) error) error {
	dir, err := read.load(root)
	if err != nil {
		return err
	}
	for _, e := range dir {
		path := prefix + e.Name
		if e.Dir {
			err = read.walkDir(e.Hash, path+"/", visit)
		} else {
			err = visit(path, e.Entry)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// diff merges the two ordered directories at each level, borrowing walk
// for subtrees present on only one side.
func (read treeReader) diff(before, after Hash) ([]string, error) {
	var paths []string
	collect := func(path string, _ Entry) error {
		paths = append(paths, path)
		return nil
	}
	var merge func(Hash, Hash, string) error
	merge = func(a, b Hash, prefix string) error {
		if a == b {
			return nil
		}
		left, err := read.load(a)
		if err != nil {
			return err
		}
		right, err := read.load(b)
		if err != nil {
			return err
		}
		for len(left) > 0 || len(right) > 0 {
			var e treeEntry
			switch {
			case len(right) == 0 || len(left) > 0 && compareTreeEntries(left[0], right[0]) < 0:
				e, left = left[0], left[1:]
			case len(left) == 0 || compareTreeEntries(left[0], right[0]) > 0:
				e, right = right[0], right[1:]
			default:
				x, y := left[0], right[0]
				left, right = left[1:], right[1:]
				if x.Dir {
					if err := merge(x.Hash, y.Hash, prefix+x.Name+"/"); err != nil {
						return err
					}
				} else if x.Entry != y.Entry {
					paths = append(paths, prefix+x.Name)
				}
				continue
			}
			if e.Dir {
				if err := read.walkDir(e.Hash, prefix+e.Name+"/", collect); err != nil {
					return err
				}
			} else {
				paths = append(paths, prefix+e.Name)
			}
		}
		return nil
	}
	if err := merge(before, after, ""); err != nil {
		return nil, err
	}
	return paths, nil
}

// newTreeFromMap constructs each directory once from a flat file snapshot.
func newTreeFromMap(files map[string]Entry) (Hash, treeObjects, error) {
	type draft struct {
		files []treeEntry
		dirs  map[string]*draft
	}
	var root draft
	for path, e := range files {
		parts, err := treePath(path)
		if err != nil {
			return Hash{}, nil, err
		}
		d := &root
		for _, name := range parts[:len(parts)-1] {
			if d.dirs == nil {
				d.dirs = make(map[string]*draft)
			}
			if d.dirs[name] == nil {
				d.dirs[name] = &draft{}
			}
			d = d.dirs[name]
		}
		d.files = append(d.files, treeEntry{Name: parts[len(parts)-1], Entry: e})
	}
	objects := make(treeObjects)
	var encode func(*draft) (Hash, error)
	encode = func(d *draft) (Hash, error) {
		for name, child := range d.dirs {
			h, err := encode(child)
			if err != nil {
				return Hash{}, err
			}
			d.files = append(d.files, treeEntry{Name: name, Dir: true, Entry: Entry{Hash: h}})
		}
		raw, err := encodeTree(d.files)
		if err != nil {
			return Hash{}, err
		}
		h := hashTree(raw)
		objects[h] = raw
		return h, nil
	}
	h, err := encode(&root)
	if err != nil {
		return Hash{}, nil, err
	}
	return h, objects, nil
}

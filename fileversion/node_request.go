package fileversion

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// nodeAskBytes renders the caller's intent as the canonical ask bytes.
// The bytes are the comparison basis of a retry, so they carry the parent,
// the line, every change with its mode, the named flag, the description and
// the optional origin.
func nodeAskBytes(r NodeRequest) ([]byte, error) {
	author, err := descAuthor(r.Desc.By)
	if err != nil {
		return nil, err
	}
	changes := make([]nodeChangeAsk, 0, len(r.Changes))
	for _, change := range r.Changes {
		entry := nodeChangeAsk{Path: change.Path, Delete: change.Delete, Mode: change.Mode}
		if !change.Delete {
			hash := change.Hash.String()
			entry.Hash = &hash
		}
		changes = append(changes, entry)
	}
	// The same paths in a different order are the same intent, so the ask
	// bytes do not depend on the order the caller listed the changes in.
	// Phase one applies the changes in the order it was given them, so a
	// replay is answered by the receipt lookup before phase one runs.
	slices.SortFunc(changes, func(a, b nodeChangeAsk) int {
		return strings.Compare(a.Path, b.Path)
	})
	ask := nodeAsk{
		Changes: changes,
		Named:   r.Named,
		Desc:    describeText{By: author, Text: r.Desc.Text},
	}
	if r.Parent != 0 {
		parent := r.Parent
		ask.Parent = &parent
	}
	switch {
	case r.NewLine != "":
		line, err := json.Marshal(r.NewLine)
		if err != nil {
			return nil, err
		}
		ask.Line = line
	case r.Line != 0:
		ask.Line = []byte(strconv.FormatUint(uint64(r.Line), 10))
	}
	if r.Origin.From != 0 || len(r.Origin.Paths) != 0 {
		ask.Origin = &originAsk{From: r.Origin.From, Paths: r.Origin.Paths}
	}
	return encodeCanonical(ask)
}

// descAuthor names a description author.
func descAuthor(by DescBy) (string, error) {
	switch by {
	case ByUser:
		return "user", nil
	case ByAuto:
		return "auto", nil
	}
	return "", fmt.Errorf("fileversion: invalid description author %d: %w", by, ErrInvalid)
}

// recheckPreconditions re-reads the state the request depends on: the head
// of the line it advances, the name of the line it opens and the parent it
// builds on.
func (s *Store) recheckPreconditions(r NodeRequest) error {
	if r.Line != 0 {
		line, ok := s.idx.lines[r.Line]
		if !ok {
			return fmt.Errorf("fileversion: line %v: %w", r.Line, ErrNotFound)
		}
		if line.Head != r.Parent {
			return fmt.Errorf("fileversion: line %v head is %v, not %v: %w", r.Line, line.Head, r.Parent, ErrLineAdvanced)
		}
	}
	if r.NewLine != "" {
		if owner := s.idx.names[r.NewLine]; owner != 0 {
			return fmt.Errorf("fileversion: line name %q belongs to line %v: %w", r.NewLine, owner, ErrLineNameTaken)
		}
	}
	if r.Parent != 0 {
		parent := s.idx.nodes[r.Parent]
		if parent == nil || parent.deleted {
			return fmt.Errorf("fileversion: parent %v: %w", r.Parent, ErrNotFound)
		}
	}
	return nil
}

// validateNodeRequest rechecks the request against the current projection.
// It runs under the project lock, after the receipt comparison, so a retry
// of a committed operation is answered before any state question.
func (s *Store) validateNodeRequest(r NodeRequest) error {
	if err := s.recheckPreconditions(r); err != nil {
		return err
	}
	// The rest of the request shape.
	if r.NewLine != "" && r.Line != 0 {
		return fmt.Errorf("fileversion: new line %q with line %v: %w", r.NewLine, r.Line, ErrInvalid)
	}
	if r.NewLine == "" && r.Line == 0 {
		return fmt.Errorf("fileversion: request names no line: %w", ErrInvalid)
	}
	if r.NewLine != "" && !validLineName(r.NewLine) {
		return fmt.Errorf("fileversion: invalid line name %q: %w", r.NewLine, ErrInvalid)
	}
	if r.Parent == 0 && len(s.idx.nodes) != 0 {
		return fmt.Errorf("fileversion: parent 0 with %d nodes: %w", len(s.idx.nodes), ErrInvalid)
	}
	if err := validateChanges(r.Changes); err != nil {
		return err
	}
	if utf8.RuneCountInString(r.Desc.Text) > 256 {
		return fmt.Errorf("fileversion: description of %d code points: %w", utf8.RuneCountInString(r.Desc.Text), ErrDescriptionTooLong)
	}
	if r.Origin.From == 0 && len(r.Origin.Paths) != 0 {
		return fmt.Errorf("fileversion: origin paths without a source node: %w", ErrInvalid)
	}
	if r.Origin.From != 0 {
		source := s.idx.nodes[r.Origin.From]
		if source == nil || source.deleted {
			return fmt.Errorf("fileversion: origin source %v: %w", r.Origin.From, ErrNotFound)
		}
	}
	return nil
}

// validateChangePaths checks the path of every change. The paths are checked
// before the ask is encoded, so a path that is not valid UTF-8 reports
// ErrInvalid instead of a canonical JSON error.
func validateChangePaths(changes []Change) error {
	for _, change := range changes {
		if err := validChangePath(change.Path); err != nil {
			return err
		}
	}
	return nil
}

// validateChanges checks the per-path deltas of a request. A deletion names
// a file: this task has no recursive directory deletion, so a path that
// names a directory is rejected with ErrInvalid.
func validateChanges(changes []Change) error {
	if err := validateChangePaths(changes); err != nil {
		return err
	}
	seen := make(map[string]bool, len(changes))
	for _, change := range changes {
		if seen[change.Path] {
			return fmt.Errorf("fileversion: duplicate path %q: %w", change.Path, ErrInvalid)
		}
		seen[change.Path] = true
		if change.Delete {
			if change.Src.Path != "" || change.Src.Data != nil {
				return fmt.Errorf("fileversion: deletion of %q carries a source: %w", change.Path, ErrInvalid)
			}
			continue
		}
		if change.Src.Path == "" && change.Src.Data == nil {
			return fmt.Errorf("fileversion: change of %q has no source: %w", change.Path, ErrInvalid)
		}
	}
	return nil
}

// deleteNamesDirectory reports whether the path names a directory in the
// tree. A deletion must name a file: this task has no recursive directory
// deletion, so a path that names a directory is rejected with ErrInvalid.
// The tree is only readable outside the project lock, so the rule is
// enforced while the tree is being built.
func deleteNamesDirectory(read treeReader, root Hash, path string) (bool, error) {
	parts, err := treePath(path)
	if err != nil {
		return false, err
	}
	current := root
	for i, name := range parts {
		entries, err := read.load(current)
		if err != nil {
			return false, err
		}
		at, found := searchTree(entries, name, true)
		if !found {
			return false, nil
		}
		if i == len(parts)-1 {
			return true, nil
		}
		current = entries[at].Hash
	}
	return false, nil
}

// validChangePath checks one tree path: it is relative, has no empty, dot
// or double-dot segment and holds no NUL. The tree root itself is not a
// deletable path.
func validChangePath(path string) error {
	if path == "" {
		return fmt.Errorf("fileversion: empty path: %w", ErrInvalid)
	}
	if !utf8.ValidString(path) {
		return fmt.Errorf("fileversion: path %q is not valid UTF-8: %w", path, ErrInvalid)
	}
	if strings.ContainsRune(path, 0) {
		return fmt.Errorf("fileversion: path %q holds a NUL: %w", path, ErrInvalid)
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("fileversion: path %q has an empty or relative segment: %w", path, ErrInvalid)
		}
	}
	return nil
}

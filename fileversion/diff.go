package fileversion

import (
	"context"
	"fmt"
	"io"
)

// DiffHunkKind tells whether a hunk holds unchanged text or a change.
type DiffHunkKind uint8

const (
	// DiffHunkEqual marks a region that is identical on both sides.
	DiffHunkEqual DiffHunkKind = iota

	// DiffHunkChanged marks a region where the two sides differ.
	DiffHunkChanged
)

// DiffHunk is one region of the difference between two versions of a path.
// The hunks of a diff cover both sides in order, so a caller can
// reconstruct either version from them alone. Line numbers are 1-based.
type DiffHunk struct {
	// Kind tells whether the region is unchanged text or a change.
	Kind DiffHunkKind

	// OldStart is the first line of the region in the old version.
	OldStart int

	// OldLines is how many lines the region covers in the old version.
	OldLines int

	// NewStart is the first line of the region in the new version.
	NewStart int

	// NewLines is how many lines the region covers in the new version.
	NewLines int
}

// DiffResult is the bounded difference between two versions of one path.
//
// A line-level difference is computed only for content that is small
// enough and text-like. Binary content and content over the diff limits
// are reported as such instead: for those the file counts as wholly
// replaced, no hunks are produced, and no line-level precision is
// claimed for the changed lines.
type DiffResult struct {
	// Changed is false when both versions carry the same content.
	Changed bool

	// Binary is true when one side looks binary. Then only the sizes are
	// filled: a binary file has no line structure to compare.
	Binary bool

	// Truncated is true when one side is over the diff limits. Then the
	// file counts as wholly replaced and no hunks are produced. Unless
	// Binary is true as well, Added and Deleted are the whole line counts
	// of the two sides: the sizes of the two files in lines, not the size
	// of a computed difference.
	Truncated bool

	// Added counts the lines the new version adds.
	Added int

	// Deleted counts the lines the old version has and the new one lacks.
	Deleted int

	// OldSize is the byte size of the old version's content.
	OldSize uint64

	// NewSize is the byte size of the new version's content.
	NewSize uint64

	// Hunks covers both sides in order.
	Hunks []DiffHunk
}

// Diff compares one path between two versions.
//
// Both versions must be alive; a missing or deleted version is
// ErrNotFound. A path that one version does not carry counts as empty
// content, so a version that adds or removes a path reads as a change.
// The comparison runs under the project lock, and every object it reads
// is read there.
func (s *Store) Diff(ctx context.Context, a, b NodeID, path string) (DiffResult, error) {
	var result DiffResult
	err := s.withProject(ctx, func() error {
		var err error
		result, err = s.diffLocked(a, b, path)
		return err
	})
	if err != nil {
		return DiffResult{}, err
	}
	return result, nil
}

// diffLocked is Diff's body, run with the project lock held.
func (s *Store) diffLocked(a, b NodeID, path string) (DiffResult, error) {
	oldSide, err := s.diffSideOf(a, path)
	if err != nil {
		return DiffResult{}, err
	}
	newSide, err := s.diffSideOf(b, path)
	if err != nil {
		return DiffResult{}, err
	}
	if oldSide.hash == newSide.hash {
		return DiffResult{}, nil
	}
	result := DiffResult{Changed: true, OldSize: oldSide.size, NewSize: newSide.size}
	if oldSide.over || newSide.over {
		result.Truncated = true
	}
	switch {
	case oldSide.binary || newSide.binary:
		result.Binary = true
	case oldSide.over || newSide.over:
		result.Added = newSide.lines
		result.Deleted = oldSide.lines
	default:
		ops, stats := textDiff(splitLines(oldSide.content), splitLines(newSide.content))
		result.Added = stats.Added
		result.Deleted = stats.Deleted
		result.Hunks = diffHunks(ops)
	}
	return result, nil
}

// diffSide is one side of a diff: the content of one path in one version.
type diffSide struct {
	hash    Hash
	size    uint64
	content []byte // nil when the content is over the byte limit
	lines   int
	binary  bool
	over    bool // over MaxDiffBytes or MaxDiffLines
}

// diffSideOf resolves one version's content for one path. A path the
// version does not carry is empty content.
func (s *Store) diffSideOf(id NodeID, path string) (diffSide, error) {
	node := s.idx.nodes[id]
	if node == nil || node.deleted {
		return diffSide{}, fmt.Errorf("fileversion: node %v: %w", id, ErrNotFound)
	}
	entry, found, err := s.treeReader(nil).lookup(node.root, path)
	if err != nil {
		return diffSide{}, err
	}
	if !found {
		return diffSide{hash: emptyBlobHash()}, nil
	}
	return s.readDiffSide(entry.Hash, entry.Size)
}

// emptyBlobHash is the content hash of an empty blob.
func emptyBlobHash() Hash {
	digest := newObjectDigest(blobKind)
	var hash Hash
	digest.Sum(hash[:0])
	return hash
}

// readDiffSide reads one side's content for a diff.
//
// Content that fits the byte limit is read whole, so the object's hash is
// verified and the line count comes from the content itself. Content over
// the limit is never materialized: one bounded-memory pass counts its
// lines exactly and keeps the prefix the binary check looks at.
func (s *Store) readDiffSide(hash Hash, size uint64) (diffSide, error) {
	side := diffSide{hash: hash, size: size}
	object, err := s.openObjectFile(hash, blobKind)
	if err != nil {
		return diffSide{}, err
	}
	defer object.Close()
	if object.remaining > MaxDiffBytes {
		probe, lines, err := countBlobLines(object)
		if err != nil {
			return diffSide{}, fmt.Errorf("fileversion: read blob %s: %w", hash, err)
		}
		side.lines = lines
		side.binary = isBinary(probe)
		side.over = true
		return side, nil
	}
	content, err := io.ReadAll(object)
	if err != nil {
		return diffSide{}, fmt.Errorf("fileversion: read blob %s: %w", hash, err)
	}
	side.content = content
	side.lines = len(splitLines(content))
	side.binary = isBinary(content)
	side.over = side.lines > MaxDiffLines
	return side, nil
}

// countBlobLines counts the lines of a blob without materializing it. The
// probe prefix it returns is the first binaryProbeLen bytes, which is what
// the binary check looks at. The line count matches splitLines: a last
// segment without a line feed still counts as a line.
func countBlobLines(object *objectReader) ([]byte, int, error) {
	var probe []byte
	lines := 0
	var last byte
	total := 0
	buffer := make([]byte, 32*1024)
	for {
		n, err := object.Read(buffer)
		for _, c := range buffer[:n] {
			if c == '\n' {
				lines++
			}
		}
		if n > 0 {
			last = buffer[n-1]
			total += n
		}
		if len(probe) < binaryProbeLen {
			probe = append(probe, buffer[:min(n, binaryProbeLen-len(probe))]...)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, 0, err
		}
	}
	if total > 0 && last != '\n' {
		lines++
	}
	return probe, lines, nil
}

// diffHunks turns the operation sequence of a text diff into hunks: an
// equal run stands alone, and consecutive deletions and insertions form
// one changed hunk.
func diffHunks(ops []diffOp) []DiffHunk {
	hunks := make([]DiffHunk, 0, len(ops))
	for i := 0; i < len(ops); {
		op := ops[i]
		if op.Kind == diffEqual {
			hunks = append(hunks, DiffHunk{
				Kind:     DiffHunkEqual,
				OldStart: op.X1 + 1,
				OldLines: op.X2 - op.X1,
				NewStart: op.Y1 + 1,
				NewLines: op.Y2 - op.Y1,
			})
			i++
			continue
		}
		hunk := DiffHunk{Kind: DiffHunkChanged, OldStart: op.X1 + 1, NewStart: op.Y1 + 1}
		for i < len(ops) && ops[i].Kind != diffEqual {
			current := ops[i]
			hunk.OldStart = min(hunk.OldStart, current.X1+1)
			hunk.NewStart = min(hunk.NewStart, current.Y1+1)
			if current.Kind == diffDelete {
				hunk.OldLines += current.X2 - current.X1
			} else {
				hunk.NewLines += current.Y2 - current.Y1
			}
			i++
		}
		hunks = append(hunks, hunk)
	}
	return hunks
}

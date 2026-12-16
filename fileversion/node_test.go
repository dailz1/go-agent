package fileversion

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// contentHash is the hash a caller must announce for inline content.
func contentHash(data []byte) Hash {
	digest := newObjectDigest(blobKind)
	digest.Write(data)
	var hash Hash
	digest.Sum(hash[:0])
	return hash
}

// blobChange is one content change with inline data.

// blobChange is one content change with inline data.
func blobChange(path, content string, mode uint32) Change {
	data := []byte(content)
	if len(data) == 0 {
		// An empty body still has to be a present source: the request rules
		// tell an inline source from a missing one by Data being set.
		data = []byte{}
	}
	return Change{Path: path, Src: Source{Data: data}, Hash: contentHash(data), Mode: mode}
}

// commitNode commits and fails the test on any error.

// commitNode commits and fails the test on any error.
func commitNode(t *testing.T, s *Store, op string, r NodeRequest) NodeResult {
	t.Helper()
	result, err := s.CommitNode(t.Context(), op, r)
	requireOK(t, err)
	return result
}

// publishedObjects counts the objects visible under objects/.

// publishedObjects counts the objects visible under objects/.
func publishedObjects(t *testing.T, s *Store) int {
	t.Helper()
	count := 0
	requireOK(t, s.walkObjects(func(string, int64) error {
		count++
		return nil
	}))
	return count
}

// injectDelete appends a deletion record, standing in for the public delete
// call that a later task adds.

// injectDelete appends a deletion record, standing in for the public delete
// call that a later task adds.
func injectDelete(t *testing.T, s *Store, ids []NodeID) {
	t.Helper()
	requireOK(t, s.withProject(t.Context(), func() error {
		candidate := indexDelete(t, s.idx.seq+1, ids, nil)
		prepared, err := prepareRecord(candidate)
		if err != nil {
			return err
		}
		_, err = s.commitRecord(prepared, nil, nil)
		return err
	}))
}

func TestCommitNode_NoStageTempLeakOnDuplicateContent(t *testing.T) {
	s := logRepo(t, osFS{})
	commitNode(t, s, "op:duplicate", NodeRequest{
		NewLine: "main",
		Changes: []Change{
			blobChange("a.txt", "same", 0o644),
			blobChange("b.txt", "same", 0o644),
		},
	})
	assertNoStageTemps(t, s)
}

func TestCommitNode_TimestampComesFromTheClock(t *testing.T) {
	s := logRepo(t, osFS{})
	clock := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	previous := timeNow
	timeNow = func() time.Time { return clock }
	t.Cleanup(func() { timeNow = previous })
	result := commitNode(t, s, "op:clock", NodeRequest{NewLine: "main"})
	info, err := s.Node(t.Context(), result.ID)
	requireOK(t, err)
	if !info.Created.Equal(clock) {
		t.Fatalf("created = %v, want %v", info.Created, clock)
	}
}

func TestCommitNode_FirstCreatesLineAndRoot(t *testing.T) {
	s := logRepo(t, osFS{})
	result := commitNode(t, s, "op:first", NodeRequest{
		NewLine: "main",
		Changes: []Change{blobChange("dir/note.txt", "hello", 0o644)},
	})
	if result.ID != 1 || result.Line != 1 {
		t.Fatalf("first commit = %+v, want node 1 on line 1", result)
	}
	info, err := s.Node(t.Context(), 1)
	requireOK(t, err)
	if info.Parent != 0 || info.Line != 1 || info.Named {
		t.Fatalf("node projection = %+v", info)
	}
	manifest, err := s.Manifest(t.Context(), 1)
	requireOK(t, err)
	if len(manifest) != 1 || manifest[0].Path != "dir/note.txt" {
		t.Fatalf("manifest = %+v", manifest)
	}
	if manifest[0].Hash != contentHash([]byte("hello")) || manifest[0].Size != 5 || manifest[0].Mode != 0o644 {
		t.Fatalf("manifest entry = %+v", manifest[0])
	}
	lines, err := s.Lines(t.Context())
	requireOK(t, err)
	if len(lines) != 1 || lines[0].ID != 1 || lines[0].Name != "main" || lines[0].Head != 1 {
		t.Fatalf("lines = %+v", lines)
	}
}

func TestCommitNode_AdvancesOnlyFromHead(t *testing.T) {
	s := logRepo(t, osFS{})
	first := commitNode(t, s, "op:1", NodeRequest{
		NewLine: "main",
		Changes: []Change{blobChange("a.txt", "one", 0o644)},
	})
	second := commitNode(t, s, "op:2", NodeRequest{
		Line:    first.Line,
		Parent:  first.ID,
		Changes: []Change{blobChange("b.txt", "two", 0o644)},
	})
	if second.ID != 2 || second.Line != first.Line {
		t.Fatalf("second commit = %+v", second)
	}
	published := publishedObjects(t, s)
	_, err := s.CommitNode(t.Context(), "op:3", NodeRequest{
		Line:    first.Line,
		Parent:  first.ID,
		Changes: []Change{blobChange("c.txt", "three", 0o644)},
	})
	requireError(t, err, ErrLineAdvanced)
	if publishedObjects(t, s) != published {
		t.Fatal("rejected commit published an object")
	}
	if len(logBytes(t, s)) == 0 {
		t.Fatal("log lost its records")
	}
}

func TestCommitNode_NewLineFromAnyNodeKeepsOldHead(t *testing.T) {
	s := logRepo(t, osFS{})
	first := commitNode(t, s, "op:1", NodeRequest{
		NewLine: "main",
		Changes: []Change{blobChange("a.txt", "one", 0o644)},
	})
	second := commitNode(t, s, "op:2", NodeRequest{
		Line:    first.Line,
		Parent:  first.ID,
		Changes: []Change{blobChange("b.txt", "two", 0o644)},
	})
	branch := commitNode(t, s, "op:3", NodeRequest{
		NewLine: "branch",
		Parent:  first.ID,
		Changes: []Change{blobChange("c.txt", "three", 0o644)},
	})
	if branch.Line == first.Line {
		t.Fatalf("branch commit = %+v", branch)
	}
	branchInfo, err := s.Node(t.Context(), branch.ID)
	requireOK(t, err)
	if branchInfo.Parent != first.ID {
		t.Fatalf("branch parent = %v, want %v", branchInfo.Parent, first.ID)
	}
	lines, err := s.Lines(t.Context())
	requireOK(t, err)
	if len(lines) != 2 {
		t.Fatalf("lines = %+v", lines)
	}
	heads := map[LineID]NodeID{}
	names := map[LineID]string{}
	for _, line := range lines {
		heads[line.ID] = line.Head
		names[line.ID] = line.Name
	}
	if heads[first.Line] != second.ID {
		t.Fatalf("old line head = %v, want %v", heads[first.Line], second.ID)
	}
	if heads[branch.Line] != branch.ID || names[branch.Line] != "branch" {
		t.Fatalf("new line = %v head %v", names[branch.Line], heads[branch.Line])
	}
}

func TestCommitNode_IdempotentByOp(t *testing.T) {
	s := logRepo(t, osFS{})
	source := filepath.Join(t.TempDir(), "source.txt")
	requireOK(t, os.WriteFile(source, []byte("payload"), 0o600))
	request := NodeRequest{
		NewLine: "main",
		Changes: []Change{{Path: "a.txt", Src: Source{Path: source}, Hash: contentHash([]byte("payload")), Mode: 0o600}},
	}
	first := commitNode(t, s, "op:retry", request)
	written := len(logBytes(t, s))
	requireOK(t, os.Remove(source))

	again, err := s.CommitNode(t.Context(), "op:retry", request)
	requireOK(t, err)
	if again != first {
		t.Fatalf("retry = %+v, want %+v", again, first)
	}
	if len(logBytes(t, s)) != written {
		t.Fatal("retry appended to the log")
	}

	request.Changes[0].Mode = 0o644
	_, err = s.CommitNode(t.Context(), "op:retry", request)
	requireError(t, err, ErrOperationMismatch)
	if len(logBytes(t, s)) != written {
		t.Fatal("mismatched retry appended to the log")
	}
}

func TestCommitNode_EmptyDeltaAllowed(t *testing.T) {
	s := logRepo(t, osFS{})
	first := commitNode(t, s, "op:empty", NodeRequest{NewLine: "main"})
	manifest, err := s.Manifest(t.Context(), first.ID)
	requireOK(t, err)
	if len(manifest) != 0 {
		t.Fatalf("manifest = %+v, want no files", manifest)
	}
	second := commitNode(t, s, "op:empty2", NodeRequest{Line: first.Line, Parent: first.ID})
	manifest, err = s.Manifest(t.Context(), second.ID)
	requireOK(t, err)
	if len(manifest) != 0 {
		t.Fatalf("manifest = %+v, want no files", manifest)
	}
	if publishedObjects(t, s) == 0 {
		t.Fatal("the empty tree has no stored object to verify")
	}
}

// TestReopen_IndexEqualsCommitted drives a seeded run of commits and
// compares the projection in memory with the one rebuilt from the log.

package fileversion

import (
	"testing"
)

// TestProcess_TwoLiveProcessesInvariant runs two live processes through 50

// commits and reads each, with a sweep between every step, and checks the

// invariants on the result.

func TestProcess_TwoLiveProcessesInvariant(t *testing.T) {
	if !platformSupported() {
		t.Skip("repository locking unavailable")
	}
	repo, _ := processRepo(t)
	s, err := Open(t.Context(), repo)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = s.Close() }()

	first := startChild(t, "commit", envRepo+"="+repo, envTag+"=alpha")
	second := startChild(t, "commit", envRepo+"="+repo, envTag+"=beta")
	for round := 0; round < 50; round++ {
		for _, child := range []*childProc{first, second} {
			child.send(t, "go")
			child.expect(t, "done")
			if _, err := s.Sweep(t.Context()); err != nil {
				t.Fatalf("sweep after round %d: %v", round, err)
			}
		}
	}
	for _, child := range []*childProc{first, second} {
		if code := child.wait(t); code != 0 {
			t.Fatalf("child exit code %d", code)
		}
	}

	assertInvariants(t, s)
	assertUsageMatchesTraversal(t, s)
	lines, err := s.Lines(t.Context())
	if err != nil {
		t.Fatalf("lines: %v", err)
	}
	if len(lines) != 3 {
		t.Fatalf("lines = %+v, want main plus one line per process", lines)
	}
	for _, line := range lines {
		if line.Name == "main" {
			continue
		}
		if s.idx.nodes[line.Head] == nil {
			t.Fatalf("line %v head %v is missing", line.ID, line.Head)
		}
	}
}

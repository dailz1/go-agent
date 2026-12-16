package fileversion

import (
	"bytes"
	"testing"
)

// The target read tests.

// TestTargetAHasZeroSiblingIOAndInheritsB holds that a read of one target
// touches that target and nothing else: the workspace is not listed, no
// sibling is read, and a sibling the base holds is inherited and not
// counted as a change.
func TestTargetAHasZeroSiblingIOAndInheritsB(t *testing.T) {
	f := newScanFixture(t)
	// The base holds two files, so the sibling is there to be inherited.
	base := commitNode(t, f.store, "op:node-both", NodeRequest{
		Line:   f.line,
		Parent: f.node,
		Changes: []Change{
			blobChange("b.txt", "two", 0o644),
		},
	})
	writeFile(t, f.root, "a.txt", "two")
	writeFile(t, f.root, "b.txt", "two")

	result, err := f.workspace.ReadTargets(t.Context(), TargetRequest{
		Targets: []string{"a.txt"},
		Base:    VersionRef{LineID: f.line, NodeID: base.ID},
	})
	requireOK(t, err)
	if len(result.Reads) != 1 {
		t.Fatalf("the read returned %d targets, want the one that was approved", len(result.Reads))
	}
	if result.Reads[0].Path != "a.txt" {
		t.Fatalf("the read returned %q, want the approved target", result.Reads[0].Path)
	}
	if result.Reads[0].Differs {
		t.Fatal("the read reports a difference where the file holds the committed bytes")
	}
	if got := f.tree.dirCount(""); got != 0 {
		t.Fatalf("the read listed the workspace %d times", got)
	}
	if f.tree.touched("b.txt") {
		t.Fatal("the read touched the sibling of the target")
	}
}

// TestTargetReadUsesDecodeLimitNotAdmissionLimit holds that the bytes of an
// old object are read under the absolute decode cap: an object that was
// committed under a higher admission limit is still readable.
func TestTargetReadUsesDecodeLimitNotAdmissionLimit(t *testing.T) {
	f := newScanFixture(t)
	data := bytes.Repeat([]byte("x"), 4096)
	base := commitNode(t, f.store, "op:node-big", NodeRequest{
		Line:   f.line,
		Parent: f.node,
		Changes: []Change{
			{Path: "big.txt", Src: Source{Data: data}, Hash: contentHash(data), Mode: 0o644},
		},
	})
	writeFile(t, f.root, "big.txt", string(data))

	// The admission limit drops below the length of the committed object.
	requireOK(t, f.store.SetLimits(t.Context(), Limits{Quota: -1, MaxBlob: 16}))

	result, err := f.workspace.ReadTargets(t.Context(), TargetRequest{
		Targets: []string{"big.txt"},
		Base:    VersionRef{LineID: f.line, NodeID: base.ID},
	})
	requireOK(t, err)
	if len(result.Reads) != 1 {
		t.Fatalf("the read returned %d targets, want the one that was approved", len(result.Reads))
	}
	if result.Reads[0].Absent {
		t.Fatal("the read reports the target as absent")
	}
	if result.Reads[0].Differs {
		t.Fatal("the read reports a difference where the file holds the committed bytes")
	}
	if result.Reads[0].Size != uint64(len(data)) {
		t.Fatalf("the read reports %d bytes, want %d", result.Reads[0].Size, len(data))
	}
}

package fileversion

import (
	"strings"
	"testing"
)

// TestCatalogOwnerExtensions pins the switch contract's owner extensions:
// reserve and plan_part are also written by a switch request or by a
// directory and rehome preparation, and write_intent, actual_write and
// stopped accept an armed restore or a confirmed directory as owner.
func TestCatalogOwnerExtensions(t *testing.T) {
	byKind := make(map[string]CatalogKind)
	for _, kind := range CatalogKinds() {
		byKind[kind.Kind] = kind
	}
	cases := []struct {
		kind        string
		owner       string
		predecessor string
	}{
		{"reserve", "switch", "switch_request"},
		{"reserve", "switch", "dir_intent"},
		{"reserve", "switch", "rehome_prepared"},
		{"plan_part", "switch", "switch_request"},
		{"plan_part", "switch", "dir_intent"},
		{"plan_part", "switch", "rehome_prepared"},
		{"plan_part", "switch", "boundary_saved"},
		{"write_intent", "switch", "restore_prepared"},
		{"write_intent", "switch", "dir_identity"},
		{"actual_write", "switch", "write_intent"},
		{"stopped", "switch", "restore_prepared"},
		{"stopped", "switch", "dir_identity"},
	}
	for _, c := range cases {
		kind, ok := byKind[c.kind]
		if !ok {
			t.Fatalf("kind %q is not in the catalog", c.kind)
		}
		if !contains(kind.Owners, c.owner) {
			t.Errorf("%s: owner %q is not declared, owners are %v", c.kind, c.owner, kind.Owners)
		}
		if !contains(kind.Predecessors, c.predecessor) {
			t.Errorf("%s: predecessor %q is not declared, predecessors are %v", c.kind, c.predecessor, kind.Predecessors)
		}
	}
}

// TestChildOperationID pins the derivation of a child operation
// identifier: it is stable, it separates the three inputs, and it is a
// lowercase hexadecimal digest.
func TestChildOperationID(t *testing.T) {
	parent := OperationID("op-1")
	first := ChildOperationID(parent, "scan", 1)
	if first != ChildOperationID(parent, "scan", 1) {
		t.Error("child operation identifier is not stable")
	}
	if first == ChildOperationID(parent, "scan", 2) {
		t.Error("child operation identifier does not separate the ordinal")
	}
	if first == ChildOperationID(parent, "write", 1) {
		t.Error("child operation identifier does not separate the purpose")
	}
	if first == ChildOperationID(OperationID("op-2"), "scan", 1) {
		t.Error("child operation identifier does not separate the parent")
	}
	if len(first) != 64 || strings.ToLower(string(first)) != string(first) {
		t.Errorf("child operation identifier is not a lowercase hex digest: %q", first)
	}
}

// TestCheckAssignments pins that an out's assignment arrays carry the next
// legal high-water values and nothing else. A record that creates several
// nodes in one frame holds the consecutive values above the high water.
func TestCheckAssignments(t *testing.T) {
	out := ProjectOpenOut{NewNodes: []NodeID{7}, NewLines: []LineID{}}
	if err := CheckAssignments(out, 6, 3, 0, 0); err != nil {
		t.Errorf("expected assignment accepted: %v", err)
	}
	if err := CheckAssignments(out, 5, 3, 0, 0); err == nil {
		t.Error("assignment below the next high water was accepted")
	}
	consecutive := ProjectOpenOut{NewNodes: []NodeID{7, 8}}
	if err := CheckAssignments(consecutive, 6, 3, 0, 0); err != nil {
		t.Errorf("expected consecutive assignment accepted: %v", err)
	}
	gap := ProjectOpenOut{NewNodes: []NodeID{7, 9}}
	if err := CheckAssignments(gap, 6, 3, 0, 0); err == nil {
		t.Error("assignment with a gap was accepted")
	}
}

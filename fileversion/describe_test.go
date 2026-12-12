package fileversion

import (
	"strings"
	"testing"
)

func TestDescribe_UserEditBeatsLaterAuto(t *testing.T) {
	s := logRepo(t, osFS{})
	node := commitNode(t, s, "op:1", NodeRequest{
		NewLine: "main",
		Desc:    Description{By: ByAuto, Text: "auto first"},
	})
	requireOK(t, s.Describe(t.Context(), "op:user", node.ID, ByUser, "user text"))
	requireOK(t, s.Describe(t.Context(), "op:auto", node.ID, ByAuto, "auto later"))

	info, err := s.Node(t.Context(), node.ID)
	requireOK(t, err)
	if info.Desc != (Description{By: ByUser, Text: "user text"}) {
		t.Fatalf("effective description = %+v, want the user revision", info.Desc)
	}
}

func TestDescribe_AutoAdvances(t *testing.T) {
	s := logRepo(t, osFS{})
	node := commitNode(t, s, "op:1", NodeRequest{
		NewLine: "main",
		Desc:    Description{By: ByAuto, Text: "auto first"},
	})
	requireOK(t, s.Describe(t.Context(), "op:auto", node.ID, ByAuto, "auto second"))

	info, err := s.Node(t.Context(), node.ID)
	requireOK(t, err)
	if info.Desc != (Description{By: ByAuto, Text: "auto second"}) {
		t.Fatalf("effective description = %+v, want the later auto revision", info.Desc)
	}
}

func TestDescribe_TextCap(t *testing.T) {
	s := logRepo(t, osFS{})
	node := commitNode(t, s, "op:1", NodeRequest{NewLine: "main"})

	requireOK(t, s.Describe(t.Context(), "op:256", node.ID, ByUser, strings.Repeat("a", 256)))
	requireOK(t, s.Describe(t.Context(), "op:wide", node.ID, ByUser, strings.Repeat("世", 256)))
	err := s.Describe(t.Context(), "op:257", node.ID, ByUser, strings.Repeat("a", 257))
	requireError(t, err, ErrDescriptionTooLong)
	err = s.Describe(t.Context(), "op:wide257", node.ID, ByUser, strings.Repeat("世", 257))
	requireError(t, err, ErrDescriptionTooLong)
}

func TestDescribe_UnknownNode(t *testing.T) {
	s := logRepo(t, osFS{})
	err := s.Describe(t.Context(), "op:missing", NodeID(99), ByUser, "text")
	requireError(t, err, ErrNotFound)

	first := commitNode(t, s, "op:1", NodeRequest{NewLine: "main"})
	second := commitNode(t, s, "op:2", NodeRequest{
		Line: first.Line, Parent: first.ID, Changes: []Change{blobChange("b.txt", "two", 0o644)},
	})
	commitNode(t, s, "op:3", NodeRequest{
		Line: first.Line, Parent: second.ID, Changes: []Change{blobChange("c.txt", "three", 0o644)},
	})
	injectDelete(t, s, []NodeID{second.ID})
	err = s.Describe(t.Context(), "op:deleted", second.ID, ByUser, "text")
	requireError(t, err, ErrNotFound)
}

func TestDescribe_IdempotentRetry(t *testing.T) {
	s := logRepo(t, osFS{})
	node := commitNode(t, s, "op:1", NodeRequest{NewLine: "main"})
	requireOK(t, s.Describe(t.Context(), "op:desc", node.ID, ByUser, "text"))
	after := len(logBytes(t, s))
	requireOK(t, s.Describe(t.Context(), "op:desc", node.ID, ByUser, "text"))
	if len(logBytes(t, s)) != after {
		t.Fatalf("a retry appended a second record: %d -> %d", after, len(logBytes(t, s)))
	}
}

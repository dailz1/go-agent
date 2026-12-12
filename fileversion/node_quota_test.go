package fileversion

import (
	"fmt"
	"strings"
	"testing"
)

func TestCommitNode_AdmissionUsesLatestLimits(t *testing.T) {
	s := logRepo(t, osFS{})
	other, err := Open(t.Context(), s.root)
	requireOK(t, err)
	t.Cleanup(func() { _ = other.Close() })
	requireOK(t, other.SetLimits(t.Context(), Limits{Quota: 16, MaxBlob: 1024}))

	_, err = s.CommitNode(t.Context(), "op:limit", NodeRequest{
		NewLine: "main",
		Changes: []Change{blobChange("a.txt", strings.Repeat("x", 100), 0o644)},
	})
	requireError(t, err, ErrQuotaExceeded)
	if publishedObjects(t, s) != 0 {
		t.Fatal("the rejected commit published an object")
	}
	if len(logBytes(t, s)) != 0 {
		t.Fatal("the rejected commit appended a record")
	}
}

func TestCommitNode_RecordTooLargePublishesNothing(t *testing.T) {
	s := logRepo(t, osFS{})
	segment := strings.Repeat("g", 60000)
	changes := []Change{blobChange("keep.txt", "kept", 0o644)}
	for i := range 9 {
		changes = append(changes, Change{Path: fmt.Sprintf("%s/%s/%d", segment, segment, i), Delete: true})
	}
	_, err := s.CommitNode(t.Context(), "op:big", NodeRequest{NewLine: "main", Changes: changes})
	requireError(t, err, ErrRecordTooLarge)
	if publishedObjects(t, s) != 0 {
		t.Fatal("the oversized record published an object")
	}
	if len(logBytes(t, s)) != 0 {
		t.Fatal("the oversized record appended a frame")
	}
}

func TestCommitNode_QuotaExceededPublishesNothing(t *testing.T) {
	s := logRepo(t, osFS{})
	requireOK(t, s.SetLimits(t.Context(), Limits{Quota: 16, MaxBlob: 1024}))
	_, err := s.CommitNode(t.Context(), "op:quota", NodeRequest{
		NewLine: "main",
		Changes: []Change{blobChange("a.txt", strings.Repeat("x", 100), 0o644)},
	})
	requireError(t, err, ErrQuotaExceeded)
	if publishedObjects(t, s) != 0 {
		t.Fatal("the rejected commit published an object")
	}
	if len(logBytes(t, s)) != 0 {
		t.Fatal("the rejected commit appended a record")
	}
}

func TestCommitNode_DedupIsNotChargedTwice(t *testing.T) {
	s := logRepo(t, osFS{})
	first := commitNode(t, s, "op:1", NodeRequest{
		NewLine: "main",
		Changes: []Change{blobChange("a.txt", "same", 0o644)},
	})
	usage, err := s.Usage(t.Context())
	requireOK(t, err)
	requireOK(t, s.SetLimits(t.Context(), Limits{Quota: usage.Total, MaxBlob: 1024}))
	second := commitNode(t, s, "op:2", NodeRequest{
		Line:    first.Line,
		Parent:  first.ID,
		Changes: []Change{blobChange("a.txt", "same", 0o644)},
	})
	if second.ID != 2 {
		t.Fatalf("second commit = %+v", second)
	}
	after, err := s.Usage(t.Context())
	requireOK(t, err)
	if after.Total != usage.Total {
		t.Fatalf("reuse charged %d bytes", after.Total-usage.Total)
	}
}

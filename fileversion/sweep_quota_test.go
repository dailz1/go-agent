package fileversion

import (
	"errors"
	"strings"
	"testing"
)

// TestUsage_LiveReclaimableQuota pins the usage report: Total is the sum of
// the known-object table, Live is the reachable bytes of the most recent
// mark, Reclaimable is their difference, and Quota is the configured limit.
func TestUsage_LiveReclaimableQuota(t *testing.T) {
	s := logRepo(t, osFS{})
	first, second := sweepFixture(t, s)
	requireOK(t, s.SetLimits(t.Context(), Limits{Quota: 4096, MaxBlob: 1024}))
	usage, err := s.Usage(t.Context())
	requireOK(t, err)
	var stored int64
	requireOK(t, s.walkObjects(func(_ string, size int64) error {
		stored += size
		return nil
	}))
	if usage.Total != stored {
		t.Fatalf("total %d, want the known-object table sum %d", usage.Total, stored)
	}
	if usage.Live != usage.Total || usage.Reclaimable != 0 {
		t.Fatalf("usage %+v, want everything live", usage)
	}
	if usage.Quota != 4096 {
		t.Fatalf("quota %d, want 4096", usage.Quota)
	}
	deleted, err := s.Delete(t.Context(), "op:usage-del", DeleteRequest{Nodes: []NodeID{first.ID}})
	requireOK(t, err)
	after, err := s.Usage(t.Context())
	requireOK(t, err)
	if after.Total != usage.Total {
		t.Fatalf("total %d, want %d: a deletion publishes no object", after.Total, usage.Total)
	}
	if after.Live >= usage.Live {
		t.Fatalf("live %d, want less than %d", after.Live, usage.Live)
	}
	if after.Reclaimable != usage.Live-after.Live {
		t.Fatalf("reclaimable %d, want %d", after.Reclaimable, usage.Live-after.Live)
	}
	if after.Reclaimable != deleted.Reclaimable {
		t.Fatalf("reclaimable %d, the deletion reported %d", after.Reclaimable, deleted.Reclaimable)
	}
	result, err := s.Sweep(t.Context())
	requireOK(t, err)
	swept, err := s.Usage(t.Context())
	requireOK(t, err)
	if swept.Total != after.Total-result.Bytes || swept.Reclaimable != 0 {
		t.Fatalf("usage %+v after the sweep of %d bytes", swept, result.Bytes)
	}
	if swept.Live != after.Live {
		t.Fatalf("live %d, want %d", swept.Live, after.Live)
	}
	manifest, err := s.Manifest(t.Context(), second.ID)
	requireOK(t, err)
	if len(manifest) != 1 {
		t.Fatalf("live manifest = %+v", manifest)
	}
}

// TestQuota_ExceededRefusesWholeCommit pins the refusal: a commit that does
// not fit publishes no object, appends no record and leaves no receipt, and
// lowering the quota deletes nothing.
func TestQuota_ExceededRefusesWholeCommit(t *testing.T) {
	s := logRepo(t, osFS{})
	sweepFixture(t, s)
	usage, err := s.Usage(t.Context())
	requireOK(t, err)
	published := publishedObjects(t, s)
	logged := len(logBytes(t, s))
	receipts := len(s.idx.receipts)
	requireOK(t, s.SetLimits(t.Context(), Limits{Quota: usage.Total, MaxBlob: 1024}))
	if after := publishedObjects(t, s); after != published {
		t.Fatalf("lowering the quota deleted objects: %d → %d", published, after)
	}
	_, err = s.CommitNode(t.Context(), "op:quota-over", NodeRequest{
		Line: 1, Parent: 2, Changes: []Change{blobChange("b.txt", "extra", 0o644)},
	})
	requireError(t, err, ErrQuotaExceeded)
	var quota *QuotaError
	if !errors.As(err, &quota) {
		t.Fatalf("error %v, want a *QuotaError", err)
	}
	if quota.Quota != usage.Total || quota.Usage != usage.Total || quota.Need <= 0 {
		t.Fatalf("quota error = %+v", quota)
	}
	if publishedObjects(t, s) != published {
		t.Fatal("the refused commit published an object")
	}
	if len(logBytes(t, s)) != logged {
		t.Fatal("the refused commit appended a record")
	}
	if len(s.idx.receipts) != receipts {
		t.Fatal("the refused commit left a receipt")
	}
	assertNoStageTemps(t, s)
}

// TestQuota_EqualityPasses pins the boundary: a commit that fills the quota
// exactly is admitted, one byte more is not.
func TestQuota_EqualityPasses(t *testing.T) {
	s := logRepo(t, osFS{})
	sweepFixture(t, s)
	usage, err := s.Usage(t.Context())
	requireOK(t, err)
	s.info.quota = usage.Total
	requireOK(t, s.admit(0))
	requireError(t, s.admit(1), ErrQuotaExceeded)
	s.info.quota = usage.Total + 10
	requireOK(t, s.admit(10))
	requireError(t, s.admit(11), ErrQuotaExceeded)
	s.info.quota = -1
	requireOK(t, s.admit(1<<30))
}

// TestDeleteThenSweepReclaimsSpace walks the whole cycle through the public
// calls: the quota is below the current usage, so a commit is refused; the
// deletion succeeds without writing an object; a separate sweep call
// reclaims the space; the refused commit now fits.
func TestDeleteThenSweepReclaimsSpace(t *testing.T) {
	s := logRepo(t, osFS{})
	first := commitNode(t, s, "op:cycle-first", NodeRequest{
		NewLine: "main", Changes: []Change{blobChange("a.txt", strings.Repeat("x", 5000), 0o644)},
	})
	second := commitNode(t, s, "op:cycle-second", NodeRequest{
		Line: first.Line, Parent: first.ID,
		Changes: []Change{blobChange("a.txt", "small", 0o644)},
	})
	usage, err := s.Usage(t.Context())
	requireOK(t, err)
	requireOK(t, s.SetLimits(t.Context(), Limits{Quota: usage.Total - 1, MaxBlob: 1 << 20}))
	published := publishedObjects(t, s)
	commit := NodeRequest{
		Line: second.Line, Parent: second.ID,
		Changes: []Change{blobChange("a.txt", "later", 0o644)},
	}
	_, err = s.CommitNode(t.Context(), "op:cycle-commit", commit)
	requireError(t, err, ErrQuotaExceeded)
	if publishedObjects(t, s) != published {
		t.Fatal("the refused commit published an object")
	}
	logged := len(logBytes(t, s))
	deleted, err := s.Delete(t.Context(), "op:cycle-delete", DeleteRequest{Nodes: []NodeID{first.ID}})
	requireOK(t, err)
	if deleted.Reclaimable <= 0 {
		t.Fatalf("reclaimable %d, want more than zero", deleted.Reclaimable)
	}
	if publishedObjects(t, s) != published {
		t.Fatal("the deletion published an object")
	}
	if len(logBytes(t, s)) <= logged {
		t.Fatal("the deletion appended no record")
	}
	assertNoStageTemps(t, s)
	if _, err := s.Usage(t.Context()); err != nil {
		t.Fatalf("usage between the deletion and the sweep: %v", err)
	}
	if publishedObjects(t, s) != published {
		t.Fatal("the deletion alone reclaimed an object file")
	}
	result, err := s.Sweep(t.Context())
	requireOK(t, err)
	if result.Removed != 2 || result.Bytes != deleted.Reclaimable {
		t.Fatalf("sweep removed %d objects and %d bytes, want 2 and %d",
			result.Removed, result.Bytes, deleted.Reclaimable)
	}
	swept, err := s.Usage(t.Context())
	requireOK(t, err)
	if swept.Total != usage.Total-result.Bytes || swept.Reclaimable != 0 {
		t.Fatalf("usage %+v after the sweep of %d bytes", swept, result.Bytes)
	}
	commitNode(t, s, "op:cycle-commit", commit)
}

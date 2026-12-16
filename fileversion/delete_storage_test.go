package fileversion

import (
	"testing"
)

func TestDelete_WritesNoObjects(t *testing.T) {
	disk := &deleteWatchFS{fsys: osFS{}}
	s := logRepo(t, disk)
	_, m, q, _ := deleteFixture(t, s)
	links, creates := disk.links, disk.creates
	published := publishedObjects(t, s)
	before, err := s.Manifest(t.Context(), q.ID)
	requireOK(t, err)
	_, err = s.Delete(t.Context(), "op:quiet", DeleteRequest{Nodes: []NodeID{m.ID}})
	requireOK(t, err)
	if disk.links != links || disk.creates != creates {
		t.Fatalf("deletion wrote objects: links %d→%d creates %d→%d", links, disk.links, creates, disk.creates)
	}
	if publishedObjects(t, s) != published {
		t.Fatal("deletion changed the published objects")
	}
	assertNoStageTemps(t, s)
	after, err := s.Manifest(t.Context(), q.ID)
	requireOK(t, err)
	if len(after) != len(before) || after[0].Entry.Hash != before[0].Entry.Hash {
		t.Fatalf("live tree changed: %+v vs %+v", after, before)
	}
}

func TestDelete_NotBlockedByReader(t *testing.T) {
	s := logRepo(t, osFS{})
	_, m, _, _ := deleteFixture(t, s)
	release, err := s.gateShared()
	requireOK(t, err)
	defer release()
	result, err := s.Delete(t.Context(), "op:reader", DeleteRequest{Nodes: []NodeID{m.ID}})
	requireOK(t, err)
	if len(result.Deleted) != 1 || result.Deleted[0] != m.ID {
		t.Fatalf("deleted = %+v, want %v", result.Deleted, m.ID)
	}
}

func TestDelete_OneRecordOnly(t *testing.T) {
	s := logRepo(t, osFS{})
	_, m, _, _ := deleteFixture(t, s)
	before := deleteRecordCount(t, s)
	result, err := s.Delete(t.Context(), "op:one", DeleteRequest{Nodes: []NodeID{m.ID}})
	requireOK(t, err)
	after := deleteRecordCount(t, s)
	if after != before+1 {
		t.Fatalf("records %d→%d, want one more", before, after)
	}
	again, err := s.Delete(t.Context(), "op:one", DeleteRequest{Nodes: []NodeID{m.ID}})
	requireOK(t, err)
	if len(again.Deleted) != len(result.Deleted) || again.Deleted[0] != result.Deleted[0] ||
		again.Reclaimable != result.Reclaimable {
		t.Fatalf("retry = %+v, want %+v", again, result)
	}
	if got := deleteRecordCount(t, s); got != after {
		t.Fatalf("the retry wrote %d records", got-after)
	}
}

func TestDelete_ReturnsReclaimableWithoutSweeping(t *testing.T) {
	s := logRepo(t, osFS{})
	_, m, _, _ := deleteFixture(t, s)
	before, err := s.Usage(t.Context())
	requireOK(t, err)
	result, err := s.Delete(t.Context(), "op:reclaim", DeleteRequest{Nodes: []NodeID{m.ID}})
	requireOK(t, err)
	if result.Reclaimable <= 0 {
		t.Fatalf("reclaimable = %d, want more than zero", result.Reclaimable)
	}
	after, err := s.Usage(t.Context())
	requireOK(t, err)
	if after.Total != before.Total {
		t.Fatalf("deletion swept: total %d→%d", before.Total, after.Total)
	}
	if after.Live != before.Live-result.Reclaimable {
		t.Fatalf("live = %d, want %d", after.Live, before.Live-result.Reclaimable)
	}
	if after.Reclaimable != before.Reclaimable+result.Reclaimable {
		t.Fatalf("reclaimable = %d, want %d", after.Reclaimable, before.Reclaimable+result.Reclaimable)
	}
}

func TestDelete_AtQuotaNeedsNoObjectSpace(t *testing.T) {
	s := logRepo(t, osFS{})
	_, m, _, _ := deleteFixture(t, s)
	usage, err := s.Usage(t.Context())
	requireOK(t, err)
	requireOK(t, s.SetLimits(t.Context(), Limits{Quota: usage.Total - 1, MaxBlob: 1024}))
	published := publishedObjects(t, s)
	result, err := s.Delete(t.Context(), "op:quota", DeleteRequest{Nodes: []NodeID{m.ID}})
	requireOK(t, err)
	if len(result.Deleted) != 1 || result.Deleted[0] != m.ID {
		t.Fatalf("deleted = %+v, want %v", result.Deleted, m.ID)
	}
	if publishedObjects(t, s) != published {
		t.Fatal("the deletion wrote an object")
	}
}

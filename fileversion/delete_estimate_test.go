package fileversion

import (
	"errors"
	"testing"
)

func TestEstimateDelete_BytesAndRefusals(t *testing.T) {
	s := logRepo(t, osFS{})
	_, m, q, _ := deleteFixture(t, s)
	estimate, err := s.EstimateDelete(t.Context(), DeleteRequest{Nodes: []NodeID{m.ID}})
	requireOK(t, err)
	if len(estimate.Refused) != 0 {
		t.Fatalf("refused = %+v", estimate.Refused)
	}
	if estimate.Reclaimable <= 0 {
		t.Fatalf("reclaimable = %d, want more than zero", estimate.Reclaimable)
	}
	result, err := s.Delete(t.Context(), "op:estimate", DeleteRequest{Nodes: []NodeID{m.ID}})
	requireOK(t, err)
	if result.Reclaimable != estimate.Reclaimable {
		t.Fatalf("deleted %d bytes, the estimate said %d", result.Reclaimable, estimate.Reclaimable)
	}
	estimate, err = s.EstimateDelete(t.Context(), DeleteRequest{Nodes: []NodeID{q.ID}})
	requireOK(t, err)
	if len(estimate.Refused) != 1 || estimate.Refused[0].Node != q.ID {
		t.Fatalf("refused = %+v, want %v", estimate.Refused, q.ID)
	}
	if !errors.Is(estimate.Refused[0].Reason, ErrProtected) {
		t.Fatalf("reason = %v, want ErrProtected", estimate.Refused[0].Reason)
	}
	if estimate.Reclaimable != 0 {
		t.Fatalf("reclaimable = %d, want zero for a refused request", estimate.Reclaimable)
	}
	if _, err := s.EstimateDelete(t.Context(), DeleteRequest{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty request = %v, want ErrInvalid", err)
	}
	if _, err := s.EstimateDelete(t.Context(), DeleteRequest{
		Nodes: []NodeID{q.ID}, IncludeNamed: []NodeID{q.ID, m.ID},
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("include_named outside the nodes = %v, want ErrInvalid", err)
	}
}

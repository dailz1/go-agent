package fileversion

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestFold_DeleteRules(t *testing.T) {
	history := []record{
		indexNode(t, 1, 1, 0, 1, "main", true, 0),
		indexNode(t, 2, 2, 1, 1, "", false, 0),
		indexNode(t, 3, 3, 2, 1, "", false, 2),
	}
	for _, tt := range []struct {
		name, reason string
		ids, allow   []NodeID
	}{
		{"head", "head", []NodeID{3}, nil},
		{"named", "named", []NodeID{1}, nil},
		{"origin", "origin", []NodeID{2}, nil},
		{"descending", "ascending", []NodeID{2, 1}, []NodeID{1}},
		{"duplicate", "ascending", []NodeID{1, 1}, []NodeID{1}},
		{"not a subset", "subset", []NodeID{1}, []NodeID{1, 2}},
		{"missing", "alive", []NodeID{4}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rejectFold(t, append(history, indexDelete(t, 4, tt.ids, tt.allow)), tt.reason)
		})
	}
	deleted := append(history, indexDelete(t, 4, []NodeID{1}, []NodeID{1}))
	rejectFold(t, append(deleted, indexDelete(t, 5, []NodeID{1}, []NodeID{1})), "alive")
	rejectFold(t, append(deleted, indexRecord(t, 5, kindDescribe, describeAsk{1, "user", "gone"}, nil)), "alive")
	rejectFold(t, append(deleted, indexNode(t, 5, 4, 3, 1, "", false, 1)), "origin")
}

func TestFold_DeleteDropsOriginEdges(t *testing.T) {
	history := []record{
		indexNode(t, 1, 1, 0, 1, "main", true, 0),
		indexNode(t, 2, 2, 1, 1, "", false, 1),
		indexNode(t, 3, 3, 2, 1, "", false, 0),
	}
	for _, tc := range []struct {
		name string
		del  []record
	}{
		{"same delete", []record{indexDelete(t, 4, []NodeID{1, 2}, []NodeID{1})}},
		{"later delete", []record{indexDelete(t, 4, []NodeID{2}, nil), indexDelete(t, 5, []NodeID{1}, []NodeID{1})}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idx, err := fold(append(history, tc.del...))
			if err != nil {
				t.Fatalf("deleting the referrer should drop its origin edge: %v", err)
			}
			if n := idx.nodes[2]; !n.deleted || n.Origin.From != 0 || len(n.Origin.Paths) != 0 {
				t.Fatalf("tombstoned referrer's origin edge survived: %+v", n)
			}
			if !idx.nodes[1].deleted || idx.nodes[3].Parent != 0 || idx.nextNode != 4 {
				t.Fatalf("unexpected post-delete projection: %+v", idx.nodes[3])
			}
		})
	}
}

func TestFold_GapAccumulatesAcrossSuccessiveDeletes(t *testing.T) {
	idx := mustFold(t,
		indexNode(t, 1, 1, 0, 1, "main", false, 0),
		indexNode(t, 2, 2, 1, 1, "", false, 0),
		indexNode(t, 3, 3, 2, 1, "", false, 0),
		indexNode(t, 4, 4, 3, 1, "", false, 0),
		indexNode(t, 5, 5, 4, 2, "branch", false, 0),
		indexNode(t, 6, 6, 4, 1, "", false, 0),
		indexDelete(t, 7, []NodeID{2, 4}, nil),
		indexDelete(t, 8, []NodeID{3}, nil),
	)
	for _, id := range []NodeID{5, 6} {
		if n := idx.nodes[id]; n.Parent != 1 || n.Gap != 3 {
			t.Errorf("%v: parent=%v, gap=%d; want v1 and 3", id, n.Parent, n.Gap)
		}
	}
}

func TestReceipt_MismatchDetected(t *testing.T) {
	r := indexNode(t, 1, 1, 0, 1, "main", false, 0)
	diff := indexNode(t, 1, 1, 0, 1, "different", false, 0)
	idx := mustFold(t, r)
	if _, err := idx.lookupReceipt(r.Op, r.Step, r.Kind, diff.Ask); !errors.Is(err, ErrOperationMismatch) {
		t.Errorf("different canonical ask: expected ErrOperationMismatch, got %v", err)
	}
	if _, err := idx.lookupReceipt(r.Op, r.Step, kindDescribe, r.Ask); !errors.Is(err, ErrOperationMismatch) {
		t.Errorf("different kind: expected ErrOperationMismatch, got %v", err)
	}
	if got, err := idx.lookupReceipt(r.Op, "separate-step", r.Kind, r.Ask); err != nil || got.seq != 0 {
		t.Errorf("separate step: expected no receipt, got %+v, %v", got, err)
	}
}

func TestAppend_OpIdempotentAndMismatch(t *testing.T) {
	ctx := context.Background()
	s := logRepo(t, osFS{})
	r := firstNode(t, s)
	appendToLog := func(req record) (receipt, error) {
		var got receipt
		candidate := preparedRecord{record: req}
		if req.Out != nil {
			var err error
			candidate, err = prepareRecord(req)
			if err != nil {
				return receipt{}, err
			}
		}
		err := s.withProject(ctx, func() error {
			var err error
			got, err = s.commitRecord(candidate, nil, nil)
			return err
		})
		return got, err
	}
	for _, rec := range []record{
		r, rooted(t, indexNode(t, 2, 2, 1, 1, "", false, 0), emptyTreeHash), indexDelete(t, 3, []NodeID{1}, nil),
	} {
		got, err := appendToLog(rec)
		if err != nil || got.seq != rec.Seq || !bytes.Equal(got.out, rec.Out) {
			t.Fatalf("append %d returned %+v, %v", rec.Seq, got, err)
		}
	}
	original := logBytes(t, s)
	checkRetry := func(t *testing.T) {
		retry := r
		retry.Seq = 4
		retry.Out = nil // Nothing needs to be allocated or computed for a retry.
		got, err := appendToLog(retry)
		if err != nil || got.seq != 1 || !bytes.Equal(got.out, r.Out) {
			t.Fatalf("retry of deleted node returned %+v, %v; want seq 1 and original result", got, err)
		}
		retry.Ask = indexNode(t, 1, 1, 0, 1, "different", false, 0).Ask
		if _, err := appendToLog(retry); !errors.Is(err, ErrOperationMismatch) {
			t.Fatalf("mismatched retry: %v", err)
		}
		if got := logBytes(t, s); !bytes.Equal(original, got) {
			t.Fatalf("retry changed log: before=%d after=%d bytes", len(original), len(got))
		}
	}
	t.Run("same handle", checkRetry)
	reopened, err := reopenLog(t, s)
	if err != nil {
		t.Fatal(err)
	}
	s = reopened
	scan, err := scanLog(s.logFile)
	if err != nil || scan.torn || len(scan.records) != 3 {
		t.Fatalf("reopened log: %+v, %v", scan, err)
	}
	t.Run("reopened handle", checkRetry)
}

func TestFold_RecordEnvelope(t *testing.T) {
	first := indexNode(t, 1, 1, 0, 1, "main", false, 0)
	second := indexNode(t, 2, 2, 1, 1, "", false, 0)
	gap := second
	gap.Seq++
	rejectFold(t, []record{first, gap}, "position")
	dup := second
	dup.Op = first.Op
	rejectFold(t, []record{first, dup}, "duplicate")

	for _, mutate := range []func(*record){
		func(r *record) { r.Fmt++ },
		func(r *record) { r.Kind = "unknown" },
		func(r *record) { r.Step = "unknown" },
	} {
		r := second
		mutate(&r)
		if idx, err := fold([]record{first, r}); idx != nil || !errors.Is(err, ErrUnsupportedFormat) {
			t.Errorf("unknown fmt=%d kind=%s step=%s: want unsupported, got index=%t err=%v",
				r.Fmt, r.Kind, r.Step, idx != nil, err)
		}
	}
}

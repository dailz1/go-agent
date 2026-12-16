package fileversion

import (
	"fmt"
	"testing"
)

// TestCaptureHappyPathWithTwoWrites runs the happy scenario of the
// capture lane on the filesystem.
//
// The preparation admits the call and pins its pre-image, two writes are
// verified, the stop proof closes the operation and the applied record
// lands the chain. Every step prints what an observer can see, so the
// same run is the manual QA of the lane.
func TestCaptureHappyPathWithTwoWrites(t *testing.T) {
	f := newCaptureFixture(t)
	fmt.Println("== workspace: repository", f.repo, "root", f.root)
	fmt.Printf("== before the capture: line %v head %v\n", f.line, f.node)
	handle, err := f.workspace.Prepare(t.Context(), f.request())
	requireOK(t, err)
	ask := f.preparedRecord(t)
	fmt.Printf("== admission sync (prepared): head=%v sourceV=%v range=%s/%d targets=%v\n",
		ask.Head, ask.SourceV.NodeID, ask.Range.Kind, ask.Range.PlanSeal.RowCount, handle.Targets)
	fmt.Printf("== pins: pre-image tree=%s base tree=%s spare line=%v\n",
		ask.PreImage.Tree, ask.PreObservation.BaseTree, handle.SpareLine)
	var head NodeID
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		head = idx.lines[f.line].Head
		return nil
	}))
	fmt.Printf("== shared line head after the admission sync: %v (unchanged: %v)\n", head, head == f.node)

	first := f.write(t, 1, "a.txt", "K1")
	fmt.Printf("== write 1 verified=%v old=%v new=%v\n", first.Verified(), first.Old, first.New)
	second := f.write(t, 2, "a.txt", "K2")
	fmt.Printf("== write 2 verified=%v new=%v\n", second.Verified(), second.New)
	fmt.Printf("== live file now: %q\n", f.read(t, "a.txt"))

	proof := f.proof(2, second)
	result, err := f.workspace.Post(t.Context(), CapturePostRequest{
		Seat: f.seat, Handle: handle, Proof: proof, Outcome: "completed",
	})
	requireOK(t, err)
	fmt.Printf("== stop proof: disposition=%s seal=%s last ordinal=%d\n",
		proof.Disposition, proof.SealID, proof.LastWriteOrdinal)
	fmt.Printf("== applied: node=%v line=%v generation=%d tool node K=%v pending=%v\n",
		result.Node, result.Line, result.Generation, result.ToolNode, result.Pending)
	applied := f.appliedAsk(t)
	fmt.Printf("== attribution: tool facts tree=%s paths=%v\n",
		applied.ToolFactsTree, captureTreePaths(t, f.store, applied.ToolFactsTree))
	fmt.Printf("== classification tree=%s paths=%v\n",
		applied.Observed.ClassificationTree, captureTreePaths(t, f.store, applied.Observed.ClassificationTree))
	fmt.Printf("== observation tree=%s tool image tree=%s\n",
		applied.Observed.ResultTree, applied.ToolImage.Tree)
	fmt.Printf("== node contents: tool node=%q visible node=%q\n",
		f.manifest(t, result.ToolNode)["a.txt"], f.manifest(t, result.Node)["a.txt"])
	var copyNode NodeID
	var generation uint64
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		state := idx.ext.copies[f.copyID]
		copyNode = state.Node
		generation = state.Generation
		return nil
	}))
	fmt.Printf("== copy after the capture: node=%v generation=%d line=%v\n",
		copyNode, generation, result.Line)
	if result.Node == 0 || result.ToolNode == 0 {
		t.Fatal("the capture installed no node")
	}
	if result.ToolNode != result.Node {
		t.Fatal("the verified image and the visible image differ although nothing changed")
	}
	if got := f.manifest(t, result.Node)["a.txt"]; got != "K2" {
		t.Fatalf("the visible node holds %q, want the last written bytes", got)
	}
	if copyNode != result.Node {
		t.Fatalf("the copy sits at %v, want the visible node %v", copyNode, result.Node)
	}
	if generation != 1 {
		t.Fatalf("the generation is %d, want the one of the copy", generation)
	}
	if head != f.node {
		t.Fatal("the preparation moved the shared line head")
	}
	facts := captureTreePaths(t, f.store, applied.ToolFactsTree)
	if len(facts) != 1 || facts[0] != "a.txt" {
		t.Fatalf("the tool facts hold %v, want only the written path", facts)
	}
	// The records survive a reopen: the log is the truth.
	reopenedStore := reopen(t, &operationFixture{store: f.store, root: f.repo})
	var reopened *AppliedAsk
	requireOK(t, reopenedStore.withReadIndex(t.Context(), func(idx *index) error {
		r, ok := idx.receipts[receiptKey{string(captureNodeOp(captureOperation, "applied")), "applied"}]
		if !ok {
			return errMissingRecord
		}
		decoded := &AppliedAsk{}
		if err := decodeCanonicalShape(r.ask, decoded); err != nil {
			return err
		}
		reopened = decoded
		return nil
	}))
	if reopened == nil || reopened.K != result.ToolNode {
		t.Fatalf("the reopened log holds %+v, want the applied record", reopened)
	}
	fmt.Printf("== reopened log: applied record K=%v tool facts tree=%s\n",
		reopened.K, reopened.ToolFactsTree)
}

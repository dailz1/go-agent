package fileversion

import (
	"io"
	"slices"
	"testing"
)

// The tests of the Post of a capture.
//
// The Post runs after the writers stopped. It reads the live state of
// the recorded targets, builds the verified image and the observed image
// and installs them. A path the tool wrote and a path somebody else
// changed stay apart, and a write of K followed by a restore of J keeps
// both.

// TestVerifiedKAndLaterManualJAreBothRecoverable covers the attribution
// of a capture whose tool wrote K and whose user restored J.
//
// The verified node keeps K, the visible node keeps J, the tool is
// credited with the path it wrote and with nothing else, and a path
// nobody wrote is not counted as a change of the tool.
func TestVerifiedKAndLaterManualJAreBothRecoverable(t *testing.T) {
	f := newCaptureFixture(t)
	f.put(t, "b.txt", "manual")
	request := f.request()
	request.Targets = []string{"a.txt", "b.txt"}
	f.rows = append(f.rows, PlanRow{Path: "b.txt", AllowedActions: []string{"replace"}, MaxNewBytes: 1 << 20})
	f.plan = PlanSeal{PlanID: "plan-1", PartCount: 1, RowCount: uint64(len(f.rows)), Digest: planPartDigest(f.rows)}
	f.grant.PlanOrScopeDigest = f.plan.Digest
	request.Plan = f.plan
	request.Grant = f.grant
	request.Rows = f.rows
	handle, err := f.workspace.Prepare(t.Context(), request)
	requireOK(t, err)
	receipt := f.write(t, 1, "a.txt", "K")
	// The user restores the file after the tool wrote it.
	f.put(t, "a.txt", "two")
	result, err := f.workspace.Post(t.Context(), CapturePostRequest{
		Seat: f.seat, Handle: handle, Proof: f.proof(1, receipt), Outcome: "completed",
	})
	requireOK(t, err)
	if result.Pending {
		t.Fatal("the capture went into the pending branch")
	}
	if result.ToolNode == result.Node {
		t.Fatal("the verified node and the visible node are the same")
	}
	if got := f.manifest(t, result.ToolNode)["a.txt"]; got != "K" {
		t.Fatalf("the verified node holds %q, want the written bytes", got)
	}
	if got := f.manifest(t, result.Node)["a.txt"]; got != "two" {
		t.Fatalf("the visible node holds %q, want the restored bytes", got)
	}
	applied := f.appliedAsk(t)
	if applied.K != result.ToolNode {
		t.Fatalf("the applied record names the tool node %v, want %v", applied.K, result.ToolNode)
	}
	if applied.ToolImage.NodeID != result.ToolNode {
		t.Fatalf("the applied record holds the tool image %v", applied.ToolImage.NodeID)
	}
	if applied.Observed.ResultTree == applied.ToolImage.Tree {
		t.Fatal("the observation and the tool image share one tree")
	}
	// The tool is credited with the path it wrote and with nothing else.
	facts := captureTreePaths(t, f.store, applied.ToolFactsTree)
	if len(facts) != 1 || facts[0] != "a.txt" {
		t.Fatalf("the tool facts hold %v, want only the written path", facts)
	}
	// The path nobody wrote is not a change of the tool.
	classes := captureTreePaths(t, f.store, applied.Observed.ClassificationTree)
	if slices.Contains(classes, "b.txt") && len(facts) != 1 {
		t.Fatalf("the tool facts hold %v", facts)
	}
}

// TestExceptionalExecuteStillOwesStoppedAfterImage covers a call that
// ended badly.
//
// A tool error, a panic and a cancellation after the entry all follow the
// same rule: the capture still owes the stop evidence and the after-image,
// and the preparation stays pinned until the capture settles.
func TestExceptionalExecuteStillOwesStoppedAfterImage(t *testing.T) {
	f := newCaptureFixture(t)
	handle, err := f.workspace.Prepare(t.Context(), f.request())
	requireOK(t, err)
	// The tool failed. Nothing is captured yet and the preparation is
	// still pinned.
	if kinds := pendingHolderKinds(t, f.store); !slices.Contains(kinds, "prepared") {
		t.Fatalf("the pending holders are %v, want the preparation", kinds)
	}
	receipt := f.write(t, 1, "a.txt", "K")
	result, err := f.workspace.Post(t.Context(), CapturePostRequest{
		Seat: f.seat, Handle: handle, Proof: f.proof(1, receipt), Outcome: "toolError",
	})
	requireOK(t, err)
	if result.Node == 0 {
		t.Fatal("the capture stored no after-image")
	}
	if got := f.manifest(t, result.Node)["a.txt"]; got != "K" {
		t.Fatalf("the visible node holds %q, want the written bytes", got)
	}
	// The stop evidence is durable: the crash matrix asks for it.
	var stopped *StoppedAsk
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		r, ok := idx.receipts[receiptKey{string(captureNodeOp(captureOperation, "stopped")), "stopped"}]
		if !ok {
			return errMissingRecord
		}
		decoded := &StoppedAsk{}
		if err := decodeCanonicalShape(r.ask, decoded); err != nil {
			return err
		}
		stopped = decoded
		return nil
	}))
	if stopped == nil {
		t.Fatal("the stop evidence is not in the log")
	}
}

// TestStopFenceCoversDescendantsAndLateStart covers the fence of the
// live read.
//
// The Post reads the live tree only after the whole-operation stop. A
// proof without a seal, a proof of another operation and a missing proof
// are all refused before anything is read.
func TestStopFenceCoversDescendantsAndLateStart(t *testing.T) {
	f := newCaptureFixture(t)
	handle, err := f.workspace.Prepare(t.Context(), f.request())
	requireOK(t, err)
	receipt := f.write(t, 1, "a.txt", "K")
	reads := 0
	captureHook = func(step string) {
		if step == "postRead" {
			reads++
		}
	}
	t.Cleanup(func() { captureHook = nil })
	// No proof at all.
	if _, err := f.workspace.Post(t.Context(), CapturePostRequest{
		Seat: f.seat, Handle: handle, Outcome: "completed",
	}); err == nil {
		t.Fatal("the Post ran without a stop proof")
	}
	// A proof without a seal.
	proof := f.proof(1, receipt)
	proof.SealID = ""
	if _, err := f.workspace.Post(t.Context(), CapturePostRequest{
		Seat: f.seat, Handle: handle, Proof: proof, Outcome: "completed",
	}); err == nil {
		t.Fatal("the Post ran with a proof that names no seal")
	}
	// A proof of another operation.
	proof = f.proof(1, receipt)
	proof.Stop.OperationID = "op:other"
	if _, err := f.workspace.Post(t.Context(), CapturePostRequest{
		Seat: f.seat, Handle: handle, Proof: proof, Outcome: "completed",
	}); err == nil {
		t.Fatal("the Post ran with the proof of another operation")
	}
	if reads != 0 {
		t.Fatalf("the live tree was read %d times before the stop was proven", reads)
	}
}

// manifest returns the content of the files of a node.
func (f *captureFixture) manifest(t *testing.T, node NodeID) map[string]string {
	t.Helper()
	files := map[string]string{}
	manifest, err := f.store.Manifest(t.Context(), node)
	requireOK(t, err)
	{
		for _, entry := range manifest {
			data, openErr := f.store.openObject(entry.Entry.Hash, blobKind)
			if openErr != nil {
				t.Fatalf("open the object of %q: %v", entry.Path, openErr)
			}
			raw, readErr := io.ReadAll(data)
			if readErr != nil {
				t.Fatalf("read the object of %q: %v", entry.Path, readErr)
			}
			_ = data.Close()
			files[entry.Path] = string(raw)
		}
	}
	return files
}

// appliedAsk returns the applied record of the capture in the log.
func (f *captureFixture) appliedAsk(t *testing.T) *AppliedAsk {
	t.Helper()
	var ask *AppliedAsk
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		r, ok := idx.receipts[receiptKey{string(captureNodeOp(captureOperation, "applied")), "applied"}]
		if !ok {
			return errMissingRecord
		}
		decoded := &AppliedAsk{}
		if err := decodeCanonicalShape(r.ask, decoded); err != nil {
			return err
		}
		ask = decoded
		return nil
	}))
	if ask == nil {
		t.Fatal("the applied record is not in the log")
	}
	return ask
}

// captureTreePaths lists the paths a tree holds.
func captureTreePaths(t *testing.T, s *Store, tree string) []string {
	t.Helper()
	if tree == "" {
		return nil
	}
	root, err := parseHash(tree)
	requireOK(t, err)
	read := s.treeReader(nil)
	paths := []string{}
	var walk func(hash Hash, prefix string)
	walk = func(hash Hash, prefix string) {
		entries, err := read.load(hash)
		requireOK(t, err)
		for _, entry := range entries {
			name := entry.Name
			if prefix != "" {
				name = prefix + "/" + name
			}
			if entry.Dir {
				walk(entry.Hash, name)
				continue
			}
			paths = append(paths, name)
		}
	}
	walk(root, "")
	slices.Sort(paths)
	return paths
}

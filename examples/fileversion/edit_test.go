package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/fileversion/host"
	"github.com/dailz1/go-agent/tool"
)

// recordingGate is a write gate that records the write it was asked to
// run and answers a receipt.
type recordingGate struct {
	writes int
	path   string
	data   []byte
}

// Write records the write and answers a receipt of the operation.
func (g *recordingGate) Write(_ context.Context, path string, content []byte) (fileversion.WriteReceipt, error) {
	g.writes++
	g.path, g.data = path, content
	blob := "blob-1"
	return fileversion.WriteReceipt{
		Operation: "op-1", Ordinal: uint64(g.writes), Path: path, Action: "replace", Status: "verified",
		New: &fileversion.FileState{Type: "regular", Blob: &blob, Size: uint64(len(content))},
	}, nil
}

// TestEditToolWritesOnlyThroughTheGate checks the refusals of the edit
// tool and the one way it writes: through the write gate of the
// operation, with the path among the approved targets.
func TestEditToolWritesOnlyThroughTheGate(t *testing.T) {
	lane := newEditLane()
	args := json.RawMessage(`{"path":"b.txt","content":"two"}`)
	if result, _ := lane.Tool.Execute(t.Context(), args); !result.IsError() || result.Content == "" {
		t.Fatalf("a call without an operation wrote or answered nothing: %+v", result)
	}
	uncovered := host.WithOperation(t.Context(), theOperation("edit", []string{"a.txt"}, &recordingGate{}))
	if result, _ := lane.Tool.Execute(uncovered, args); !result.IsError() {
		t.Fatalf("a call whose approval does not cover the path was not refused: %+v", result)
	}
	gate := &recordingGate{}
	covered := host.WithOperation(t.Context(), theOperation("edit", []string{"b.txt"}, gate))
	result, err := lane.Tool.Execute(covered, args)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.IsError() || gate.writes != 1 || gate.path != "b.txt" || string(gate.data) != "two" {
		t.Fatalf("the edit did not run through the gate: result %+v, gate %+v", result, gate)
	}
	if result.Content != "wrote b.txt: replace, ordinal 1, 3 bytes" {
		t.Fatalf("the edit answered %q", result.Content)
	}
	for _, bad := range []string{`{"path":"../escape","content":"x"}`, `{"path":"/abs","content":"x"}`, `{"path":"","content":"x"}`, `{"path":"b.txt"}`, `not json`} {
		if _, err := editTargets(json.RawMessage(bad)); err == nil {
			t.Fatalf("the arguments %s were accepted", bad)
		}
	}
	if targets, err := editTargets(args); err != nil || len(targets) != 1 || targets[0] != "b.txt" {
		t.Fatalf("editTargets: %v, %v", targets, err)
	}
	if err := lane.Policy.Validate(); err != nil {
		t.Fatalf("the policy of the edit tool is refused: %v", err)
	}
}

// TestEditStopperAnswersFromTheReceipts checks the stopping capability:
// an operation without a receipt never started, and an operation with a
// receipt joined its writers and names the ordinal and the content
// object of its last write.
func TestEditStopperAnswersFromTheReceipts(t *testing.T) {
	lane := newEditLane()
	proof, err := lane.stopper.VerifyStop(t.Context(), "op-none")
	if err != nil || proof.Disposition != fileversion.DispositionNeverStarted || proof.SealID == "" || proof.LastWriteOrdinal != 0 {
		t.Fatalf("an operation without a receipt: %+v, %v", proof, err)
	}
	gate := &recordingGate{}
	gate.Write(t.Context(), "b.txt", []byte("two"))
	lane.stopper.record(gate.receipt())
	joined, err := lane.stopper.VerifyStop(t.Context(), "op-1")
	if err != nil || joined.Disposition != fileversion.DispositionJoined || joined.LastWriteOrdinal != 1 ||
		joined.ReceiptBlob != "blob-1" || joined.Stop.OperationID != "op-1" {
		t.Fatalf("an operation with a receipt: %+v, %v", joined, err)
	}
}

// receipt returns the last receipt the gate answered.
func (g *recordingGate) receipt() fileversion.WriteReceipt {
	blob := "blob-1"
	return fileversion.WriteReceipt{Operation: "op-1", Ordinal: uint64(g.writes), New: &fileversion.FileState{Blob: &blob}}
}

// TestRefusingWriteGateRefuses checks that the write gate a policy of the
// example names refuses every write: the managed run installs the gate
// of the approved call, and a write that reaches the policy's own gate
// belongs to no approved call.
func TestRefusingWriteGateRefuses(t *testing.T) {
	_, err := refusingWriteGate{}.Write(t.Context(), "b.txt", []byte("two"))
	if !errors.Is(err, host.ErrWriteNotGranted) {
		t.Fatalf("the policy's own gate did not refuse: %v", err)
	}
}

// TestEditToolAsksForApproval checks the declaration the approval
// declaration check of the host reads.
func TestEditToolAsksForApproval(t *testing.T) {
	var registered tool.Tool = newEditLane().Tool
	if !registered.Info().RequiresApproval || registered.Info().Name != "edit_file" {
		t.Fatalf("the edit tool does not ask for an approval: %+v", registered.Info())
	}
}

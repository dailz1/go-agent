package main

// The known-target edit tool.
//
// The tool writes one file of the managed directory from a path and a
// full content. Its policy is KnownTargets: the extractor takes the one
// path out of the arguments, the approval of the owner binds the rows of
// that path, and the write runs through the write gate the managed
// execution injected with the operation. The tool holds no file write of
// its own: a call that reaches it without an operation, with a path the
// approval does not cover or without a gate writes nothing.
//
// The stopping capability of the tool is the return of the tool itself.
// The tool runs in the process of the call and starts no writer, so when
// Execute returned, every write it made came back with a receipt. The
// stopper answers the Post with the proof built from the last receipt of
// the operation: a call that wrote nothing never started.

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/fileversion/host"
	"github.com/dailz1/go-agent/tool"
)

// editToolName is the name the edit tool is announced under.
const editToolName = "edit_file"

// editMaxOutputBytes bounds the bytes one edit writes.
const editMaxOutputBytes = 1 << 20

// editLane is the edit tool together with the stopping capability that
// proves its writes stopped.
type editLane struct {
	// Tool is the known-target edit tool.
	Tool tool.Tool

	// Policy is the policy the tool is frozen with.
	Policy host.Policy

	stopper *editStopper
}

// newEditLane returns the edit tool and the policy it is frozen with.
func newEditLane() *editLane {
	stopper := &editStopper{last: map[fileversion.OperationID]fileversion.WriteReceipt{}}
	return &editLane{
		Tool:    editTool{stopper: stopper},
		stopper: stopper,
		Policy: host.Policy{
			Access:         host.KnownTargets,
			Targets:        editTargets,
			MaxOutputBytes: editMaxOutputBytes,
			Stopper:        stopper,
			Writes:         refusingWriteGate{},
		},
	}
}

// refusingWriteGate is the write gate a policy of the example names.
//
// The managed run installs the gate of the approved call into the
// operation the tool executes with, and the policy's own gate is never
// asked to write: a write that reaches it belongs to no approved call.
type refusingWriteGate struct{}

// Write refuses the write: the policy of the example grants no write of
// its own.
func (refusingWriteGate) Write(_ context.Context, path string, _ []byte) (fileversion.WriteReceipt, error) {
	return fileversion.WriteReceipt{}, fmt.Errorf("the policy of the example carries no write gate of its own and writes no %s: %w",
		path, host.ErrWriteNotGranted)
}

// editTargets extracts the path of one edit call.
func editTargets(args json.RawMessage) ([]string, error) {
	path, _, err := parseEditArgs(args)
	if err != nil {
		return nil, err
	}
	return []string{path}, nil
}

// editArgs are the parsed arguments of one edit call.
type editArgs struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// parseEditArgs reads the arguments of one edit call. Both the path and
// the content have to be present: an edit names the complete new content.
func parseEditArgs(args json.RawMessage) (string, string, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(args, &fields); err != nil {
		return "", "", fmt.Errorf("the arguments of the %s call are no JSON object: %w", editToolName, err)
	}
	if _, ok := fields["path"]; !ok {
		return "", "", fmt.Errorf("the %s call names no path", editToolName)
	}
	if _, ok := fields["content"]; !ok {
		return "", "", fmt.Errorf("the %s call names no content", editToolName)
	}
	var raw editArgs
	if err := json.Unmarshal(args, &raw); err != nil {
		return "", "", fmt.Errorf("the arguments of the %s call are no strings: %w", editToolName, err)
	}
	if raw.Path == "" || !cleanRelativePath(raw.Path) {
		return "", "", fmt.Errorf("the %s call names no clean relative path: %q", editToolName, raw.Path)
	}
	return raw.Path, raw.Content, nil
}

// cleanRelativePath reports whether a path is a clean relative path
// that stays inside the managed directory.
func cleanRelativePath(p string) bool {
	return p == path.Clean(p) && !path.IsAbs(p) && p != "." && p != ".." && !strings.HasPrefix(p, "../")
}

// editTool is the known-target edit tool.
type editTool struct {
	// stopper receives the receipts of the writes the tool made.
	stopper *editStopper
}

// Info announces the edit tool.
func (editTool) Info() tool.ToolInfo {
	parameters := tool.NewParameterSchema()
	parameters.Properties["path"] = tool.Param("string", "the relative path of the file inside the managed directory")
	parameters.Properties["content"] = tool.Param("string", "the complete new content of the file")
	parameters.Required = []string{"path", "content"}
	return tool.ToolInfo{
		Name:             editToolName,
		Description:      "writes one known file of the managed directory with its complete new content; every call needs the owner's approval of the exact path",
		Parameters:       parameters,
		RequiresApproval: true,
	}
}

// Execute writes the approved path through the write gate of the call.
//
// A call without an operation, a path the approval does not cover, a
// call without a gate and a refused write are soft results the model
// reads. A write that passes returns its receipt, and the receipt is
// what the stopping capability proves the stop with.
func (t editTool) Execute(ctx context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	path, content, err := parseEditArgs(args)
	if err != nil {
		return tool.NewErrorResult("%v", err), nil
	}
	op, err := host.OperationFromContext(ctx)
	if err != nil {
		return tool.NewErrorResult("the %s call carries no approved operation: the owner was not asked or refused the call", editToolName), nil
	}
	if !slices.Contains(op.Targets, path) {
		return tool.NewErrorResult("the approval of the %s call does not cover %q", editToolName, path), nil
	}
	if op.Write == nil {
		return tool.NewErrorResult("the %s call carries no write gate: nothing was written", editToolName), nil
	}
	receipt, err := op.Write.Write(ctx, path, []byte(content))
	if err != nil {
		return tool.NewErrorResult("the write of %q was refused: %v", path, err), nil
	}
	t.stopper.record(receipt)
	return tool.NewTextResult(fmt.Sprintf("wrote %s: %s, ordinal %d, %d bytes",
		path, receipt.Action, receipt.Ordinal, len(content))), nil
}

// editStopper proves that the writes of one edit call stopped.
//
// The tool runs in the process of the call and starts no writer: when
// Execute returned, its writes are over and each came back with a
// receipt. The stopper keeps the last receipt of each operation and
// builds the proof from it.
type editStopper struct {
	mu   sync.Mutex
	last map[fileversion.OperationID]fileversion.WriteReceipt
}

// record keeps the receipt of the last write of an operation.
func (s *editStopper) record(receipt fileversion.WriteReceipt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last[receipt.Operation] = receipt
}

// VerifyStop answers the proof of the stop of one operation.
//
// An operation with a receipt joined its writers and names the ordinal
// and the content object of its last write. An operation without a
// receipt never started: the call was refused or wrote nothing.
func (s *editStopper) VerifyStop(_ context.Context, op fileversion.OperationID) (fileversion.StopProof, error) {
	s.mu.Lock()
	receipt, wrote := s.last[op]
	s.mu.Unlock()
	proof := fileversion.StopProof{
		Stop: fileversion.StopEvidence{
			Method: "host", IssuerID: "fileversion-example", ExecutionDomain: "managed-run",
			ArmID: string(op), OperationID: op,
		},
		Disposition: fileversion.DispositionNeverStarted,
		SealID:      "edit:" + string(op),
	}
	if !wrote {
		return proof, nil
	}
	proof.Disposition = fileversion.DispositionJoined
	proof.LastWriteOrdinal = receipt.Ordinal
	if receipt.New != nil && receipt.New.Blob != nil {
		proof.ReceiptBlob = *receipt.New.Blob
	}
	return proof, nil
}

package host

// The manual acceptance of the approval layer.
//
// The test walks the real surface of a managed run over a scratch
// workspace and prints every step: the approval of a known-target edit,
// the preview with the captured edit list and its escaped paths, the Pre
// that consumes the grant, the write the write service accepts, the
// second Pre that is refused, the request that arrives before the
// round-start result is published and the read credential a new approval
// does not refresh.
//
// Run it in a real terminal:
//
//	go test -count=1 -run TestQAApproval -v ./fileversion/host

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/tool"
)

// TestQAApproval walks the approval layer of a managed run on a scratch
// workspace.
func TestQAApproval(t *testing.T) {
	f := newApprovalFixture(t, knownTargetsPolicy("a.txt"), true)
	f.session.preview = func(preview Preview) {
		fmt.Println("--- the preview the owner sees ---")
		fmt.Print(preview.String())
		fmt.Println("--- end of the preview ---")
	}
	f.session.approval = func(info tool.ToolInfo, args json.RawMessage) bool {
		fmt.Printf("the owner was asked about %q with %s\n", info.Name, string(args))
		return true
	}

	// A manual edit outside the agent. Its name carries a newline, so the
	// preview has to escape it.
	writeRunFile(t, f.work, "we\nird.txt", "manual")
	fmt.Println("=== the run starts and the round-start scan settles ===")
	run := f.startRun(t)
	result, err := run.WaitStart(t.Context())
	if err != nil {
		t.Fatalf("WaitStart: %v", err)
	}
	fmt.Printf("the round-start result published the node %v with the captured edits %v\n",
		result.Node, result.Manual)

	fmt.Println("=== the approval of a known-target edit ===")
	args := json.RawMessage(`{"path":"a.txt"}`)
	approved := run.Approval(tool.ToolInfo{Name: "writer", RequiresApproval: true}, args)
	fmt.Printf("the approval answered: %v\n", approved)
	if !approved {
		t.Fatal("the owner refused the approval")
	}

	fmt.Println("=== the Pre that follows consumes the grant ===")
	operation := &Operation{Registration: f.registration}
	consumed, err := run.ConsumeGrant(t.Context(), writerCall(args), operation)
	if err != nil {
		t.Fatalf("ConsumeGrant: %v", err)
	}
	fmt.Printf("the grant %q is bound to the call %q with the ordinal %d\n",
		consumed.Grant.GrantID, consumed.Call.CallID, consumed.Call.DispatchOrdinal)
	fmt.Printf("the grant covers the plan %q and the copy %q at generation %d\n",
		consumed.Grant.PlanOrScopeDigest, consumed.Grant.SourceC.CopyID, consumed.Grant.SourceC.Generation)
	for _, row := range consumed.Rows {
		fmt.Printf("the approved row covers %q with the actions %v\n", row.Path, row.AllowedActions)
	}

	fmt.Println("=== the write service accepts the write ===")
	seal, err := fileversion.SealPlanRows("plan-"+f.registration.ID, consumed.Rows)
	if err != nil {
		t.Fatalf("SealPlanRows: %v", err)
	}
	writeOperation := fileversion.OperationID(string(run.obligation.Obligation) + ":qa")
	handle, err := f.session.workspace.Prepare(t.Context(), fileversion.CaptureRequest{
		Seat:       run.seatOf(),
		Operation:  writeOperation,
		Obligation: run.obligation.Obligation,
		Copy:       consumed.Grant.SourceC,
		Call:       consumed.Call,
		Grant:      consumed.Grant,
		Base:       consumed.Grant.SourceV,
		Targets:    consumed.Targets,
		Rows:       consumed.Rows,
		Plan:       seal,
		Scope:      consumed.Scope,
		Limits:     fileversion.CaptureLimits{MaxPaths: 8, MaxWrites: 8, MaxFileBytes: 1 << 20},
		Stop: fileversion.StopEvidence{
			Method: "qa", IssuerID: "host", InstanceID: "qa-1",
			ExecutionDomain: "qa", ArmID: "qa", OperationID: writeOperation,
			Copy: consumed.Grant.SourceC,
		},
		Window:        fileversion.ScanWindow{Attempt: 1, StartUTCns: 1, EndUTCns: 2, ElapsedNS: 1},
		HostRunNo:     consumed.Grant.Request.HostRunNo,
		Description:   "the edit",
		DescriptionBy: "model",
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	fmt.Printf("the capture admitted the operation %q\n", handle.Operation)
	receipt, err := f.session.workspace.Replace(t.Context(), run.seatOf(), fileversion.WriteRequest{
		Operation: writeOperation,
		Ordinal:   1,
		Row:       consumed.Rows[0],
		Read:      consumed.Reads[0],
		Grant:     consumed.Grant,
		Limits:    fileversion.CaptureLimits{MaxPaths: 8, MaxWrites: 8, MaxFileBytes: 1 << 20},
		Data:      []byte("two"),
		Mode:      0o644,
	})
	if err != nil {
		t.Fatalf("Replace: %v", err)
	}
	fmt.Printf("the write service answered %q for %q\n", receipt.Status, receipt.Path)

	fmt.Println("=== the second Pre finds no grant ===")
	second, err := run.ConsumeGrant(t.Context(), writerCall(args), operation)
	fmt.Printf("the second Pre answered %v: %v\n", second.Grant.GrantID, err)
	if err == nil {
		t.Fatal("the second Pre consumed the grant of the first one")
	}

	fmt.Println("=== a new approval does not refresh an obsolete read ===")
	read, err := run.ReadPath(t.Context(), "a.txt")
	if err != nil {
		t.Fatalf("ReadPath: %v", err)
	}
	fmt.Printf("the read of %q issued the credential %q\n", read.Path, read.Credential.ReadID)
	writeRunFile(t, f.work, "a.txt", "three")
	if !run.Approval(tool.ToolInfo{Name: "writer", RequiresApproval: true}, args) {
		t.Fatal("the owner refused the second approval")
	}
	stale := run.CheckRead(t.Context(), read.Credential)
	fmt.Printf("the credential of the first read is %v\n", stale)
	if stale == nil {
		t.Fatal("the obsolete credential is still valid")
	}

	fmt.Println("=== a request that arrives before the round-start result is published ===")
	late, err := f.session.NewRun(RunRequest{ThreadID: "th-unknown", Input: "hello", HostRequestID: "req-qa"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for range late.Stream(t.Context()) {
		}
	}()
	<-finished
	answer := late.Approval(tool.ToolInfo{Name: "writer", RequiresApproval: true}, args)
	fmt.Printf("the approval of the run without an opening answered: %v\n", answer)
	if answer {
		t.Fatal("the run without an opening was approved")
	}
}

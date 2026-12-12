package host

// The tool hook adapter of a managed run.
//
// The kernel's execution hook cannot replace the context the tool
// executes with: the kernel calls Execute itself, with the round's
// context. The adapter therefore hands the operation to the run's private
// serial call slot, and the managed execution wrapper injects it into the
// context the tool runs with.
//
// The Pre of a call runs in a fixed order. The same-round guard and the
// live context of the call come first, then the policy of the frozen
// registration, the stopping capability, the bounds and the physical
// reservation, then the approval of the owner, and the seat's Prepare
// comes last. Everything that can refuse the call is checked before the
// capture is prepared: a prepared record is a pending work that only a
// Post or the sealing of the finishing work may settle.
//
// The Post of a call runs after Execute. It seals the writer admission
// and obtains the stop proof first, and only then the live state of the
// original targets is read. The Post never returns a refusal: a stop
// that is not confirmed, a capture that fails and an apply that fails are
// hard errors, and they leave the pending work where it is.
//
// The cancellation gap is the case the kernel leaves open: it calls the
// tool itself, and a Pre that ends the round never reaches the Post. The
// prepared record of such a call belongs to the finishing work of the
// run. The host side seals it when the writers never started, and it
// never executes it.
//
// The switch is the case the hook stays out of: a model-initiated switch
// uses the seat of the running turn and the switch operation owns its own
// capture. The generic hook adds no second capture and takes no second
// lock for it.

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"sync"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
)

// hookStep is the seam of the adapter. A test observes the steps of the
// hook and may end the round between them.
var hookStep = func(step string) {}

// pendingCapture is the prepared record of one call in flight.
//
// The record is the pending work of the call: it is settled by the Post
// of the call, and by the sealing of the finishing work when the call
// never reached its Post.
type pendingCapture struct {
	// handle is what the seat's Prepare admitted.
	handle fileversion.CaptureHandle

	// seat is the seat the call ran under.
	seat *fileversion.Seat

	// operation is the operation the capture belongs to.
	operation fileversion.OperationID

	// stopper proves that the writers of the call stopped.
	stopper Stopper

	// owed reports that the session still owes this record: neither the
	// Post of the call nor the finishing work of the run could settle
	// it. A record that is owed keeps the session open.
	owed bool
}

// setPending records the prepared record of the call in flight.
func (r *Run) setPending(pending *pendingCapture) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pending = pending
}

// owePending marks the prepared record as work the session still owes.
//
// The record is not lost: the finishing work of the run settles it, and
// the session refuses to close while it is outstanding.
func (r *Run) owePending(pending *pendingCapture) {
	r.mu.Lock()
	if pending.owed {
		r.mu.Unlock()
		return
	}
	pending.owed = true
	r.mu.Unlock()
	r.session.oweCapture()
}

// settlePending reports that a prepared record was settled.
func (r *Run) settlePending(pending *pendingCapture) {
	r.mu.Lock()
	owed := pending.owed
	pending.owed = false
	r.mu.Unlock()
	if owed {
		r.session.settleCapture()
	}
}

// takePending forgets the prepared record of the call in flight and
// returns it.
func (r *Run) takePending() *pendingCapture {
	r.mu.Lock()
	defer r.mu.Unlock()
	pending := r.pending
	r.pending = nil
	return pending
}

// PendingCapture returns the prepared record the run still owes.
//
// A record that is still here belongs to the finishing work of the run:
// the call was admitted and never reached its Post.
func (r *Run) PendingCapture() (fileversion.CaptureHandle, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending == nil {
		return fileversion.CaptureHandle{}, false
	}
	return r.pending.handle, true
}

// MarkSwitchCall marks the run as running the switch operation.
//
// The switch path of the host owns the capture of a switch and the
// approval of it. The generic hook admits the call and stays out of the
// capture: it prepares no second record and it takes no second lock.
func (r *Run) MarkSwitchCall() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.switching = true
}

// switchCallNow reports that the run runs the switch operation.
func (r *Run) switchCallNow() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.switching
}

// preHook is the Pre phase of the tool hook.
//
// The order of the checks is the order of the capture contract: the
// guard of the round and the live context of the call, the policy of the
// frozen registration, the stopping capability, the bounds and the
// physical reservation, the approval of the owner, and the preparation of
// the seat. A refusal is the answer to a call the run does not admit: the
// kernel turns it into a tool result the model reads, and the tool does
// not run.
func (r *Run) preHook(ctx context.Context, call agent.ToolHookCall) (string, error) {
	// The slot starts empty: the operation of an earlier call and the
	// prepared record of an earlier attempt are never reused.
	r.slot.reset()
	if _, owed := r.PendingCapture(); owed {
		// The run still owes a prepared record. A record that is not
		// settled is never overwritten by a later call: the finishing
		// work of the run owns it.
		return refusalOf(fmt.Errorf("fileversion/host: the run still owes a prepared record: %w",
			fileversion.ErrPendingWork)), nil
	}
	if err := r.guardCall(ctx, call); err != nil {
		return refusalOf(err), nil
	}
	start, err := r.WaitStart(ctx)
	if err != nil {
		return "", fmt.Errorf("fileversion/host: the round-start result is not published: %w", err)
	}
	if err := r.checkStartContext(ctx, start); err != nil {
		return refusalOf(err), nil
	}
	op, err := r.gate.Admit(ctx, call.Name, call.Args)
	if err != nil {
		return refusalOf(err), nil
	}
	if err := CheckApprovalDeclaration(op.Registration); err != nil {
		return refusalOf(err), nil
	}
	policy := op.Registration.Policy
	if policy.Access == UnknownWrites {
		return refusalOf(fmt.Errorf("fileversion/host: the registration %q writes a set it does not name and the direct tool lane cannot confine it: %w",
			op.Registration.ID, ErrConfinementUnavailable)), nil
	}
	if writesWorkspace(policy) {
		if err := checkStopCapability(op.Registration); err != nil {
			return refusalOf(err), nil
		}
	}
	if r.switchCallNow() {
		// The switch operation owns its capture and its approval: the
		// hook hands the operation over and prepares nothing.
		r.slot.set(op)
		hookStep("switch")
		return "", nil
	}
	consumed, err := r.consumeApproval(ctx, call, op)
	if err != nil {
		return refusalOf(err), nil
	}
	if !writesWorkspace(policy) {
		// The call changes nothing of the workspace: there is nothing to
		// capture, and the operation of the call is all it gets.
		r.slot.set(op)
		hookStep("pre")
		return "", nil
	}
	pending, err := r.prepareCapture(ctx, op, consumed, start)
	if err != nil {
		return refusalOf(err), nil
	}
	r.slot.set(op)
	r.setPending(pending)
	hookStep("pre")
	return "", nil
}

// postHook is the Post phase of the tool hook.
//
// The stop comes first: the live state of the original targets is read
// only after the writers of the call stopped. The Post never returns a
// refusal, so the result of the tool stays the result of the tool: a
// soft error, a Go error and an empty success all keep their own shape.
//
// The kernel calls the Post even when the execution context was
// cancelled, so the stop and the capture run on a context that is not
// cancelled: a call that was cancelled after it entered its execution
// still has to record its actual effect.
//
// A hard error leaves pending work: the prepared record goes back to the
// run, and the finishing work of the run settles it.
func (r *Run) postHook(ctx context.Context, call agent.ToolHookCall) (string, error) {
	pending := r.takePending()
	r.slot.reset()
	if pending == nil {
		// Nothing was prepared for this call: it touched no path the
		// run had to capture.
		return "", nil
	}
	work := context.WithoutCancel(ctx)
	proof, err := r.stopProof(work, pending)
	if err != nil {
		r.setPending(pending)
		r.owePending(pending)
		return "", fmt.Errorf("fileversion/host: the writers of the call %q did not stop: %w", call.CallID, err)
	}
	err = r.session.withProject(func() error {
		var err error
		_, err = r.session.workspace.Post(work, fileversion.CapturePostRequest{
			Seat:    pending.seat,
			Handle:  pending.handle,
			Proof:   proof,
			Outcome: outcomeOf(call, ctx),
		})
		return err
	})
	if err != nil {
		r.setPending(pending)
		r.owePending(pending)
		return "", fmt.Errorf("fileversion/host: the capture of the call %q did not settle: %w", call.CallID, err)
	}
	r.settlePending(pending)
	hookStep("post")
	return "", nil
}

// guardCall checks the same-round guard and the live context of a call.
//
// The real guard belongs to the request machine of row 34: it binds the
// call to the attempt of the round and to the environment the round
// published. Until it is wired, the guard refuses the call of another
// thread and the call of a switched reply. The attempt of the round is
// checked by the approval layer: the grant of the call carries it.
func (r *Run) guardCall(ctx context.Context, call agent.ToolHookCall) error {
	if call.ThreadID != "" && call.ThreadID != r.session.thread {
		return fmt.Errorf("fileversion/host: the call %q belongs to the thread %q, the run serves %q: %w",
			call.CallID, call.ThreadID, r.session.thread, ErrNotWired)
	}
	if r.approvals.switchedNow() {
		return fmt.Errorf("fileversion/host: the reply switched lines: %w", ErrSwitched)
	}
	return nil
}

// consumeApproval consumes the grant of the call.
//
// A call that writes needs a grant: the approval of the owner is one use,
// and only the Pre that follows it may consume it. A call that writes
// nothing needs no grant, and a grant that waits for it is consumed all
// the same, because an unused grant never survives the next request.
func (r *Run) consumeApproval(ctx context.Context, call agent.ToolHookCall, op *Operation) (ConsumedGrant, error) {
	_, ok := r.approvals.pendingApproval()
	if !ok {
		if writesWorkspace(op.Registration.Policy) {
			return ConsumedGrant{}, fmt.Errorf("fileversion/host: the call %q holds no grant: %w",
				call.CallID, ErrGrantMissing)
		}
		return ConsumedGrant{}, nil
	}
	return r.ConsumeGrant(ctx, call, op)
}

// prepareCapture admits the call at the seat and returns the prepared
// record of the call.
//
// The request carries the frozen facts of the call: the grant it was
// admitted with, the rows of the approved plan, the scope of the
// operation and the bounds the call works under.
func (r *Run) prepareCapture(ctx context.Context, op *Operation, consumed ConsumedGrant,
	start StartResult) (*pendingCapture, error) {
	seat := r.seatOf()
	if seat == nil {
		return nil, fmt.Errorf("fileversion/host: the run holds no seat: %w", ErrNotWired)
	}
	if len(consumed.Rows) == 0 {
		return nil, fmt.Errorf("fileversion/host: the call approves no path: %w", ErrInvalidPolicy)
	}
	plan, err := fileversion.SealPlanRows("plan-"+op.Registration.ID, consumed.Rows)
	if err != nil {
		return nil, err
	}
	if plan.Digest != consumed.Grant.PlanOrScopeDigest {
		return nil, fmt.Errorf("fileversion/host: the plan of the call is not the plan of the approval: %w",
			ErrGrantMismatch)
	}
	state, err := r.session.copyState(ctx)
	if err != nil {
		return nil, err
	}
	operation := r.captureOperation(consumed)
	limits := captureLimits(op.Registration.Policy, len(consumed.Rows))
	request := fileversion.CaptureRequest{
		Seat:          seat,
		Operation:     operation,
		Obligation:    r.obligationOf(),
		Copy:          state,
		Call:          consumed.Call,
		Grant:         consumed.Grant,
		Base:          fileversion.VersionRef{LineID: start.Line, NodeID: start.Node},
		Targets:       consumed.Targets,
		Rows:          consumed.Rows,
		Scope:         r.approvals.frozenScope(),
		Plan:          plan,
		Limits:        limits,
		Stop:          r.stopEvidence(operation, state),
		HostRunNo:     r.hostRunNo(),
		Description:   "",
		DescriptionBy: "host",
		Window:        start.Window,
	}
	var handle fileversion.CaptureHandle
	err = r.session.withProject(func() error {
		var err error
		handle, err = r.session.workspace.Prepare(ctx, request)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("fileversion/host: the call was not admitted: %w", err)
	}
	// Every live change of the call goes through the write service: the
	// gate of the call carries the row, the read credential and the
	// grant of the approval.
	op.Write = &writeGate{
		run:       r,
		operation: operation,
		grant:     consumed.Grant,
		rows:      consumed.Rows,
		reads:     consumed.Reads,
		limits:    limits,
	}
	return &pendingCapture{
		handle:    handle,
		seat:      seat,
		operation: operation,
		stopper:   op.Registration.Policy.Stopper,
	}, nil
}

// captureOperation names the operation of one call.
//
// The name carries the duty and the ordinal of the call, so two calls of
// one duty never share an operation and a retry of the same call does.
func (r *Run) captureOperation(consumed ConsumedGrant) fileversion.OperationID {
	return fileversion.OperationID(string(r.obligationOf()) + ":call:" +
		strconv.FormatUint(consumed.Call.DispatchOrdinal, 10))
}

// obligationOf returns the duty the run serves.
func (r *Run) obligationOf() fileversion.ObligationID {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.obligation.Obligation
}

// stopEvidence is the stop evidence the call is armed with.
//
// The arming names the operation and the copy the call acts on: the file
// side compares both with what it recorded before it reads anything.
func (r *Run) stopEvidence(operation fileversion.OperationID, state fileversion.CopyState) fileversion.StopEvidence {
	return fileversion.StopEvidence{
		Method:          "host",
		IssuerID:        r.session.holderID,
		InstanceID:      strconv.FormatUint(r.hostRunNo(), 10),
		ExecutionDomain: "managed-run",
		ArmID:           string(operation),
		OperationID:     operation,
		Copy:            state,
	}
}

// stopProof obtains the proof that the writers of the call stopped.
//
// The proof has to belong to the operation the host asked about: a proof
// of another operation describes another writer.
func (r *Run) stopProof(ctx context.Context, pending *pendingCapture) (fileversion.StopProof, error) {
	if pending.stopper == nil {
		return fileversion.StopProof{}, fmt.Errorf("fileversion/host: the call holds no stopping capability: %w",
			ErrStopUnconfirmed)
	}
	proof, err := pending.stopper.VerifyStop(ctx, pending.operation)
	if err != nil {
		return fileversion.StopProof{}, fmt.Errorf("the stopping capability failed: %w: %w",
			ErrStopUnconfirmed, err)
	}
	if proof.Stop.OperationID != "" && proof.Stop.OperationID != pending.operation {
		return fileversion.StopProof{}, fmt.Errorf("fileversion/host: the stop proof belongs to the operation %q: %w",
			proof.Stop.OperationID, fileversion.ErrOperationMismatch)
	}
	return proof, nil
}

// sealPendingCapture settles a prepared record whose call never reached
// its Post.
//
// The kernel calls the tool itself, and a Pre that ends the round never
// reaches the Post: a call that was admitted and then cancelled leaves a
// prepared record behind. The host side seals it when the writers never
// started, and it never executes it. A call whose writer really ran is
// not sealed here: the finishing work of the run joins the real writer.
func (r *Run) sealPendingCapture(ctx context.Context) error {
	pending := r.takePending()
	if pending == nil {
		return nil
	}
	proof, err := r.stopProof(ctx, pending)
	if err != nil {
		r.setPending(pending)
		r.owePending(pending)
		return err
	}
	if proof.Disposition != fileversion.DispositionNeverStarted || r.slot.enteredNow() {
		// The writer really ran: the finishing work joins it.
		r.setPending(pending)
		r.owePending(pending)
		return nil
	}
	if err := r.session.workspace.SealNeverStarted(ctx, pending.handle, proof); err != nil {
		r.setPending(pending)
		r.owePending(pending)
		return fmt.Errorf("fileversion/host: the preparation of the call was not sealed: %w", err)
	}
	r.settlePending(pending)
	return nil
}

// outcomeOf names how the call ended.
//
// The outcome is what the host observed: a tool that failed, a tool that
// was cancelled and a tool that succeeded. A panic is never inferred
// from the text of a result: the kernel turns a panic into an error
// result, and that is an ordinary failed call.
func outcomeOf(call agent.ToolHookCall, ctx context.Context) string {
	if call.Err != nil {
		return "toolError"
	}
	if call.Result != nil && call.Result.IsError() {
		return "toolError"
	}
	if ctx.Err() != nil {
		return "cancelled"
	}
	return "completed"
}

// checkStopCapability checks that the registration can prove that the
// writers of a call stopped.
//
// A registration that writes without the capability may never close its
// capture, so the call is refused before it runs.
func checkStopCapability(registration Registration) error {
	if registration.Policy.Stopper == nil {
		return fmt.Errorf("fileversion/host: the registration %q holds no stopping capability: %w",
			registration.ID, ErrStopUnconfirmed)
	}
	return nil
}

// writesWorkspace reports whether the policy of a registration lets the
// call change the workspace.
func writesWorkspace(policy Policy) bool {
	return policy.Access == KnownTargets || policy.Access == UnknownWrites
}

// captureLimits are the bounds one capture operation works under.
//
// The paths are the approved ones and the writes are bounded by them: a
// call writes every approved path once. The file bytes are bounded by
// the output bound of the policy.
func captureLimits(policy Policy, paths int) fileversion.CaptureLimits {
	paths64 := int64(paths)
	return fileversion.CaptureLimits{
		MaxPaths:          paths64,
		MaxWrites:         paths64,
		MaxFileBytes:      policy.MaxOutputBytes,
		MaxStageBytes:     policy.MaxOutputBytes,
		MaxPublishedBytes: policy.MaxOutputBytes,
		MaxRecoveryBytes:  policy.MaxOutputBytes,
	}
}

// refusalOf renders an error as the refusal of a call.
//
// The refusal reaches the model as a tool result: the call does not run,
// and the model reads why.
func refusalOf(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// writeGate is the write gate of one call.
//
// Every live change of the call goes through the write service of the
// version layer. The gate holds the approved row of the path, the read
// credential the row was built from and the one-use grant of the call, so
// a write that no approval covers never reaches the tree.
type writeGate struct {
	// run is the run the call belongs to.
	run *Run

	// operation is the operation the writes belong to.
	operation fileversion.OperationID

	// grant is the one-use authorization of the call.
	grant fileversion.Grant

	// rows are the approved rows of the call.
	rows []fileversion.PlanRow

	// reads are the read credentials the rows were built from.
	reads []fileversion.ReadCredential

	// limits are the bounds of the operation.
	limits fileversion.CaptureLimits

	// mu guards the ordinal.
	mu sync.Mutex

	// ordinal counts the writes of the call.
	ordinal uint64
}

// Write runs one approved write through the write service.
func (g *writeGate) Write(ctx context.Context, path string, content []byte) (fileversion.WriteReceipt, error) {
	row, ok := rowOfPath(g.rows, path)
	if !ok {
		return fileversion.WriteReceipt{}, fmt.Errorf("fileversion/host: the approval of the call does not cover %q: %w",
			path, ErrGrantMismatch)
	}
	read, ok := readOfPath(g.reads, path)
	if !ok {
		return fileversion.WriteReceipt{}, fmt.Errorf("fileversion/host: the call holds no read credential for %q: %w",
			path, ErrStaleRead)
	}
	if err := g.run.CheckRead(ctx, read); err != nil {
		return fileversion.WriteReceipt{}, err
	}
	action := "replace"
	if row.ExpectedF.Type == "absent" {
		action = "create"
	}
	if !slices.Contains(row.AllowedActions, action) {
		return fileversion.WriteReceipt{}, fmt.Errorf("fileversion/host: the approval of %q does not allow %q: %w",
			path, action, ErrInvalidPolicy)
	}
	g.mu.Lock()
	g.ordinal++
	ordinal := g.ordinal
	g.mu.Unlock()
	seat := g.run.seatOf()
	if seat == nil {
		return fileversion.WriteReceipt{}, fmt.Errorf("fileversion/host: the run holds no seat: %w", ErrNotWired)
	}
	request := fileversion.WriteRequest{
		Operation: g.operation,
		Ordinal:   ordinal,
		Row:       row,
		Read:      read,
		Grant:     g.grant,
		Limits:    g.limits,
		Data:      content,
		Mode:      row.ExpectedF.Mode,
	}
	var receipt fileversion.WriteReceipt
	err := g.run.session.withProject(func() error {
		var err error
		if action == "create" {
			receipt, err = g.run.session.workspace.Create(ctx, seat, request)
			return err
		}
		receipt, err = g.run.session.workspace.Replace(ctx, seat, request)
		return err
	})
	return receipt, err
}

// rowOfPath returns the approved row of one path.
func rowOfPath(rows []fileversion.PlanRow, path string) (fileversion.PlanRow, bool) {
	for _, row := range rows {
		if row.Path == path {
			return row, true
		}
	}
	return fileversion.PlanRow{}, false
}

// readOfPath returns the read credential of one path.
func readOfPath(reads []fileversion.ReadCredential, path string) (fileversion.ReadCredential, bool) {
	for _, read := range reads {
		if read.Path == path {
			return read, true
		}
	}
	return fileversion.ReadCredential{}, false
}

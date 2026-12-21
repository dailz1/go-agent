package host

// The establishment and the finishing work of the managed run.
//
// The establishment proves that the invocation entered the session: the
// direct request of a round or the exit credential of the kernel. The
// finishing work joins the invocation and the round-start scan, records the
// end of the duty, gives the seat back and publishes the savepoint. A
// caller that stops waiting for it does not cancel it.

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/store"
)

// markDirectRequest records the witness of a direct request.
//
// The kernel asks for the round context only after it opened the thread
// session of the run, so the request itself proves that the invocation
// entered the session.
func (r *Run) markDirectRequest(ctx context.Context) error {
	return r.establish(ctx, "directRequest")
}

// establish records that the invocation entered the session.
//
// The witness is the direct request of the round or the exit credential of
// the kernel. The record that proves the invocation is the unique run start
// at or after the revision the thread had before the invocation; its
// payload belongs to the kernel and is never decoded.
func (r *Run) establish(ctx context.Context, witness string) error {
	r.establishMu.Lock()
	defer r.establishMu.Unlock()
	if r.establishedNow() {
		return nil
	}
	r.mu.Lock()
	duty := r.obligation
	r.mu.Unlock()
	// A duty that an interrupted attempt established keeps its
	// establishment: the takeover continues the duty instead of proving it
	// a second time.
	established, err := r.dutyEstablished(ctx)
	if err != nil {
		return err
	}
	if established {
		r.markEstablished()
		return nil
	}
	identity, err := r.sessionStart(ctx)
	if err != nil {
		return err
	}
	err = r.session.withProject(func() error {
		_, err := r.session.workspace.RecordExecution(ctx, fileversion.ExecutionRecord{
			Operation:   fileversion.OperationID(string(duty.Obligation) + ":established"),
			Obligation:  duty.Obligation,
			Kind:        "established",
			Owner:       duty.Owner,
			Start:       duty.Start,
			Witness:     witness,
			KernelRunID: identity,
		})
		return err
	})
	if err != nil {
		return err
	}
	r.markEstablished()
	return nil
}

// dutySwitched reports whether a switch commit moved the copy of the duty
// of the run. The ledger decides: a latch the host set on its own is not
// a switched duty.
func (r *Run) dutySwitched(ctx context.Context) (bool, error) {
	r.mu.Lock()
	duty := r.obligation
	r.mu.Unlock()
	if duty.Obligation == "" {
		return false, nil
	}
	var switched bool
	err := r.session.withProject(func() error {
		var err error
		switched, err = r.session.workspace.DutySwitched(ctx, duty.Obligation)
		return err
	})
	return switched, err
}

// closeSwitchedDuty closes the duty of a run whose reply switched the copy.
//
// The switch commit moved the copy of the duty and is the file side of
// the run: the duty was established and its run joined, and it closes
// with the switched reason instead of a savepoint. An end scan against
// the opening of the run would read the switched tree as a change and
// move the line the switch left where it was. A failure is a save
// failure: the duty stays open for the recovery, and nothing is saved
// over the switched tree.
func (r *Run) closeSwitchedDuty(ctx context.Context) {
	r.mu.Lock()
	duty := r.obligation
	r.mu.Unlock()
	if duty.Obligation == "" {
		return
	}
	state, err := r.session.copyState(ctx)
	if err != nil {
		r.setSaveError(err)
		return
	}
	err = r.session.withProject(func() error {
		return r.session.workspace.CloseObligation(ctx, fileversion.CloseObligationRequest{
			Operation:  r.finishOperation(duty),
			Obligation: duty.Obligation,
			Owner:      duty.Owner,
			LastC:      state,
			SaveOp:     fileversion.SaveOperation(duty.Obligation),
			Reason:     fileversion.FinishSwitched,
		})
	})
	if err != nil {
		r.setSaveError(err)
		return
	}
	r.setSavepoint(SavepointResult{Reason: "a reply switched lines: the switch commit is the file side of the run"})
}

// handoffBranchIntents hands the branch intents the reply registered over
// to their second phase.
//
// The handoff record is written once the duty finished: the version
// layer checks that the run of the duty exited and that its end save is
// the record the handoff names, so a model intent becomes materializable
// exactly when the run's save settled. The seat is not handed over here
// (the run never released the copy for the intent); the finishing work
// gives the seat back after this. A handoff the ledger refuses is a save
// failure of the run: the intent stays in its intent stage for the
// recovery lane, and the owner learns it through WaitSaved.
func (r *Run) handoffBranchIntents(ctx context.Context) {
	r.mu.Lock()
	intents := append([]fileversion.OperationID(nil), r.branchIntents...)
	duty := r.obligation
	r.mu.Unlock()
	if len(intents) == 0 || duty.Obligation == "" {
		return
	}
	state, err := r.session.copyState(ctx)
	if err != nil {
		r.setSaveError(err)
		return
	}
	endSave := fileversion.RecordRef{Op: string(r.finishOperation(duty)), Step: "obligation_finish"}
	for _, intent := range intents {
		_, err := handoffBranch(ctx, r.session.workspace, fileversion.BranchHandoff{
			Intent:     intent,
			Owner:      duty.Owner,
			SourceC:    state,
			EndSaveRef: &endSave,
		})
		if err != nil {
			r.setSaveError(fmt.Errorf("fileversion/host: the branch intent %q the reply registered was not handed over: %w", intent, err))
			return
		}
	}
}

// markEstablished records that the invocation entered the session.
func (r *Run) markEstablished() {
	r.mu.Lock()
	r.established = true
	r.mu.Unlock()
	close(r.establishedCh)
}

// dutyEstablished reports that the duty of the run is established already.
func (r *Run) dutyEstablished(ctx context.Context) (bool, error) {
	r.mu.Lock()
	duty := r.obligation
	r.mu.Unlock()
	if duty.Obligation == "" {
		return false, nil
	}
	var ledger fileversion.LedgerState
	err := r.session.withProject(func() error {
		var err error
		ledger, err = r.session.ledger.ReadLedger(ctx)
		return err
	})
	if err != nil {
		return false, err
	}
	for _, obligation := range ledger.Obligations {
		if obligation.Obligation == duty.Obligation {
			return obligation.Established, nil
		}
	}
	return false, nil
}

// sessionStart returns the identity of the one session record that proves
// the invocation.
//
// The record is the unique run start at or after the revision the thread
// had before the invocation. The host uses the identity of the record alone
// and never decodes its payload.
func (r *Run) sessionStart(ctx context.Context) (string, error) {
	r.mu.Lock()
	head := r.headBefore
	r.mu.Unlock()
	records, err := r.session.store.Store.History(ctx, r.request.ThreadID, head)
	if err != nil {
		return "", err
	}
	var found []store.Record
	for _, record := range records {
		if record.Kind == store.KindRunStarted {
			found = append(found, record)
		}
	}
	if len(found) != 1 {
		return "", fmt.Errorf("fileversion/host: the thread %q holds %d run starts at or after the revision %d, want exactly one: %w",
			r.request.ThreadID, len(found), head, ErrAmbiguousEstablishment)
	}
	r.rememberSessionProof(found[0])
	return found[0].ID, nil
}

// rememberSessionProof records the session record that proves the
// invocation.
//
// The host keeps the identity of the record alone: it never decodes the
// payload of the kernel.
func (r *Run) rememberSessionProof(record store.Record) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessionProof = &fileversion.SessionRef{
		Thread:   r.session.threadRef(),
		Seq:      uint64(record.Seq),
		RecordID: record.ID,
		Kind:     record.Kind,
		Schema:   uint64(record.Schema),
	}
}

// finish performs the finishing work of the run.
//
// The work joins the invocation and the round-start scan, joins the real
// writers, records the end of the duty, saves the round and gives the
// seat back. It is not cancelled by the caller: a caller that stops
// waiting for it does not cancel the cleanup.
//
// The order is fixed. The invocation, the round-start worker and the real
// writers are joined first, the opening is committed or preserved, and
// only then does the independent end-of-round scan run and the savepoint
// frame close the duty. Nothing is released before that.
func (r *Run) finish(ctx context.Context, class string) {
	work := context.WithoutCancel(ctx)
	r.mu.Lock()
	if r.finishing {
		r.mu.Unlock()
		return
	}
	r.finishing = true
	running := r.scanRunning
	token := r.token
	r.mu.Unlock()

	// The exit credential is the second witness: it proves that the
	// invocation entered the session even when the model was never called.
	if token != nil {
		if err := r.establish(work, "exitToken"); err != nil {
			r.setSaveError(err)
			if errors.Is(err, ErrAmbiguousEstablishment) {
				r.markAmbiguous()
			}
		}
	}
	// The invocation is over: a scan that waits for an establishment that
	// never comes gives up and publishes nothing.
	close(r.over)
	// The run is over: the grant and every read credential of the run
	// leave nothing usable behind.
	r.approvals.lapse()
	if !running {
		// The scan never started: the barrier is completed here, so the
		// waiters of the run are woken instead of waiting forever.
		r.barrier.complete(StartResult{}, fmt.Errorf("fileversion/host: the run never started: %w", ErrStartScanFailed))
		close(r.scanDone)
	}
	<-r.scanDone
	// The real writers are joined before anything is released.
	if err := r.joinWriters(work); err != nil {
		r.setSaveError(err)
	}
	r.recordExit(work, class)
	frozen := r.frozenByNow() != ""
	if class == ExitCancelledReadOnly {
		r.mu.Lock()
		r.cancelledReadOnly = true
		r.mu.Unlock()
	}
	if !r.establishedNow() && !frozen {
		// A frozen duty closes through its redirect: the redirect proves
		// the exception and carries the completion into the frame.
		reason := fileversion.FinishSetupNotEstablished
		if class == ExitCancelledReadOnly {
			reason = fileversion.FinishCancelledReadOnlyResume
		}
		r.closeDuty(work, reason)
	}
	if switched, err := r.dutySwitched(work); err != nil {
		r.setSaveError(err)
	} else if !switched {
		r.publishSavepoint(work)
	} else {
		r.closeSwitchedDuty(work)
	}
	// The branch intents the reply registered are handed over to their
	// second phase now that the duty finished; the owner materializes
	// them from there.
	r.handoffBranchIntents(work)
	// The description of the round goes on the node the run installed.
	// The nodes the run inherited keep the description they have.
	r.describeRound(work, class)
	if frozen || r.dutyHeldAfterFinish(work) {
		// The seat stays with the run until the frame of the redirect is
		// durable; neither Done nor a late task releases it. A freeze that
		// landed after the snapshot above leaves the duty open under the
		// redirect, and the refused ordinary finish keeps the seat too.
		close(r.finished)
		return
	}
	r.releaseSeat(work)
	r.session.release(r)
	close(r.finished)
}

// finishNotStarted ends a run refused before it started: nothing was taken,
// so no seat, duty or scan exists to settle, and the waiters of the start
// and of the finishing work are released at once with the refusal instead
// of waiting for their own deadlines. The refusal is terminal for the run,
// which is one-shot; a run that already started an iteration owns its own
// cleanup and is left alone.
func (r *Run) finishNotStarted(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.used || r.finishing {
		return
	}
	r.used = true
	r.finishing = true
	r.saveErr = err
	r.barrier.complete(StartResult{}, fmt.Errorf("fileversion/host: the run never started: %w", err))
	close(r.finished)
}

// dutyHeldAfterFinish reports that the duty is still open and frozen by a
// redirect after the ordinary finish: the freeze may have landed after the
// finish took its snapshot, so the ledger decides under the lock.
func (r *Run) dutyHeldAfterFinish(ctx context.Context) bool {
	duty := r.obligationNow()
	held := false
	err := r.session.withProject(func() error {
		_, frozen, err := r.session.workspace.RedirectOfDuty(ctx, duty.Obligation)
		if err != nil {
			return err
		}
		held = frozen
		return nil
	})
	return err == nil && held
}

// joinWriters joins the real writers of the run.
//
// A call that was admitted and then cancelled leaves its prepared record
// behind. A record whose writer never started is sealed and it executes
// nothing. A record whose writer really ran is joined here: the stop
// comes first and the capture settles after it.
func (r *Run) joinWriters(ctx context.Context) error {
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
	if proof.Disposition == fileversion.DispositionNeverStarted && !r.slot.enteredNow() {
		err := r.session.withProject(func() error {
			return r.session.workspace.SealNeverStarted(ctx, pending.handle, proof)
		})
		if err != nil {
			r.setPending(pending)
			r.owePending(pending)
			return fmt.Errorf("fileversion/host: the preparation of the call was not sealed: %w", err)
		}
		r.settlePending(pending)
		return nil
	}
	err = r.session.withProject(func() error {
		var err error
		_, err = r.session.workspace.Post(ctx, fileversion.CapturePostRequest{
			Seat:    pending.seat,
			Handle:  pending.handle,
			Proof:   proof,
			Outcome: "cancelled",
		})
		return err
	})
	if err != nil {
		r.setPending(pending)
		r.owePending(pending)
		return fmt.Errorf("fileversion/host: the capture of the interrupted call did not settle: %w", err)
	}
	r.settlePending(pending)
	return nil
}

// owedCapture reports that the run still owes a prepared record.
//
// A record that no Post could settle keeps the round unfinished: the
// writers of the call are not known to have stopped, and the savepoint is
// not written.
func (r *Run) owedCapture() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pending != nil && r.pending.owed
}

// recordExit records the end of the invocation.
//
// The exit record carries the classification of the invocation: the class
// of the exit, the final sentence of a complete reply and the flag that
// says the reply was cut short. A run that never entered the session
// records no exit: it closes its duty with a no-run reason instead.
func (r *Run) recordExit(ctx context.Context, class string) {
	r.mu.Lock()
	duty := r.obligation
	established := r.established
	reply := r.reply
	token := r.token
	r.mu.Unlock()
	if duty.Obligation == "" || !established {
		return
	}
	state, err := r.session.copyState(ctx)
	if err != nil {
		r.setSaveError(err)
		return
	}
	// The exit record keeps the original credential of this invocation:
	// a redirect reads the token from there and from nowhere else.
	exitToken := ""
	if token != nil && keepExitToken() {
		exitToken = fileversion.SessionToken{ThreadID: token.ThreadID, RunID: token.RunID, ExpectedHead: token.ExpectedHead}.Encode()
	}
	err = r.session.withProject(func() error {
		_, err := r.session.workspace.RecordExecution(ctx, fileversion.ExecutionRecord{
			Operation:     r.exitOperation(duty),
			Obligation:    duty.Obligation,
			Kind:          "exit",
			Owner:         duty.Owner,
			ExitClass:     class,
			FinalSentence: finalSentence(reply, class),
			Truncated:     truncated(reply),
			LastC:         state,
			ExitToken:     exitToken,
		})
		return err
	})
	if err != nil {
		r.setSaveError(err)
	}
}

// exitOperation names the exit record of one attempt.
//
// The epoch of the owner is part of the name: a successor that takes the
// duty over records its own exit, and the exit of the interrupted
// attempt never stands in for it.
func (r *Run) exitOperation(duty fileversion.RunObligation) fileversion.OperationID {
	return fileversion.OperationID(string(duty.Obligation) + ":exit:" +
		strconv.FormatUint(duty.Owner.ClaimEpoch, 10))
}

// closeDuty closes a duty that reached no run.
//
// The two no-run reasons install no node: the duty closes with the
// provisional setup it recorded and the tree stays as it was. A duty whose
// establishment is ambiguous stays open: it waits for an explicit
// decision.
func (r *Run) closeDuty(ctx context.Context, reason string) {
	r.mu.Lock()
	duty := r.obligation
	established := r.established
	ambiguous := r.ambiguous
	r.mu.Unlock()
	if duty.Obligation == "" || established || ambiguous {
		return
	}
	state, err := r.session.copyState(ctx)
	if err != nil {
		r.setSaveError(err)
		return
	}
	err = r.session.withProject(func() error {
		return r.session.workspace.CloseObligation(ctx, fileversion.CloseObligationRequest{
			Operation:  r.finishOperation(duty),
			Obligation: duty.Obligation,
			Owner:      duty.Owner,
			LastC:      state,
			SaveOp:     fileversion.SaveOperation(duty.Obligation),
			Reason:     reason,
		})
	})
	if err != nil {
		r.setSaveError(err)
	}
}

// finishOperation names the frame that closes one duty.
//
// The epoch of the owner is part of the name: the frame of a successor
// never stands in for the frame of the attempt it took over.
func (r *Run) finishOperation(duty fileversion.RunObligation) fileversion.OperationID {
	return fileversion.OperationID(string(duty.Obligation) + ":finish:" +
		strconv.FormatUint(duty.Owner.ClaimEpoch, 10))
}

// rememberReply records the final reply of the kernel.
func (r *Run) rememberReply(reply *agent.DoneEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reply = reply
}

// markAmbiguous records that the evidence cannot tell a failed setup from
// an established invocation.
func (r *Run) markAmbiguous() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ambiguous = true
}

// startFailure returns the failure of the round-start barrier.
//
// The barrier carries the failure of the round-start scan. A run whose
// round-start failed saved nothing, and the caller has to see it.
func (r *Run) startFailure() error {
	_, err := r.barrier.published()
	return err
}

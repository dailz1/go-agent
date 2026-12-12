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
	"fmt"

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
	return found[0].ID, nil
}

// finish performs the finishing work of the run.
//
// The work joins the invocation and the round-start scan, records the end of
// the duty, gives the seat back and publishes the savepoint. It is not
// cancelled by the caller: a caller that stops waiting for it does not
// cancel the cleanup.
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
	// The cancellation gap: a call that was admitted and then cancelled
	// leaves a prepared record behind. The host side seals it when the
	// writers never started, and it never executes it.
	if err := r.sealPendingCapture(work); err != nil {
		r.setSaveError(err)
	}
	r.settleDuty(work, class)
	r.publishSavepoint(work)
	r.releaseSeat(work)
	r.session.release(r)
	close(r.finished)
}

// settleDuty records the end of the duty.
//
// An established run records its exit. A duty that never reached a run is
// closed with one of the two no-run reasons: it installs no node and leaves
// no save point.
func (r *Run) settleDuty(ctx context.Context, class string) {
	r.mu.Lock()
	duty := r.obligation
	established := r.established
	r.mu.Unlock()
	if duty.Obligation == "" {
		return
	}
	state, err := r.session.copyState(ctx)
	if err != nil {
		r.setSaveError(err)
		return
	}
	if established {
		err := r.session.withProject(func() error {
			_, err := r.session.workspace.RecordExecution(ctx, fileversion.ExecutionRecord{
				Operation:  fileversion.OperationID(string(duty.Obligation) + ":exit"),
				Obligation: duty.Obligation,
				Kind:       "exit",
				Owner:      duty.Owner,
				ExitClass:  class,
				LastC:      state,
			})
			return err
		})
		if err != nil {
			r.setSaveError(err)
		}
		return
	}
	reason := "setupNotEstablished"
	if class == "cancelledReadOnly" {
		reason = "cancelledReadOnlyResume"
	}
	err = r.session.withProject(func() error {
		return r.session.workspace.CloseObligation(ctx, fileversion.CloseObligationRequest{
			Operation:  fileversion.OperationID(string(duty.Obligation) + ":finish"),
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

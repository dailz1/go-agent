package host

// The admission of the managed run.
//
// The seat is taken first: it checks the binding of the thread against the
// ledger and refuses a stale expectation. The duty is synced next, and the
// round-start scan starts here and runs beside the kernel call.

import (
	"context"
	"errors"
	"fmt"

	"github.com/dailz1/go-agent/fileversion"
)

// scanWorkspace is the seam of the round-start scan. The overlap of the
// scan and the kernel call is observed through it.
var scanWorkspace = func(ctx context.Context, w *fileversion.Workspace, seat *fileversion.Seat, req fileversion.ScanRequest) (fileversion.ScanResult, error) {
	return w.FullScan(ctx, seat, req)
}

// claim reserves the one execution of the run.
// usedNow reports whether the run passed the admission: a refused run
// waits for nothing.
func (r *Run) usedNow() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.used
}

func (r *Run) claim() error {
	if r.session.recoveringNow() {
		return errRecovering()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.used {
		return fmt.Errorf("fileversion/host: the run was started already: %w", ErrRunAlreadyStarted)
	}
	r.used = true
	return nil
}

// begin performs the admission of the run.
//
// The seat is taken first: it checks the binding of the thread against the
// ledger and refuses a stale expectation. The duty is synced next, and the
// round-start scan starts here and runs beside the kernel call.
func (r *Run) begin(ctx context.Context) error {
	if err := r.session.checkOpen(); err != nil {
		return err
	}
	expectation, err := r.session.threadExpectation(ctx)
	if err != nil {
		return err
	}
	var seat *fileversion.Seat
	err = r.session.withProject(func() error {
		var err error
		seat, err = r.session.workspace.Acquire(ctx, fileversion.AdmissionRequest{
			CopyID: r.session.copyID,
			Thread: r.session.threadRef(),
			Expect: &expectation,
			Mode:   "write",
		})
		return err
	})
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.seat = seat
	r.mu.Unlock()
	r.session.adopt(r)
	state, err := r.session.store.Store.Latest(ctx, r.request.ThreadID)
	if err != nil {
		return err
	}
	base, err := r.session.admittedVersion(ctx)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.headBefore = state.Head
	r.base = base
	r.mu.Unlock()
	duty, err := r.adoptDuty(ctx, seat, base)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.obligation = duty
	r.scanRunning = true
	r.mu.Unlock()
	// The run holds the tool hook and the sticky same-round guard from
	// here on, so the approval layer may answer.
	r.approvals.arm()
	// The scope of the operation is frozen before the scan runs: a duty
	// that continues the opening of another holder scans nothing, and the
	// approval of an unknown write set is taken against this scope.
	scope, err := r.session.workspace.FrozenScope(r.scopeRules(), r.session.neverPaths())
	if err != nil {
		return fmt.Errorf("fileversion/host: the scope of the operation is not frozen: %w", err)
	}
	r.approvals.observeScope(scope)
	go r.opening(ctx)
	return nil
}

// adoptDuty takes the duty of the run over.
//
// An open duty of the thread is taken over: the claim raises the epoch and
// retargets the completion authority, and the interrupted attempt of the
// previous holder is discarded. A thread without an open duty gets a new
// one.
func (r *Run) adoptDuty(ctx context.Context, seat *fileversion.Seat, base fileversion.VersionRef) (fileversion.RunObligation, error) {
	existing, err := r.session.openDuty(ctx)
	if err != nil {
		return fileversion.RunObligation{}, err
	}
	if existing == nil {
		return r.openDuty(ctx, seat, base)
	}
	owner := r.owner(existing.Owner.ClaimEpoch + 1)
	err = r.session.withProject(func() error {
		return r.session.workspace.ClaimObligation(ctx, fileversion.ClaimObligationRequest{
			Operation:     fileversion.OperationID(string(existing.Obligation) + ":claim"),
			Obligation:    existing.Obligation,
			Copy:          existing.Copy,
			PreviousOwner: existing.Owner,
			NewOwner:      owner,
		})
	})
	if err != nil {
		return fileversion.RunObligation{}, err
	}
	r.mu.Lock()
	r.adopted = true
	r.mu.Unlock()
	return fileversion.RunObligation{
		Obligation: existing.Obligation,
		HostRunNo:  existing.RunNo,
		Start:      fileversion.RecordRef{Op: string(existing.Op), Step: "obligation_open"},
		Version:    existing.Version,
		Owner:      owner,
		Thread:     existing.Thread,
	}, nil
}

// openDuty opens the duty of the run.
//
// The duty records the provisional setup, the admission baseline, the
// input, the current owner and the expected completion identity, and it
// allocates the host run number.
func (r *Run) openDuty(ctx context.Context, seat *fileversion.Seat, base fileversion.VersionRef) (fileversion.RunObligation, error) {
	state, err := r.session.copyState(ctx)
	if err != nil {
		return fileversion.RunObligation{}, err
	}
	for attempt := 0; attempt < 8; attempt++ {
		name := r.dutyName(attempt)
		var duty fileversion.RunObligation
		err := r.session.withProject(func() error {
			var err error
			duty, err = r.session.workspace.BeginRun(ctx, fileversion.RunObligationRequest{
				Operation:      fileversion.OperationID(name),
				Seat:           seat,
				Obligation:     fileversion.ObligationID(name),
				Thread:         r.session.threadRef(),
				Copy:           state,
				Version:        base,
				Owner:          r.owner(1),
				Mode:           "managed",
				ThreadHead:     base,
				PrepareOp:      fileversion.OpeningOperation(fileversion.ObligationID(name)),
				SaveOp:         fileversion.SaveOperation(fileversion.ObligationID(name)),
				InputPrefix:    r.inputPrefix(),
				InputTruncated: r.inputTruncated(),
			})
			return err
		})
		if err == nil {
			return duty, nil
		}
		if !errors.Is(err, fileversion.ErrObligationClosed) {
			return fileversion.RunObligation{}, err
		}
	}
	return fileversion.RunObligation{}, fmt.Errorf("fileversion/host: the run opened no duty: %w", fileversion.ErrObligationClosed)
}

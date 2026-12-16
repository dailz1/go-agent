package host

// The context of the managed run.
//
// The published result is the one every consumer of the run reads. The live
// context is the caller's own: the copy it sits on, the duty it serves and
// the owner that holds it.

import (
	"context"
	"fmt"
	"slices"

	"github.com/dailz1/go-agent/fileversion"
)

// scanEndWorkspace is the seam of the end-of-round scan.
//
// The end-of-round scan is a scan of its own: it never stands in for the
// round-start scan, and the round-start scan never stands in for it.
var scanEndWorkspace = func(ctx context.Context, w *fileversion.Workspace, seat *fileversion.Seat, req fileversion.ScanRequest) (fileversion.ScanResult, error) {
	return w.FullScan(ctx, seat, req)
}

// publishSavepoint records what the file side of the run committed.
//
// The savepoint of a run is the pair of the round: the opening the run
// published and the round-end node the independent end-of-round scan
// committed. A run that never established or whose round-start failed
// leaves no save point at all.
func (r *Run) publishSavepoint(ctx context.Context) {
	if r.frozenByNow() != "" {
		// The redirect holds the run: it runs the file side in stage S and
		// the frame of the redirect carries the completion.
		r.setSavepoint(SavepointResult{Reason: "the run is frozen by a redirect"})
		return
	}
	start, err := r.barrier.wait(ctx)
	if err != nil {
		r.setSavepoint(SavepointResult{Reason: err.Error()})
		return
	}
	if !r.establishedNow() {
		r.setSavepoint(SavepointResult{Reason: "the run was never established"})
		return
	}
	if r.owedCapture() {
		// The writers of the run are not known to have stopped: the round
		// is not saved and the duty waits for an explicit decision.
		r.setSavepoint(SavepointResult{Reason: "the writers of the run did not stop"})
		return
	}
	end, err := r.endScan(ctx, start)
	if err != nil {
		r.setSaveError(err)
		r.setSavepoint(SavepointResult{Reason: err.Error()})
		return
	}
	outcome, err := r.commitSavepoint(ctx, start, end)
	if err != nil {
		r.setSaveError(err)
		r.setSavepoint(SavepointResult{Reason: err.Error()})
		return
	}
	r.setSavepoint(SavepointResult{
		Saved:   true,
		Node:    outcome.Node,
		Line:    outcome.Line,
		Opening: start.Node,
	})
}

// endScan is what the end-of-round scan of a run found.
type endScan struct {
	// out is what the commit of the scan produced.
	out fileversion.ScanResultOut

	// base is the node the scan was taken against.
	base fileversion.VersionRef

	// window is the window of the scan.
	window fileversion.ScanWindow
}

// endScan runs the end-of-round scan of the run and commits its result.
//
// The scan is independent of the round-start scan: it reads the managed
// root again, at the end of the round, and it commits a result of its
// own. A round with no tool and no dirty program still scans.
//
// The scan is taken against the head of the run's own chain: the opening
// the run published, advanced by the captures the run itself applied. A
// line head that another holder advanced is not part of that chain, and
// the scan of such a head is refused: the moved head is retained for an
// explicit decision and never silently overwritten.
func (r *Run) endScan(ctx context.Context, start StartResult) (endScan, error) {
	r.mu.Lock()
	duty := r.obligation
	r.mu.Unlock()
	var head fileversion.NodeID
	err := r.session.withProject(func() error {
		var err error
		head, err = r.session.workspace.RunChainHead(ctx, duty.Obligation, start.Node)
		return err
	})
	if err != nil {
		return endScan{}, err
	}
	base := fileversion.VersionRef{LineID: start.Line, NodeID: head}
	result, err := scanEndWorkspace(ctx, r.session.workspace, r.seatOf(), r.endScanRequest(base))
	if err != nil {
		return endScan{}, fmt.Errorf("fileversion/host: the end-of-round scan failed: %w", err)
	}
	state, err := r.session.copyState(ctx)
	if err != nil {
		return endScan{}, err
	}
	var out fileversion.ScanResultOut
	err = r.session.withProject(func() error {
		var err error
		out, err = r.session.workspace.CommitScan(ctx, fileversion.ScanCommitRequest{
			Seat:         r.seatOf(),
			Occasion:     fileversion.ScanRoundEnd,
			ScanOp:       fileversion.OperationID(string(duty.Obligation) + ":end"),
			NodeOp:       fileversion.OperationID(string(duty.Obligation) + ":end:node"),
			Obligation:   &duty.Obligation,
			Phase:        "roundEnd",
			Copy:         state,
			Base:         base,
			ExpectedHead: head,
			Generation:   state.Generation,
			Scope:        result.Scope,
			Result:       result,
		})
		return err
	})
	if err != nil {
		return endScan{}, fmt.Errorf("fileversion/host: the end-of-round scan was not committed: %w", err)
	}
	return endScan{out: out, base: base, window: result.Window}, nil
}

// endScanRequest is the request of the end-of-round scan.
//
// The scan reads the whole managed root. The version repository, the locks
// and the session store are never part of it.
func (r *Run) endScanRequest(base fileversion.VersionRef) fileversion.ScanRequest {
	return fileversion.ScanRequest{
		Occasion: fileversion.ScanRoundEnd,
		Rules:    r.scopeRules(),
		Base:     base,
		Never:    r.session.neverPaths(),
		Timeout:  r.session.scanTimeout,
	}
}

// commitSavepoint writes the frame that closes the duty.
//
// The frame installs the pair of the round, advances the ordinary binding
// to the round-end node and clears the dirty versions that match. The
// facts of the completion are checked under the project lock: a stale
// completion releases nothing.
//
// The ordinary tree and the complete program tree are committed in the
// same frame: the receipts of the verified saves of the duty are fed into
// the frame, and only the versions those receipts cover are cleared.
func (r *Run) commitSavepoint(ctx context.Context, start StartResult, end endScan) (fileversion.SavepointOutcome, error) {
	return r.commitSavepointWith(ctx, start, end, nil)
}

// commitSavepointWith writes the frame that closes the duty with the
// completion of a redirect when the duty is frozen.
func (r *Run) commitSavepointWith(ctx context.Context, start StartResult, end endScan, redirect *fileversion.RedirectCompletion) (fileversion.SavepointOutcome, error) {
	r.mu.Lock()
	duty := r.obligation
	proof := r.sessionProof
	r.mu.Unlock()
	state, err := r.session.copyState(ctx)
	if err != nil {
		return fileversion.SavepointOutcome{}, err
	}
	receipts, err := r.session.workspace.ProgramReceipts(ctx, duty.Obligation)
	if err != nil {
		return fileversion.SavepointOutcome{}, err
	}
	cleared := make([]uint64, 0, len(receipts))
	for _, receipt := range receipts {
		cleared = append(cleared, receipt.ActualDirtyVersion)
	}
	var opening fileversion.OpeningRecord
	err = r.session.withProject(func() error {
		var err error
		opening, _, err = r.session.workspace.CommittedOpening(ctx, duty.Obligation)
		return err
	})
	if err != nil {
		return fileversion.SavepointOutcome{}, err
	}
	effect := &fileversion.BindEffect{
		Reason:        "savepoint",
		CopyID:        state.CopyID,
		NewR:          r.session.registration,
		NewGeneration: state.Generation,
		NewV:          fileversion.VersionRef{LineID: end.out.Line, NodeID: end.out.Node},
		Thread:        r.session.threadRef(),
		ExpectedAfter: fileversion.Expectation{
			CopyID:             state.CopyID,
			ExpectedLine:       end.out.Line,
			ExpectedGeneration: state.Generation,
			AnchorNode:         end.out.Node,
		},
	}
	request := fileversion.Savepoint{
		Operation:   r.finishOperation(duty),
		Obligation:  duty.Obligation,
		Owner:       duty.Owner,
		LastC:       state,
		SaveOp:      fileversion.SaveOperation(duty.Obligation),
		Opening:     &opening.Ref,
		OpeningNode: start.Node,
		BaseNode:    end.base.NodeID,
		Node:        end.out.Node,
		Line:        end.out.Line,
		Window:      end.window,
		Program:     receipts,
		Cleared:     cleared,
		Session:     proof,
		Binding:     effect,
		Generation:  state.Generation,
		Redirect:    redirect,
	}
	var outcome fileversion.SavepointOutcome
	err = r.session.withProject(func() error {
		var err error
		outcome, err = r.session.workspace.Savepoint(ctx, request)
		return err
	})
	if err != nil {
		return fileversion.SavepointOutcome{}, err
	}
	return outcome, nil
}

// finishFiles does the file side of a frozen run in stage S of its
// redirect: the run reuses the opening it published, or repeats the
// opening scan under the same duty with its actual new window when the
// opening never settled; the distinct full end-of-round scan runs even
// for a run without tools; the frame that closes the duty carries the
// completion. The scans read outside the lock of the session and commit
// under it.
func (r *Run) finishFiles(ctx context.Context, completion *fileversion.RedirectCompletion) (SavepointResult, error) {
	// A duty an interrupted holder established keeps the opening it
	// committed: the takeover reuses it and never commits a second one.
	start, reused, err := r.reuseOpening(ctx)
	if err != nil {
		return SavepointResult{}, err
	}
	if !reused {
		start, err = r.barrier.wait(ctx)
		if err != nil {
			result, scanErr := scanWorkspace(ctx, r.session.workspace, r.seatOf(), r.scanRequest())
			if scanErr != nil {
				return SavepointResult{}, fmt.Errorf("fileversion/host: the opening scan of the duty %q: %w: %w",
					r.obligationNow().Obligation, ErrStartScanFailed, scanErr)
			}
			start, err = r.publishOpening(ctx, result)
			if err != nil {
				return SavepointResult{}, err
			}
		}
	}
	// A matched end scan the duty committed is reused: the ordinary finish
	// that a late freeze refused may have committed its scan already.
	committed, base, found, err := r.session.workspace.CommittedEndScan(ctx, r.obligationNow().Obligation)
	if err != nil {
		return SavepointResult{}, err
	}
	end := endScan{out: committed, base: base, window: committed.Window}
	if !found {
		end, err = r.endScan(ctx, start)
		if err != nil {
			return SavepointResult{}, err
		}
	}
	outcome, err := r.commitSavepointWith(ctx, start, end, completion)
	if err != nil {
		return SavepointResult{}, err
	}
	// The intents of the reply wait for the duty to finish: a frozen run
	// finishes its file side here, and the handoff follows the frame. A
	// handoff the ledger refuses is recorded as the save failure; the
	// frame itself landed.
	r.handoffBranchIntents(ctx)
	return SavepointResult{Saved: true, Node: outcome.Node, Line: outcome.Line, Opening: start.Node}, nil
}

// obligationNow returns the duty the run serves.
func (r *Run) obligationNow() fileversion.RunObligation {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.obligation
}

// releaseSeat gives the seat of the run back.
func (r *Run) releaseSeat(ctx context.Context) {
	r.mu.Lock()
	seat := r.seat
	r.seat = nil
	r.mu.Unlock()
	if seat != nil {
		_ = seat.Release(ctx)
	}
}

// establishedNow reports that the invocation entered the session.
func (r *Run) establishedNow() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.established
}

// setSavepoint records the savepoint of the run.
func (r *Run) setSavepoint(result SavepointResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.savepoint = result
}

// setSaveError records the failure of the finishing work.
func (r *Run) setSaveError(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.saveErr == nil {
		r.saveErr = err
	}
}

// scanRequest is the request of the round-start scan.
//
// The scan reads the whole managed root. The version repository, the locks
// and the session store are never part of it.
func (r *Run) scanRequest() fileversion.ScanRequest {
	r.mu.Lock()
	base := r.base
	r.mu.Unlock()
	return fileversion.ScanRequest{
		Occasion: fileversion.ScanOpening,
		Rules:    r.scopeRules(),
		Base:     base,
		Never:    r.session.neverPaths(),
		Timeout:  r.session.scanTimeout,
	}
}

// scopeRules are the rules of the frozen scope of the operation.
//
// The rules are the same on the path of a fresh opening and on the path
// of a duty that continues one, so the scope of the operation has one
// hash on both.
func (r *Run) scopeRules() fileversion.Scope {
	return fileversion.Scope{}
}

// dutyName names the duty of the run.
//
// The holder, the host request and the thread revision before the
// invocation name it: the same attempt always opens the same duty, and a
// later attempt of the same request gets the next name.
func (r *Run) dutyName(attempt int) string {
	r.mu.Lock()
	head := r.headBefore
	r.mu.Unlock()
	name := "ob:" + r.session.holderID + ":" + r.request.HostRequestID + ":" + fmt.Sprint(head)
	if attempt > 0 {
		name += ":" + fmt.Sprint(attempt)
	}
	return name
}

// owner returns the owner of the duty at the given epoch.
func (r *Run) owner(epoch uint64) fileversion.Owner {
	return fileversion.Owner{HolderID: r.session.holderID, ClaimEpoch: epoch}
}

// inputPrefix is the bounded prefix of the input of the run.
func (r *Run) inputPrefix() string {
	const limit = 512
	if len(r.request.Input) <= limit {
		return r.request.Input
	}
	return r.request.Input[:limit]
}

// inputTruncated reports that the input of the run did not fit in the
// prefix the duty records.
func (r *Run) inputTruncated() bool {
	return len(r.request.Input) > len(r.inputPrefix())
}

// manualEdits are the paths the scan found changed outside the agent.
func manualEdits(result fileversion.ScanResult) []string {
	paths := make([]string, 0, len(result.Added)+len(result.Modified)+len(result.Removed))
	paths = append(paths, result.Added...)
	paths = append(paths, result.Modified...)
	paths = append(paths, result.Removed...)
	slices.Sort(paths)
	return paths
}

// checkStartContext checks the published round-start result against the
// live state of the copy.
//
// The result is the one every consumer reads; the live context is the
// caller's own: a copy that moved since the result was published refuses
// the call.
func (r *Run) checkStartContext(ctx context.Context, result StartResult) error {
	state, err := r.session.copyState(ctx)
	if err != nil {
		return err
	}
	if result.Generation != state.Generation {
		return fmt.Errorf("fileversion/host: the copy %q is at generation %d, the round-start result is from %d: %w",
			state.CopyID, state.Generation, result.Generation, fileversion.ErrGenerationChanged)
	}
	return nil
}

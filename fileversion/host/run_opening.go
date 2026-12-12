package host

// The round-start opening of the managed run.
//
// The opening of a duty is the scan of the managed root that the duty
// publishes: the scan runs beside the kernel call, and its result is
// published once the invocation proved that it entered the session.
//
// A host that takes a duty over continues it. An opening the dead holder
// committed already is the opening of the duty: the successor reads it
// through the version layer and publishes it, instead of scanning the
// managed root a second time and committing a second opening on a line
// that moved.

import (
	"context"
	"fmt"

	"github.com/dailz1/go-agent/fileversion"
)

// errNotEstablished is the failure of a run that never proved that it
// entered the session.
var errNotEstablished = fmt.Errorf("fileversion/host: the run was never established: %w", ErrStartScanFailed)

// opening runs the round-start scan of the run.
//
// The scan reads the managed root beside the kernel call. Its result is
// published only after the invocation proved that it entered the session: a
// run that never started publishes nothing and leaves no save point.
//
// A duty that committed its opening already is published as it is: the
// managed root is not scanned a second time.
func (r *Run) opening(ctx context.Context) {
	defer close(r.scanDone)
	work := context.WithoutCancel(ctx)
	reused, found, err := r.reuseOpening(work)
	if err != nil {
		r.barrier.complete(StartResult{}, err)
		return
	}
	if found {
		if !r.waitEstablished() {
			r.barrier.complete(StartResult{}, errNotEstablished)
			return
		}
		r.barrier.complete(reused, nil)
		return
	}
	result, err := scanWorkspace(work, r.session.workspace, r.seat, r.scanRequest())
	if err != nil {
		r.barrier.complete(StartResult{}, fmt.Errorf("fileversion/host: the round-start scan failed: %w", err))
		return
	}
	if !r.waitEstablished() {
		r.barrier.complete(StartResult{}, errNotEstablished)
		return
	}
	published, err := r.publishOpening(work, result)
	if err != nil {
		r.barrier.complete(StartResult{}, err)
		return
	}
	// The scope of the scan is the frozen scope of the operation: an
	// unknown write set is approved against it.
	r.approvals.observeScope(result.Scope)
	r.barrier.complete(published, nil)
}

// waitEstablished waits for the establishment of the invocation.
//
// The wait ends when the invocation proved that it entered the session, or
// when the invocation is over: a run that never started publishes nothing.
func (r *Run) waitEstablished() bool {
	if r.establishedNow() {
		return true
	}
	select {
	case <-r.establishedCh:
		return true
	case <-r.over:
		return false
	}
}

// reuseOpening reads the opening the duty of the run committed already.
//
// A duty of the run's own has no committed opening: the opening is
// committed under the name of the duty, and a fresh duty has no name yet.
// A duty that an interrupted holder established keeps the opening it
// published, and the takeover continues that duty.
func (r *Run) reuseOpening(ctx context.Context) (StartResult, bool, error) {
	r.mu.Lock()
	adopted := r.adopted
	duty := r.obligation
	r.mu.Unlock()
	if !adopted {
		return StartResult{}, false, nil
	}
	var record fileversion.OpeningRecord
	var found bool
	err := r.session.withProject(func() error {
		var err error
		record, found, err = r.session.workspace.CommittedOpening(ctx, duty.Obligation)
		return err
	})
	if err != nil {
		return StartResult{}, false, fmt.Errorf("fileversion/host: the committed opening of the duty %q is unreadable: %w",
			duty.Obligation, err)
	}
	if !found {
		return StartResult{}, false, nil
	}
	return StartResult{
		Node:       record.Node,
		Line:       record.Line,
		Generation: record.Generation,
		Window:     record.Window,
		Manual:     record.Manual,
		Unknown:    []string{},
	}, true, nil
}

// publishOpening commits the result of the round-start scan.
//
// The commit checks the seat, the copy, the generation and the line head
// again under the project lock of the version layer.
func (r *Run) publishOpening(ctx context.Context, result fileversion.ScanResult) (StartResult, error) {
	r.mu.Lock()
	duty := r.obligation
	base := r.base
	r.mu.Unlock()
	state, err := r.session.copyState(ctx)
	if err != nil {
		return StartResult{}, err
	}
	var out fileversion.ScanResultOut
	err = r.session.withProject(func() error {
		var err error
		out, err = r.session.workspace.CommitScan(ctx, fileversion.ScanCommitRequest{
			Seat:         r.seat,
			Occasion:     fileversion.ScanOpening,
			ScanOp:       fileversion.OpeningOperation(duty.Obligation),
			NodeOp:       fileversion.OperationID(string(duty.Obligation) + ":node"),
			Obligation:   &duty.Obligation,
			Phase:        "opening",
			Copy:         state,
			Base:         base,
			ExpectedHead: base.NodeID,
			Generation:   state.Generation,
			Scope:        result.Scope,
			Result:       result,
		})
		return err
	})
	if err != nil {
		return StartResult{}, fmt.Errorf("fileversion/host: the round-start scan was not committed: %w", err)
	}
	return StartResult{
		Node:       out.Node,
		Line:       out.Line,
		Generation: state.Generation,
		Window:     result.Window,
		Manual:     manualEdits(result),
		Unknown:    []string{},
	}, nil
}

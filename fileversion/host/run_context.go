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

// publishSavepoint records what the file side of the run committed.
//
// The savepoint of a run is the opening it published: a run that never
// established leaves no save point at all.
func (r *Run) publishSavepoint(ctx context.Context) {
	result, err := r.barrier.wait(ctx)
	if err != nil {
		r.setSavepoint(SavepointResult{Reason: err.Error()})
		return
	}
	r.setSavepoint(SavepointResult{Saved: true, Node: result.Node, Line: result.Line})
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

package host

// The managed run.
//
// A run is prepared without a seat and without a disk write: NewRun only
// builds the execution object. The stream is lazy and one-shot: the seat,
// the binding check, the duty and the round-start scan all happen when the
// iteration starts, and the scan runs beside the kernel call, so the first
// model request never waits for it.
//
// The round-start result is shared: one barrier, one published result, and
// every consumer of the run reads that one result.

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"sync"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/tool"
)

// Run is one prepared managed run.
//
// The run takes no seat and writes nothing when it is prepared: it is the
// execution object the run lane starts.
type Run struct {
	// session is the session the run belongs to.
	session *Session

	// agent is the executable agent the run drives.
	agent *agent.Agent

	// request is the request the run was prepared with.
	request RunRequest

	// barrier is the shared barrier of the round-start result.
	barrier *startBarrier

	// approvals is the approval state machine of the run. It holds the
	// one-use grant of the call that waits for its Pre.
	approvals *approvalMachine

	// rounds is the request machine of the run. It holds the state of
	// the round, the binding of the last direct request and the
	// environment the round works on.
	rounds roundMachine

	// net is the net change of the tools of the round. The description
	// of the round reports it, and never the edits the user made by
	// hand.
	net netChange

	// roundNodes are the nodes the round created: the nodes the captures
	// installed and the node the round-end scan committed. The
	// description of the round goes on them.
	roundNodes []fileversion.NodeID

	// gate is the policy gate of the frozen registrations. It admits a
	// call under the policy that was frozen with its registration.
	gate *Gate

	// slot is the serial call slot of the run: the kernel executes the
	// calls of a round one after another, so one call is in flight at a
	// time. The operation of the call in flight travels through it.
	slot *callSlot

	// mu guards the fields below.
	mu sync.Mutex

	// establishMu serializes the establishment of the run.
	establishMu sync.Mutex

	// used reports that the run was started already.
	used bool

	// established reports that the invocation entered the session.
	established bool

	// ambiguous reports that the evidence cannot tell a failed setup
	// from an established invocation. The duty of such a run stays open
	// and waits for an explicit decision.
	ambiguous bool

	// finishing reports that the finishing work is running.
	finishing bool

	// scanRunning reports that the round-start scan is running.
	scanRunning bool

	// adopted reports that the run continues the duty of an interrupted
	// attempt instead of opening one of its own.
	adopted bool

	// pending is the prepared record of the call in flight. It is the
	// pending work of the call until the Post settles it or the
	// finishing work seals it.
	pending *pendingCapture

	// switching reports that the run runs the switch operation. The
	// switch owns its own capture, so the hook prepares no second one.
	switching bool

	// switchFailure is the failure of the version layer the approval
	// closure of the switch tool met while it planned the call in
	// flight. The closure cannot return an error to the kernel, so the
	// tool reads it and fails hard; the next closure call clears it.
	switchFailure error

	// branchIntents are the branch intents the reply registered. The
	// finishing work hands them over to the second phase once the duty
	// finished.
	branchIntents []fileversion.OperationID

	// obligation is the duty the run serves.
	obligation fileversion.RunObligation

	// base is the admitted version the run started from.
	base fileversion.VersionRef

	// headBefore is the thread revision before the invocation.
	headBefore int64

	// seat is the seat the run holds.
	seat *fileversion.Seat

	// token is the exit credential the kernel copied.
	token *agent.SettlementToken

	// reply is the final reply of the kernel, when it produced one.
	reply *agent.DoneEvent

	// sessionProof is the session record that proves the invocation.
	sessionProof *fileversion.SessionRef

	// establishedCh is closed when the invocation entered the session.
	establishedCh chan struct{}

	// over is closed when the invocation is over.
	over chan struct{}

	// scanDone is closed when the round-start scan settled.
	scanDone chan struct{}

	// finished is closed when the finishing work is done.
	finished chan struct{}

	// savepoint is what the file side of the run committed.
	savepoint SavepointResult

	// saveErr is the failure of the finishing work.
	saveErr error

	// frozenBy names the redirect that holds the run, empty while none
	// does. A held run keeps its seat and writes no savepoint: the file
	// side belongs to the redirect.
	frozenBy string

	// expectations are the session records the kernel proposed for this
	// invocation, by role, as the store wrapper recorded them before the
	// records were forwarded.
	expectations map[string]expectedRecord

	// cancel stops the invocation of the run. It is the derived context
	// of the stream; a redirect signals it after the freeze is durable.
	cancel context.CancelFunc

	// streamCtx is the derived context the invocation runs on.
	streamCtx context.Context

	// cancelledReadOnly reports that the run was a read-only resume of a
	// settled thread that was cancelled before anything of it ran.
	cancelledReadOnly bool

	// resumedStart names the start record of the original run when the run
	// continues an active resume, nil for a fresh invocation.
	resumedStart *fileversion.RecordRef
}

// deriveStreamContext gives the invocation a context of its own: a
// redirect stops it after the freeze is durable, and the caller's context
// still bounds the caller's own wait. Every managed entry that calls the
// kernel goes through it, the resume included.
func (r *Run) deriveStreamContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	r.mu.Lock()
	r.cancel = cancel
	r.streamCtx = ctx
	if r.expectations == nil {
		r.expectations = make(map[string]expectedRecord)
	}
	r.mu.Unlock()
	return ctx, cancel
}

// Stream returns the one-shot lazy iterator of the run.
//
// Nothing is taken and nothing is written before the iteration starts: the
// seat, the binding check, the duty and the round-start scan happen when
// the first event is pulled. Breaking out of the iteration is safe; the
// finishing work still runs and the seat is given back.
//
// A failed round-start barrier reaches the caller: the run saved nothing,
// and it must not look like a success.
func (r *Run) Stream(ctx context.Context) iter.Seq2[agent.AgentEvent, error] {
	return func(yield func(agent.AgentEvent, error) bool) {
		if err := r.claim(); err != nil {
			yield(nil, err)
			return
		}
		// The invocation runs on a context of its own: a redirect stops
		// it after the freeze is durable, and the caller's context still
		// bounds the caller's own wait.
		ctx, cancel := r.deriveStreamContext(ctx)
		defer cancel()
		if err := r.begin(ctx); err != nil {
			yield(nil, err)
			r.finish(ctx, ExitFailed)
			return
		}
		stream, err := r.agent.RunStream(ctx, r.request.Input, r.runOptions()...)
		if err != nil {
			yield(nil, err)
			r.finish(ctx, ExitFailed)
			return
		}
		var failure error
		var reply *agent.DoneEvent
		broken := false
		for event, err := range stream {
			if err != nil && failure == nil {
				failure = err
			}
			if done, ok := event.(agent.DoneEvent); ok {
				reply = &done
			}
			if !yield(event, err) {
				broken = true
				break
			}
		}
		class := exitClass(ctx, reply, failure)
		r.rememberReply(reply)
		r.finish(ctx, class)
		if broken {
			return
		}
		if err := r.startFailure(); err != nil {
			yield(nil, err)
		}
	}
}

// runOptions are the kernel options of the run.
//
// The thread of the run is named and the iteration cap of the request
// reaches the kernel as the per-call option of this run: a run that
// declares no cap keeps the kernel's own default, and the cap of one run
// never reaches another run.
func (r *Run) runOptions() []agent.RunOption {
	options := []agent.RunOption{agent.WithThread(r.request.ThreadID)}
	if r.request.MaxIterations > 0 {
		options = append(options, agent.RunWithMaxIter(r.request.MaxIterations))
	}
	return options
}

// Run executes the run and waits for the file savepoint.
//
// The call returns when the invocation ended and the finishing work
// settled. A context that ends stops the wait, never the cleanup.
func (r *Run) Run(ctx context.Context) (*agent.RunResult, error) {
	var result *agent.RunResult
	var failure error
	for event, err := range r.Stream(ctx) {
		if err != nil {
			failure = err
			break
		}
		if done, ok := event.(agent.DoneEvent); ok {
			result = &agent.RunResult{
				Message:    done.Message,
				History:    done.History,
				ToolCalls:  done.ToolCalls,
				Truncated:  done.Truncated,
				Retries:    done.Retries,
				Usage:      done.Usage,
				TotalUsage: done.TotalUsage,
				ThreadID:   done.ThreadID,
			}
		}
	}
	if !r.usedNow() {
		// A run the admission refused never began: it has no finish to
		// wait for, and the refusal is the answer.
		return nil, failure
	}
	if _, err := r.WaitSaved(ctx); err != nil && failure == nil {
		failure = err
	}
	if failure != nil {
		return nil, failure
	}
	if result == nil {
		return nil, fmt.Errorf("fileversion/host: the run produced no result: %w", ErrRunIncomplete)
	}
	return result, nil
}

// WaitStart waits for the single persisted round-start result.
//
// Every consumer of the run reads that one result: the barrier closes once
// and the published result never changes.
func (r *Run) WaitStart(ctx context.Context) (StartResult, error) {
	return r.barrier.wait(ctx)
}

// ToolHook is the mandatory tool hook of the run.
//
// The Pre phase admits the call and prepares it at the seat: the guard
// of the round, the policy of the frozen registration, the approval of
// the owner and the preparation of the capture come in that order. The
// Post phase closes the call: the writers of the call are stopped first,
// and the live state of the original targets is read afterwards.
//
// The adapter lives in hook.go. The hook never executes the tool itself:
// the kernel does that, with the context of the round.
func (r *Run) ToolHook(ctx context.Context, call agent.ToolHookCall) (string, error) {
	switch call.Phase {
	case agent.ToolHookPre:
		return r.preHook(ctx, call)
	case agent.ToolHookPost:
		return r.postHook(ctx, call)
	}
	return "", nil
}

// Approval is the per-run approval closure.
//
// The approval waits for the shared round-start result: a preview never
// runs on a result that was not published. The grant of the call is one
// use, and only the serial Pre that follows may consume it. Without a
// callback of the owner the approval refuses.
func (r *Run) Approval(info tool.ToolInfo, args json.RawMessage) bool {
	return r.approval(info, args)
}

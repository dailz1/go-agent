package host

// The shared round-start barrier.
//
// One run owns one barrier: the producer publishes the immutable result of
// the round-start scan and closes the barrier exactly once. Every consumer
// — the approval preview, the Pre check, the caller of WaitStart — reads
// that one result.
//
// A failure completes the barrier too: completion wakes the waiters, only
// success lets the work through. The failed barrier of an old run never
// turns green, and the result of one run is never the result of another.

import (
	"context"
	"sync"

	"github.com/dailz1/go-agent/fileversion"
)

// StartResult is the published result of the round-start scan.
//
// The result is immutable once it is published: every consumer sees the same
// node, the same window and the same list of the edits the scan found, even
// when the line has moved on and holds those edits itself.
type StartResult struct {
	// Node is the committed node of the round-start scan.
	Node fileversion.NodeID

	// Line is the line the node belongs to.
	Line fileversion.LineID

	// Generation is the generation of the copy the scan ran against.
	Generation uint64

	// Window is the observation window of the attempt that settled.
	Window fileversion.ScanWindow

	// Manual are the paths the scan found changed outside the agent.
	Manual []string

	// Unknown are the paths the scan could not attribute to the agent.
	// The round-start scan attributes every difference it finds to the
	// manual list: the agent has written nothing yet, and the capture
	// lane classifies the write set of a tool call later. The list of the
	// round start is therefore empty, and it is published as an empty
	// list rather than as a missing one.
	Unknown []string
}

// SavepointResult is what the file side of one run committed.
type SavepointResult struct {
	// Saved reports whether the run committed a file savepoint.
	Saved bool

	// Node is the committed node of the savepoint: the round-end node.
	Node fileversion.NodeID

	// Line is the line the savepoint belongs to.
	Line fileversion.LineID

	// Opening is the round-start node the savepoint is paired with.
	Opening fileversion.NodeID

	// Reason names why there is no savepoint.
	Reason string
}

// startBarrier is the owner-owned barrier of one run's round-start result.
type startBarrier struct {
	// done is closed when the producer published its result.
	done chan struct{}

	// mu guards the fields below.
	mu     sync.Mutex
	closed bool
	result StartResult
	err    error
}

// newStartBarrier builds the barrier of one run.
func newStartBarrier() *startBarrier {
	return &startBarrier{done: make(chan struct{})}
}

// complete publishes the result of the round-start scan.
//
// The result is installed before the barrier closes, so a waiter that wakes
// up sees the published result. The barrier closes exactly once: a later
// completion never replaces the first one, and a failed barrier never turns
// green.
func (b *startBarrier) complete(result StartResult, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	b.result = result
	b.err = err
	close(b.done)
}

// wait waits for the published result.
//
// The wait ends when the barrier closes or when the context ends. A caller
// that stops waiting does not cancel the producer: the scan keeps running
// and its result is published anyway.
func (b *startBarrier) wait(ctx context.Context) (StartResult, error) {
	select {
	case <-b.done:
	case <-ctx.Done():
		return StartResult{}, ctx.Err()
	}
	return b.published()
}

// published returns the published result of the barrier.
//
// The call never waits: it is made after the barrier closed.
func (b *startBarrier) published() (StartResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.result, b.err
}

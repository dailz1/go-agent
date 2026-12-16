package host

// The manual quality assurance of the inherited nested execution.
//
// The walk is over the real surfaces: a real session store is owned, the
// session is opened over a real repository and a real managed copy, and
// a real run takes the seat, admits the call of the parent, runs the
// nested call under the operation of the parent and closes the run. Every
// step prints what an observer can see.

import (
	"fmt"
	"testing"
)

// TestQANestedExecutionWalksTheRealSurface walks the real surface of the
// nested execution and prints every step.
//
// The walk covers the two cases of the wrapper: a sub-agent that writes
// two paths under the operation of the parent on the shared root, and a
// call that names another root and is refused.
func TestQANestedExecutionWalksTheRealSurface(t *testing.T) {
	f := newNestedFixture(t)
	fmt.Printf("== session over the copy %q of the thread %q\n", "copy-1", "th-1")

	run := f.startRun(t, t.Context())
	result, err := run.Run(t.Context())
	if err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	fmt.Printf("== the run ended with %d tool calls\n", result.ToolCalls)
	fmt.Printf("== the parent wrote %q under the operation %q with the ordinal %d\n",
		f.parent.receipt.Path, f.parent.receipt.Operation, f.parent.receipt.Ordinal)
	fmt.Printf("== the nested call wrote %q under the operation %q with the ordinal %d\n",
		f.child.nestedReceipt().Path, f.child.nestedReceipt().Operation, f.child.nestedReceipt().Ordinal)
	fmt.Printf("== the nested call inherited the operation %q of the copy %q\n",
		f.child.inherited().Operation, f.child.inherited().Copy.CopyID)
	fmt.Printf("== the stop was asked about %v\n", f.stopper.askedOperations())
	fmt.Printf("== the second seat of the copy was refused: %v\n", f.child.seatFailure())
	fmt.Printf("== the tools ran %d times and wrote %d times\n", f.counter.executed(), f.counter.written())
	for _, version := range f.timeline(t) {
		entries := f.manifest(t, version.Node)
		fmt.Printf("== the version %v holds a.txt %s and b.txt %s\n", version.Node,
			hashOf(entries, "a.txt"), hashOf(entries, "b.txt"))
	}
	fmt.Printf("== the managed directory holds a.txt %q and b.txt %q\n",
		f.content(t, "a.txt"), f.content(t, "b.txt"))

	// The independent root: the nested call names another copy and is
	// refused, because that root has no capture of its own yet.
	other := newNestedFixture(t)
	other.parent.nestedCopy = "copy-2"
	otherRun := other.startRun(t, t.Context())
	if _, err := otherRun.Run(t.Context()); err != nil {
		t.Fatalf("the run of the independent root failed: %v", err)
	}
	fmt.Printf("== the nested call on the independent root was refused: %v\n", other.parent.nestedFailure())
	fmt.Printf("== the independent root still holds b.txt %q\n", other.content(t, "b.txt"))
	if handle, open := otherRun.PendingCapture(); open {
		fmt.Printf("== the run of the independent root owes the record %v\n", handle)
	} else {
		fmt.Printf("== the run of the independent root owes nothing\n")
	}
}

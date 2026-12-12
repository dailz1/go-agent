package host

// The test of the switch guard of the nested lane.
//
// A nested execution is a composite operation that can reach the root, so
// the guard of the round covers it: a registration that touches the
// workspace is refused once the reply switched lines, whatever it
// declares about approvals. The direct lane refuses the same
// registration after a switch.

import (
	"errors"
	"testing"

	"github.com/dailz1/go-agent/fileversion"
)

// TestNestedSwitchGuardRefusesWorkspaceTouchingRegistration checks that
// the nested lane refuses a registration that touches the workspace after
// the reply switched lines.
//
// The registration of the fixture asks for no approval, so the guard of
// the nested lane used to be skipped for it: the nested call ran under a
// reply that had already switched the lines.
func TestNestedSwitchGuardRefusesWorkspaceTouchingRegistration(t *testing.T) {
	f := newNestedFixtureWithChild(t, func(Stopper) Policy {
		return Policy{Access: ReadOnly, MaxOutputBytes: 1024}
	})
	f.child.noApproval = true

	var run *Run
	restore := hookStep
	hookStep = func(step string) {
		// The switch happens after the Pre of the parent admitted it and
		// before the tool of the parent runs its nested call.
		if step == "pre" && run != nil {
			run.MarkSwitched(run.noteRoundOf(t))
		}
	}
	t.Cleanup(func() { hookStep = restore })
	run = f.startRun(t, t.Context())
	if _, err := run.Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	failure := f.parent.nestedFailure()
	if failure == nil {
		t.Fatal("the nested call of the switched reply ran")
	}
	if !errors.Is(failure, ErrReplan) {
		t.Fatalf("the nested call of the switched reply returned %v, want ErrReplan", failure)
	}
	if got := f.counter.executed(); got != 1 {
		t.Fatalf("%d tools ran, want only the parent", got)
	}
	if wrote := f.child.nestedWrote(); wrote {
		t.Fatal("the nested call of the switched reply wrote its path")
	}
	// The managed file keeps the bytes the round before it left.
	handle, err := fileversion.Open(t.Context(), f.repo)
	if err != nil {
		t.Fatalf("fileversion.Open: %v", err)
	}
	defer handle.Close()
	if _, err := handle.Manifest(t.Context(), f.node); err != nil {
		t.Fatalf("Manifest: %v", err)
	}
}

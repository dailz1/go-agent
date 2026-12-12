//go:build !linux || !amd64

package fileversion

// The confined staging area is a Linux mechanism: it needs user, mount,
// PID, network, IPC and UTS namespaces, pivot_root, seccomp and pidfds.
// On every other platform the entries refuse.
//
// The probe is the one entry that answers instead of failing: on a
// platform without the mechanism its answer is Neither, with the
// platform reason, because "no confinement is available here" is a
// result and not a malfunction.

import (
	"context"
	"fmt"
)

// stagePlatform holds what the platform of the stage keeps: the handle
// on the trusted launcher and the identity of the slot. A platform
// without a launcher keeps none.
type stagePlatform struct{}

// Probe reports the strongest mode this executable, service identity,
// target and requested tool can reach on this machine.
func (s *Stager) Probe(ctx context.Context, req Requirements) Capability {
	return Capability{
		Mode: ModeNeither,
		Reasons: []Reason{{
			Code:   ReasonUnsupportedPlatform,
			Step:   ProbeStepPreconditions,
			Detail: "the confined staging area exists only on linux/amd64",
		}},
	}
}

// Create materializes one staging area for a pinned pre-image.
func (s *Stager) Create(ctx context.Context, p Preimage, want Mode) (*Stage, error) {
	return nil, fmt.Errorf("%w: the confined staging area exists only on linux/amd64", ErrUnsupported)
}

// Reopen attaches to an existing operation for recovery. It never
// launches anything.
func (s *Stager) Reopen(ctx context.Context, op OperationID) (*Stage, error) {
	return nil, fmt.Errorf("%w: the confined staging area exists only on linux/amd64", ErrUnsupported)
}

// Run admits the command at most once. Its outcome is not a stop
// credential.
func (s *Stage) Run(ctx context.Context, cmd Command) (Outcome, error) {
	return Outcome{}, fmt.Errorf("%w: the confined staging area exists only on linux/amd64", ErrUnsupported)
}

// ProveStopped fences further launches and obtains the producer's sealed
// proof, or reports that the proof is still pending.
func (s *Stage) ProveStopped(ctx context.Context) (ProducerSeal, error) {
	return ProducerSeal{}, fmt.Errorf("%w: the confined staging area exists only on linux/amd64", ErrUnsupported)
}

// ExtractPlan verifies the stopped copy and pins its net change. It
// never writes the live tree.
func (s *Stage) ExtractPlan(ctx context.Context, seal ProducerSeal) (*Plan, error) {
	return nil, fmt.Errorf("%w: the confined staging area exists only on linux/amd64", ErrUnsupported)
}

// Cleanup releases the stage only after the whole-operation stop proof
// and a synced final disposition.
func (s *Stage) Cleanup(ctx context.Context, stop OperationStop, end Disposition) error {
	return fmt.Errorf("%w: the confined staging area exists only on linux/amd64", ErrUnsupported)
}

// stageCgroupEmpty reports whether a leaf holds no process. There is no
// cgroup on this platform, so the answer is always an error: the
// absence of the mechanism proves nothing.
func stageCgroupEmpty(path string) (bool, error) {
	return false, fmt.Errorf("%w: the confined staging area exists only on linux/amd64", ErrUnsupported)
}

// stageInitPresent reports whether the init is still on the machine.
// There is no confinement on this platform, so nothing can be checked.
func stageInitPresent(init InitIdentity) (bool, error) {
	return false, fmt.Errorf("%w: the confined staging area exists only on linux/amd64", ErrUnsupported)
}

// verifyInitOutside checks the init from the trusted side. There is no
// confinement on this platform, so nothing can be checked.
func verifyInitOutside(init InitIdentity) error {
	return fmt.Errorf("%w: the confined staging area exists only on linux/amd64", ErrUnsupported)
}

// syncStageFile syncs one file or directory.
func syncStageFile(path string) error {
	return fmt.Errorf("%w: the confined staging area exists only on linux/amd64", ErrUnsupported)
}

// syncStageSlot syncs the contents of the slot and its directory
// chains.
func syncStageSlot(root string) error {
	return fmt.Errorf("%w: the confined staging area exists only on linux/amd64", ErrUnsupported)
}

// stageSlotIdentityOf returns the device and the inode of a slot.
func stageSlotIdentityOf(path string) (uint64, uint64, error) {
	return 0, 0, fmt.Errorf("%w: the confined staging area exists only on linux/amd64", ErrUnsupported)
}

// stageSlotDigest computes a digest over the content of a slot.
func stageSlotDigest(root string) (string, int, error) {
	return "", 0, fmt.Errorf("%w: the confined staging area exists only on linux/amd64", ErrUnsupported)
}

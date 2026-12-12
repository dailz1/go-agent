package fileversion

// This file holds what a stop proof is bound to.
//
// The binding is made before the command may start, so nothing about
// the run is known to the caller before the proof is bound to it. It
// names the method, the operation, the physical root, the generation,
// the launch, the identity of the namespace's init process and the
// exclusive cgroup leaf when the run has one.
//
// The identity of the init carries its start time, the identifier of
// the boot and the inode of its namespace, because a process number
// alone names nothing: the kernel reuses the numbers.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// The ways a confined run's writers are stopped and proven stopped.
const (
	// stopMethodInitReap proves the stop by the terminal reap of the
	// namespace's init process.
	stopMethodInitReap = "namespace-init-reap"

	// stopMethodInitReapGroup proves the stop by the terminal reap of
	// the namespace's init process and confirms it with the population
	// of an exclusive cgroup.
	stopMethodInitReapGroup = "namespace-init-reap+cgroup-v2"
)

// InitIdentity identifies the init process of the command's PID
// namespace.
//
// The process number alone names nothing: it is reused. The identity
// carries the start time of the process, the identifier of the boot and
// the inode of the namespace, so a later process with the same number
// cannot pass for the init.
type InitIdentity struct {
	// PID is the host process number of the init.
	PID int

	// StartTicks is the start time of the init in clock ticks since the
	// boot.
	StartTicks uint64

	// BootID is the identifier of the boot the init belongs to.
	BootID string

	// NamespaceID is the inode of the init's PID namespace.
	NamespaceID uint64
}

// Validate rejects an identity that names no process.
func (i InitIdentity) Validate() error {
	if i.PID <= 0 {
		return fmt.Errorf("%w: the init identity names no process", ErrInvalid)
	}
	if i.StartTicks == 0 {
		return fmt.Errorf("%w: the init identity carries no start time", ErrInvalid)
	}
	if i.BootID == "" {
		return fmt.Errorf("%w: the init identity carries no boot id", ErrInvalid)
	}
	if i.NamespaceID == 0 {
		return fmt.Errorf("%w: the init identity carries no namespace", ErrInvalid)
	}
	return nil
}

// Equal reports whether two identities name the same init.
func (i InitIdentity) Equal(other InitIdentity) bool {
	return i.PID == other.PID &&
		i.StartTicks == other.StartTicks &&
		i.BootID == other.BootID &&
		i.NamespaceID == other.NamespaceID
}

// CgroupIdentity identifies an exclusive cgroup v2 leaf. The leaf is
// optional: a run without one is proven by the reap of its init.
type CgroupIdentity struct {
	// Path is the absolute path of the leaf.
	Path string

	// Enrolled says the init of the run was enrolled in the leaf and
	// the membership was read back. A leaf that was never enrolled
	// carries no evidence: its population was zero before the run
	// existed, and that zero says nothing.
	Enrolled bool
}

// Valid reports whether the identity names a leaf.
func (c CgroupIdentity) Valid() bool { return c.Path != "" }

// StopBinding binds a stop proof to one operation. It is made before
// the command may start, so nothing about the run is known before the
// proof is bound to it.
type StopBinding struct {
	// Method names how the writers are stopped and proven stopped.
	Method string

	// Operation is the operation the run belongs to.
	Operation OperationID

	// Root is the canonical absolute path of the registered root.
	Root string

	// Generation is the generation of the copy the run serves.
	Generation uint64

	// LaunchID names the launch. It is the nonce that opens the gate.
	LaunchID string

	// Init identifies the namespace's init process.
	Init InitIdentity

	// Cgroup is the exclusive cgroup leaf, when the run has one.
	Cgroup CgroupIdentity
}

// Validate checks the binding against the scope it must belong to.
func (b StopBinding) Validate(scope StageScope) error {
	if err := scope.Validate(); err != nil {
		return err
	}
	if b.Method != stopMethodInitReap && b.Method != stopMethodInitReapGroup {
		return fmt.Errorf("%w: unknown stop method %q", ErrInvalid, b.Method)
	}
	if b.Operation != scope.Operation {
		return fmt.Errorf("%w: the binding belongs to operation %s", ErrOperationMismatch, b.Operation)
	}
	if b.Root != scope.Root {
		return fmt.Errorf("%w: the binding belongs to another root", ErrOperationMismatch)
	}
	if b.Generation != scope.Copy.Generation {
		return fmt.Errorf("%w: the binding was made at another generation", ErrGenerationChanged)
	}
	if b.LaunchID == "" {
		return fmt.Errorf("%w: the binding names no launch", ErrInvalid)
	}
	if err := b.Init.Validate(); err != nil {
		return err
	}
	if b.Cgroup.Valid() && b.Method != stopMethodInitReapGroup {
		return fmt.Errorf("%w: the binding names a cgroup but not its method", ErrInvalid)
	}
	return nil
}

// SealID returns the identifier of the seal this binding produces. It
// is derived from the binding itself, so two runs of one operation
// cannot carry the same seal.
func (b StopBinding) SealID() string {
	digest := sha256.New()
	fmt.Fprintf(digest, "op=%s\n", b.Operation)
	fmt.Fprintf(digest, "gen=%d\n", b.Generation)
	fmt.Fprintf(digest, "launch=%s\n", b.LaunchID)
	fmt.Fprintf(digest, "pid=%d\n", b.Init.PID)
	fmt.Fprintf(digest, "ticks=%d\n", b.Init.StartTicks)
	fmt.Fprintf(digest, "boot=%s\n", b.Init.BootID)
	fmt.Fprintf(digest, "ns=%d\n", b.Init.NamespaceID)
	return hex.EncodeToString(digest.Sum(nil))
}

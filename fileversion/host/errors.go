package host

import (
	"errors"
	"fmt"
)

// The host's own refusals. The refusals of the version layer itself live
// in the fileversion package and are matched with errors.Is there.
var (
	// ErrUnknownPolicy is returned when a registered tool has no policy.
	// The host never guesses a policy from a tool's name or its
	// annotations.
	ErrUnknownPolicy = errors.New("fileversion/host: unknown policy")

	// ErrInvalidPolicy is returned when a policy names an impossible
	// combination of access levels and capabilities.
	ErrInvalidPolicy = errors.New("fileversion/host: invalid policy")

	// ErrWriteNotGranted is returned when a call asks for a write its
	// frozen policy grants no way. A registration that touches no path of
	// the workspace, or one that only reads, writes through no grant: the
	// grant of another call grants it nothing.
	ErrWriteNotGranted = errors.New("fileversion/host: the policy grants no write")

	// ErrConfinementUnavailable is returned when the confinement a policy
	// requires cannot be established. The operation is refused or
	// downgraded to read-only; it is never run unconfined.
	ErrConfinementUnavailable = errors.New("fileversion/host: confinement unavailable")

	// ErrStopUnconfirmed is returned when a policy grants a write and
	// the host cannot prove that the writers of the operation stopped.
	// The write is refused; a writer that may still be alive is never
	// taken for a stopped one.
	ErrStopUnconfirmed = errors.New("fileversion/host: stop unconfirmed")

	// ErrSessionClosed is returned by every operation on a closed
	// session.
	ErrSessionClosed = errors.New("fileversion/host: session closed")

	// ErrStoreNotOwned is returned when a session store is used without
	// this process holding its ownership lease.
	ErrStoreNotOwned = errors.New("fileversion/host: store not owned")

	// ErrStoreAlreadyOwned is returned when another process or another
	// handle already holds the ownership lease of a session store.
	ErrStoreAlreadyOwned = errors.New("fileversion/host: store already owned")

	// ErrNotWired is returned by an entry point whose machinery is owned
	// by a later task. The call refuses instead of running half of a
	// workflow.
	ErrNotWired = errors.New("fileversion/host: not wired yet")

	// ErrInvalidConfig is returned when a configuration cannot start a
	// session at all.
	ErrInvalidConfig = errors.New("fileversion/host: invalid configuration")

	// ErrRunAlreadyStarted is returned when a run is executed twice. The
	// iterator of a run is one-shot.
	ErrRunAlreadyStarted = errors.New("fileversion/host: run already started")

	// ErrRunIncomplete is returned when a managed run ended without a
	// result of the kernel.
	ErrRunIncomplete = errors.New("fileversion/host: run incomplete")

	// ErrStartScanFailed is returned when the round-start scan of a run
	// published no result. A run that never started has no opening.
	ErrStartScanFailed = errors.New("fileversion/host: start scan failed")

	// ErrAmbiguousEstablishment is returned when the evidence cannot tell
	// a failed setup from an established invocation. The run stays pending
	// for an explicit decision.
	ErrAmbiguousEstablishment = errors.New("fileversion/host: ambiguous establishment")

	// ErrGrantMissing is returned when a Pre finds no approval to
	// consume. The grant of a call is one-use, and a call that never
	// asked for one holds none.
	ErrGrantMissing = errors.New("fileversion/host: no grant to consume")

	// ErrGrantMismatch is returned when a grant does not match the call
	// that presents it: other arguments, another registration, another
	// attempt, another target or another plan.
	ErrGrantMismatch = errors.New("fileversion/host: the grant does not match the call")

	// ErrGrantExpired is returned when the grant of a call expired.
	ErrGrantExpired = errors.New("fileversion/host: the grant expired")

	// ErrStaleRead is returned when a read credential no longer stands
	// for the state of its path.
	ErrStaleRead = errors.New("fileversion/host: the read credential is stale")

	// ErrSwitched is returned when the reply in flight switched lines.
	// The switched reply no longer describes the workspace the call would
	// read or write.
	ErrSwitched = errors.New("fileversion/host: the reply switched lines")

	// ErrReplan is the refusal of a call that belongs to a reply which
	// switched lines.
	//
	// The text is the one the capture contract names: the lines changed,
	// so the model has to plan again. The refusal reaches the model as a
	// tool result, and it is a switch refusal as well: errors.Is finds
	// ErrSwitched through it.
	ErrReplan = fmt.Errorf("已换线，请重新规划: %w", ErrSwitched)

	// ErrRoundMismatch is returned when a call belongs to a round the run
	// does not serve, or to a round that never asked for a request. The
	// round works on the environment it built, and a call of another
	// round is refused.
	ErrRoundMismatch = errors.New("fileversion/host: the call belongs to another round")

	// ErrWritebackRefused is returned when the write-back of an unknown
	// write set carries no approval of its own, or when its plan reaches
	// beyond the scope the staged execution ran under.
	ErrWritebackRefused = errors.New("fileversion/host: the write-back was refused")
)

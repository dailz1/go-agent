package host

import "errors"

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

	// ErrMandatoryOptionConflict is returned when managed execution would
	// override a mandatory agent option. The mandatory options are
	// installed last.
	ErrMandatoryOptionConflict = errors.New("fileversion/host: mandatory option conflict")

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
)

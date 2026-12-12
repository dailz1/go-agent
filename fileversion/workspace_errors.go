package fileversion

import "errors"

// The upper layers' refusals. The storage core's own sentinels
// (ErrBusy, ErrUnsupported, ErrQuotaExceeded, ErrOperationMismatch) are
// shared with this layer: a caller classifies them with errors.Is and
// never by the package they were declared in.
//
// A wrapped I/O error and a wrapped context error stay what they are. A
// failed sync is reported as the sync failure it is and never as an
// ordinary permission refusal, because the two demand different recovery
// and a caller that cannot tell them apart retries a mutation that may
// already have happened.
var (
	// ErrRecoveryRequired is returned when an unresolved operation keeps
	// the project from normal admission.
	ErrRecoveryRequired = errors.New("fileversion: recovery required")

	// ErrFrozen is returned when the thread is frozen for cancellation or
	// recovery.
	ErrFrozen = errors.New("fileversion: thread frozen")

	// ErrRootChanged is returned when the physical identity of a
	// registered root no longer matches its registration.
	ErrRootChanged = errors.New("fileversion: root identity changed")

	// ErrRootOverlap is returned when a registration overlaps another
	// registered root.
	ErrRootOverlap = errors.New("fileversion: root overlaps another registration")

	// ErrGenerationChanged is returned when a credential or a thread
	// expectation no longer matches the copy's generation.
	ErrGenerationChanged = errors.New("fileversion: generation changed")

	// ErrBindingConfirmationRequired is returned when a binding needs an
	// explicit confirmation before it may be applied.
	ErrBindingConfirmationRequired = errors.New("fileversion: binding confirmation required")

	// ErrReserveUnavailable is returned when the actual reserved capacity
	// is not available, even though the logical quota allows the work.
	ErrReserveUnavailable = errors.New("fileversion: reserved capacity unavailable")

	// ErrLockOrder is returned when a lock acquisition would wait for an
	// outer lock while an inner lock is held. The refusal keeps the fixed
	// order instead of deadlocking.
	ErrLockOrder = errors.New("fileversion: lock order violated")

	// ErrControlProjectConflict is returned when a session store and a
	// thread would get a second control project, or when a project would
	// control a second session store and thread.
	ErrControlProjectConflict = errors.New("fileversion: control project conflict")
)

// The run lifecycle refusals.
var (
	// ErrExplicitThreadRequired is returned when a managed run is
	// requested without a nonempty durable thread identifier.
	ErrExplicitThreadRequired = errors.New("fileversion: explicit thread required")

	// ErrRunAlreadyStarted is returned when a run that has already been
	// started is started again.
	ErrRunAlreadyStarted = errors.New("fileversion: run already started")

	// ErrStartScanFailed is returned when the opening scan of a run could
	// not produce a committed result.
	ErrStartScanFailed = errors.New("fileversion: start scan failed")

	// ErrStartConflict is returned when the opening scan found a head
	// conflict that needs a recorded decision.
	ErrStartConflict = errors.New("fileversion: start conflict")

	// ErrStopUnconfirmed is returned when the stop of an operation could
	// not be proven.
	ErrStopUnconfirmed = errors.New("fileversion: stop unconfirmed")

	// ErrSavePending is returned when a savepoint is still owed.
	ErrSavePending = errors.New("fileversion: save pending")

	// ErrRecoveryDecisionRequired is returned when recovery needs an
	// explicit user decision before it may continue.
	ErrRecoveryDecisionRequired = errors.New("fileversion: recovery decision required")

	// ErrPendingWork is returned when a session is closed while work or
	// an obligation still needs it.
	ErrPendingWork = errors.New("fileversion: pending work")
)

// The write service refusals.
var (
	// ErrOutsideScope is returned when a path is outside the operation's
	// approved scope.
	ErrOutsideScope = errors.New("fileversion: path outside scope")

	// ErrExcludedPath is returned when a path is excluded from capture.
	ErrExcludedPath = errors.New("fileversion: path excluded")

	// ErrUnsupportedPathType is returned for a path whose type the write
	// service cannot handle, such as a link or a special file.
	ErrUnsupportedPathType = errors.New("fileversion: unsupported path type")

	// ErrUnreadablePreimage is returned when the synchronized preimage
	// cannot be read back for the byte comparison.
	ErrUnreadablePreimage = errors.New("fileversion: preimage unreadable")

	// ErrStaleRead is returned when a read credential no longer stands
	// for the path's current state.
	ErrStaleRead = errors.New("fileversion: stale read credential")

	// ErrWriteConflict is returned when the live state differs from the
	// state the write expected.
	ErrWriteConflict = errors.New("fileversion: write conflict")

	// ErrApprovalRequired is returned when a write needs an approval that
	// was not granted.
	ErrApprovalRequired = errors.New("fileversion: approval required")

	// ErrApprovalStale is returned when the approval no longer covers the
	// plan it was given for.
	ErrApprovalStale = errors.New("fileversion: approval stale")

	// ErrOutputLimit is returned when a write would exceed the bounds of
	// its plan.
	ErrOutputLimit = errors.New("fileversion: output limit exceeded")
)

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

	// ErrSessionClosed is returned by every operation on a closed
	// session.
	ErrSessionClosed = errors.New("fileversion/host: session closed")

	// ErrStoreNotOwned is returned when a session store is used without
	// this process holding its ownership lease.
	ErrStoreNotOwned = errors.New("fileversion/host: store not owned")

	// ErrMandatoryOptionConflict is returned when managed execution would
	// override a mandatory agent option. The mandatory options are
	// installed last.
	ErrMandatoryOptionConflict = errors.New("fileversion/host: mandatory option conflict")
)

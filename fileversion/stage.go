package fileversion

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
)

// This file holds the confined staging area's public surface: the
// capability probe's answer, the seat-scoped staging service, the
// command the stage admits, the plan it extracts and the two separate
// stop proofs.
//
// Three rules run through the whole surface.
//
// The staging entries hang off a seat-scoped service instead of
// package-level functions, so no entry can be mistaken for the
// repository constructor (R28).
//
// The two stop proofs stay separate. A producer seal says the tool and
// its writers stopped; the whole-operation stop says the write-back side
// finished its last write ordinal. Only the producer seal permits
// extracting the net change; only the whole-operation stop permits the
// live post-scan, releasing the seat and cleaning up (R5).
//
// The confinement itself is built by the later staging tasks. What this
// file fixes is the contract they implement: the closed mode set, the
// reason codes, the validation every entry performs before it acts and
// the refusals.

// Mode is the confinement a staging area offers. The set is closed:
// exactly Writable, ReadOnly or Neither.
type Mode string

const (
	// ModeWritable is a staging area whose copy the tool may write.
	ModeWritable Mode = "Writable"

	// ModeReadOnly is a staging area whose copy the tool may only read.
	ModeReadOnly Mode = "ReadOnly"

	// ModeNeither is no staging area at all.
	ModeNeither Mode = "Neither"
)

// ParseMode returns the mode with the given name. A name outside the
// closed set is an error: no other value can reach a Capability.
func ParseMode(name string) (Mode, error) {
	switch mode := Mode(name); mode {
	case ModeWritable, ModeReadOnly, ModeNeither:
		return mode, nil
	default:
		return ModeNeither, fmt.Errorf("%w: unknown staging mode %q", ErrInvalid, name)
	}
}

// Valid reports whether the mode is one of the three.
func (m Mode) Valid() bool {
	switch m {
	case ModeWritable, ModeReadOnly, ModeNeither:
		return true
	default:
		return false
	}
}

// The probe's reason codes. They are stable: a caller classifies a
// refusal by its code, not by its text.
const (
	// ReasonAborted marks a probe that did not finish because its
	// context ended.
	ReasonAborted = "Aborted"

	// ReasonUnsupportedPlatform marks a platform without a confined
	// staging area.
	ReasonUnsupportedPlatform = "UnsupportedPlatform"

	// ReasonUnsupportedPrincipal marks an identity the confinement
	// cannot use.
	ReasonUnsupportedPrincipal = "UnsupportedPrincipal"

	// ReasonUnsafeGroups marks a path the sandbox shows that the
	// identity's own groups can write (R23).
	ReasonUnsafeGroups = "UnsafeGroups"

	// ReasonUntrustedExecutable marks an executable the sandbox may not
	// re-exec.
	ReasonUntrustedExecutable = "UntrustedExecutable"

	// ReasonRootUnverified marks a registered root that is missing, not
	// a directory or not canonical.
	ReasonRootUnverified = "RootUnverified"

	// ReasonPathConflict marks a path that collides with a reserved
	// runtime path or reaches into the live tree.
	ReasonPathConflict = "PathConflict"

	// ReasonCoreDumpUnverified marks a crash handler whose behaviour
	// cannot be verified from this machine.
	ReasonCoreDumpUnverified = "CoreDumpUnverified"

	// ReasonCoreDumpWriteChannel marks a crash handler that can write
	// outside the staging area.
	ReasonCoreDumpWriteChannel = "CoreDumpWriteChannel"

	// ReasonNetworkRequired marks a tool that needs network access.
	ReasonNetworkRequired = "NetworkRequired"

	// ReasonRemoteWriterUnproven marks a tool whose writes come from
	// outside this process.
	ReasonRemoteWriterUnproven = "RemoteWriterUnproven"

	// ReasonWritableNotEstablished marks the writable profile that this
	// build does not establish.
	ReasonWritableNotEstablished = "WritableNotEstablished"

	// ReasonNoBoundedSlot marks a machine without the bounded
	// persistent slot a writable stage needs.
	ReasonNoBoundedSlot = "NoBoundedSlot"

	// ReasonObserverUnavailable marks a machine whose syscall observer
	// cannot be established, so the logical byte cap has nothing to
	// enforce it.
	ReasonObserverUnavailable = "ObserverUnavailable"

	// ReasonIsolationUnproven marks a machine where the confinement
	// itself could not be measured: the re-exec, the mappings, the
	// private mounts, the pivot, the descriptor closure, the credential
	// drop or the syscall profile did not hold.
	ReasonIsolationUnproven = "IsolationUnproven"

	// ReasonUserNSDenied marks a user namespace the kernel refused.
	ReasonUserNSDenied = "UserNSDenied"

	// ReasonIDMapDenied marks an identity mapping the kernel refused.
	ReasonIDMapDenied = "IDMapDenied"

	// ReasonMountDenied marks a mount the kernel refused.
	ReasonMountDenied = "MountDenied"

	// ReasonPivotDenied marks a pivot the kernel refused.
	ReasonPivotDenied = "PivotDenied"

	// ReasonProfileDenied marks a syscall profile the kernel refused.
	ReasonProfileDenied = "ProfileDenied"

	// ReasonStopUnprovable marks a machine where the writers of a run
	// cannot be proven stopped.
	ReasonStopUnprovable = "StopUnprovable"

	// ReasonUncontrolledLiveWriter marks a machine with a writer the
	// exclusion cannot reach.
	ReasonUncontrolledLiveWriter = "UncontrolledLiveWriter"

	// ReasonRepositorySyncUnverified marks a repository whose durable
	// state could not be verified.
	ReasonRepositorySyncUnverified = "RepositorySyncUnverified"
)

// The probe's steps. Step 1 checks the machine and the request; steps 2
// to 4 measure the confinement itself and arrive with the later staging
// tasks.
const (
	// ProbeStepPreconditions covers the identity, the trusted
	// executable, the registered root, the path conflicts, the
	// crash-handler policy and the requested network and remote
	// behavior.
	ProbeStepPreconditions = 1

	// ProbeStepIsolation covers the measurement of the confinement
	// itself: the re-exec, the mappings, the private mounts, the pivot,
	// the descriptor closure, the credential drop and the syscall
	// profile.
	ProbeStepIsolation = 2

	// ProbeStepWritable covers the writable profile's measurement.
	ProbeStepWritable = 3
)

// Reason is one typed reason the probe gives. Code is stable and
// machine-readable; Step is the probe step that produced it; Syscall and
// Errno keep the system call and the errno the failure came from,
// because EPERM alone cannot tell seccomp, a missing permission and
// AppArmor apart; Detail explains it in one sentence.
type Reason struct {
	// Code is the stable reason code.
	Code string

	// Step is the probe step that produced the reason.
	Step int

	// Syscall is the raw system call number the failure came from, 0
	// when the reason did not come from a system call.
	Syscall int

	// Errno is the errno the kernel returned, 0 when none applies.
	Errno int

	// Detail explains the reason in one sentence.
	Detail string
}

// Capability is the probe's answer for one executable, one service
// identity, one target and one requested tool. It is not a machine-wide
// promise.
//
// Mode is the strongest confinement this build can justify for the
// request. The isolation measurements that prove it arrive with the
// later staging tasks and can only narrow it, so a mode here is a
// permission to try, not a measurement. StopMethod, StageBacking and
// ProfileDigest name the mechanism and the profile; the last two stay
// empty until a profile was measured.
type Capability struct {
	// Mode is the strongest mode the request may use.
	Mode Mode

	// StopMethod names how writers would be stopped and proven stopped.
	StopMethod string

	// StageBacking names the backing the copy would live on.
	StageBacking string

	// ProfileDigest identifies the measured confinement profile.
	ProfileDigest string

	// Reasons explain why stronger modes were not offered.
	Reasons []Reason
}

// Validate rejects a capability whose mode is outside the closed set.
func (c Capability) Validate() error {
	if !c.Mode.Valid() {
		return fmt.Errorf("%w: unknown staging mode %q", ErrInvalid, c.Mode)
	}
	return nil
}

// Requirements describes what the requested tool needs from the staging
// area.
type Requirements struct {
	// Tool names the requested tool.
	Tool string

	// Target names the target path or scope the tool works on.
	Target string

	// Writable asks for a staging area the tool may write. A writable
	// request is never answered with a read-only mode: it is refused
	// with the reason that says why.
	Writable bool

	// Network asks for network access. The confined profile has no
	// network, so the request is refused.
	Network bool

	// RemoteWriter asks for a writer outside this process. Its writes
	// cannot be attributed to the staging area, so the request is
	// refused.
	RemoteWriter bool
}

// Config describes the machine and the registration a staging area is
// admitted for. Every field is checked by the probe; a field that does
// not hold becomes a typed reason rather than a Go error, so the caller
// learns why the confinement is unavailable.
type Config struct {
	// Executable is the host executable the sandbox re-execs. It must
	// be an absolute path to a file no one but the service identity and
	// root may write.
	Executable string

	// ServiceUID and ServiceGID are the identity the sandbox runs as.
	// It must be an unprivileged identity, and an unprivileged launcher
	// can only map its own.
	ServiceUID int
	ServiceGID int

	// Root is the canonical absolute path of the registered root.
	Root string

	// VisiblePaths are the paths the sandbox shows. Every one of them
	// must be unreachable for writing through the identity's groups
	// (R23). A path that does not exist yet is not visible to anything
	// and is skipped.
	VisiblePaths []string

	// StageSlot is the absolute path of the bounded persistent slot the
	// writable copy of the workspace lives on. The host prepares it: a
	// dedicated filesystem of at most a gibibyte with a bounded number
	// of inodes, outside the workspace and the repository. An empty
	// path means the host offers no writable stage, and the probe
	// answers with the no-bounded-slot reason.
	StageSlot string

	// ControlDir is the directory the durable records of the operation
	// live in: the arming, the receipt of the wait and the seal. The
	// host prepares it. An empty path means the records live in a
	// private directory of their own, and a writable stage keeps them
	// next to the slot.
	ControlDir string

	// HostArgs are the arguments the host program is re-executed with
	// inside the namespaces.
	HostArgs []string

	// Runtime names the approved files a command may run against. The
	// synthetic root carries no host filesystem, so a command that is
	// not in this list cannot run at all.
	Runtime RuntimeManifest

	// ProbeCommand is the command the capability probe measures the
	// confinement with. It has to be a program of the runtime manifest.
	ProbeCommand Command

	// Workspace is the repository the pre-image and the candidate
	// objects come from and go to. A stage without one can neither
	// materialize a pre-image nor pin a candidate.
	Workspace *Workspace
}

// StageScope is the admission scope of one staging area: the operation,
// the physical copy and the registered root it serves. The seat layer
// fills it from the seat it holds; a zero scope admits nothing.
type StageScope struct {
	// Operation is the operation the staging area belongs to.
	Operation OperationID

	// Copy is the physical copy the staging area serves. Its
	// generation is the generation the scope is at.
	Copy CopyState

	// Root is the canonical absolute path of the registered root.
	Root string
}

// Validate rejects a scope that names no operation, no copy or no root.
func (s StageScope) Validate() error {
	if !s.Operation.Valid() {
		return fmt.Errorf("%w: the staging scope names no operation", ErrInvalid)
	}
	if s.Copy.CopyID == "" || s.Copy.RegistrationID == "" {
		return fmt.Errorf("%w: the staging scope names no copy", ErrInvalid)
	}
	if s.Root == "" {
		return fmt.Errorf("%w: the staging scope names no root", ErrInvalid)
	}
	if !filepath.IsAbs(s.Root) {
		return fmt.Errorf("%w: the staging scope root %q is not absolute", ErrInvalid, s.Root)
	}
	return nil
}

// Role is the role a host executable is re-executed as inside the
// confined staging area.
type Role string

const (
	// RoleLauncher is the trusted launcher outside the sandbox: it
	// creates the namespaces and re-executes the host binary.
	RoleLauncher Role = "launcher"

	// RoleWrapper is the re-executed host inside the namespaces: it
	// builds the synthetic root and execs the payload.
	RoleWrapper Role = "wrapper"

	// RolePayload is the command itself, running as the namespace's
	// init process.
	RolePayload Role = "payload"
)

// The environment markers that select the role and carry the control
// pipe. The marker alone selects nothing: only the private one-shot
// control pipe authorizes the operation.
const (
	// EnvRoleMarker names the environment variable that selects the
	// role.
	EnvRoleMarker = "FILEVERSION_HOST_ROLE"

	// EnvControlFD names the environment variable that carries the file
	// descriptor of the private one-shot control pipe.
	EnvControlFD = "FILEVERSION_HOST_CONTROL_FD"
)

// ParseRole returns the role with the given name. A name outside the
// set is an error: an unknown role is never treated as an ordinary host.
func ParseRole(name string) (Role, error) {
	switch role := Role(name); role {
	case RoleLauncher, RoleWrapper, RolePayload:
		return role, nil
	default:
		return "", fmt.Errorf("%w: unknown re-exec role %q", ErrInvalid, name)
	}
}

// Command is one command to run inside a staging area. It carries no
// live-root descriptor and no unrestricted host callback: the stage
// builds every descriptor it hands to the command itself, from the
// frozen environment.
type Command struct {
	// Path is the absolute path of the program to run inside the stage.
	Path string

	// Args are the arguments, starting with argv[0].
	Args []string

	// Env is the environment, already reduced to the frozen set.
	Env []string

	// Dir is the working directory inside the stage.
	Dir string

	// Stdin is the bounded standard input.
	Stdin []byte
}

// validate checks the command before it is admitted.
func (c Command) validate() error {
	if c.Path == "" || !filepath.IsAbs(c.Path) {
		return fmt.Errorf("%w: the command path must be absolute", ErrInvalid)
	}
	if len(c.Args) == 0 {
		return fmt.Errorf("%w: the command needs its arguments", ErrInvalid)
	}
	return nil
}

// Outcome is the result of one admitted command. It is not a stop
// credential: a command that exited says nothing about whether other
// writers are gone.
type Outcome struct {
	// ExitCode is the command's exit status, -1 when it was killed.
	ExitCode int

	// Stdout and Stderr are the captured output, bounded.
	Stdout []byte
	Stderr []byte
}

// The staging refusals that are not the storage core's own.
var (
	// ErrConfinementUnavailable is returned when the confinement a
	// request needs cannot be established on this machine. The request
	// is refused; it is never run unconfined and never answered with a
	// weaker mode without saying so.
	ErrConfinementUnavailable = errors.New("fileversion: confinement unavailable")

	// ErrStopPending is returned when the stop proof is not available
	// yet. The waiter keeps waiting and the logical seat is retained.
	ErrStopPending = errors.New("fileversion: stop pending")

	// ErrAlreadyAdmitted is returned when a staging area is asked to
	// admit a second command.
	ErrAlreadyAdmitted = errors.New("fileversion: staging area already admitted its command")

	// ErrStageFenced is returned when a staging area is asked to launch
	// after its stop was proven or its proof was asked for.
	ErrStageFenced = errors.New("fileversion: staging area is fenced against new launches")

	// ErrNoNetChange is returned when the sealed stage holds no change
	// of the pre-image. There is no plan to import, and that is not a
	// failure of the run.
	ErrNoNetChange = errors.New("fileversion: the stage holds no net change")
)

// ConfinementError reports that the confinement a request needs cannot be
// established. It carries the probe's reasons, so a caller learns why
// without asking again.
type ConfinementError struct {
	// Mode is the mode the probe established.
	Mode Mode

	// Reasons are the typed reasons the probe gave.
	Reasons []Reason
}

// Error implements error.
func (e *ConfinementError) Error() string {
	if len(e.Reasons) == 0 {
		return fmt.Sprintf("fileversion: confinement unavailable: mode %s", e.Mode)
	}
	return fmt.Sprintf("fileversion: confinement unavailable: mode %s: %s: %s",
		e.Mode, e.Reasons[0].Code, e.Reasons[0].Detail)
}

// Is makes errors.Is(err, ErrConfinementUnavailable) true.
func (e *ConfinementError) Is(target error) bool { return target == ErrConfinementUnavailable }

// Stager is the seat-scoped service that owns staging areas. It hangs off
// a scope, so no staging entry point shares a name with the repository
// constructor (R28).
type Stager struct {
	scope StageScope
	cfg   Config
}

// NewStager returns the staging service for one scope and machine
// configuration. A scope that admits nothing is refused; a
// configuration that does not hold becomes a probe reason instead.
func NewStager(scope StageScope, cfg Config) (*Stager, error) {
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	return &Stager{scope: scope, cfg: cfg}, nil
}

// Scope returns the scope the service serves.
func (s *Stager) Scope() StageScope { return s.scope }

// Config returns the machine configuration the service probes with.
func (s *Stager) Config() Config { return s.cfg }

// Stage is one confined staging area. It carries the scope it serves,
// the mode it was admitted with and the two one-way fences: the command
// admission and the launch fence.
type Stage struct {
	scope StageScope
	mode  Mode
	cfg   Config

	// preimage is the pinned pre-image the stage materialized.
	preimage Preimage

	// tree is the directory the copy lives in.
	tree string

	// control is the directory the durable records of the operation live
	// in.
	control string

	// repo is the repository the objects come from and go to.
	repo *Workspace

	// launchID names the launch of the operation. It is empty until the
	// command is admitted.
	launchID string

	mu       sync.Mutex
	admitted bool
	fenced   bool
	launcher stageLauncherHandle
}

// Scope returns the scope the stage serves.
func (s *Stage) Scope() StageScope { return s.scope }

// Mode returns the mode the stage was admitted with.
func (s *Stage) Mode() Mode { return s.mode }

// admit takes the stage's single command admission. The admission is
// spent when the run starts, not when it ends: a runtime that fails
// after the command was started leaves the stage spent, because the
// command may have run.
func (s *Stage) admit(cmd Command) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fenced {
		return ErrStageFenced
	}
	if s.admitted {
		return ErrAlreadyAdmitted
	}
	if err := cmd.validate(); err != nil {
		return err
	}
	s.admitted = true
	return nil
}

// fence closes the stage against further launches. It is called before
// the stop proof is obtained, so no writer can start while the proof is
// pending.
func (s *Stage) fence() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fenced = true
}

// Fenced reports whether the stage refuses new launches.
func (s *Stage) Fenced() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fenced
}

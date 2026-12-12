package fileversion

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

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"
)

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

// Preimage is the pinned pre-image a staging area materializes: the
// committed content the tool sees as its starting state, bound to the
// scope it was taken in. The stage materializes this pre-image and
// never a second copy of the live tree.
type Preimage struct {
	op        OperationID
	copyState CopyState
	root      string
	head      NodeID
	tree      string
}

// NewPreimage binds a pre-image to a scope.
func NewPreimage(scope StageScope, head NodeID, tree string) (Preimage, error) {
	if err := scope.Validate(); err != nil {
		return Preimage{}, err
	}
	if tree == "" {
		return Preimage{}, fmt.Errorf("%w: the pre-image names no tree", ErrInvalid)
	}
	return Preimage{
		op:        scope.Operation,
		copyState: scope.Copy,
		root:      scope.Root,
		head:      head,
		tree:      tree,
	}, nil
}

// Validate checks the pre-image against the scope it must belong to. The
// zero pre-image is refused.
func (p Preimage) Validate(scope StageScope) error {
	if p.op == "" || p.tree == "" {
		return fmt.Errorf("%w: the pre-image is empty", ErrInvalid)
	}
	if p.op != scope.Operation {
		return fmt.Errorf("%w: the pre-image belongs to operation %s", ErrOperationMismatch, p.op)
	}
	if p.copyState.CopyID != scope.Copy.CopyID {
		return fmt.Errorf("%w: the pre-image belongs to copy %s", ErrOperationMismatch, p.copyState.CopyID)
	}
	if p.root != scope.Root {
		return fmt.Errorf("%w: the pre-image belongs to another root", ErrOperationMismatch)
	}
	return nil
}

// Head returns the committed node the pre-image was taken at.
func (p Preimage) Head() NodeID { return p.head }

// Tree returns the tree digest of the pre-image.
func (p Preimage) Tree() string { return p.tree }

// Plan is the net change a stopped staging area proposes, pinned against
// the pre-image it was computed from. It is intent only: applying it
// stays on the single write service, never on the stage.
type Plan struct {
	op         OperationID
	copyState  CopyState
	root       string
	generation uint64
	rows       []PlanRow
	digest     string
}

// NewPlan pins the rows of a net change to a scope. The digest is
// computed over the rows, so a plan that is carried anywhere else can
// be checked against what it says it contains.
func NewPlan(scope StageScope, rows []PlanRow) (Plan, error) {
	if err := scope.Validate(); err != nil {
		return Plan{}, err
	}
	if len(rows) == 0 {
		return Plan{}, fmt.Errorf("%w: the plan has no rows", ErrInvalid)
	}
	digest, err := planDigest(rows)
	if err != nil {
		return Plan{}, err
	}
	pinned := make([]PlanRow, len(rows))
	copy(pinned, rows)
	return Plan{
		op:         scope.Operation,
		copyState:  scope.Copy,
		root:       scope.Root,
		generation: scope.Copy.Generation,
		rows:       pinned,
		digest:     digest,
	}, nil
}

// Rows returns the rows of the net change.
func (p Plan) Rows() []PlanRow {
	rows := make([]PlanRow, len(p.rows))
	copy(rows, p.rows)
	return rows
}

// Digest returns the digest over the pinned rows.
func (p Plan) Digest() string { return p.digest }

// Validate checks the plan against the scope it must belong to. The
// zero plan is refused.
func (p Plan) Validate(scope StageScope) error {
	if p.op == "" || p.digest == "" || len(p.rows) == 0 {
		return fmt.Errorf("%w: the plan is empty", ErrInvalid)
	}
	if p.op != scope.Operation {
		return fmt.Errorf("%w: the plan belongs to operation %s", ErrOperationMismatch, p.op)
	}
	if p.copyState.CopyID != scope.Copy.CopyID {
		return fmt.Errorf("%w: the plan belongs to copy %s", ErrOperationMismatch, p.copyState.CopyID)
	}
	if p.generation != scope.Copy.Generation {
		return fmt.Errorf("%w: the plan was computed at another generation", ErrGenerationChanged)
	}
	if p.root != scope.Root {
		return fmt.Errorf("%w: the plan belongs to another root", ErrOperationMismatch)
	}
	return nil
}

// planDigest computes the digest over the rows of a plan. The rows are
// hashed length-prefixed, so no two different row lists share a
// digest.
func planDigest(rows []PlanRow) (string, error) {
	h := sha256.New()
	for _, row := range rows {
		encoded, err := encodeCanonical(row)
		if err != nil {
			return "", fmt.Errorf("%w: a plan row cannot be encoded: %v", ErrInvalid, err)
		}
		writeLengthPrefixed(h, encoded)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// The dispositions a staging area can end in. They match the capture
// vocabulary: an operation that never started a writer and an operation
// that joined the write-back.
const (
	// DispositionNeverStarted is the disposition of an operation that
	// never started a writer.
	DispositionNeverStarted = "neverStarted"

	// DispositionJoined is the disposition of an operation that joined
	// the write-back and finished its last write ordinal.
	DispositionJoined = "joined"
)

// Disposition is the synced final disposition of an operation. Cleanup
// accepts it only together with the whole-operation stop proof; the
// zero disposition releases nothing.
type Disposition struct {
	op             OperationID
	copyState      CopyState
	root           string
	kind           string
	sealID         string
	lastWriteOrder uint64
}

// NewDisposition records the final disposition of an operation.
func NewDisposition(scope StageScope, kind, sealID string, lastWriteOrder uint64) (Disposition, error) {
	if err := scope.Validate(); err != nil {
		return Disposition{}, err
	}
	switch kind {
	case DispositionNeverStarted:
		if lastWriteOrder != 0 {
			return Disposition{}, fmt.Errorf("%w: an operation that never started has no write ordinal", ErrInvalid)
		}
	case DispositionJoined:
		if lastWriteOrder == 0 {
			return Disposition{}, fmt.Errorf("%w: a joined operation has a write ordinal", ErrInvalid)
		}
	default:
		return Disposition{}, fmt.Errorf("%w: unknown disposition %q", ErrInvalid, kind)
	}
	if sealID == "" {
		return Disposition{}, fmt.Errorf("%w: the disposition names no seal", ErrInvalid)
	}
	return Disposition{
		op:             scope.Operation,
		copyState:      scope.Copy,
		root:           scope.Root,
		kind:           kind,
		sealID:         sealID,
		lastWriteOrder: lastWriteOrder,
	}, nil
}

// Validate checks the disposition against the scope it must belong to.
func (d Disposition) Validate(scope StageScope) error {
	if d.op == "" || d.kind == "" || d.sealID == "" {
		return fmt.Errorf("%w: the disposition is empty", ErrInvalid)
	}
	if d.op != scope.Operation {
		return fmt.Errorf("%w: the disposition belongs to operation %s", ErrOperationMismatch, d.op)
	}
	if d.copyState.CopyID != scope.Copy.CopyID {
		return fmt.Errorf("%w: the disposition belongs to copy %s", ErrOperationMismatch, d.copyState.CopyID)
	}
	if d.root != scope.Root {
		return fmt.Errorf("%w: the disposition belongs to another root", ErrOperationMismatch)
	}
	return nil
}

// The producer's exit results. They say how the staged run ended, not
// whether it succeeded.
const (
	// ProducerResultClean means the producer stopped without touching a
	// limit.
	ProducerResultClean = "clean"

	// ProducerResultLimit means the producer stopped after touching a
	// capacity limit.
	ProducerResultLimit = "limit"

	// ProducerResultObservationLost means the producer's observation of
	// its writers was lost, so nothing can be said about them.
	ProducerResultObservationLost = "observationLost"
)

// ProducerSeal is the producer's sealed proof that the staged command
// and its writers stopped. Only a producer seal permits extracting the
// net change (R5).
type ProducerSeal struct {
	op         OperationID
	copyState  CopyState
	root       string
	generation uint64
	result     string
	sealID     string
}

// NewProducerSeal records the producer's sealed proof of a stop.
func NewProducerSeal(scope StageScope, result, sealID string) (ProducerSeal, error) {
	if err := scope.Validate(); err != nil {
		return ProducerSeal{}, err
	}
	switch result {
	case ProducerResultClean, ProducerResultLimit, ProducerResultObservationLost:
	default:
		return ProducerSeal{}, fmt.Errorf("%w: unknown producer result %q", ErrInvalid, result)
	}
	if sealID == "" {
		return ProducerSeal{}, fmt.Errorf("%w: the producer seal names no seal", ErrInvalid)
	}
	return ProducerSeal{
		op:         scope.Operation,
		copyState:  scope.Copy,
		root:       scope.Root,
		generation: scope.Copy.Generation,
		result:     result,
		sealID:     sealID,
	}, nil
}

// Result returns how the staged run ended.
func (p ProducerSeal) Result() string { return p.result }

// SealID returns the identifier of the sealed record.
func (p ProducerSeal) SealID() string { return p.sealID }

// Validate checks the seal against the scope it must belong to. The
// zero seal confers nothing.
func (p ProducerSeal) Validate(scope StageScope) error {
	if p.op == "" || p.sealID == "" || p.result == "" {
		return fmt.Errorf("%w: the producer seal is empty", ErrInvalid)
	}
	if p.op != scope.Operation {
		return fmt.Errorf("%w: the producer seal belongs to operation %s", ErrOperationMismatch, p.op)
	}
	if p.copyState.CopyID != scope.Copy.CopyID {
		return fmt.Errorf("%w: the producer seal belongs to copy %s", ErrOperationMismatch, p.copyState.CopyID)
	}
	if p.generation != scope.Copy.Generation {
		return fmt.Errorf("%w: the producer seal was made at another generation", ErrGenerationChanged)
	}
	if p.root != scope.Root {
		return fmt.Errorf("%w: the producer seal belongs to another root", ErrOperationMismatch)
	}
	return nil
}

// OperationStop is the whole-operation stop proof: the write-back side
// finished its last write ordinal. Only this proof permits the live
// post-scan, releasing the seat and cleaning up (R5). It is deliberately
// not the producer's seal: extraction needs the producer's seal alone,
// while the write-back must not wait for an extraction that needs a plan
// it has not produced yet.
type OperationStop struct {
	op             OperationID
	copyState      CopyState
	root           string
	generation     uint64
	disposition    string
	lastWriteOrder uint64
	sealID         string
	receiptBlob    string
}

// NewOperationStop binds a durable stop record to a scope. The record is
// the proof; the value is its checked form.
func NewOperationStop(scope StageScope, proof StopProof) (OperationStop, error) {
	if err := scope.Validate(); err != nil {
		return OperationStop{}, err
	}
	if proof.Stop.OperationID != scope.Operation {
		return OperationStop{}, fmt.Errorf("%w: the stop record belongs to operation %s", ErrOperationMismatch, proof.Stop.OperationID)
	}
	if proof.Stop.Copy.CopyID != scope.Copy.CopyID {
		return OperationStop{}, fmt.Errorf("%w: the stop record belongs to copy %s", ErrOperationMismatch, proof.Stop.Copy.CopyID)
	}
	switch proof.Disposition {
	case DispositionNeverStarted:
		if proof.LastWriteOrdinal != 0 {
			return OperationStop{}, fmt.Errorf("%w: an operation that never started has no write ordinal", ErrInvalid)
		}
	case DispositionJoined:
		if proof.LastWriteOrdinal == 0 {
			return OperationStop{}, fmt.Errorf("%w: a joined operation has a write ordinal", ErrInvalid)
		}
		if proof.ReceiptBlob == "" {
			return OperationStop{}, fmt.Errorf("%w: a joined operation names no receipt", ErrInvalid)
		}
	default:
		return OperationStop{}, fmt.Errorf("%w: unknown disposition %q", ErrInvalid, proof.Disposition)
	}
	if proof.SealID == "" {
		return OperationStop{}, fmt.Errorf("%w: the stop record names no seal", ErrInvalid)
	}
	return OperationStop{
		op:             scope.Operation,
		copyState:      scope.Copy,
		root:           scope.Root,
		generation:     scope.Copy.Generation,
		disposition:    proof.Disposition,
		lastWriteOrder: proof.LastWriteOrdinal,
		sealID:         proof.SealID,
		receiptBlob:    proof.ReceiptBlob,
	}, nil
}

// Disposition returns the synced disposition the stop carries.
func (o OperationStop) Disposition() string { return o.disposition }

// LastWriteOrdinal returns the last write ordinal the write-back side
// completed.
func (o OperationStop) LastWriteOrdinal() uint64 { return o.lastWriteOrder }

// SealID returns the identifier of the sealed record.
func (o OperationStop) SealID() string { return o.sealID }

// Validate checks the stop against the scope it must belong to. The
// zero stop confers nothing.
func (o OperationStop) Validate(scope StageScope) error {
	if o.op == "" || o.sealID == "" || o.disposition == "" {
		return fmt.Errorf("%w: the operation stop is empty", ErrInvalid)
	}
	if o.op != scope.Operation {
		return fmt.Errorf("%w: the operation stop belongs to operation %s", ErrOperationMismatch, o.op)
	}
	if o.copyState.CopyID != scope.Copy.CopyID {
		return fmt.Errorf("%w: the operation stop belongs to copy %s", ErrOperationMismatch, o.copyState.CopyID)
	}
	if o.generation != scope.Copy.Generation {
		return fmt.Errorf("%w: the operation stop was made at another generation", ErrGenerationChanged)
	}
	if o.root != scope.Root {
		return fmt.Errorf("%w: the operation stop belongs to another root", ErrOperationMismatch)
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

// The private control pipe's wire format. The launcher writes exactly
// one record into the pipe and closes it; the re-executed host reads
// exactly one record and closes the pipe. A second read finds it closed,
// so the authorization cannot be replayed.
const (
	roleControlMagic      = "FVHOSTC1"
	roleControlRecordLen  = 16
	roleControlCodeOffset = len(roleControlMagic)
)

// The role codes carried by a control record.
const (
	roleCodeLauncher = 1
	roleCodeWrapper  = 2
	roleCodePayload  = 3
)

// RoleControlRecord returns the authorization record for a role. The
// launcher writes it once into the private control pipe.
func RoleControlRecord(role Role) ([]byte, error) {
	code, ok := roleCode(role)
	if !ok {
		return nil, fmt.Errorf("%w: unknown re-exec role %q", ErrInvalid, role)
	}
	record := make([]byte, roleControlRecordLen)
	copy(record, roleControlMagic)
	record[roleControlCodeOffset] = code
	return record, nil
}

// VerifyRoleControlRecord checks an authorization record against the
// role it must authorize. A malformed record and a record for another
// role are both refused.
func VerifyRoleControlRecord(record []byte, role Role) error {
	if len(record) != roleControlRecordLen {
		return fmt.Errorf("%w: the control record has %d bytes, want %d", ErrInvalid, len(record), roleControlRecordLen)
	}
	if string(record[:roleControlCodeOffset]) != roleControlMagic {
		return fmt.Errorf("%w: the control record is malformed", ErrInvalid)
	}
	want, ok := roleCode(role)
	if !ok {
		return fmt.Errorf("%w: unknown re-exec role %q", ErrInvalid, role)
	}
	if record[roleControlCodeOffset] != want {
		return fmt.Errorf("%w: the control record authorizes another role", ErrInvalid)
	}
	return nil
}

// ReadRoleControlRecord reads exactly one authorization record from a
// reader and checks it against the role it must authorize. It reads no
// more than the record: the control pipe carries one record and nothing
// else.
func ReadRoleControlRecord(r io.Reader, role Role) error {
	record := make([]byte, roleControlRecordLen)
	if _, err := io.ReadFull(r, record); err != nil {
		return fmt.Errorf("%w: the control pipe delivered no authorization: %v", ErrInvalid, err)
	}
	return VerifyRoleControlRecord(record, role)
}

// roleCode returns the wire code of a role.
func roleCode(role Role) (byte, bool) {
	switch role {
	case RoleLauncher:
		return roleCodeLauncher, true
	case RoleWrapper:
		return roleCodeWrapper, true
	case RolePayload:
		return roleCodePayload, true
	default:
		return 0, false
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

	mu       sync.Mutex
	admitted bool
	fenced   bool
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

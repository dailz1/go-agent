package fileversion

// The request and the handle of a capture.

// CaptureRequest is one Pre of a tool call.
type CaptureRequest struct {
	// Seat is the seat the call runs under.
	Seat *Seat

	// Operation is the host-issued operation ID of the capture.
	Operation OperationID

	// Obligation is the duty the capture serves.
	Obligation ObligationID

	// Copy is the physical copy the call acts on.
	Copy CopyState

	// Call is the tool call the approval was bound to.
	Call ToolCall

	// Grant is the one-use authorization of the call.
	Grant Grant

	// Base is the committed version the copy shows: the head H.
	Base VersionRef

	// Targets are the approved relative paths of a known-target call.
	Targets []string

	// Rows are the approved plan rows the grant covers. The lane reads
	// the paths these rows name and refuses a path outside them.
	Rows []PlanRow

	// UnknownSet marks the lane of a call whose write set is unknown.
	UnknownSet bool

	// Scope is the frozen scope of the operation.
	Scope ScanScope

	// Plan is the sealed plan of the approved rows.
	Plan PlanSeal

	// Limits are the bounds of the operation.
	Limits CaptureLimits

	// Stop is the stop evidence the call is armed with.
	Stop StopEvidence

	// ReservationIDs are the physical reservations the call holds.
	ReservationIDs []string

	// Program is the resident program the call belongs to.
	Program *ProgramComponent

	// HostRunNo is the host run number the call belongs to.
	HostRunNo uint64

	// Description is the provisional description of the new node.
	Description string

	// DescriptionBy names who wrote the description.
	DescriptionBy string

	// Window is the window the pre-image was read in.
	Window ScanWindow
}

// CaptureHandle is the admitted operation: what the Post needs.
type CaptureHandle struct {
	// Operation is the operation the preparation belongs to.
	Operation OperationID

	// Obligation is the duty the capture serves.
	Obligation ObligationID

	// Copy is the copy the capture acts on.
	Copy CopyState

	// Line is the line the capture prepares from.
	Line LineID

	// Head is the node the capture prepared from: H.
	Head NodeID

	// Base is the committed version the capture was compared against.
	Base VersionRef

	// Scope is the frozen scope of the operation.
	Scope ScanScope

	// PreImage is the mirror of the pinned pre-image P.
	PreImage NodeImage

	// PreTree is the tree digest of the pre-image.
	PreTree string

	// BaseTree is the tree digest of the head the pre-image differs from.
	BaseTree string

	// Range says what the capture covers.
	Range ScanRange

	// Window is the window the pre-image was read in.
	Window ScanWindow

	// Targets are the approved relative paths.
	Targets []string

	// ScopeHash identifies the frozen scope.
	ScopeHash string

	// SpareLine is the line ID reserved for the late conflict.
	SpareLine LineID

	// Limits are the bounds of the operation.
	Limits CaptureLimits

	// ReservationIDs are the physical reservations the call holds.
	ReservationIDs []string

	// Call is the tool call the approval was bound to.
	Call ToolCall

	// Grant is the one-use authorization of the call.
	Grant Grant

	// UnknownSet marks the lane of a call whose write set is unknown.
	UnknownSet bool

	// Program is the resident program the call belongs to.
	Program *ProgramComponent

	// HostRunNo is the host run number the call belongs to.
	HostRunNo uint64

	// Description is the provisional description of the new node.
	Description string

	// DescriptionBy names who wrote the description.
	DescriptionBy string
}

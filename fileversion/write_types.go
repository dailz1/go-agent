package fileversion

// The types of the write service.
//
// The service is the one path every change of the managed tree takes: the
// ordinary tools, the staged imports, the restore of a switch, the rollback
// of a file and the in-place save of a program. The order of one write is
// fixed: the intent and the candidate become durable first, the live bytes
// are compared with the committed old state at the mutation point, the
// installation is verified immediately through the descriptor it was
// installed with, and the receipt is the last thing that becomes durable.

// The actions one write can take.
const (
	// writeActionCreate installs a file where no file was.
	writeActionCreate = "create"
	// writeActionReplace installs new bytes over an existing file.
	writeActionReplace = "replace"
	// writeActionDelete removes an existing file.
	writeActionDelete = "delete"
	// writeActionEnsureParent creates one approved missing ancestor.
	writeActionEnsureParent = "ensureParent"
)

// The verdicts one write can end with.
const (
	// writeStatusVerified means the change is durable and was proved.
	writeStatusVerified = "verified"
	// writeStatusNotWritten means the write was refused and nothing was touched.
	writeStatusNotWritten = "notWritten"
	// writeStatusIndeterminate means the write may or may not have happened.
	writeStatusIndeterminate = "indeterminate"
)

// The kinds of entry a file state can name.
const (
	// fileTypeRegular is an ordinary file.
	fileTypeRegular = "regular"
	// fileTypeDirectory is a directory.
	fileTypeDirectory = "directory"
	// fileTypeAbsent is a path that does not exist.
	fileTypeAbsent = "absent"
)

// The purposes of the derived operation IDs of the write lane. The ID of a
// write names the owner operation, the purpose and the ordinal, so two
// ordinals of one operation never share a record.
const (
	// writePurposeIntent is the purpose of the intent record.
	writePurposeIntent = "write_intent"
	// writePurposeReceipt is the purpose of the receipt record.
	writePurposeReceipt = "actual_write"
)

// UpdateRequest is one request to read a path before a write touches it.
type UpdateRequest struct {
	// Path is the relative path of the file.
	Path string

	// Copy is the copy the path belongs to.
	Copy CopyState
}

// UpdateRead is the outcome of a read for update. The read either returns
// the bytes of the file or a witnessed absence, and in both cases it hands
// out the opaque credential that stands for what it saw.
type UpdateRead struct {
	// Path is the relative path that was read.
	Path string

	// Absent reports that the path does not exist. The absence was
	// witnessed, never assumed.
	Absent bool

	// Data holds the bytes of the file. It is empty for an absent path.
	Data []byte

	// Mode holds the permission bits of the file.
	Mode uint32

	// Credential is the credential the read hands out. It stands for the
	// bytes or the witnessed absence of the path at one generation.
	Credential ReadCredential
}

// WriteRequest is one approved change of one path.
type WriteRequest struct {
	// Operation names the operation the write belongs to.
	Operation OperationID

	// Ordinal is the position of the write in the operation. It counts
	// from one.
	Ordinal uint64

	// Row is the approved plan row the write acts on. It names the path,
	// the actions the approval allows, the state the approval expects and
	// the bound of the new content.
	Row PlanRow

	// Read is the credential the write acts on. It must be valid for the
	// bytes the write expects to find.
	Read ReadCredential

	// Grant is the one-use authorization of the call.
	Grant Grant

	// Limits are the frozen bounds of the operation.
	Limits CaptureLimits

	// Data holds the proposed bytes. A deletion ignores it.
	Data []byte

	// Mode holds the proposed permission bits. A deletion ignores it.
	Mode uint32

	// laneGuard is the authority of the lane the write belongs to, read
	// again under the project lock before the intent and before the
	// mutation. Only a lane of this package sets it.
	laneGuard func(*index) error
}

// WriteReceipt is the outcome of one write. It is the verified report of
// what happened, and it is the answer the caller gets before the next
// write of the same operation starts.
type WriteReceipt struct {
	// Operation names the operation the write belongs to.
	Operation OperationID

	// Ordinal is the position of the write in the operation.
	Ordinal uint64

	// Path is the relative path the write acted on.
	Path string

	// Action is what the write did.
	Action string

	// Status is the verdict of the write.
	Status string

	// Old is the state the path held before the write.
	Old FileState

	// OldIdentity is the physical identity of the file the comparison
	// read. It is empty when the path held no file.
	OldIdentity string

	// InstalledIdentity is the physical identity of the entry the write
	// installed.
	InstalledIdentity string

	// New is the state the path holds after the write. A deletion leaves
	// an absent state; a refusal leaves no state at all.
	New *FileState

	// CheckOld is the verdict of the comparison at the mutation point.
	CheckOld string

	// MutationResult is the verdict of the mutation itself.
	MutationResult string

	// ReadbackResult is the verdict of the immediate verification.
	ReadbackResult string

	// DirSyncResult is the verdict of the directory sync.
	DirSyncResult string

	// Error describes a refusal or a failure.
	Error *ErrDetail
}

// Verified reports whether the write is durable and was proved.
func (r WriteReceipt) Verified() bool { return r.Status == writeStatusVerified }

// IsControlStep reports whether the write was a directory control step
// rather than a change of a file. A control step never belongs to the file
// difference of a tool.
func (r WriteReceipt) IsControlStep() bool { return r.Action == writeActionEnsureParent }

// writePlan is one resolved write: what the mutation may do, and nothing
// it may decide for itself.
type writePlan struct {
	// action is what the write does.
	action string

	// path is the relative path of the target.
	path string

	// parent is the relative path of the directory that holds the target.
	parent string

	// name is the last component of the path.
	name string

	// copy is the copy the write acts on.
	copy CopyState

	// old is the state the write expects to find.
	old FileState

	// proposed is the state the write wants to install: its kind, its size
	// and its permission bits.
	proposed FileState

	// candidate is the proposed state with the content object of the new
	// bytes. The hash of the bytes is known before they are staged.
	candidate FileState

	// parentID is the physical identity of the parent directory.
	parentID string

	// previous is the ordinal of the last verified write of the path.
	previous *uint64

	// done is the receipt of an earlier attempt at the same ordinal. A
	// write is never applied twice.
	done *WriteReceipt
}

// preparedTemp is the private candidate of one write: the bytes that were
// written, the descriptor they were written through and the identity of the
// inode. The descriptor is what the installation is verified through.
type preparedTemp struct {
	// name is the name of the candidate inside the parent directory.
	name string

	// file is the descriptor of the candidate.
	file writeHandle

	// data holds the immutable bytes of the candidate.
	data []byte

	// identity is the physical identity of the candidate.
	identity string
}

// close releases the descriptor of the candidate.
func (t *preparedTemp) close() {
	if t != nil && t.file != nil {
		_ = t.file.Close()
		t.file = nil
	}
}

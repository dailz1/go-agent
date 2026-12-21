package fileversion

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
)

// This file holds the upper layers' request and result types: the field
// groups the three contracts share, one ask and one out per record kind of
// the normalized catalog (.omo/design/file-versioning-record-catalog.md),
// and the strict decoders those records are read back with.
//
// The storage core's frame format is unchanged: FVL1 frames, fmt=1,
// canonical JSON, the four legacy kinds on step=c, and every new kind on
// step=kind. This file adds no frame format and no object format.

// OperationID identifies one host-issued operation. The host allocates it
// and it is never a model call identifier.
type OperationID string

// maxOperationIDLen bounds an operation identifier the way the storage
// core bounds a record's op field.
const maxOperationIDLen = 128

// String returns the operation identifier as written.
func (id OperationID) String() string { return string(id) }

// Valid reports whether the identifier is usable as an operation
// identifier: a non-empty name of letters, digits, dot, underscore, colon
// and dash.
func (id OperationID) Valid() bool {
	if len(id) == 0 || len(id) > maxOperationIDLen {
		return false
	}
	for i := range len(id) {
		switch b := id[i]; {
		case 'a' <= b && b <= 'z', 'A' <= b && b <= 'Z', '0' <= b && b <= '9',
			b == '.', b == '_', b == ':', b == '-':
		default:
			return false
		}
	}
	return true
}

// ChildOperationID derives the operation identifier of a repeated child
// operation: hex(SHA256(length-prefixed parentID, purpose, ordinal)). The
// length prefix keeps the three inputs unambiguous, so a scan attempt, a
// write ordinal and a recovery decision cannot collide.
func ChildOperationID(parent OperationID, purpose string, ordinal uint64) OperationID {
	h := sha256.New()
	writeLengthPrefixed(h, []byte(parent))
	writeLengthPrefixed(h, []byte(purpose))
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], ordinal)
	writeLengthPrefixed(h, n[:])
	return OperationID(hex.EncodeToString(h.Sum(nil)))
}

func writeLengthPrefixed(h hash.Hash, b []byte) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(b)))
	h.Write(n[:])
	h.Write(b)
}

// RecordRef identifies one record by its position in the log: the sequence
// number, the operation identifier and the step. Every reference between
// records uses this shape.
type RecordRef struct {
	Seq  uint64 `json:"seq"`
	Op   string `json:"op"`
	Step string `json:"step"`
}

// Registration is the physical root registration (R): the durable identity
// of one managed directory. A runtime device or inode number is comparison
// evidence, never a substitute for this registration.
type Registration struct {
	RegistrationID       string `json:"registrationID"`
	CanonicalPath        string `json:"canonicalPath"`
	FsID                 string `json:"fsID"`
	HandleType           string `json:"handleType"`
	PersistentRootHandle string `json:"persistentRootHandle"`
	MarkerID             string `json:"markerID"`
}

// CopyState is one copy of a registered root (C): which registration it
// belongs to and which generation it is at.
type CopyState struct {
	CopyID         string `json:"copyID"`
	RegistrationID string `json:"registrationID"`
	Generation     uint64 `json:"generation"`
}

// ThreadRef is one durable conversation (T): a namespace inside the
// session store and a thread identifier inside it.
type ThreadRef struct {
	StoreNamespace string `json:"storeNamespace"`
	ThreadID       string `json:"threadID"`
}

// VersionRef is one position in the version graph (V): a line and a node.
// A node number is never used in place of a line identifier.
type VersionRef struct {
	LineID LineID `json:"lineID"`
	NodeID NodeID `json:"nodeID"`
}

// Expectation is a thread's expectation (E): the copy, line and generation
// it believes it is talking to, and the node it is anchored at.
type Expectation struct {
	CopyID             string `json:"copyID"`
	ExpectedLine       LineID `json:"expectedLine"`
	ExpectedGeneration uint64 `json:"expectedGeneration"`
	AnchorNode         NodeID `json:"anchorNode"`
}

// ObligationID names one managed duty: the run admission, its capture and
// its save.
type ObligationID string

// Owner is the holder of a seat: who holds it and since which claim
// epoch. A claim changes the completion authority, never the identity of an
// earlier write or stop proof.
type Owner struct {
	HolderID   string `json:"holderID"`
	ClaimEpoch uint64 `json:"claimEpoch"`
}

// RequestAttempt is one host request attempt (Q): the host run number, the
// thread, the round and the attempt.
type RequestAttempt struct {
	HostRunNo uint64    `json:"hostRunNo"`
	Thread    ThreadRef `json:"thread"`
	Round     uint64    `json:"round"`
	Attempt   uint64    `json:"attempt"`
}

// ToolCall is one dispatched tool call (Call). The dispatch ordinal
// separates two calls even when the provider repeats a call identifier.
type ToolCall struct {
	Request         RequestAttempt `json:"request"`
	DispatchOrdinal uint64         `json:"dispatchOrdinal"`
	CallID          string         `json:"callID"`
	RegistrationID  string         `json:"registrationID"`
	ToolName        string         `json:"toolName"`
	ArgsByteLength  uint64         `json:"argsByteLength"`
	ArgsSHA256      string         `json:"argsSHA256"`
}

// Scope is the frozen definition of what a scan may read (Scope). It is
// persisted as an immutable blob and never widened mid-operation.
type Scope struct {
	RuleVersion       uint64   `json:"ruleVersion"`
	OrdinaryIncludes  []string `json:"ordinaryIncludes"`
	Excludes          []string `json:"excludes"`
	ProgramOwnedPaths []string `json:"programOwnedPaths"`
	MaxFileBytes      int64    `json:"maxFileBytes"`
	MaxFiles          int64    `json:"maxFiles"`
	MaxDepth          int64    `json:"maxDepth"`
	MaxDirEntries     int64    `json:"maxDirEntries"`
	MaxTotalBytes     int64    `json:"maxTotalBytes"`
	ScanTimeoutNS     int64    `json:"scanTimeoutNS"`
}

// ScanRange says what a capture covers (Range): the declared targets of a
// known-target call, or the whole scope.
type ScanRange struct {
	Kind      string    `json:"kind"`
	PlanSeal  *PlanSeal `json:"planSeal"`
	ScopeHash string    `json:"scopeHash"`
	// Targets are the approved relative paths of a target window. A
	// full scan holds none: its scope digest names the whole scope.
	Targets []string `json:"targets"`
}

// ScanWindow is the stable window one scan attempt covered (W).
type ScanWindow struct {
	Attempt    uint64 `json:"attempt"`
	StartUTCns int64  `json:"startUTCns"`
	EndUTCns   int64  `json:"endUTCns"`
	ElapsedNS  int64  `json:"elapsedNS"`
}

// FileState is the state of one path (F): its type, the content object
// holding its bytes, its size and its permission bits. An absent path has
// no content object; a zero-byte regular file has a real one.
type FileState struct {
	Type string  `json:"type"`
	Blob *string `json:"blob"`
	Size uint64  `json:"size"`
	Mode uint32  `json:"mode"`
}

// Classification is one leaf of the attribution tree: who changed a path,
// and what evidence supports that.
type Classification struct {
	Source     string   `json:"source"`
	EvidenceID string   `json:"evidenceID"`
	Adds       []string `json:"adds"`
	Deletes    []string `json:"deletes"`
	Binary     bool     `json:"binary"`
	Truncated  bool     `json:"truncated"`
}

// Observation is what one scan saw (Observation): the base tree, the result
// tree, the attribution tree and the window the observation was taken in.
type Observation struct {
	BaseTree           string     `json:"baseTree"`
	ResultTree         string     `json:"resultTree"`
	ClassificationTree string     `json:"classificationTree"`
	Window             ScanWindow `json:"window"`
}

// ImageOrigin records where a node's content came from: one node plus the
// paths copied out of it.
type ImageOrigin struct {
	NodeID NodeID   `json:"nodeID"`
	Paths  []string `json:"paths"`
}

// NodeImage is the mirror of a node inside a record (I). It is either an
// existing node or the description of a new one. Every image is a complete
// tree; only the checked entries are replaced.
type NodeImage struct {
	Kind                  string       `json:"kind"`
	NodeID                NodeID       `json:"nodeID"`
	Parent                NodeID       `json:"parent"`
	Tree                  string       `json:"tree"`
	Named                 bool         `json:"named"`
	Origin                *ImageOrigin `json:"origin"`
	DescriptionBy         string       `json:"descriptionBy"`
	DescriptionText       string       `json:"descriptionText"`
	Role                  string       `json:"role"`
	HostRunNo             *uint64      `json:"hostRunNo"`
	Window                *ScanWindow  `json:"window"`
	LastPairedProgramTree string       `json:"lastPairedProgramTree"`
}

// PlanRow is one row of a write plan: the path, the actions allowed on it,
// the state expected there, the state wanted and the bounds of the change.
type PlanRow struct {
	Path              string     `json:"path"`
	AllowedActions    []string   `json:"allowedActions"`
	ExpectedF         FileState  `json:"expectedF"`
	DesiredF          *FileState `json:"desiredF"`
	MaxNewBytes       int64      `json:"maxNewBytes"`
	ReadID            string     `json:"readID"`
	AllowedNewParents []string   `json:"allowedNewParents"`
}

// PlanSeal seals a plan over its length-prefixed canonical rows.
type PlanSeal struct {
	PlanID    string `json:"planID"`
	PartCount uint64 `json:"partCount"`
	RowCount  uint64 `json:"rowCount"`
	Digest    string `json:"digest"`
}

// Grant is the one-use write authorization of a known-target call. It is
// bound to the request attempt and to the actual call in Pre.
type Grant struct {
	GrantID           string         `json:"grantID"`
	Request           RequestAttempt `json:"request"`
	RegistrationID    string         `json:"registrationID"`
	ArgsByteLength    uint64         `json:"argsByteLength"`
	ArgsSHA256        string         `json:"argsSHA256"`
	SourceC           CopyState      `json:"sourceC"`
	SourceV           VersionRef     `json:"sourceV"`
	TargetNode        *NodeID        `json:"targetNode"`
	PlanOrScopeDigest string         `json:"planOrScopeDigest"`
	ExpiryUTCns       int64          `json:"expiryUTCns"`
}

// ReadCredential is the opaque credential a read hands out: it stands for
// the bytes or the witnessed absence of one path at one generation.
type ReadCredential struct {
	ReadID    string    `json:"readID"`
	HostRunNo uint64    `json:"hostRunNo"`
	Copy      CopyState `json:"copy"`
	Path      string    `json:"path"`
	State     FileState `json:"state"`
}

// StopEvidence is the fixed part of a stop proof (Stop): who stopped what,
// in which execution domain, under which arming.
type StopEvidence struct {
	Method          string      `json:"method"`
	IssuerID        string      `json:"issuerID"`
	InstanceID      string      `json:"instanceID"`
	ExecutionDomain string      `json:"executionDomain"`
	ArmID           string      `json:"armID"`
	OperationID     OperationID `json:"operationID"`
	Copy            CopyState   `json:"copy"`
}

// StopProof is the durable evidence that an operation stopped (Proof).
type StopProof struct {
	Stop             StopEvidence `json:"stop"`
	Disposition      string       `json:"disposition"`
	SealID           string       `json:"sealID"`
	LastWriteOrdinal uint64       `json:"lastWriteOrdinal"`
	ReceiptBlob      string       `json:"receiptBlob"`
}

// Allocation is one reserved capacity block on one filesystem.
type Allocation struct {
	ReservationID   string `json:"reservationID"`
	FsID            string `json:"fsID"`
	Class           string `json:"class"`
	ArenaID         string `json:"arenaID"`
	AllocatedBytes  int64  `json:"allocatedBytes"`
	AllocatedInodes uint64 `json:"allocatedInodes"`
}

// CaptureLimits are the bounds one capture operation works under.
type CaptureLimits struct {
	MaxPaths          int64 `json:"maxPaths"`
	MaxWrites         int64 `json:"maxWrites"`
	MaxFileBytes      int64 `json:"maxFileBytes"`
	MaxStageBytes     int64 `json:"maxStageBytes"`
	MaxPublishedBytes int64 `json:"maxPublishedBytes"`
	MaxRecoveryBytes  int64 `json:"maxRecoveryBytes"`
}

// OutboxItem is one pending notification. It is embedded in the binding
// record that caused it; there is no standalone enqueue record.
type OutboxItem struct {
	NotificationID  string      `json:"notificationID"`
	OperationID     OperationID `json:"operationID"`
	Thread          ThreadRef   `json:"thread"`
	CopyID          string      `json:"copyID"`
	Generation      uint64      `json:"generation"`
	OldLine         LineID      `json:"oldLine"`
	NewLine         LineID      `json:"newLine"`
	TargetNode      NodeID      `json:"targetNode"`
	ChangedCount    int64       `json:"changedCount"`
	TemplateVersion uint64      `json:"templateVersion"`
	IdempotencyKey  string      `json:"idempotencyKey"`
	ExactText       string      `json:"exactText"`
}

// BindEffect is the binding effect one bind record installs (Bind).
type BindEffect struct {
	Reason            string        `json:"reason"`
	CopyID            string        `json:"copyID"`
	OldR              *Registration `json:"oldR"`
	NewR              Registration  `json:"newR"`
	OldGeneration     *uint64       `json:"oldGeneration"`
	NewGeneration     uint64        `json:"newGeneration"`
	OldV              *VersionRef   `json:"oldV"`
	NewV              VersionRef    `json:"newV"`
	Thread            ThreadRef     `json:"thread"`
	ExpectedBefore    *Expectation  `json:"expectedBefore"`
	ExpectedAfter     Expectation   `json:"expectedAfter"`
	DecisionID        string        `json:"decisionID"`
	DirectoryIntentID string        `json:"directoryIntentID"`
	Outbox            *OutboxItem   `json:"outbox"`
}

// Program is the identity of one resident modeling program.
type Program struct {
	InstanceID           string `json:"instanceID"`
	EngineeringProjectID string `json:"engineeringProjectID"`
}

// ProgramCredential is one attempt's program credential (PCred). It is
// an identity, never a bearer secret.
type ProgramCredential struct {
	CredentialID string      `json:"credentialID"`
	Project      string      `json:"project"`
	Copy         CopyState   `json:"copy"`
	HostRunNo    uint64      `json:"hostRunNo"`
	OperationID  OperationID `json:"operationID"`
	Program      Program     `json:"program"`
	DirtyVersion uint64      `json:"dirtyVersion"`
	ExportDirID  string      `json:"exportDirID"`
	TargetNode   *NodeID     `json:"targetNode"`
	ExpectedHash string      `json:"expectedHash"`
}

// Transfer moves a program's dirty duty from one generation to another.
//
// The fork of a late conflict moves the duty of the resident program: the
// instance and the engineering project stay, the versions that no paired
// commit cleared keep their numbers, and the save duty of the new
// generation replaces the one of the old generation.
type Transfer struct {
	// Program is the instance and the engineering project the duty belongs
	// to. The instance does not change: the fork moves the duty, not the
	// program.
	Program Program `json:"program"`

	// OldC is the copy state the duty belonged to before the transfer.
	OldC CopyState `json:"oldC"`

	// NewC is the copy state the duty belongs to after the transfer.
	NewC CopyState `json:"newC"`

	// Obligation is the duty the transfer moves.
	Obligation ObligationID `json:"obligation"`

	// OldSavedThrough is the version the saves of the old generation
	// reached.
	OldSavedThrough uint64 `json:"oldSavedThrough"`

	// High is the high water mark of the dirty versions. It does not move:
	// a transfer never renumbers a version.
	High uint64 `json:"high"`

	// OutstandingVersions are the dirty versions that no paired commit
	// cleared. They move with the duty and keep their numbers.
	OutstandingVersions []uint64 `json:"outstandingVersions"`

	// OldSaveOps are the save operations of the old generation.
	OldSaveOps []OperationID `json:"oldSaveOps"`

	// NewSaveOps are the save operations of the new generation.
	NewSaveOps []OperationID `json:"newSaveOps"`

	// LastPairedRef is the node of the last paired point of the program.
	LastPairedRef *NodeID `json:"lastPairedRef"`

	// RevokedCredentialIDs are the credentials of the old generation that
	// the transfer revokes. A revoked credential never starts an attempt
	// again.
	RevokedCredentialIDs []string `json:"revokedCredentialIDs"`

	// NewCredentials are the credentials of the new generation. The frame
	// binds them; the holder hands them out after the frame is durable.
	NewCredentials []ProgramCredential `json:"newCredentials"`
}

// ErrDetail is the bounded error detail one record carries (Err).
type ErrDetail struct {
	Code          string `json:"code"`
	Phase         string `json:"phase"`
	Path          string `json:"path"`
	BoundedDetail string `json:"boundedDetail"`
}

// SessionRef identifies one session record whose exact content the host
// checks (SessionRef).
type SessionRef struct {
	Thread        ThreadRef `json:"thread"`
	Seq           uint64    `json:"seq"`
	RecordID      string    `json:"recordID"`
	Kind          string    `json:"kind"`
	Schema        uint64    `json:"schema"`
	PayloadSHA256 string    `json:"payloadSHA256"`
}

// SwitchBase is the base of a switch request (Base): the registration, the
// copy, the thread, the expectation and the version the request works on,
// with the attachment saying whether the version is the live head or a
// historical node.
type SwitchBase struct {
	Registration Registration  `json:"registration"`
	Copy         CopyState     `json:"copy"`
	Thread       ThreadRef     `json:"thread"`
	Expectation  Expectation   `json:"expectation"`
	Version      VersionRef    `json:"version"`
	Attachment   string        `json:"attachment"`
	Obligation   *ObligationID `json:"obligation"`
	Owner        Owner         `json:"owner"`
	ScopeHash    string        `json:"scopeHash"`
}

// Selection is what a switch request selects (Selection): the whole
// tree, one file or one directory, and the route the result takes.
type Selection struct {
	Action      string     `json:"action"`
	TargetV     VersionRef `json:"targetV"`
	Route       string     `json:"route"`
	Path        string     `json:"path"`
	NewLineName string     `json:"newLineName"`
	Destination string     `json:"destination"`
	NewT        *ThreadRef `json:"newT"`
}

// Destination is where a new directory copy will live (Destination).
type Destination struct {
	CanonicalPath        string   `json:"canonicalPath"`
	ExistingAncestorPath string   `json:"existingAncestorPath"`
	AncestorFsID         string   `json:"ancestorFsID"`
	AncestorHandleType   string   `json:"ancestorHandleType"`
	AncestorHandle       string   `json:"ancestorHandle"`
	MissingComponents    []string `json:"missingComponents"`
}

// Consent is the authorization of one switch (Consent). The principal says
// who gave it: only the model principal carries a model grant and a model
// call.
type Consent struct {
	Principal       string       `json:"principal"`
	DecisionID      string       `json:"decisionID"`
	ActorT          ThreadRef    `json:"actorT"`
	SourceR         Registration `json:"sourceR"`
	SourceC         CopyState    `json:"sourceC"`
	SourceV         VersionRef   `json:"sourceV"`
	SourceTree      string       `json:"sourceTree"`
	TargetV         VersionRef   `json:"targetV"`
	SelectionDigest string       `json:"selectionDigest"`
	ScopeHash       string       `json:"scopeHash"`
	SealDigest      string       `json:"sealDigest"`
	ExpiresUTCns    int64        `json:"expiresUTCns"`
	ModelGrant      *Grant       `json:"modelGrant"`
	Call            *ToolCall    `json:"call"`
	ConflictRef     *RecordRef   `json:"conflictRef"`
}

// EndCheck is the endpoint check of one restore direction (EndCheck).
type EndCheck struct {
	Direction          string     `json:"direction"`
	ScopeHash          string     `json:"scopeHash"`
	Seal               PlanSeal   `json:"seal"`
	ObservationTree    string     `json:"observationTree"`
	ReceiptSetDigest   string     `json:"receiptSetDigest"`
	ControlSetDigest   string     `json:"controlSetDigest"`
	Window             ScanWindow `json:"window"`
	RootRegistrationID string     `json:"rootRegistrationID"`
	ProgramProofRef    *RecordRef `json:"programProofRef"`
}

// DutyEffect is the duty hand-over a binding performs.
type DutyEffect struct {
	Obligation   ObligationID `json:"obligation"`
	OldC         CopyState    `json:"oldC"`
	NewC         CopyState    `json:"newC"`
	OldSaveOp    *OperationID `json:"oldSaveOp"`
	NewSaveOp    *OperationID `json:"newSaveOp"`
	TransferRefs []RecordRef  `json:"transferRefs"`
}

// DecisionFinish is the completion of one conflict decision.
type DecisionFinish struct {
	Obligation  ObligationID `json:"obligation"`
	ConflictID  string       `json:"conflictID"`
	DecisionID  string       `json:"decisionID"`
	ConflictRef *RecordRef   `json:"conflictRef"`
}

// BindPlus is the capture binding effect plus the switch extras: the
// attachments, the guard request, the duty hand-over and the decision
// completion, all installed in one frame.
type BindPlus struct {
	Reason            string          `json:"reason"`
	CopyID            string          `json:"copyID"`
	OldR              *Registration   `json:"oldR"`
	NewR              Registration    `json:"newR"`
	OldGeneration     *uint64         `json:"oldGeneration"`
	NewGeneration     uint64          `json:"newGeneration"`
	OldV              *VersionRef     `json:"oldV"`
	NewV              VersionRef      `json:"newV"`
	Thread            ThreadRef       `json:"thread"`
	ExpectedBefore    *Expectation    `json:"expectedBefore"`
	ExpectedAfter     Expectation     `json:"expectedAfter"`
	DecisionID        string          `json:"decisionID"`
	DirectoryIntentID string          `json:"directoryIntentID"`
	Outbox            *OutboxItem     `json:"outbox"`
	OldAttachment     string          `json:"oldAttachment"`
	NewAttachment     string          `json:"newAttachment"`
	GuardQ            *RequestAttempt `json:"guardQ"`
	DutyEffect        *DutyEffect     `json:"dutyEffect"`
	DecisionFinish    *DecisionFinish `json:"decisionFinish"`
	ProgramLoads      []ProgramLoad   `json:"programLoads"`
	ResidentAfter     string          `json:"residentAfter"`
}

// ProgramLoad is one program's load, embedded in the terminal binding.
type ProgramLoad struct {
	IntentRef             RecordRef         `json:"intentRef"`
	Credential            ProgramCredential `json:"credential"`
	Method                string            `json:"method"`
	ReceiptOrStatusBlob   string            `json:"receiptOrStatusBlob"`
	VerifiedTree          string            `json:"verifiedTree"`
	InstanceStateRevision uint64            `json:"instanceStateRevision"`
}

// LineEffect is the effect a switch commit has on the lines: exactly one
// of none, requireHead, createReserved or advanceCAS.
type LineEffect struct {
	Kind         string `json:"kind"`
	Line         LineID `json:"line"`
	Name         string `json:"name"`
	Head         NodeID `json:"head"`
	ExpectedHead NodeID `json:"expectedHead"`
	NewHead      NodeID `json:"newHead"`
}

// ProgramRequirement names what a program adapter must have done before a
// switch may commit.
type ProgramRequirement struct {
	OperationID OperationID `json:"operationID"`
	Target      string      `json:"target"`
	Hash        string      `json:"hash"`
}

// SessionToken is the kernel's original settlement token, preserved
// exactly.
type SessionToken struct {
	ThreadID     string `json:"threadID"`
	RunID        string `json:"runID"`
	ExpectedHead int64  `json:"expectedHead"`
}

// ProgramStage is one staged entry of a program's private export.
type ProgramStage struct {
	StageID            string `json:"stageID"`
	ParentRegistration string `json:"parentRegistration"`
	RelativeEntry      string `json:"relativeEntry"`
	FsID               string `json:"fsID"`
	HandleType         string `json:"handleType"`
	PersistentHandle   string `json:"persistentHandle"`
	ReservationID      string `json:"reservationID"`
}

// ProgramReceipt is one completed program action.
type ProgramReceipt struct {
	Credential                 ProgramCredential `json:"credential"`
	Action                     string            `json:"action"`
	ActualInstanceID           string            `json:"actualInstanceID"`
	ActualEngineeringProjectID string            `json:"actualEngineeringProjectID"`
	ActualDirtyVersion         uint64            `json:"actualDirtyVersion"`
	Outcome                    string            `json:"outcome"`
	FilesTree                  string            `json:"filesTree"`
	ActualHash                 string            `json:"actualHash"`
	StopProofRef               *RecordRef        `json:"stopProofRef"`
	InstanceStateRevision      uint64            `json:"instanceStateRevision"`
}

// WriteAuthorization is the labeled union of everything that may
// authorize a write (model credential, UI consent, recovery decision,
// program credential, directory marker, relocation marker). Every variant
// names its parent record, and a model credential is never forged for
// another principal.
type WriteAuthorization struct {
	Kind              string             `json:"kind"`
	ParentRef         RecordRef          `json:"parentRef"`
	ModelGrant        *Grant             `json:"modelGrant"`
	ModelCall         *ToolCall          `json:"modelCall"`
	UIRef             *RecordRef         `json:"uiRef"`
	RecoveryRef       *RecordRef         `json:"recoveryRef"`
	ProgramCredential *ProgramCredential `json:"programCredential"`
	DirectoryMarker   *RecordRef         `json:"directoryMarker"`
	RelocationMarker  *RecordRef         `json:"relocationMarker"`
}

// BackupOwner labels which lane owns a pending scan record: the capture
// lane or the switch lane.
type BackupOwner string

const (
	// BackupOwnerCapture labels a pending scan owned by the capture lane.
	BackupOwnerCapture BackupOwner = "capture"

	// BackupOwnerSwitch labels a pending scan owned by the switch lane.
	BackupOwnerSwitch BackupOwner = "switch"
)

// TempRef identifies the private installation inode of a staged write.
type TempRef struct {
	Name         string `json:"name"`
	FileIdentity string `json:"fileIdentity"`
}

// ConflictDecisionExt is the extended form of a conflict decision: it
// carries the holder and the digest of the choice that was made.
type ConflictDecisionExt struct {
	Holder          Owner  `json:"holder"`
	SelectionDigest string `json:"selectionDigest"`
}

// ProjectOpenAsk is the ask of a project_open record.
type ProjectOpenAsk struct {
	// Project names the project this record belongs to.
	Project       string `json:"project"`
	MetaProjectID string `json:"metaProjectID"`
	ShortRadix    uint64 `json:"shortRadix"`
	ShortWidth    uint64 `json:"shortWidth"`
}

// ProjectOpenOut is the out of a project_open record.
type ProjectOpenOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (ProjectOpenAsk) AskKind() string { return "project_open" }

// ProjectName returns the project this ask names.
func (a ProjectOpenAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (ProjectOpenOut) OutKind() string { return "project_open" }

// Assignments returns the four ordered assignment arrays.
func (o ProjectOpenOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// CopyRegisterAsk is the ask of a copy_register record.
type CopyRegisterAsk struct {
	// Project names the project this record belongs to.
	Project             string        `json:"project"`
	CopyID              string        `json:"copyID"`
	Registration        *Registration `json:"registration"`
	ScopeHash           string        `json:"scopeHash"`
	Visibility          string        `json:"visibility"`
	InitialV            VersionRef    `json:"initialV"`
	BaselineImage       NodeImage     `json:"baselineImage"`
	BaselineObservation *Observation  `json:"baselineObservation"`
	DirectoryIntentID   OperationID   `json:"directoryIntentID"`
}

// CopyRegisterOut is the out of a copy_register record.
type CopyRegisterOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos    []uint64      `json:"newRunNos"`
	Registration *Registration `json:"registration"`
	Generation   uint64        `json:"generation"`
	CopyCode     uint64        `json:"copyCode"`
	Node         NodeID        `json:"node"`
	Line         LineID        `json:"line"`
}

// AskKind names the record kind of this ask.
func (CopyRegisterAsk) AskKind() string { return "copy_register" }

// ProjectName returns the project this ask names.
func (a CopyRegisterAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (CopyRegisterOut) OutKind() string { return "copy_register" }

// Assignments returns the four ordered assignment arrays.
func (o CopyRegisterOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// BindAsk is the ask of a bind record.
type BindAsk struct {
	// Project names the project this record belongs to.
	Project string     `json:"project"`
	Effect  BindEffect `json:"effect"`
}

// BindOut is the out of a bind record.
type BindOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos  []uint64 `json:"newRunNos"`
	Generation uint64   `json:"generation"`
}

// AskKind names the record kind of this ask.
func (BindAsk) AskKind() string { return "bind" }

// ProjectName returns the project this ask names.
func (a BindAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (BindOut) OutKind() string { return "bind" }

// Assignments returns the four ordered assignment arrays.
func (o BindOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// ObligationOpenAsk is the ask of a obligation_open record.
type ObligationOpenAsk struct {
	// Project names the project this record belongs to.
	Project          string       `json:"project"`
	Obligation       ObligationID `json:"obligation"`
	Thread           ThreadRef    `json:"thread"`
	Copy             CopyState    `json:"copy"`
	Version          VersionRef   `json:"version"`
	Owner            Owner        `json:"owner"`
	Mode             string       `json:"mode"`
	ThreadHeadBefore VersionRef   `json:"threadHeadBefore"`
	ResumedStartRef  *RecordRef   `json:"resumedStartRef"`
	PrepareOp        OperationID  `json:"prepareOp"`
	SaveOp           OperationID  `json:"saveOp"`
	InputPrefix      string       `json:"inputPrefix"`
	InputTruncated   bool         `json:"inputTruncated"`
	InputSourceRun   *uint64      `json:"inputSourceRun"`
}

// ObligationOpenOut is the out of a obligation_open record.
type ObligationOpenOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
	HostRunNo uint64   `json:"hostRunNo"`
	Node      NodeID   `json:"node"`
}

// AskKind names the record kind of this ask.
func (ObligationOpenAsk) AskKind() string { return "obligation_open" }

// ProjectName returns the project this ask names.
func (a ObligationOpenAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (ObligationOpenOut) OutKind() string { return "obligation_open" }

// Assignments returns the four ordered assignment arrays.
func (o ObligationOpenOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// ObligationClaimAsk is the ask of a obligation_claim record.
type ObligationClaimAsk struct {
	// Project names the project this record belongs to.
	Project       string       `json:"project"`
	Obligation    ObligationID `json:"obligation"`
	Copy          CopyState    `json:"copy"`
	PreviousOwner Owner        `json:"previousOwner"`
	NewOwner      Owner        `json:"newOwner"`
}

// ObligationClaimOut is the out of a obligation_claim record.
type ObligationClaimOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (ObligationClaimAsk) AskKind() string { return "obligation_claim" }

// ProjectName returns the project this ask names.
func (a ObligationClaimAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (ObligationClaimOut) OutKind() string { return "obligation_claim" }

// Assignments returns the four ordered assignment arrays.
func (o ObligationClaimOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// RunEstablishedAsk is the ask of a run_established record.
type RunEstablishedAsk struct {
	// Project names the project this record belongs to.
	Project     string       `json:"project"`
	Obligation  ObligationID `json:"obligation"`
	StartRef    RecordRef    `json:"startRef"`
	Witness     string       `json:"witness"`
	KernelRunID string       `json:"kernelRunID"`
}

// RunEstablishedOut is the out of a run_established record.
type RunEstablishedOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (RunEstablishedAsk) AskKind() string { return "run_established" }

// ProjectName returns the project this ask names.
func (a RunEstablishedAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (RunEstablishedOut) OutKind() string { return "run_established" }

// Assignments returns the four ordered assignment arrays.
func (o RunEstablishedOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// RunExitAsk is the ask of a run_exit record.
type RunExitAsk struct {
	// Project names the project this record belongs to.
	Project       string       `json:"project"`
	Obligation    ObligationID `json:"obligation"`
	Owner         Owner        `json:"owner"`
	LastC         CopyState    `json:"lastC"`
	ExitToken     string       `json:"exitToken"`
	ExitClass     string       `json:"exitClass"`
	FinalSentence string       `json:"finalSentence"`
	Truncated     bool         `json:"truncated"`
}

// RunExitOut is the out of a run_exit record.
type RunExitOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (RunExitAsk) AskKind() string { return "run_exit" }

// ProjectName returns the project this ask names.
func (a RunExitAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (RunExitOut) OutKind() string { return "run_exit" }

// Assignments returns the four ordered assignment arrays.
func (o RunExitOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// ReserveAsk is the ask of a reserve record.
type ReserveAsk struct {
	// Project names the project this record belongs to.
	Project     string        `json:"project"`
	OwnerOp     OperationID   `json:"ownerOp"`
	Obligation  *ObligationID `json:"obligation"`
	Copy        CopyState     `json:"copy"`
	Limits      CaptureLimits `json:"limits"`
	Allocations []Allocation  `json:"allocations"`
	StageRootID string        `json:"stageRootID"`
}

// ReserveOut is the out of a reserve record.
type ReserveOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos      []uint64 `json:"newRunNos"`
	ReservationIDs []string `json:"reservationIDs"`
}

// AskKind names the record kind of this ask.
func (ReserveAsk) AskKind() string { return "reserve" }

// ProjectName returns the project this ask names.
func (a ReserveAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (ReserveOut) OutKind() string { return "reserve" }

// Assignments returns the four ordered assignment arrays.
func (o ReserveOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// ReserveReleaseAsk is the ask of a reserve_release record.
type ReserveReleaseAsk struct {
	// Project names the project this record belongs to.
	Project        string      `json:"project"`
	OwnerOp        OperationID `json:"ownerOp"`
	ReservationIDs []string    `json:"reservationIDs"`
	TerminalRef    RecordRef   `json:"terminalRef"`
}

// ReserveReleaseOut is the out of a reserve_release record.
type ReserveReleaseOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (ReserveReleaseAsk) AskKind() string { return "reserve_release" }

// ProjectName returns the project this ask names.
func (a ReserveReleaseAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (ReserveReleaseOut) OutKind() string { return "reserve_release" }

// Assignments returns the four ordered assignment arrays.
func (o ReserveReleaseOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// PlanPartAsk is the ask of a plan_part record.
type PlanPartAsk struct {
	// Project names the project this record belongs to.
	Project string      `json:"project"`
	OwnerOp OperationID `json:"ownerOp"`
	PlanID  string      `json:"planID"`
	Index   uint64      `json:"index"`
	Rows    []PlanRow   `json:"rows"`
}

// PlanPartOut is the out of a plan_part record.
type PlanPartOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
	Digest    string   `json:"digest"`
	RowCount  uint64   `json:"rowCount"`
}

// AskKind names the record kind of this ask.
func (PlanPartAsk) AskKind() string { return "plan_part" }

// ProjectName returns the project this ask names.
func (a PlanPartAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (PlanPartOut) OutKind() string { return "plan_part" }

// Assignments returns the four ordered assignment arrays.
func (o PlanPartOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// ScanResultAsk is the ask of a scan_result record.
type ScanResultAsk struct {
	// Project names the project this record belongs to.
	Project        string        `json:"project"`
	Obligation     *ObligationID `json:"obligation"`
	ScanOp         OperationID   `json:"scanOp"`
	ScanTry        uint64        `json:"scanTry"`
	Copy           CopyState     `json:"copy"`
	Phase          string        `json:"phase"`
	BaseV          VersionRef    `json:"baseV"`
	ExpectedHead   NodeID        `json:"expectedHead"`
	Status         string        `json:"status"`
	Image          *NodeImage    `json:"image"`
	Observation    *Observation  `json:"observation"`
	AttemptWindows []ScanWindow  `json:"attemptWindows"`
	Error          *ErrDetail    `json:"error"`
}

// ScanResultOut is the out of a scan_result record.
type ScanResultOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64   `json:"newRunNos"`
	Node      NodeID     `json:"node"`
	Line      LineID     `json:"line"`
	Window    ScanWindow `json:"window"`
}

// AskKind names the record kind of this ask.
func (ScanResultAsk) AskKind() string { return "scan_result" }

// ProjectName returns the project this ask names.
func (a ScanResultAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (ScanResultOut) OutKind() string { return "scan_result" }

// Assignments returns the four ordered assignment arrays.
func (o ScanResultOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// HeadConflictAsk is the ask of a head_conflict record.
type HeadConflictAsk struct {
	// Project names the project this record belongs to.
	Project              string       `json:"project"`
	Obligation           ObligationID `json:"obligation"`
	ConflictID           string       `json:"conflictID"`
	Copy                 CopyState    `json:"copy"`
	OriginalV            VersionRef   `json:"originalV"`
	ObservedHead         NodeID       `json:"observedHead"`
	ScanOp               OperationID  `json:"scanOp"`
	RetainedImage        *NodeImage   `json:"retainedImage"`
	Observation          *Observation `json:"observation"`
	SupersedesConflictID string       `json:"supersedesConflictID"`
}

// HeadConflictOut is the out of a head_conflict record.
type HeadConflictOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (HeadConflictAsk) AskKind() string { return "head_conflict" }

// ProjectName returns the project this ask names.
func (a HeadConflictAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (HeadConflictOut) OutKind() string { return "head_conflict" }

// Assignments returns the four ordered assignment arrays.
func (o HeadConflictOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// ConflictDecisionAsk is the ask of a conflict_decision record.
type ConflictDecisionAsk struct {
	// Project names the project this record belongs to.
	Project              string              `json:"project"`
	Obligation           ObligationID        `json:"obligation"`
	ConflictID           string              `json:"conflictID"`
	DecisionID           string              `json:"decisionID"`
	Copy                 CopyState           `json:"copy"`
	Choice               string              `json:"choice"`
	TargetV              VersionRef          `json:"targetV"`
	TargetPath           string              `json:"targetPath"`
	ObservedHead         NodeID              `json:"observedHead"`
	SupersedesDecisionID string              `json:"supersedesDecisionID"`
	Extension            ConflictDecisionExt `json:"extension"`
}

// ConflictDecisionOut is the out of a conflict_decision record.
type ConflictDecisionOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (ConflictDecisionAsk) AskKind() string { return "conflict_decision" }

// ProjectName returns the project this ask names.
func (a ConflictDecisionAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (ConflictDecisionOut) OutKind() string { return "conflict_decision" }

// Assignments returns the four ordered assignment arrays.
func (o ConflictDecisionOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// SourceFinishedAsk is the ask of a source_finished_directory_pending
// record.
//
// The record says that the files of the source are finished while the
// directory decision waits. It breaks the cycle of a cancelled run that met
// a start conflict and chose a new directory: the physical handoff may
// happen and the logical freeze of the duty stays.
type SourceFinishedAsk struct {
	// Project names the project this record belongs to.
	Project string `json:"project"`

	// Obligation is the duty of the cancelled run.
	Obligation ObligationID `json:"obligation"`

	// Copy is the copy the run left behind.
	Copy CopyState `json:"copy"`

	// Owner is the holder that owns the duty.
	Owner Owner `json:"owner"`

	// SourceV is the version the source finished at.
	SourceV VersionRef `json:"sourceV"`

	// DecisionRef is the conflict decision that chose the new directory.
	DecisionRef RecordRef `json:"decisionRef"`
}

// SourceFinishedOut is the out of a source_finished_directory_pending
// record.
type SourceFinishedOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (SourceFinishedAsk) AskKind() string { return "source_finished_directory_pending" }

// ProjectName returns the project this ask names.
func (a SourceFinishedAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (SourceFinishedOut) OutKind() string { return "source_finished_directory_pending" }

// Assignments returns the four ordered assignment arrays.
func (o SourceFinishedOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// PreparedAsk is the ask of a prepared record.
type PreparedAsk struct {
	// Project names the project this record belongs to.
	Project               string        `json:"project"`
	Obligation            ObligationID  `json:"obligation"`
	Copy                  CopyState     `json:"copy"`
	Call                  ToolCall      `json:"call"`
	Range                 ScanRange     `json:"range"`
	Window                ScanWindow    `json:"window"`
	SourceV               VersionRef    `json:"sourceV"`
	Head                  NodeID        `json:"head"`
	PreImage              NodeImage     `json:"preImage"`
	PreObservation        Observation   `json:"preObservation"`
	Grant                 Grant         `json:"grant"`
	Stop                  StopEvidence  `json:"stop"`
	Limits                CaptureLimits `json:"limits"`
	ReservationIDs        []string      `json:"reservationIDs"`
	LastPairedProgramNode *NodeID       `json:"lastPairedProgramNode"`
}

// PreparedOut is the out of a prepared record.
type PreparedOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
	SpareLine LineID   `json:"spareLine"`
	Node      NodeID   `json:"node"`
}

// AskKind names the record kind of this ask.
func (PreparedAsk) AskKind() string { return "prepared" }

// ProjectName returns the project this ask names.
func (a PreparedAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (PreparedOut) OutKind() string { return "prepared" }

// Assignments returns the four ordered assignment arrays.
func (o PreparedOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// WritePlanAsk is the ask of a write_plan record.
type WritePlanAsk struct {
	// Project names the project this record belongs to.
	Project     string      `json:"project"`
	CaptureOp   OperationID `json:"captureOp"`
	Copy        CopyState   `json:"copy"`
	StageSealID string      `json:"stageSealID"`
	NetPlanSeal PlanSeal    `json:"netPlanSeal"`
	Grant       Grant       `json:"grant"`

	// CandidateTree is the root of the tree of the candidate objects
	// the sealed plan will install. It stays a retention root until the
	// operation settles.
	CandidateTree string `json:"candidateTree"`

	// BlockerTree is the root of the tree of the paths the sealed plan
	// could not import. It stays a retention root until the operation
	// settles.
	BlockerTree string `json:"blockerTree"`
}

// WritePlanOut is the out of a write_plan record.
type WritePlanOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (WritePlanAsk) AskKind() string { return "write_plan" }

// ProjectName returns the project this ask names.
func (a WritePlanAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (WritePlanOut) OutKind() string { return "write_plan" }

// Assignments returns the four ordered assignment arrays.
func (o WritePlanOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// WriteIntentAsk is the ask of a write_intent record.
type WriteIntentAsk struct {
	// Project names the project this record belongs to.
	Project                 string         `json:"project"`
	OwnerOp                 OperationID    `json:"ownerOp"`
	Copy                    CopyState      `json:"copy"`
	Ordinal                 uint64         `json:"ordinal"`
	Path                    string         `json:"path"`
	Action                  string         `json:"action"`
	PreviousVerifiedOrdinal *uint64        `json:"previousVerifiedOrdinal"`
	Read                    ReadCredential `json:"read"`
	GrantID                 string         `json:"grantID"`
	ExpectedOld             FileState      `json:"expectedOld"`
	CandidateNew            FileState      `json:"candidateNew"`
	TempRef                 *TempRef       `json:"tempRef"`
	ParentIdentity          string         `json:"parentIdentity"`
}

// WriteIntentOut is the out of a write_intent record.
type WriteIntentOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (WriteIntentAsk) AskKind() string { return "write_intent" }

// ProjectName returns the project this ask names.
func (a WriteIntentAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (WriteIntentOut) OutKind() string { return "write_intent" }

// Assignments returns the four ordered assignment arrays.
func (o WriteIntentOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// ActualWriteAsk is the ask of a actual_write record.
type ActualWriteAsk struct {
	// Project names the project this record belongs to.
	Project           string      `json:"project"`
	OwnerOp           OperationID `json:"ownerOp"`
	Copy              CopyState   `json:"copy"`
	Ordinal           uint64      `json:"ordinal"`
	Path              string      `json:"path"`
	Action            string      `json:"action"`
	OldF              FileState   `json:"oldF"`
	NewF              *FileState  `json:"newF"`
	OldIdentity       string      `json:"oldIdentity"`
	InstalledIdentity string      `json:"installedIdentity"`
	CheckOld          string      `json:"checkOld"`
	MutationResult    string      `json:"mutationResult"`
	ReadbackResult    string      `json:"readbackResult"`
	DirSyncResult     string      `json:"dirSyncResult"`
	Status            string      `json:"status"`
	Error             *ErrDetail  `json:"error"`
}

// ActualWriteOut is the out of a actual_write record.
type ActualWriteOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (ActualWriteAsk) AskKind() string { return "actual_write" }

// ProjectName returns the project this ask names.
func (a ActualWriteAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (ActualWriteOut) OutKind() string { return "actual_write" }

// Assignments returns the four ordered assignment arrays.
func (o ActualWriteOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// StoppedAsk is the ask of a stopped record.
type StoppedAsk struct {
	// Project names the project this record belongs to.
	Project string      `json:"project"`
	OwnerOp OperationID `json:"ownerOp"`
	Copy    CopyState   `json:"copy"`
	Proof   StopProof   `json:"proof"`
}

// StoppedOut is the out of a stopped record.
type StoppedOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (StoppedAsk) AskKind() string { return "stopped" }

// ProjectName returns the project this ask names.
func (a StoppedAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (StoppedOut) OutKind() string { return "stopped" }

// Assignments returns the four ordered assignment arrays.
func (o StoppedOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// BackupLinePendingAsk is the ask of a backup_line_pending record.
type BackupLinePendingAsk struct {
	// Project names the project this record belongs to.
	Project       string       `json:"project"`
	Obligation    ObligationID `json:"obligation"`
	CaptureOp     OperationID  `json:"captureOp"`
	Copy          CopyState    `json:"copy"`
	Head          NodeID       `json:"head"`
	PreImage      NodeID       `json:"preImage"`
	SpareLine     LineID       `json:"spareLine"`
	K             NodeID       `json:"k"`
	Observed      Observation  `json:"observed"`
	ToolFactsTree string       `json:"toolFactsTree"`
	SaveOp        OperationID  `json:"saveOp"`
	PostWindow    ScanWindow   `json:"postWindow"`
	OwnerKind     BackupOwner  `json:"ownerKind"`
	// Candidate is the private result of a switch preparation that a
	// rollback preserved: the pending record installs it as K, the next
	// node on the reserved spare line. A capture owner leaves it nil: its
	// after-image is already a node.
	Candidate *NodeImage `json:"candidate,omitempty"`
}

// BackupLinePendingOut is the out of a backup_line_pending record.
type BackupLinePendingOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (BackupLinePendingAsk) AskKind() string { return "backup_line_pending" }

// ProjectName returns the project this ask names.
func (a BackupLinePendingAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (BackupLinePendingOut) OutKind() string { return "backup_line_pending" }

// Assignments returns the four ordered assignment arrays.
func (o BackupLinePendingOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// AppliedAsk is the ask of a applied record.
type AppliedAsk struct {
	// Project names the project this record belongs to.
	Project             string       `json:"project"`
	Obligation          ObligationID `json:"obligation"`
	CaptureOp           OperationID  `json:"captureOp"`
	Copy                CopyState    `json:"copy"`
	Head                NodeID       `json:"head"`
	PreImage            NodeID       `json:"preImage"`
	ToolImage           NodeImage    `json:"toolImage"`
	K                   NodeID       `json:"k"`
	Observed            Observation  `json:"observed"`
	ToolFactsTree       string       `json:"toolFactsTree"`
	PostWindow          ScanWindow   `json:"postWindow"`
	ExecutionOutcome    string       `json:"executionOutcome"`
	Route               string       `json:"route"`
	SpareLine           *LineID      `json:"spareLine"`
	BoundaryObservation *Observation `json:"boundaryObservation"`
	VisibleImage        NodeImage    `json:"visibleImage"`
	BindingEffect       *BindEffect  `json:"bindingEffect"`
	Transfers           []Transfer   `json:"transfers"`
	// Outbox is the notice a UI switch that lost its line queues with the
	// binding of this frame. A capture and a model switch queue none.
	Outbox *OutboxItem `json:"outbox,omitempty"`
}

// AppliedOut is the out of a applied record.
type AppliedOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos  []uint64 `json:"newRunNos"`
	Node       NodeID   `json:"node"`
	Line       LineID   `json:"line"`
	Generation uint64   `json:"generation"`
}

// AskKind names the record kind of this ask.
func (AppliedAsk) AskKind() string { return "applied" }

// ProjectName returns the project this ask names.
func (a AppliedAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (AppliedOut) OutKind() string { return "applied" }

// Assignments returns the four ordered assignment arrays.
func (o AppliedOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// DirtyBumpAsk is the ask of a dirty_bump record.
type DirtyBumpAsk struct {
	// Project names the project this record belongs to.
	Project         string       `json:"project"`
	Obligation      ObligationID `json:"obligation"`
	CausingOp       OperationID  `json:"causingOp"`
	Copy            CopyState    `json:"copy"`
	Program         Program      `json:"program"`
	PreviousVersion uint64       `json:"previousVersion"`
	NewVersion      uint64       `json:"newVersion"`
}

// DirtyBumpOut is the out of a dirty_bump record.
type DirtyBumpOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (DirtyBumpAsk) AskKind() string { return "dirty_bump" }

// ProjectName returns the project this ask names.
func (a DirtyBumpAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (DirtyBumpOut) OutKind() string { return "dirty_bump" }

// Assignments returns the four ordered assignment arrays.
func (o DirtyBumpOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// SavePreparedAsk is the ask of a save_prepared record.
type SavePreparedAsk struct {
	// Project names the project this record belongs to.
	Project        string            `json:"project"`
	Obligation     ObligationID      `json:"obligation"`
	SaveOp         OperationID       `json:"saveOp"`
	Copy           CopyState         `json:"copy"`
	Path           string            `json:"path"`
	J              FileState         `json:"j"`
	ImageJ         NodeImage         `json:"imageJ"`
	Credential     ProgramCredential `json:"credential"`
	PlanSeal       PlanSeal          `json:"planSeal"`
	ReservationIDs []string          `json:"reservationIDs"`
}

// SavePreparedOut is the out of a save_prepared record.
type SavePreparedOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (SavePreparedAsk) AskKind() string { return "save_prepared" }

// ProjectName returns the project this ask names.
func (a SavePreparedAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (SavePreparedOut) OutKind() string { return "save_prepared" }

// Assignments returns the four ordered assignment arrays.
func (o SavePreparedOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// HoldAsk is the ask of a hold record.
type HoldAsk struct {
	// Project names the project this record belongs to.
	Project    string        `json:"project"`
	Obligation *ObligationID `json:"obligation"`
	OwnerOp    OperationID   `json:"ownerOp"`
	Copy       CopyState     `json:"copy"`
	Phase      string        `json:"phase"`
	Error      ErrDetail     `json:"error"`
}

// HoldOut is the out of a hold record.
type HoldOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (HoldAsk) AskKind() string { return "hold" }

// ProjectName returns the project this ask names.
func (a HoldAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (HoldOut) OutKind() string { return "hold" }

// Assignments returns the four ordered assignment arrays.
func (o HoldOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// ObligationFinishAsk is the ask of a obligation_finish record.
type ObligationFinishAsk struct {
	// Project names the project this record belongs to.
	Project          string           `json:"project"`
	Obligation       ObligationID     `json:"obligation"`
	Owner            Owner            `json:"owner"`
	LastC            CopyState        `json:"lastC"`
	SaveOp           OperationID      `json:"saveOp"`
	Reason           string           `json:"reason"`
	OpeningRef       *RecordRef       `json:"openingRef"`
	EndObservation   *Observation     `json:"endObservation"`
	PairedImage      *NodeImage       `json:"pairedImage"`
	ProgramReceipts  []ProgramReceipt `json:"programReceipts"`
	ClearedVersions  []uint64         `json:"clearedVersions"`
	SessionProof     *SessionRef      `json:"sessionProof"`
	DispositionID    string           `json:"dispositionID"`
	BindingEffect    *BindEffect      `json:"bindingEffect"`
	RedirectComplete *RecordRef       `json:"redirectComplete"`
}

// ObligationFinishOut is the out of a obligation_finish record.
type ObligationFinishOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos  []uint64 `json:"newRunNos"`
	Node       NodeID   `json:"node"`
	Line       LineID   `json:"line"`
	Generation uint64   `json:"generation"`
}

// AskKind names the record kind of this ask.
func (ObligationFinishAsk) AskKind() string { return "obligation_finish" }

// ProjectName returns the project this ask names.
func (a ObligationFinishAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (ObligationFinishOut) OutKind() string { return "obligation_finish" }

// Assignments returns the four ordered assignment arrays.
func (o ObligationFinishOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// BoundarySavedAsk is the ask of a boundary_saved record.
type BoundarySavedAsk struct {
	// Project names the project this record belongs to.
	Project         string       `json:"project"`
	Obligation      ObligationID `json:"obligation"`
	Owner           Owner        `json:"owner"`
	Copy            CopyState    `json:"copy"`
	SaveOp          OperationID  `json:"saveOp"`
	SourceV         VersionRef   `json:"sourceV"`
	EndObservation  Observation  `json:"endObservation"`
	PairedImage     *NodeImage   `json:"pairedImage"`
	VerifiedRefs    []RecordRef  `json:"verifiedRefs"`
	ClearedVersions []uint64     `json:"clearedVersions"`
	BindingEffect   *BindEffect  `json:"bindingEffect"`
	Route           string       `json:"route"`
	Image           *NodeImage   `json:"image"`
	Window          ScanWindow   `json:"window"`
	Observation     *Observation `json:"observation"`
	PairedSaveRef   *RecordRef   `json:"pairedSaveRef"`
	RequestRef      *RecordRef   `json:"requestRef"`
	ExpectedHead    NodeID       `json:"expectedHead"`
	ScanWindows     []ScanWindow `json:"scanWindows"`
}

// BoundarySavedOut is the out of a boundary_saved record.
type BoundarySavedOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
	Node      NodeID   `json:"node"`
	Line      LineID   `json:"line"`
}

// AskKind names the record kind of this ask.
func (BoundarySavedAsk) AskKind() string { return "boundary_saved" }

// ProjectName returns the project this ask names.
func (a BoundarySavedAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (BoundarySavedOut) OutKind() string { return "boundary_saved" }

// Assignments returns the four ordered assignment arrays.
func (o BoundarySavedOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// SwitchRequestAsk is the ask of a switch_request record.
type SwitchRequestAsk struct {
	// Project names the project this record belongs to.
	Project     string     `json:"project"`
	Base        SwitchBase `json:"base"`
	Selection   Selection  `json:"selection"`
	FrontEnd    string     `json:"frontEnd"`
	ConflictRef *RecordRef `json:"conflictRef"`
}

// SwitchRequestOut is the out of a switch_request record.
type SwitchRequestOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
	RequestID string   `json:"requestID"`
}

// AskKind names the record kind of this ask.
func (SwitchRequestAsk) AskKind() string { return "switch_request" }

// ProjectName returns the project this ask names.
func (a SwitchRequestAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (SwitchRequestOut) OutKind() string { return "switch_request" }

// Assignments returns the four ordered assignment arrays.
func (o SwitchRequestOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// RestorePreparedAsk is the ask of a restore_prepared record.
type RestorePreparedAsk struct {
	// Project names the project this record belongs to.
	Project            string              `json:"project"`
	SourceRef          RecordRef           `json:"sourceRef"`
	SourceC            CopyState           `json:"sourceC"`
	OldG               uint64              `json:"oldG"`
	NewG               uint64              `json:"newG"`
	P                  NodeID              `json:"p"`
	TargetV            VersionRef          `json:"targetV"`
	Selection          Selection           `json:"selection"`
	SourceScope        Scope               `json:"sourceScope"`
	TargetScope        Scope               `json:"targetScope"`
	Seal               PlanSeal            `json:"seal"`
	SiteBeforeTree     string              `json:"siteBeforeTree"`
	ResultI            *NodeImage          `json:"resultI"`
	Consent            Consent             `json:"consent"`
	ReservationIDs     []string            `json:"reservationIDs"`
	ProgramRequirement *ProgramRequirement `json:"programRequirement"`
	ConflictRef        *RecordRef          `json:"conflictRef"`
}

// RestorePreparedOut is the out of a restore_prepared record.
type RestorePreparedOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos   []uint64 `json:"newRunNos"`
	PrivateNode NodeID   `json:"privateNode"`
	SpareLine   LineID   `json:"spareLine"`
	NewLine     LineID   `json:"newLine"`
}

// AskKind names the record kind of this ask.
func (RestorePreparedAsk) AskKind() string { return "restore_prepared" }

// ProjectName returns the project this ask names.
func (a RestorePreparedAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (RestorePreparedOut) OutKind() string { return "restore_prepared" }

// Assignments returns the four ordered assignment arrays.
func (o RestorePreparedOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// RestoreObservedAsk is the ask of a restore_observed record.
type RestoreObservedAsk struct {
	// Project names the project this record belongs to.
	Project      string       `json:"project"`
	OwnerRef     RecordRef    `json:"ownerRef"`
	Attempt      uint64       `json:"attempt"`
	Row          uint64       `json:"row"`
	Ordinal      *uint64      `json:"ordinal"`
	Registration Registration `json:"registration"`
	Copy         CopyState    `json:"copy"`
	ObservedF    *FileState   `json:"observedF"`
	Identity     string       `json:"identity"`
	Side         string       `json:"side"`
	ObjectRef    *RecordRef   `json:"objectRef"`
	Error        *ErrDetail   `json:"error"`
}

// RestoreObservedOut is the out of a restore_observed record.
type RestoreObservedOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (RestoreObservedAsk) AskKind() string { return "restore_observed" }

// ProjectName returns the project this ask names.
func (a RestoreObservedAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (RestoreObservedOut) OutKind() string { return "restore_observed" }

// Assignments returns the four ordered assignment arrays.
func (o RestoreObservedOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// RestoreDirectionAsk is the ask of a restore_direction record.
type RestoreDirectionAsk struct {
	// Project names the project this record belongs to.
	Project              string     `json:"project"`
	PreparedRef          RecordRef  `json:"preparedRef"`
	PreviousDirectionRef *RecordRef `json:"previousDirectionRef"`
	Owner                Owner      `json:"owner"`
	DecisionID           string     `json:"decisionID"`
	Direction            string     `json:"direction"`
	SiteCheck            EndCheck   `json:"siteCheck"`
	Consent              Consent    `json:"consent"`
}

// RestoreDirectionOut is the out of a restore_direction record.
type RestoreDirectionOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (RestoreDirectionAsk) AskKind() string { return "restore_direction" }

// ProjectName returns the project this ask names.
func (a RestoreDirectionAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (RestoreDirectionOut) OutKind() string { return "restore_direction" }

// Assignments returns the four ordered assignment arrays.
func (o RestoreDirectionOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// SwitchCommitAsk is the ask of a switch_commit record.
type SwitchCommitAsk struct {
	// Project names the project this record belongs to.
	Project     string     `json:"project"`
	PreparedRef RecordRef  `json:"preparedRef"`
	EndCheck    EndCheck   `json:"endCheck"`
	ResultNode  NodeID     `json:"resultNode"`
	VisibleI    NodeImage  `json:"visibleI"`
	LineEffect  LineEffect `json:"lineEffect"`
	Bind        BindPlus   `json:"bind"`
	LoadRef     *RecordRef `json:"loadRef"`
	BackupRef   *RecordRef `json:"backupRef"`
}

// SwitchCommitOut is the out of a switch_commit record.
type SwitchCommitOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos  []uint64 `json:"newRunNos"`
	Generation uint64   `json:"generation"`
	Node       NodeID   `json:"node"`
	Line       LineID   `json:"line"`
}

// AskKind names the record kind of this ask.
func (SwitchCommitAsk) AskKind() string { return "switch_commit" }

// ProjectName returns the project this ask names.
func (a SwitchCommitAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (SwitchCommitOut) OutKind() string { return "switch_commit" }

// Assignments returns the four ordered assignment arrays.
func (o SwitchCommitOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// DirIntentAsk is the ask of a dir_intent record.
type DirIntentAsk struct {
	// Project names the project this record belongs to.
	Project      string        `json:"project"`
	SourceRef    RecordRef     `json:"sourceRef"`
	Registration Registration  `json:"registration"`
	Copy         CopyState     `json:"copy"`
	P            NodeID        `json:"p"`
	TargetV      VersionRef    `json:"targetV"`
	TargetScope  Scope         `json:"targetScope"`
	Seal         PlanSeal      `json:"seal"`
	Consent      Consent       `json:"consent"`
	Destination  Destination   `json:"destination"`
	NewCopyID    string        `json:"newCopyID"`
	NewT         ThreadRef     `json:"newT"`
	NewLineName  string        `json:"newLineName"`
	Obligation   *ObligationID `json:"obligation"`
	ConflictRef  *RecordRef    `json:"conflictRef"`
}

// DirIntentOut is the out of a dir_intent record.
type DirIntentOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
	IntentID  string   `json:"intentID"`
	CopyCode  uint64   `json:"copyCode"`
	Line      LineID   `json:"line"`
}

// AskKind names the record kind of this ask.
func (DirIntentAsk) AskKind() string { return "dir_intent" }

// ProjectName returns the project this ask names.
func (a DirIntentAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (DirIntentOut) OutKind() string { return "dir_intent" }

// Assignments returns the four ordered assignment arrays.
func (o DirIntentOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// DirHandoffAsk is the ask of a dir_handoff record.
type DirHandoffAsk struct {
	// Project names the project this record belongs to.
	Project            string     `json:"project"`
	IntentRef          RecordRef  `json:"intentRef"`
	Owner              Owner      `json:"owner"`
	SourceC            CopyState  `json:"sourceC"`
	ExitRef            *RecordRef `json:"exitRef"`
	StopRef            *RecordRef `json:"stopRef"`
	OpeningRef         *RecordRef `json:"openingRef"`
	EndSaveRef         *RecordRef `json:"endSaveRef"`
	SessionTerminalRef *RecordRef `json:"sessionTerminalRef"`
}

// DirHandoffOut is the out of a dir_handoff record.
type DirHandoffOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (DirHandoffAsk) AskKind() string { return "dir_handoff" }

// ProjectName returns the project this ask names.
func (a DirHandoffAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (DirHandoffOut) OutKind() string { return "dir_handoff" }

// Assignments returns the four ordered assignment arrays.
func (o DirHandoffOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// DirPrepareAsk is the ask of a dir_prepare record.
type DirPrepareAsk struct {
	// Project names the project this record belongs to.
	Project        string       `json:"project"`
	IntentRef      RecordRef    `json:"intentRef"`
	HandoffRef     RecordRef    `json:"handoffRef"`
	SourceR        Registration `json:"sourceR"`
	SourceC        CopyState    `json:"sourceC"`
	Destination    Destination  `json:"destination"`
	Seal           PlanSeal     `json:"seal"`
	ReservationIDs []string     `json:"reservationIDs"`
}

// DirPrepareOut is the out of a dir_prepare record.
type DirPrepareOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (DirPrepareAsk) AskKind() string { return "dir_prepare" }

// ProjectName returns the project this ask names.
func (a DirPrepareAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (DirPrepareOut) OutKind() string { return "dir_prepare" }

// Assignments returns the four ordered assignment arrays.
func (o DirPrepareOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// DirIdentityAsk is the ask of a dir_identity record.
type DirIdentityAsk struct {
	// Project names the project this record belongs to.
	Project          string        `json:"project"`
	PrepareRef       RecordRef     `json:"prepareRef"`
	ComponentIndex   uint64        `json:"componentIndex"`
	ParentIdentity   string        `json:"parentIdentity"`
	CanonicalPath    string        `json:"canonicalPath"`
	FsID             string        `json:"fsID"`
	HandleType       string        `json:"handleType"`
	PersistentHandle string        `json:"persistentHandle"`
	FinalR           *Registration `json:"finalR"`
}

// DirIdentityOut is the out of a dir_identity record.
type DirIdentityOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (DirIdentityAsk) AskKind() string { return "dir_identity" }

// ProjectName returns the project this ask names.
func (a DirIdentityAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (DirIdentityOut) OutKind() string { return "dir_identity" }

// Assignments returns the four ordered assignment arrays.
func (o DirIdentityOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// DirCompleteAsk is the ask of a dir_complete record.
type DirCompleteAsk struct {
	// Project names the project this record belongs to.
	Project      string       `json:"project"`
	IntentRef    RecordRef    `json:"intentRef"`
	PrepareRef   RecordRef    `json:"prepareRef"`
	FinalR       Registration `json:"finalR"`
	EndCheck     EndCheck     `json:"endCheck"`
	PinnedNode   NodeID       `json:"pinnedNode"`
	NewLineID    LineID       `json:"newLineID"`
	NewT         ThreadRef    `json:"newT"`
	Bind         BindPlus     `json:"bind"`
	ProgramState string       `json:"programState"`
	// RedirectComplete completes the redirect that froze the source duty
	// the frame closes: a frozen duty closes only with the confirmation of
	// its redirect at S, and an unfrozen duty carries none.
	RedirectComplete *RecordRef `json:"redirectComplete"`
}

// DirCompleteOut is the out of a dir_complete record.
type DirCompleteOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
	CopyCode  uint64   `json:"copyCode"`
	Line      LineID   `json:"line"`
}

// AskKind names the record kind of this ask.
func (DirCompleteAsk) AskKind() string { return "dir_complete" }

// ProjectName returns the project this ask names.
func (a DirCompleteAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (DirCompleteOut) OutKind() string { return "dir_complete" }

// Assignments returns the four ordered assignment arrays.
func (o DirCompleteOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// OperationCancelAsk is the ask of a operation_cancel record.
type OperationCancelAsk struct {
	// Project names the project this record belongs to.
	Project        string     `json:"project"`
	OwnerRef       RecordRef  `json:"ownerRef"`
	DecisionID     string     `json:"decisionID"`
	Owner          Owner      `json:"owner"`
	ExpectedStage  string     `json:"expectedStage"`
	Reason         string     `json:"reason"`
	EndCheck       *EndCheck  `json:"endCheck"`
	DispositionRef *RecordRef `json:"dispositionRef"`
}

// OperationCancelOut is the out of a operation_cancel record.
type OperationCancelOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (OperationCancelAsk) AskKind() string { return "operation_cancel" }

// ProjectName returns the project this ask names.
func (a OperationCancelAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (OperationCancelOut) OutKind() string { return "operation_cancel" }

// Assignments returns the four ordered assignment arrays.
func (o OperationCancelOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// RehomePreparedAsk is the ask of a rehome_prepared record.
type RehomePreparedAsk struct {
	// Project names the project this record belongs to.
	Project        string       `json:"project"`
	Kind           string       `json:"kind"`
	OldR           Registration `json:"oldR"`
	OldC           CopyState    `json:"oldC"`
	OldV           VersionRef   `json:"oldV"`
	ActorT         ThreadRef    `json:"actorT"`
	OldE           Expectation  `json:"oldE"`
	CandidateR     Registration `json:"candidateR"`
	DestCopyID     string       `json:"destCopyID"`
	ScopeHash      string       `json:"scopeHash"`
	BaselineI      NodeImage    `json:"baselineI"`
	Observation    Observation  `json:"observation"`
	StopRef        RecordRef    `json:"stopRef"`
	ConfirmationID string       `json:"confirmationID"`
	SoleSource     bool         `json:"soleSource"`
	OldMarkerF     FileState    `json:"oldMarkerF"`
	NewMarkerF     FileState    `json:"newMarkerF"`
	NewT           *ThreadRef   `json:"newT"`
	NewLineName    string       `json:"newLineName"`
}

// RehomePreparedOut is the out of a rehome_prepared record.
type RehomePreparedOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (RehomePreparedAsk) AskKind() string { return "rehome_prepared" }

// ProjectName returns the project this ask names.
func (a RehomePreparedAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (RehomePreparedOut) OutKind() string { return "rehome_prepared" }

// Assignments returns the four ordered assignment arrays.
func (o RehomePreparedOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// RehomeCommitAsk is the ask of a rehome_commit record.
type RehomeCommitAsk struct {
	// Project names the project this record belongs to.
	Project         string       `json:"project"`
	PrepareRef      RecordRef    `json:"prepareRef"`
	CandidateR      Registration `json:"candidateR"`
	MarkerCheck     EndCheck     `json:"markerCheck"`
	ContentCheckRef RecordRef    `json:"contentCheckRef"`
	Bind            BindPlus     `json:"bind"`
	LineEffect      LineEffect   `json:"lineEffect"`
}

// RehomeCommitOut is the out of a rehome_commit record.
type RehomeCommitOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos  []uint64 `json:"newRunNos"`
	Generation uint64   `json:"generation"`
}

// AskKind names the record kind of this ask.
func (RehomeCommitAsk) AskKind() string { return "rehome_commit" }

// ProjectName returns the project this ask names.
func (a RehomeCommitAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (RehomeCommitOut) OutKind() string { return "rehome_commit" }

// Assignments returns the four ordered assignment arrays.
func (o RehomeCommitOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// RetainedReleaseAsk is the ask of a retained_release record.
type RetainedReleaseAsk struct {
	// Project names the project this record belongs to.
	Project        string    `json:"project"`
	HoldRef        RecordRef `json:"holdRef"`
	UserDecisionID string    `json:"userDecisionID"`
}

// RetainedReleaseOut is the out of a retained_release record.
type RetainedReleaseOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (RetainedReleaseAsk) AskKind() string { return "retained_release" }

// ProjectName returns the project this ask names.
func (a RetainedReleaseAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (RetainedReleaseOut) OutKind() string { return "retained_release" }

// Assignments returns the four ordered assignment arrays.
func (o RetainedReleaseOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// SessionExpectAsk is the ask of a session_expect record.
type SessionExpectAsk struct {
	// Project names the project this record belongs to.
	Project       string       `json:"project"`
	Obligation    ObligationID `json:"obligation"`
	HostRunNo     uint64       `json:"hostRunNo"`
	Thread        ThreadRef    `json:"thread"`
	Role          string       `json:"role"`
	KernelRunID   string       `json:"kernelRunID"`
	RecordID      string       `json:"recordID"`
	Kind          string       `json:"kind"`
	Schema        uint64       `json:"schema"`
	PayloadSHA256 string       `json:"payloadSHA256"`
}

// SessionExpectOut is the out of a session_expect record.
type SessionExpectOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (SessionExpectAsk) AskKind() string { return "session_expect" }

// ProjectName returns the project this ask names.
func (a SessionExpectAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (SessionExpectOut) OutKind() string { return "session_expect" }

// Assignments returns the four ordered assignment arrays.
func (o SessionExpectOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// RedirectFreezeAsk is the ask of a redirect_freeze record.
type RedirectFreezeAsk struct {
	// Project names the project this record belongs to.
	Project     string       `json:"project"`
	RedirectID  string       `json:"redirectID"`
	Obligation  ObligationID `json:"obligation"`
	HostRunNo   uint64       `json:"hostRunNo"`
	Thread      ThreadRef    `json:"thread"`
	Owner       Owner        `json:"owner"`
	SourceC     CopyState    `json:"sourceC"`
	SourceV     VersionRef   `json:"sourceV"`
	OpeningOp   OperationID  `json:"openingOp"`
	SaveOp      OperationID  `json:"saveOp"`
	StartRef    *RecordRef   `json:"startRef"`
	KernelRunID string       `json:"kernelRunID"`
	Stage       string       `json:"stage"`
	Frozen      bool         `json:"frozen"`
}

// RedirectFreezeOut is the out of a redirect_freeze record.
type RedirectFreezeOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (RedirectFreezeAsk) AskKind() string { return "redirect_freeze" }

// ProjectName returns the project this ask names.
func (a RedirectFreezeAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (RedirectFreezeOut) OutKind() string { return "redirect_freeze" }

// Assignments returns the four ordered assignment arrays.
func (o RedirectFreezeOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// RedirectTokenAsk is the ask of a redirect_token record.
type RedirectTokenAsk struct {
	// Project names the project this record belongs to.
	Project       string       `json:"project"`
	RedirectID    string       `json:"redirectID"`
	Obligation    ObligationID `json:"obligation"`
	Thread        ThreadRef    `json:"thread"`
	HostRunNo     uint64       `json:"hostRunNo"`
	StartRef      RecordRef    `json:"startRef"`
	LastC         CopyState    `json:"lastC"`
	Owner         Owner        `json:"owner"`
	OriginalToken SessionToken `json:"originalToken"`
	ExitRef       RecordRef    `json:"exitRef"`
	StopRefs      []RecordRef  `json:"stopRefs"`
	Stage         string       `json:"stage"`
	Frozen        bool         `json:"frozen"`
}

// RedirectTokenOut is the out of a redirect_token record.
type RedirectTokenOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (RedirectTokenAsk) AskKind() string { return "redirect_token" }

// ProjectName returns the project this ask names.
func (a RedirectTokenAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (RedirectTokenOut) OutKind() string { return "redirect_token" }

// Assignments returns the four ordered assignment arrays.
func (o RedirectTokenOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// RedirectDecisionAsk is the ask of a redirect_decision record.
type RedirectDecisionAsk struct {
	// Project names the project this record belongs to.
	Project              string       `json:"project"`
	DecisionID           string       `json:"decisionID"`
	RedirectID           string       `json:"redirectID"`
	Obligation           ObligationID `json:"obligation"`
	Thread               ThreadRef    `json:"thread"`
	Owner                Owner        `json:"owner"`
	LastC                CopyState    `json:"lastC"`
	StartRef             RecordRef    `json:"startRef"`
	Choice               string       `json:"choice"`
	ExactTarget          string       `json:"exactTarget"`
	SupersedesDecisionID string       `json:"supersedesDecisionID"`
}

// RedirectDecisionOut is the out of a redirect_decision record.
type RedirectDecisionOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (RedirectDecisionAsk) AskKind() string { return "redirect_decision" }

// ProjectName returns the project this ask names.
func (a RedirectDecisionAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (RedirectDecisionOut) OutKind() string { return "redirect_decision" }

// Assignments returns the four ordered assignment arrays.
func (o RedirectDecisionOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// RedirectConfirmedAsk is the ask of a redirect_confirmed record.
type RedirectConfirmedAsk struct {
	// Project names the project this record belongs to.
	Project      string       `json:"project"`
	RedirectID   string       `json:"redirectID"`
	Obligation   ObligationID `json:"obligation"`
	Thread       ThreadRef    `json:"thread"`
	HostRunNo    uint64       `json:"hostRunNo"`
	Owner        Owner        `json:"owner"`
	LastC        CopyState    `json:"lastC"`
	Origin       string       `json:"origin"`
	DecisionID   string       `json:"decisionID"`
	StartRef     *RecordRef   `json:"startRef"`
	TerminalRef  *RecordRef   `json:"terminalRef"`
	NoStartProof *RecordRef   `json:"noStartProof"`
	ExitRef      *RecordRef   `json:"exitRef"`
	StopRefs     []RecordRef  `json:"stopRefs"`
	Stage        string       `json:"stage"`
	Frozen       bool         `json:"frozen"`
}

// RedirectConfirmedOut is the out of a redirect_confirmed record.
type RedirectConfirmedOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (RedirectConfirmedAsk) AskKind() string { return "redirect_confirmed" }

// ProjectName returns the project this ask names.
func (a RedirectConfirmedAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (RedirectConfirmedOut) OutKind() string { return "redirect_confirmed" }

// Assignments returns the four ordered assignment arrays.
func (o RedirectConfirmedOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// OutboxPauseAsk is the ask of a outbox_pause record.
type OutboxPauseAsk struct {
	// Project names the project this record belongs to.
	Project        string    `json:"project"`
	NotificationID string    `json:"notificationID"`
	BindRef        RecordRef `json:"bindRef"`
	Thread         ThreadRef `json:"thread"`
	CopyID         string    `json:"copyID"`
	Generation     uint64    `json:"generation"`
	AttemptNo      uint64    `json:"attemptNo"`
	Reason         string    `json:"reason"`
	Error          ErrDetail `json:"error"`
}

// OutboxPauseOut is the out of a outbox_pause record.
type OutboxPauseOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (OutboxPauseAsk) AskKind() string { return "outbox_pause" }

// ProjectName returns the project this ask names.
func (a OutboxPauseAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (OutboxPauseOut) OutKind() string { return "outbox_pause" }

// Assignments returns the four ordered assignment arrays.
func (o OutboxPauseOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// OutboxAckAsk is the ask of a outbox_ack record.
type OutboxAckAsk struct {
	// Project names the project this record belongs to.
	Project        string     `json:"project"`
	NotificationID string     `json:"notificationID"`
	BindRef        RecordRef  `json:"bindRef"`
	Thread         ThreadRef  `json:"thread"`
	CopyID         string     `json:"copyID"`
	Generation     uint64     `json:"generation"`
	QueuedID       string     `json:"queuedID"`
	SessionRef     SessionRef `json:"sessionRef"`
}

// OutboxAckOut is the out of a outbox_ack record.
type OutboxAckOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (OutboxAckAsk) AskKind() string { return "outbox_ack" }

// ProjectName returns the project this ask names.
func (a OutboxAckAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (OutboxAckOut) OutKind() string { return "outbox_ack" }

// Assignments returns the four ordered assignment arrays.
func (o OutboxAckOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// BoundaryOpenAsk is the ask of a boundary_open record.
type BoundaryOpenAsk struct {
	// Project names the project this record belongs to.
	Project    string        `json:"project"`
	Obligation ObligationID  `json:"obligation"`
	ParentO    *ObligationID `json:"parentO"`
	Purpose    string        `json:"purpose"`
	Copy       CopyState     `json:"copy"`
	Version    VersionRef    `json:"version"`
	Thread     *ThreadRef    `json:"thread"`
	Owner      Owner         `json:"owner"`
	SaveOp     OperationID   `json:"saveOp"`
	LoadOp     OperationID   `json:"loadOp"`
}

// BoundaryOpenOut is the out of a boundary_open record.
type BoundaryOpenOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
	HostRunNo uint64   `json:"hostRunNo"`
}

// AskKind names the record kind of this ask.
func (BoundaryOpenAsk) AskKind() string { return "boundary_open" }

// ProjectName returns the project this ask names.
func (a BoundaryOpenAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (BoundaryOpenOut) OutKind() string { return "boundary_open" }

// Assignments returns the four ordered assignment arrays.
func (o BoundaryOpenOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// ProgramAttachAsk is the ask of a program_attach record.
type ProgramAttachAsk struct {
	// Project names the project this record belongs to.
	Project        string       `json:"project"`
	Obligation     ObligationID `json:"obligation"`
	Copy           CopyState    `json:"copy"`
	Program        Program      `json:"program"`
	State          string       `json:"state"`
	PairedNode     *NodeID      `json:"pairedNode"`
	PairedTree     string       `json:"pairedTree"`
	StatusProofRef *RecordRef   `json:"statusProofRef"`
}

// ProgramAttachOut is the out of a program_attach record.
type ProgramAttachOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (ProgramAttachAsk) AskKind() string { return "program_attach" }

// ProjectName returns the project this ask names.
func (a ProgramAttachAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (ProgramAttachOut) OutKind() string { return "program_attach" }

// Assignments returns the four ordered assignment arrays.
func (o ProgramAttachOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// SaveIntentAsk is the ask of a save_intent record.
type SaveIntentAsk struct {
	// Project names the project this record belongs to.
	Project        string            `json:"project"`
	Obligation     ObligationID      `json:"obligation"`
	SaveOp         OperationID       `json:"saveOp"`
	AttemptOp      OperationID       `json:"attemptOp"`
	Owner          Owner             `json:"owner"`
	Copy           CopyState         `json:"copy"`
	SourceV        VersionRef        `json:"sourceV"`
	Program        Program           `json:"program"`
	SavedThrough   uint64            `json:"savedThrough"`
	High           uint64            `json:"high"`
	Credential     ProgramCredential `json:"credential"`
	Mode           string            `json:"mode"`
	Stage          ProgramStage      `json:"stage"`
	PlanSeal       *PlanSeal         `json:"planSeal"`
	ReservationIDs []string          `json:"reservationIDs"`
}

// SaveIntentOut is the out of a save_intent record.
type SaveIntentOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (SaveIntentAsk) AskKind() string { return "save_intent" }

// ProjectName returns the project this ask names.
func (a SaveIntentAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (SaveIntentOut) OutKind() string { return "save_intent" }

// Assignments returns the four ordered assignment arrays.
func (o SaveIntentOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// LoadIntentAsk is the ask of a load_intent record.
type LoadIntentAsk struct {
	// Project names the project this record belongs to.
	Project            string            `json:"project"`
	Obligation         ObligationID      `json:"obligation"`
	ParentSwitchOp     OperationID       `json:"parentSwitchOp"`
	AttemptOp          OperationID       `json:"attemptOp"`
	Owner              Owner             `json:"owner"`
	Copy               CopyState         `json:"copy"`
	SourceV            VersionRef        `json:"sourceV"`
	SourceProgram      *Program          `json:"sourceProgram"`
	SourceHigh         uint64            `json:"sourceHigh"`
	SourceSavedThrough uint64            `json:"sourceSavedThrough"`
	TargetC            CopyState         `json:"targetC"`
	TargetV            VersionRef        `json:"targetV"`
	TargetProgram      Program           `json:"targetProgram"`
	ExpectedTree       string            `json:"expectedTree"`
	Credential         ProgramCredential `json:"credential"`
	RestoreRef         RecordRef         `json:"restoreRef"`
}

// LoadIntentOut is the out of a load_intent record.
type LoadIntentOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (LoadIntentAsk) AskKind() string { return "load_intent" }

// ProjectName returns the project this ask names.
func (a LoadIntentAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (LoadIntentOut) OutKind() string { return "load_intent" }

// Assignments returns the four ordered assignment arrays.
func (o LoadIntentOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// ProgramStartAsk is the ask of a program_start record.
type ProgramStartAsk struct {
	// Project names the project this record belongs to.
	Project      string       `json:"project"`
	Obligation   ObligationID `json:"obligation"`
	AttemptOp    OperationID  `json:"attemptOp"`
	CredentialID string       `json:"credentialID"`
	IssuedOwner  Owner        `json:"issuedOwner"`
	Copy         CopyState    `json:"copy"`
	Action       string       `json:"action"`
	ArmID        string       `json:"armID"`
}

// ProgramStartOut is the out of a program_start record.
type ProgramStartOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (ProgramStartAsk) AskKind() string { return "program_start" }

// ProjectName returns the project this ask names.
func (a ProgramStartAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (ProgramStartOut) OutKind() string { return "program_start" }

// Assignments returns the four ordered assignment arrays.
func (o ProgramStartOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// ProgramRetireAsk is the ask of a program_retire record.
type ProgramRetireAsk struct {
	// Project names the project this record belongs to.
	Project      string       `json:"project"`
	Obligation   ObligationID `json:"obligation"`
	AttemptOp    OperationID  `json:"attemptOp"`
	CredentialID string       `json:"credentialID"`
	Copy         CopyState    `json:"copy"`
	Owner        Owner        `json:"owner"`
	Reason       string       `json:"reason"`
	ProofRef     *RecordRef   `json:"proofRef"`
}

// ProgramRetireOut is the out of a program_retire record.
type ProgramRetireOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (ProgramRetireAsk) AskKind() string { return "program_retire" }

// ProjectName returns the project this ask names.
func (a ProgramRetireAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (ProgramRetireOut) OutKind() string { return "program_retire" }

// Assignments returns the four ordered assignment arrays.
func (o ProgramRetireOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// SaveVerifiedAsk is the ask of a save_verified record.
type SaveVerifiedAsk struct {
	// Project names the project this record belongs to.
	Project          string            `json:"project"`
	Obligation       ObligationID      `json:"obligation"`
	SaveOp           OperationID       `json:"saveOp"`
	AttemptOp        OperationID       `json:"attemptOp"`
	Owner            Owner             `json:"owner"`
	Copy             CopyState         `json:"copy"`
	Credential       ProgramCredential `json:"credential"`
	ReceiptBlob      string            `json:"receiptBlob"`
	ProgramTree      string            `json:"programTree"`
	ProofRef         RecordRef         `json:"proofRef"`
	WriteReceiptRefs []RecordRef       `json:"writeReceiptRefs"`
}

// SaveVerifiedOut is the out of a save_verified record.
type SaveVerifiedOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (SaveVerifiedAsk) AskKind() string { return "save_verified" }

// ProjectName returns the project this ask names.
func (a SaveVerifiedAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (SaveVerifiedOut) OutKind() string { return "save_verified" }

// Assignments returns the four ordered assignment arrays.
func (o SaveVerifiedOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// ProgramLossAsk is the ask of a program_loss record.
type ProgramLossAsk struct {
	// Project names the project this record belongs to.
	Project      string       `json:"project"`
	Obligation   ObligationID `json:"obligation"`
	AttemptOp    OperationID  `json:"attemptOp"`
	CredentialID string       `json:"credentialID"`
	Copy         CopyState    `json:"copy"`
	Owner        Owner        `json:"owner"`
	Reason       string       `json:"reason"`
	ContentRef   string       `json:"contentRef"`
	DecisionID   string       `json:"decisionID"`

	// Versions are the dirty versions the decision abandons. They stay
	// unsaved and are never listed among the cleared versions.
	Versions []uint64 `json:"versions"`

	// JRefs are the pinned pre-images that survive the loss.
	JRefs []RecordRef `json:"jRefs"`

	// StopRefs are the stop proofs of the writers of the program.
	StopRefs []RecordRef `json:"stopRefs"`
}

// ProgramLossOut is the out of a program_loss record.
type ProgramLossOut struct {
	// AtUTCns is when the record committed, in nanoseconds since the
	// Unix epoch.
	AtUTCns int64 `json:"atUTCns"`
	// NewNodes are the nodes this record allocated, in order.
	NewNodes []NodeID `json:"newNodes"`
	// NewLines are the lines this record allocated, in order.
	NewLines []LineID `json:"newLines"`
	// NewCopyCodes are the copy codes this record allocated, in order.
	NewCopyCodes []uint64 `json:"newCopyCodes"`
	// NewRunNos are the host run numbers this record allocated, in order.
	NewRunNos []uint64 `json:"newRunNos"`
}

// AskKind names the record kind of this ask.
func (ProgramLossAsk) AskKind() string { return "program_loss" }

// ProjectName returns the project this ask names.
func (a ProgramLossAsk) ProjectName() string { return a.Project }

// OutKind names the record kind of this out.
func (ProgramLossOut) OutKind() string { return "program_loss" }

// Assignments returns the four ordered assignment arrays.
func (o ProgramLossOut) Assignments() ([]NodeID, []LineID, []uint64, []uint64) {
	return o.NewNodes, o.NewLines, o.NewCopyCodes, o.NewRunNos
}

// RecordAsk is the ask side of one record kind. Every ask names its
// project.
type RecordAsk interface {
	// AskKind names the record kind this ask belongs to.
	AskKind() string

	// ProjectName returns the project this ask names.
	ProjectName() string
}

// RecordOut is the out side of one record kind. Every out carries the
// timestamp and the four ordered assignment arrays.
type RecordOut interface {
	// OutKind names the record kind this out belongs to.
	OutKind() string

	// Assignments returns the four ordered assignment arrays: the new
	// nodes, the new lines, the new copy codes and the new run numbers.
	// An array is empty when the record uses that assignment.
	Assignments() (nodes []NodeID, lines []LineID, copyCodes []uint64, runNos []uint64)
}

// CatalogKind is one record kind of the normalized catalog with the Go
// types of its ask and out, the lanes that may write it and the records
// that must already exist.
type CatalogKind struct {
	// Kind is the wire spelling of the record kind.
	Kind string

	// Ask is the ask type of that kind.
	Ask RecordAsk

	// Out is the out type of that kind.
	Out RecordOut

	// Owners are the lanes that may write this record kind. A kind
	// listed by more than one lane accepts that lane's own preparation
	// as a predecessor.
	Owners []string

	// Predecessors are the record kinds that must already exist. An
	// empty list means the record's own validation decides.
	Predecessors []string
}

// CatalogKinds lists every record kind of the normalized catalog. The
// document .omo/design/file-versioning-record-catalog.md is the same list
// with the owner, the legal predecessors, the terminal effect and the pins
// of each kind.
func CatalogKinds() []CatalogKind {
	return []CatalogKind{
		{Kind: "project_open", Ask: ProjectOpenAsk{}, Out: ProjectOpenOut{}, Owners: []string{"host"}, Predecessors: []string{}},
		{Kind: "copy_register", Ask: CopyRegisterAsk{}, Out: CopyRegisterOut{}, Owners: []string{"host"}, Predecessors: []string{"project_open"}},
		{Kind: "bind", Ask: BindAsk{}, Out: BindOut{}, Owners: []string{"host"}, Predecessors: []string{"copy_register"}},
		{Kind: "obligation_open", Ask: ObligationOpenAsk{}, Out: ObligationOpenOut{}, Owners: []string{"capture"}, Predecessors: []string{"bind"}},
		{Kind: "obligation_claim", Ask: ObligationClaimAsk{}, Out: ObligationClaimOut{}, Owners: []string{"capture"}, Predecessors: []string{"obligation_open"}},
		{Kind: "run_established", Ask: RunEstablishedAsk{}, Out: RunEstablishedOut{}, Owners: []string{"capture"}, Predecessors: []string{"obligation_open"}},
		{Kind: "run_exit", Ask: RunExitAsk{}, Out: RunExitOut{}, Owners: []string{"capture"}, Predecessors: []string{"run_established"}},
		{Kind: "reserve", Ask: ReserveAsk{}, Out: ReserveOut{}, Owners: []string{"capture", "switch"}, Predecessors: []string{"obligation_open", "switch_request", "dir_intent", "rehome_prepared"}},
		{Kind: "reserve_release", Ask: ReserveReleaseAsk{}, Out: ReserveReleaseOut{}, Owners: []string{"capture"}, Predecessors: []string{"reserve"}},
		{Kind: "plan_part", Ask: PlanPartAsk{}, Out: PlanPartOut{}, Owners: []string{"capture", "switch"}, Predecessors: []string{"prepared", "restore_prepared", "save_prepared", "boundary_saved", "switch_request", "dir_intent", "rehome_prepared"}},
		{Kind: "scan_result", Ask: ScanResultAsk{}, Out: ScanResultOut{}, Owners: []string{"capture"}, Predecessors: []string{"obligation_open"}},
		{Kind: "head_conflict", Ask: HeadConflictAsk{}, Out: HeadConflictOut{}, Owners: []string{"capture"}, Predecessors: []string{"scan_result"}},
		{Kind: "conflict_decision", Ask: ConflictDecisionAsk{}, Out: ConflictDecisionOut{}, Owners: []string{"capture"}, Predecessors: []string{"head_conflict"}},
		{Kind: "source_finished_directory_pending", Ask: SourceFinishedAsk{}, Out: SourceFinishedOut{}, Owners: []string{"capture"}, Predecessors: []string{"conflict_decision"}},
		{Kind: "prepared", Ask: PreparedAsk{}, Out: PreparedOut{}, Owners: []string{"capture"}, Predecessors: []string{"obligation_open", "scan_result"}},
		{Kind: "write_plan", Ask: WritePlanAsk{}, Out: WritePlanOut{}, Owners: []string{"capture"}, Predecessors: []string{"prepared"}},
		{Kind: "write_intent", Ask: WriteIntentAsk{}, Out: WriteIntentOut{}, Owners: []string{"capture", "switch"}, Predecessors: []string{"prepared", "write_plan", "restore_prepared", "dir_identity"}},
		{Kind: "actual_write", Ask: ActualWriteAsk{}, Out: ActualWriteOut{}, Owners: []string{"capture", "switch"}, Predecessors: []string{"write_intent"}},
		{Kind: "stopped", Ask: StoppedAsk{}, Out: StoppedOut{}, Owners: []string{"capture", "switch"}, Predecessors: []string{"prepared", "restore_prepared", "dir_identity"}},
		{Kind: "backup_line_pending", Ask: BackupLinePendingAsk{}, Out: BackupLinePendingOut{}, Owners: []string{"capture", "switch"}, Predecessors: []string{"prepared", "stopped"}},
		{Kind: "applied", Ask: AppliedAsk{}, Out: AppliedOut{}, Owners: []string{"capture"}, Predecessors: []string{"prepared", "stopped"}},
		{Kind: "dirty_bump", Ask: DirtyBumpAsk{}, Out: DirtyBumpOut{}, Owners: []string{"program"}, Predecessors: []string{"save_intent", "obligation_open"}},
		{Kind: "save_prepared", Ask: SavePreparedAsk{}, Out: SavePreparedOut{}, Owners: []string{"program"}, Predecessors: []string{"save_intent"}},
		{Kind: "hold", Ask: HoldAsk{}, Out: HoldOut{}, Owners: []string{"host"}, Predecessors: []string{}},
		{Kind: "obligation_finish", Ask: ObligationFinishAsk{}, Out: ObligationFinishOut{}, Owners: []string{"capture"}, Predecessors: []string{"obligation_open", "run_exit", "boundary_saved"}},
		{Kind: "boundary_saved", Ask: BoundarySavedAsk{}, Out: BoundarySavedOut{}, Owners: []string{"capture"}, Predecessors: []string{"obligation_open", "boundary_open"}},
		{Kind: "switch_request", Ask: SwitchRequestAsk{}, Out: SwitchRequestOut{}, Owners: []string{"switch"}, Predecessors: []string{"bind"}},
		{Kind: "restore_prepared", Ask: RestorePreparedAsk{}, Out: RestorePreparedOut{}, Owners: []string{"switch"}, Predecessors: []string{"switch_request"}},
		{Kind: "restore_observed", Ask: RestoreObservedAsk{}, Out: RestoreObservedOut{}, Owners: []string{"switch"}, Predecessors: []string{"restore_prepared"}},
		{Kind: "restore_direction", Ask: RestoreDirectionAsk{}, Out: RestoreDirectionOut{}, Owners: []string{"switch"}, Predecessors: []string{"restore_prepared"}},
		{Kind: "switch_commit", Ask: SwitchCommitAsk{}, Out: SwitchCommitOut{}, Owners: []string{"switch"}, Predecessors: []string{"restore_prepared"}},
		{Kind: "dir_intent", Ask: DirIntentAsk{}, Out: DirIntentOut{}, Owners: []string{"switch"}, Predecessors: []string{"switch_request"}},
		{Kind: "dir_handoff", Ask: DirHandoffAsk{}, Out: DirHandoffOut{}, Owners: []string{"switch"}, Predecessors: []string{"dir_intent"}},
		{Kind: "dir_prepare", Ask: DirPrepareAsk{}, Out: DirPrepareOut{}, Owners: []string{"switch"}, Predecessors: []string{"dir_handoff"}},
		{Kind: "dir_identity", Ask: DirIdentityAsk{}, Out: DirIdentityOut{}, Owners: []string{"switch"}, Predecessors: []string{"dir_prepare"}},
		{Kind: "dir_complete", Ask: DirCompleteAsk{}, Out: DirCompleteOut{}, Owners: []string{"switch"}, Predecessors: []string{"dir_identity"}},
		{Kind: "operation_cancel", Ask: OperationCancelAsk{}, Out: OperationCancelOut{}, Owners: []string{"switch"}, Predecessors: []string{"switch_request"}},
		{Kind: "rehome_prepared", Ask: RehomePreparedAsk{}, Out: RehomePreparedOut{}, Owners: []string{"switch"}, Predecessors: []string{"bind"}},
		{Kind: "rehome_commit", Ask: RehomeCommitAsk{}, Out: RehomeCommitOut{}, Owners: []string{"switch"}, Predecessors: []string{"rehome_prepared"}},
		{Kind: "retained_release", Ask: RetainedReleaseAsk{}, Out: RetainedReleaseOut{}, Owners: []string{"switch"}, Predecessors: []string{}},
		{Kind: "session_expect", Ask: SessionExpectAsk{}, Out: SessionExpectOut{}, Owners: []string{"redirect"}, Predecessors: []string{"obligation_open"}},
		{Kind: "redirect_freeze", Ask: RedirectFreezeAsk{}, Out: RedirectFreezeOut{}, Owners: []string{"redirect"}, Predecessors: []string{"obligation_open"}},
		{Kind: "redirect_token", Ask: RedirectTokenAsk{}, Out: RedirectTokenOut{}, Owners: []string{"redirect"}, Predecessors: []string{"redirect_freeze"}},
		{Kind: "redirect_decision", Ask: RedirectDecisionAsk{}, Out: RedirectDecisionOut{}, Owners: []string{"redirect"}, Predecessors: []string{"redirect_freeze"}},
		{Kind: "redirect_confirmed", Ask: RedirectConfirmedAsk{}, Out: RedirectConfirmedOut{}, Owners: []string{"redirect"}, Predecessors: []string{"redirect_token"}},
		{Kind: "outbox_pause", Ask: OutboxPauseAsk{}, Out: OutboxPauseOut{}, Owners: []string{"redirect"}, Predecessors: []string{"bind"}},
		{Kind: "outbox_ack", Ask: OutboxAckAsk{}, Out: OutboxAckOut{}, Owners: []string{"redirect"}, Predecessors: []string{"outbox_pause"}},
		{Kind: "boundary_open", Ask: BoundaryOpenAsk{}, Out: BoundaryOpenOut{}, Owners: []string{"program"}, Predecessors: []string{"bind"}},
		{Kind: "program_attach", Ask: ProgramAttachAsk{}, Out: ProgramAttachOut{}, Owners: []string{"program"}, Predecessors: []string{"boundary_open"}},
		{Kind: "save_intent", Ask: SaveIntentAsk{}, Out: SaveIntentOut{}, Owners: []string{"program"}, Predecessors: []string{"dirty_bump"}},
		{Kind: "load_intent", Ask: LoadIntentAsk{}, Out: LoadIntentOut{}, Owners: []string{"program"}, Predecessors: []string{"restore_prepared"}},
		{Kind: "program_start", Ask: ProgramStartAsk{}, Out: ProgramStartOut{}, Owners: []string{"program"}, Predecessors: []string{"save_intent", "load_intent"}},
		{Kind: "program_retire", Ask: ProgramRetireAsk{}, Out: ProgramRetireOut{}, Owners: []string{"program"}, Predecessors: []string{"program_start"}},
		{Kind: "save_verified", Ask: SaveVerifiedAsk{}, Out: SaveVerifiedOut{}, Owners: []string{"program"}, Predecessors: []string{"save_intent"}},
		{Kind: "program_loss", Ask: ProgramLossAsk{}, Out: ProgramLossOut{}, Owners: []string{"program"}, Predecessors: []string{"save_verified", "load_intent"}},
	}
}

// assignmentNames are the four assignment arrays every out carries.
var assignmentNames = [...]string{"newNodes", "newLines", "newCopyCodes", "newRunNos"}

// DecodeAsk decodes one canonical ask payload into dst. The decode is
// strict: unknown fields, missing fields and non-canonical bytes are
// rejected, and the ask must name its project.
func DecodeAsk(data []byte, dst RecordAsk) error {
	if err := decodeCanonicalShape(data, dst); err != nil {
		return fmt.Errorf("fileversion: decode ask: %w", err)
	}
	if dst.ProjectName() == "" {
		return fmt.Errorf("fileversion: ask without project")
	}
	return nil
}

// DecodeOut decodes one canonical out payload into dst. The decode is
// strict, and the four assignment arrays must be present; an array is
// empty when the record does not use that assignment.
func DecodeOut(data []byte, dst RecordOut) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("fileversion: decode out: %w", err)
	}
	for _, name := range assignmentNames {
		if _, ok := raw[name]; !ok {
			return fmt.Errorf("fileversion: out without %s", name)
		}
	}
	if err := decodeCanonicalShape(data, dst); err != nil {
		return fmt.Errorf("fileversion: decode out: %w", err)
	}
	nodes, lines, copyCodes, runNos := dst.Assignments()
	if nodes == nil || lines == nil || copyCodes == nil || runNos == nil {
		return fmt.Errorf("fileversion: out without assignment arrays")
	}
	return nil
}

// CheckAssignments verifies that the four assignment arrays of out carry
// the next legal high-water values above the given current high waters.
// Each array is either empty (the record does not use that assignment) or
// holds the consecutive values above the high water: a record that creates
// several nodes in one frame publishes all of them, in order. A reserved
// but unused identifier is burned and never advertised again.
func CheckAssignments(out RecordOut, nodeHigh, lineHigh, copyCodeHigh, runNoHigh uint64) error {
	nodes, lines, copyCodes, runNos := out.Assignments()
	if err := checkNodeAssignment("newNodes", nodes, nodeHigh); err != nil {
		return err
	}
	if err := checkLineAssignment("newLines", lines, lineHigh); err != nil {
		return err
	}
	if err := checkNumberAssignment("newCopyCodes", copyCodes, copyCodeHigh); err != nil {
		return err
	}
	return checkNumberAssignment("newRunNos", runNos, runNoHigh)
}

func checkNodeAssignment(name string, got []NodeID, high uint64) error {
	if len(got) == 0 {
		return nil
	}
	for i, id := range got {
		if uint64(id) != high+1+uint64(i) {
			return fmt.Errorf("fileversion: %s must hold the high-water values %d and up, got %v",
				name, high+1, got)
		}
	}
	return nil
}

func checkLineAssignment(name string, got []LineID, high uint64) error {
	if len(got) == 0 {
		return nil
	}
	for i, id := range got {
		if uint64(id) != high+1+uint64(i) {
			return fmt.Errorf("fileversion: %s must hold the high-water values %d and up, got %v",
				name, high+1, got)
		}
	}
	return nil
}

func checkNumberAssignment(name string, got []uint64, high uint64) error {
	if len(got) == 0 {
		return nil
	}
	for i, value := range got {
		if value != high+1+uint64(i) {
			return fmt.Errorf("fileversion: %s must hold the high-water values %d and up, got %v",
				name, high+1, got)
		}
	}
	return nil
}

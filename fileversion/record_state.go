package fileversion

import "strconv"

// The reservation classes of the typed operation records: the pins a
// holder declares over seats, threads, stages and the line IDs and names a
// pending switch preparation reserved.
const (
	reservationLine     = "line"
	reservationLineName = "line-name"
	reservationScope    = "scope"
)

// lineReservationID names the reservation of one reserved line ID.
func lineReservationID(line LineID) string { return strconv.FormatUint(uint64(line), 10) }

// extIndex is the projection of the typed operation records: the records
// themselves, the obligations, the copies, the reservations and the three
// reference classes.
type extIndex struct {
	kinds        map[string]int
	records      map[string]recordInfo
	ops          map[string]bool
	holderKeys   map[string]bool
	obligations  map[string]*obligationState
	copies       map[string]*copyState
	threads      map[string]Expectation
	reservations map[string]*reservationState
	holders      map[holderKey]*pendingHolder
	pins         map[NodeID]map[holderKey]bool
	roots        map[string]map[holderKey]bool
	resPins      map[string]map[holderKey]bool
	plans        map[string]*planState
	conflicts    map[string]*conflictState
	intents      map[string]*intentState
	redirects    map[string]*stageState
	switches     map[string]*stageState
	dirs         map[string]*stageState
	requestIDs   map[string]bool
	cancelled    map[string]bool
	programs     map[string]*programState
	credentials  map[string]string
	consumed     map[string]string
	retired      map[string]string
	transfers    []Transfer
	projectOpen  bool
	nextCopyCode uint64
	nextRunNo    uint64
}

// recordInfo is one folded operation record.
type recordInfo struct {
	Kind string
	Seq  uint64
	Op   string
	Step string
}

// obligationState is the folded state of one obligation.
type obligationState struct {
	Op          string
	Obligation  ObligationID
	ParentO     *ObligationID
	Copy        CopyState
	Owner       Owner
	Thread      ThreadRef
	Version     VersionRef
	Mode        string
	SaveOp      OperationID
	PrepareOp   OperationID
	Established bool
	Exited      bool
	Finished    bool
	SourceDone  bool
	RunNo       uint64
	Dirty       map[uint64]bool

	// Switched reports that a switch commit moved the copy of the duty to
	// the switched binding: the switch frame is the file side of the
	// round, and the duty closes with it instead of a savepoint.
	Switched bool
}

// copyState is the folded state of one registered copy.
type copyState struct {
	CopyID       string
	Registration Registration
	Generation   uint64
	Visibility   string
	Code         uint64
	Line         LineID
	Node         NodeID
}

// reservationState is the folded state of one capacity reservation.
type reservationState struct {
	Op       string
	ID       string
	Class    string
	FsID     string
	ArenaID  string
	Bytes    int64
	Inodes   uint64
	Released bool
}

// pendingHolder is one operation that still holds references. A holder is
// released by its terminal record or by an explicit retained release; it
// never expires.
// holderKey identifies one pending holder: the record it stands for. A
// holder of a synthetic pin (a reservation, a notification, a write) has
// no kind.
type holderKey struct {
	Op   string
	Kind string
}

type pendingHolder struct {
	Kind   string
	Op     string
	Seq    uint64
	Refs   recordRefs
	Reason string
}

// planState is the folded state of one plan: its parts and their digest.
type planState struct {
	PlanID string
	Parts  uint64
	Rows   uint64
	Digest string
}

// conflictState is the folded state of one head conflict.
//
// The copy, the original version and the observed head are the facts a
// decision has to restate; the decision is the latest one recorded.
type conflictState struct {
	ID         string
	Obligation ObligationID
	Decision   string
	Target     NodeID
	Copy       CopyState
	Original   VersionRef
	Observed   NodeID
}

// intentState is the folded state of one write intent.
type intentState struct {
	Op       string
	Ordinal  uint64
	Path     string
	Action   string
	Verified bool
}

// stageState is the folded stage of a switch, a directory change or a
// redirect.
type stageState struct {
	Stage  string
	Frozen bool
}

// programState is the folded state of one resident program.
type programState struct {
	InstanceID           string
	EngineeringProjectID string
	PairedTree           string
	PairedNode           NodeID
	Obligation           ObligationID
	Copy                 CopyState
	State                string
	High                 uint64
	SavedThrough         uint64
	Outstanding          map[uint64]bool
	Abandoned            map[uint64]bool
	ResidentLoaded       bool
}

func newExtIndex() *extIndex {
	return &extIndex{
		kinds:        make(map[string]int),
		records:      make(map[string]recordInfo),
		ops:          make(map[string]bool),
		holderKeys:   make(map[string]bool),
		obligations:  make(map[string]*obligationState),
		copies:       make(map[string]*copyState),
		threads:      make(map[string]Expectation),
		reservations: make(map[string]*reservationState),
		holders:      make(map[holderKey]*pendingHolder),
		pins:         make(map[NodeID]map[holderKey]bool),
		roots:        make(map[string]map[holderKey]bool),
		resPins:      make(map[string]map[holderKey]bool),
		plans:        make(map[string]*planState),
		conflicts:    make(map[string]*conflictState),
		intents:      make(map[string]*intentState),
		redirects:    make(map[string]*stageState),
		switches:     make(map[string]*stageState),
		requestIDs:   make(map[string]bool),
		dirs:         make(map[string]*stageState),
		cancelled:    make(map[string]bool),
		programs:     make(map[string]*programState),
		credentials:  make(map[string]string),
		consumed:     make(map[string]string),
		retired:      make(map[string]string),
		nextCopyCode: 0,
		nextRunNo:    0,
	}
}

// recordKey identifies a folded record by its operation and step.

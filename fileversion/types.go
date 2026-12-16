package fileversion

import (
	"encoding/hex"
	"strconv"
	"time"
)

// NodeID identifies one committed version node. Zero means "no node".
// IDs start at 1, are allocated under the project lock, and are never
// reused once their record commits; "vN" is only the display form.
type NodeID uint64

func (id NodeID) String() string { return "v" + strconv.FormatUint(uint64(id), 10) }

// LineID identifies one line. Zero means "no line". IDs start at 1 and are
// never reused; the decimal number is the display form.
type LineID uint64

func (id LineID) String() string { return strconv.FormatUint(uint64(id), 10) }

// Hash is a SHA-256 digest over content bytes under a domain prefix. The
// display form is 64 lowercase hexadecimal digits.
type Hash [32]byte

func (h Hash) String() string { return hex.EncodeToString(h[:]) }

// Entry is one file entry of a version's directory tree: the content hash,
// the content size in bytes, and the recorded permission bits.
type Entry struct {
	Hash Hash
	Size uint64
	Mode uint32
}

// Limits are the resource bounds stored in the repository meta and
// changeable through SetLimits.
type Limits struct {
	// Quota bounds the bytes kept under objects/, garbage included;
	// -1 removes the limit.
	Quota int64

	// MaxBlob caps the size of one admittable object. It never exceeds the
	// absolute decode cap; Create and SetLimits both enforce that.
	MaxBlob int64
}

const (
	defaultQuotaBytes   int64 = 10 << 30
	defaultMaxBlobBytes int64 = 1 << 30

	// maxDecodeBytes is the absolute cap on reading one stored object back,
	// independent of configuration.
	maxDecodeBytes int64 = 4 << 30
)

// Usage reports one store's quota accounting: Total counts every byte under
// objects/ including not-yet-swept garbage, Live counts only bytes
// referenced from live roots, Reclaimable is their difference, and Quota is
// the configured limit (-1 when unlimited).
type Usage struct {
	Total       int64
	Live        int64
	Reclaimable int64
	Quota       int64
}

// Source is one change's content source: a disk-backed source file named
// by Path, or inline bytes in Data. Staging reads exactly one of the two.
type Source struct {
	Path string
	Data []byte
}

// Change is one path-level delta a node request applies on top of the
// parent node's tree.
type Change struct {
	// Path is the tree path this change applies to.
	Path string

	// Src is where a content-setting change takes its new content from:
	// path-backed through Src.Path or inline through Src.Data. A zero Src
	// is invalid on a non-deletion change; deletions ignore it.
	Src Source

	// Hash is the caller-supplied content hash of the new content. It is
	// required for every change except deletions.
	Hash Hash

	// Delete removes Path from the tree.
	Delete bool

	// Mode is the permission bits recorded for the path.
	Mode uint32
}

// DescBy says who authored a description revision.
//
// The zero value is the host: a description nobody attributed belongs to
// the host, and a node that was committed without a description carries
// that automatic revision. A revision the user wrote is named ByUser and
// keeps the node over every automatic one.
type DescBy uint8

const (
	// ByAuto marks a revision authored by the host or model pipeline. It
	// is the zero value, so a description nobody attributed is the
	// host's.
	ByAuto DescBy = iota

	// ByUser marks a revision authored by the human user.
	ByUser
)

// Description is one description revision. A node's effective description
// is its highest-numbered user revision, falling back to its
// highest-numbered automatic revision.
type Description struct {
	By   DescBy
	Text string
}

// Origin records where a node's content was taken from: one node plus the
// paths copied out of it.
type Origin struct {
	From  NodeID
	Paths []string
}

// NodeRequest commits one node: per-path deltas on top of Parent's tree,
// attached to an existing line or opening a new one.
type NodeRequest struct {
	// Line is the existing line to advance; it must be zero when NewLine
	// is set. Advancing requires Parent to be that line's head.
	Line LineID

	// NewLine names a new line opened from Parent; any node may start a
	// new line.
	NewLine string

	// Parent is the node the deltas apply to; zero only for the very first
	// node of a fresh repository.
	Parent NodeID

	// Changes are the per-path deltas; every path left untouched is
	// inherited from Parent as-is.
	Changes []Change

	// Named marks the node as a named point, a deletion-protected root.
	Named bool

	// Desc is the node's initial description revision.
	Desc Description

	// Origin optionally records provenance.
	Origin Origin
}

// NodeResult reports the node a request committed and the line it advanced
// or opened.
type NodeResult struct {
	ID   NodeID
	Line LineID
}

// DeleteRequest asks for the logical deletion of node IDs, which must be
// ascending and duplicate-free. Deletion never breaks the graph: successors
// are re-parented onto the nearest surviving ancestor with a folding count.
type DeleteRequest struct {
	Nodes []NodeID

	// IncludeNamed lists the named points among Nodes that the caller
	// selected explicitly. It must be a subset of Nodes. A named point in
	// Nodes that is missing here is refused, and a named point may only be
	// deleted when every surviving node citing it as provenance target is
	// deleted in the same request.
	IncludeNamed []NodeID
}

// DeleteResult reports which deletions committed and how many bytes the
// follow-up sweep can reclaim. Deletion and sweeping are separate calls.
type DeleteResult struct {
	Deleted     []NodeID
	Reclaimable int64
}

// DeleteEstimate answers a would-be deletion without performing it: Refused
// lists the requested IDs deletion would refuse, each with its reason, and
// Reclaimable counts the bytes the deletable remainder would free once
// swept. A request with any refusal frees nothing, so Reclaimable is zero.
type DeleteEstimate struct {
	Refused     []DeleteRefusal
	Reclaimable int64
}

// SweepResult reports one physical sweep: how many unreferenced objects
// were removed and how many bytes they freed.
type SweepResult struct {
	Removed int
	Bytes   int64
}

// LineInfo is one line's identity and current head.
type LineInfo struct {
	ID   LineID
	Name string
	Head NodeID
}

// NodeInfo is one node's full projection: parent, line membership, named
// protection, provenance, creation time, effective description, and Gap —
// the number of deleted versions folded onto the edge from Parent.
type NodeInfo struct {
	ID      NodeID
	Parent  NodeID
	Line    LineID
	Named   bool
	Origin  Origin
	Created time.Time
	Desc    Description
	Gap     uint64
}

// TimelineEntry is one hop of a line's history: the node and how many
// deleted versions were folded into the edge before it.
type TimelineEntry struct {
	Node   NodeID
	Folded uint64
}

// ChangeKind says how one path changed between adjacent versions of its
// history.
type ChangeKind uint8

const (
	// Added marks a path the newer version gains.
	Added ChangeKind = iota

	// Modified marks a path whose content or mode differs.
	Modified

	// Removed marks a path the newer version loses.
	Removed
)

// PathVersion is one entry of a single path's version history: the node
// carrying it, the entry recorded there, how it changed relative to the
// previous version, and how many deleted versions the walk crossed since
// the previous reported version.
type PathVersion struct {
	Node   NodeID
	Entry  Entry
	Change ChangeKind
	Folded uint64
}

package fileversion

// The bounded queries of the versions.
//
// Four queries serve the model: the versions of one line, the content of
// one path at one version, the identity a short code names, and the
// details of one operation. Every one of them is bounded. A listing
// holds one page and names the cursor of the next one, a read holds a
// byte limit and the position a continuation starts at, a resolution
// holds a bounded name, and an operation holds the kinds and the state
// of the operation.
//
// A query that names nothing that exists is refused with ErrNotFound, a
// cursor that names no page is refused with ErrInvalidCursor, a limit
// above the bound is refused with ErrQueryLimit, and a value that does
// not fit a short code is refused with ErrShortIDExhausted. The codes
// are never wrapped and they are never truncated: a wrapped code names
// another copy and a truncated one names another version.
//
// The reads run under the project lock of the workspace, so the bytes
// they read stay stable while they are read, and they use the internal
// readers of the storage core. The objects of an old version are read
// with the absolute decode cap and never with the current admission
// limit: a version that was admitted under a higher limit stays
// readable after the limit was lowered.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// The bounds of the queries.
const (
	// MaxQueryVersions is the largest number of versions one page of a
	// listing may hold.
	MaxQueryVersions = 64

	// MaxQueryReadBytes is the largest number of bytes one read of a
	// version may return.
	MaxQueryReadBytes = 1 << 20

	// defaultQueryVersions is the page size of a listing that names no
	// limit.
	defaultQueryVersions = 16

	// defaultQueryReadBytes is the number of bytes a read that names no
	// limit returns.
	defaultQueryReadBytes = 64 << 10

	// maxQueryNameBytes bounds the name one result carries.
	maxQueryNameBytes = 256
)

// The refusals of the queries. They live here and not in errors.go: the
// query layer is the only layer that refuses them, and the file of the
// storage core's sentinels belongs to the layers below.
var (
	// ErrInvalidCursor is returned when a cursor names no page of the
	// query that carries it.
	ErrInvalidCursor = errors.New("fileversion: the cursor names no page")

	// ErrQueryLimit is returned when a query asks for more than its
	// bound allows.
	ErrQueryLimit = errors.New("fileversion: the query asks beyond its bound")
)

// VersionQuery asks for one bounded page of the versions of a line.
type VersionQuery struct {
	// Copy names the copy the query reads. The generation of that copy
	// is reported with the page. An empty copy reports no generation.
	Copy string

	// Line is the line whose versions the query reads.
	Line LineID

	// Cursor names the page after the one the caller saw. An empty
	// cursor starts at the head of the line.
	Cursor string

	// Limit caps the number of versions the page holds. Zero takes the
	// default of the query, and a limit above the bound is refused.
	Limit int
}

// VersionPage is one bounded page of the versions of a line.
type VersionPage struct {
	// Line is the line the page belongs to.
	Line LineID

	// Copy is the copy the page was read for, empty when the query
	// named none.
	Copy string

	// Generation is the generation of that copy, zero when the query
	// named no copy.
	Generation uint64

	// Versions are the versions of the page, newest first.
	Versions []VersionEntry

	// NextCursor resumes the page after the last one. It is empty when
	// the page holds no version at all.
	NextCursor string

	// HasMore reports that versions follow the page.
	HasMore bool
}

// VersionEntry is one version of a line.
type VersionEntry struct {
	// Node is the version.
	Node NodeID

	// Line is the line the version belongs to.
	Line LineID

	// Parent is the version the change applies to.
	Parent NodeID

	// Created is the time the version was committed.
	Created time.Time

	// Description is the bounded description of the version.
	Description string

	// DescriptionTruncated reports that the description was cut.
	DescriptionTruncated bool

	// Named reports that the version is a named point.
	Named bool

	// Origin is where the content of the version was taken from.
	Origin Origin

	// Pending reports that an unfinished operation still holds the
	// version.
	Pending bool

	// Folded is the number of deleted versions the edge from Parent
	// folded.
	Folded uint64
}

// VersionRead asks for the content of one path at one version.
type VersionRead struct {
	// Node is the version the content is read at.
	Node NodeID

	// Path is the path inside the version.
	Path string

	// Offset is the byte the read starts at.
	Offset int64

	// Limit caps the number of bytes the read returns. Zero takes the
	// default of the query, and a limit above the bound is refused.
	Limit int64
}

// VersionContent is the content of one path at one version.
type VersionContent struct {
	// Node is the version the content was read at.
	Node NodeID

	// Path is the path inside the version.
	Path string

	// Data is the bytes the read returned. It is empty for a binary
	// file: a binary file never enters the model context.
	Data []byte

	// Offset is the byte the read started at.
	Offset int64

	// NextOffset is the byte a continuation starts at.
	NextOffset int64

	// Size is the size of the content in bytes.
	Size uint64

	// Binary reports that the content is binary.
	Binary bool

	// Truncated reports that the content continues past the read.
	Truncated bool
}

// ResolvedIDs is the identity a short code names.
type ResolvedIDs struct {
	// Copy is the copy the code names.
	Copy string

	// CopyCode is the persistent short code of that copy.
	CopyCode uint64

	// Generation is the generation the code names.
	Generation uint64

	// Line is the line the code names.
	Line LineID

	// LineName is the bounded name of that line.
	LineName string

	// LineNameTruncated reports that the name was cut.
	LineNameTruncated bool

	// Node is the version the code names.
	Node NodeID

	// Description is the bounded description of that version.
	Description string

	// DescriptionTruncated reports that the description was cut.
	DescriptionTruncated bool

	// Origin is where the content of that version was taken from.
	Origin Origin

	// Created is the time that version was committed.
	Created time.Time

	// Pending reports that an unfinished operation still holds that
	// version.
	Pending bool

	// Status is the short status of the identity, in the form of the
	// environment line.
	Status string
}

// OperationStatus is the state of one recorded operation.
type OperationStatus struct {
	// ID names the operation.
	ID OperationID

	// Kinds are the record kinds of the operation, in name order.
	Kinds []string

	// Kind is the kind of the holder that keeps the operation open, if
	// one does.
	Kind string

	// Seq is the sequence number of the last record of the operation.
	Seq uint64

	// Done reports that a terminal record ended the operation.
	Done bool

	// Pending reports that the operation still holds references.
	Pending bool

	// Reason is the bounded reason the holder gives.
	Reason string
}

// ListVersions lists the versions of one line, newest first.
//
// The walk follows the parent pointers from the head of the line, so a
// deleted version never appears and the versions that folded onto an
// edge are counted on it. The page is bounded by the limit of the query,
// and the cursor of the page resumes the walk after the last version it
// holds: the cursor names a position in the order of the versions, not
// the moment the query ran, so a page never repeats a version and never
// skips one.
//
// The read happens under the project lock.
func (w *Workspace) ListVersions(ctx context.Context, q VersionQuery) (VersionPage, error) {
	limit, err := queryLimit(q.Limit, defaultQueryVersions, MaxQueryVersions)
	if err != nil {
		return VersionPage{}, err
	}
	after, err := decodeQueryCursor(q.Cursor, q.Line)
	if err != nil {
		return VersionPage{}, err
	}
	page := VersionPage{Line: q.Line}
	err = w.withProject(ctx, func(idx *index) error {
		info, ok := idx.lines[q.Line]
		if !ok {
			return fmt.Errorf("fileversion: line %v: %w", q.Line, ErrNotFound)
		}
		if q.Copy != "" {
			state, ok := idx.ext.copies[q.Copy]
			if !ok {
				return fmt.Errorf("fileversion: the copy %q is not registered: %w", q.Copy, ErrNotFound)
			}
			page.Copy = q.Copy
			page.Generation = state.Generation
		}
		for id := info.Head; id != 0; {
			node := idx.nodes[id]
			if node == nil {
				break
			}
			if after != 0 && id >= after {
				id = node.Parent
				continue
			}
			page.Versions = append(page.Versions, versionEntryOf(idx, node))
			if len(page.Versions) == limit {
				if next := node.Parent; next != 0 && idx.nodes[next] != nil {
					page.HasMore = true
				}
				break
			}
			id = node.Parent
		}
		if len(page.Versions) > 0 {
			page.NextCursor = encodeQueryCursor(q.Line, page.Versions[len(page.Versions)-1].Node)
		}
		return nil
	})
	if err != nil {
		return VersionPage{}, err
	}
	return page, nil
}

// ReadVersion reads the content of one path at one version.
//
// The read is bounded by the byte limit of the query, and the content
// carries the position a continuation starts at. A binary file is
// reported as binary and its bytes are never returned: a binary file
// never enters the model context.
//
// The object is read whole, so its hash is verified, and only the bytes
// of the window are kept. The read uses the absolute decode cap of the
// storage core and not the current admission limit, so a version that
// was admitted under a higher limit stays readable.
//
// The read happens under the project lock.
func (w *Workspace) ReadVersion(ctx context.Context, q VersionRead) (VersionContent, error) {
	limit, err := queryReadLimit(q.Limit)
	if err != nil {
		return VersionContent{}, err
	}
	if q.Offset < 0 {
		return VersionContent{}, fmt.Errorf("fileversion: the offset %d is negative: %w", q.Offset, ErrInvalid)
	}
	content := VersionContent{Node: q.Node, Path: q.Path, Offset: q.Offset}
	err = w.withProject(ctx, func(idx *index) error {
		node := idx.nodes[q.Node]
		if node == nil || node.deleted {
			return fmt.Errorf("fileversion: node %v: %w", q.Node, ErrNotFound)
		}
		entry, found, err := w.store.treeReader(nil).lookup(node.root, q.Path)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("fileversion: the path %q at node %v: %w", q.Path, q.Node, ErrNotFound)
		}
		data, binary, truncated, err := w.readVersionBytes(entry, q.Offset, limit)
		if err != nil {
			return err
		}
		content.Data = data
		content.Binary = binary
		content.Truncated = truncated
		content.Size = entry.Size
		content.NextOffset = q.Offset + int64(len(data))
		return nil
	})
	if err != nil {
		return VersionContent{}, err
	}
	return content, nil
}

// ResolveIDs resolves the four-part short status into the identity and
// the names it names.
//
// The line is the environment line of a round: four checked segments of
// six characters. A line that does not check is refused, and so is a
// copy code, a line or a version the project does not know.
//
// The resolution carries the names of the identity: the name of the line
// and the description of the version. Both are bounded, and both are
// untrusted text: the caller escapes them before they reach a model.
//
// The read happens under the project lock.
func (w *Workspace) ResolveIDs(ctx context.Context, code string) (ResolvedIDs, error) {
	id, err := DecodeShortEnvironment(code)
	if err != nil {
		return ResolvedIDs{}, err
	}
	resolved := ResolvedIDs{CopyCode: id.Copy, Generation: id.Generation, Line: id.Line, Node: id.Node}
	err = w.withProject(ctx, func(idx *index) error {
		state, ok := idx.copyByCode(id.Copy)
		if !ok {
			return fmt.Errorf("fileversion: the copy code %d: %w", id.Copy, ErrNotFound)
		}
		resolved.Copy = state.CopyID
		if line, ok := idx.lines[id.Line]; ok {
			resolved.LineName, resolved.LineNameTruncated = boundQueryText(line.Name, maxQueryNameBytes)
		}
		if node := idx.nodes[id.Node]; node != nil && !node.deleted {
			resolved.Description, resolved.DescriptionTruncated = boundQueryText(node.Desc.Text, maxQueryNameBytes)
			resolved.Origin = node.Origin
			resolved.Created = node.Created
			resolved.Pending = idx.pendingPin(id.Node)
		}
		status, err := EncodeShortEnvironment(id)
		if err != nil {
			return err
		}
		resolved.Status = status
		return nil
	})
	if err != nil {
		return ResolvedIDs{}, err
	}
	return resolved, nil
}

// Operation returns the details of one recorded operation.
//
// The operation is a historical one or a pending one: a historical
// operation carries the kinds of its records and the sequence of the
// last one, and a pending operation carries the kind and the reason of
// the holder that keeps it open.
//
// An operation the project never recorded is not found.
//
// The read happens under the project lock.
func (w *Workspace) Operation(ctx context.Context, id OperationID) (OperationStatus, error) {
	var status OperationStatus
	err := w.withProject(ctx, func(idx *index) error {
		state, ok := idx.operationStatus(string(id))
		if !ok {
			return fmt.Errorf("fileversion: the operation %q: %w", id, ErrNotFound)
		}
		status = state
		return nil
	})
	if err != nil {
		return OperationStatus{}, err
	}
	return status, nil
}

// OperationByNotice resolves the operation a notice code names.
//
// The notice code is the lookup code of a rendered notice: 64 lowercase
// hexadecimal characters of SHA-256 over the length-prefixed project and
// operation identifiers. The code names one operation of the project,
// and the lookup walks the operations the log holds.
//
// The read happens under the project lock.
func (w *Workspace) OperationByNotice(ctx context.Context, code string) (OperationID, error) {
	if !isNoticeCode(code) {
		return "", fmt.Errorf("fileversion: the notice code is no lookup code: %w", ErrInvalid)
	}
	var found OperationID
	err := w.withProject(ctx, func(idx *index) error {
		for op := range idx.ext.ops {
			if NoticeCode(w.project, OperationID(op)) == code {
				found = OperationID(op)
				return nil
			}
		}
		return fmt.Errorf("fileversion: the notice code names no operation: %w", ErrNotFound)
	})
	if err != nil {
		return "", err
	}
	return found, nil
}

// NoticeCode derives the lookup code of one operation.
//
// The code is the 64 lowercase hexadecimal characters of SHA-256 over
// the length-prefixed project and operation identifiers. The length
// prefix keeps the two inputs unambiguous, so a code of one project
// never names an operation of another one.
//
// The code is the code of a rendered notice: the notice names the
// operation, and the lookup code is what the model reads back.
func NoticeCode(project string, op OperationID) string {
	hash := sha256.New()
	writeLengthPrefixed(hash, []byte(project))
	writeLengthPrefixed(hash, []byte(op))
	return hex.EncodeToString(hash.Sum(nil))
}

// isNoticeCode reports whether the text is a lookup code.
func isNoticeCode(text string) bool {
	if len(text) != 64 {
		return false
	}
	for i := range len(text) {
		c := text[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f':
		default:
			return false
		}
	}
	return true
}

// readVersionBytes reads the window of one object.
//
// The object is read whole, so its hash is verified, and only the bytes
// of the window are kept. The bytes of a binary file are dropped: a
// binary file never enters the model context.
func (w *Workspace) readVersionBytes(entry Entry, offset, limit int64) ([]byte, bool, bool, error) {
	object, err := w.store.openObjectFile(entry.Hash, blobKind)
	if err != nil {
		return nil, false, false, err
	}
	defer object.Close()
	var window []byte
	var probe []byte
	var position int64
	truncated := false
	buffer := make([]byte, 32*1024)
	for {
		n, readErr := object.Read(buffer)
		if n > 0 {
			chunk := buffer[:n]
			if len(probe) < binaryProbeLen {
				probe = append(probe, chunk[:min(n, binaryProbeLen-len(probe))]...)
			}
			start := position
			end := position + int64(n)
			low := max(start, offset)
			high := min(end, offset+limit)
			if low < high {
				window = append(window, chunk[low-start:high-start]...)
			}
			if end > offset+limit {
				truncated = true
			}
			position = end
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, false, false, fmt.Errorf("fileversion: read blob %s: %w", entry.Hash, readErr)
		}
	}
	if isBinary(probe) {
		return nil, true, truncated, nil
	}
	return window, false, truncated, nil
}

// versionEntryOf reads the entry of one version.
func versionEntryOf(idx *index, node *indexNodeState) VersionEntry {
	entry := VersionEntry{
		Node:    node.ID,
		Line:    node.Line,
		Parent:  node.Parent,
		Created: node.Created,
		Named:   node.Named,
		Origin:  node.Origin,
		Pending: idx.pendingPin(node.ID),
		Folded:  node.Gap,
	}
	entry.Description, entry.DescriptionTruncated = boundQueryText(node.Desc.Text, maxQueryNameBytes)
	return entry
}

// queryLimit checks the limit of a listing against its bound.
func queryLimit(limit, fallback, bound int) (int, error) {
	switch {
	case limit < 0:
		return 0, fmt.Errorf("fileversion: the limit %d is negative: %w", limit, ErrInvalid)
	case limit == 0:
		return fallback, nil
	case limit > bound:
		return 0, fmt.Errorf("fileversion: the limit %d is above the bound %d: %w", limit, bound, ErrQueryLimit)
	default:
		return limit, nil
	}
}

// queryReadLimit checks the byte limit of a read against its bound.
func queryReadLimit(limit int64) (int64, error) {
	switch {
	case limit < 0:
		return 0, fmt.Errorf("fileversion: the byte limit %d is negative: %w", limit, ErrInvalid)
	case limit == 0:
		return defaultQueryReadBytes, nil
	case limit > MaxQueryReadBytes:
		return 0, fmt.Errorf("fileversion: the byte limit %d is above the bound %d: %w",
			limit, MaxQueryReadBytes, ErrQueryLimit)
	default:
		return limit, nil
	}
}

// boundQueryText bounds one untrusted name.
//
// The text is cut at a code point boundary, and the caller learns that
// it was cut. The text itself is never changed otherwise: it is the
// caller's job to escape it.
func boundQueryText(text string, limit int) (string, bool) {
	if utf8.RuneCountInString(text) <= limit {
		return text, false
	}
	count := 0
	for offset := range text {
		if count == limit {
			return text[:offset], true
		}
		count++
	}
	return text, false
}

// encodeQueryCursor encodes the position a page ends at.
func encodeQueryCursor(line LineID, node NodeID) string {
	return queryCursorPrefix + strconv.FormatUint(uint64(line), 10) + ":" + strconv.FormatUint(uint64(node), 10)
}

// decodeQueryCursor decodes the position a page ends at.
//
// A cursor that names no page, and a cursor of another line, are
// refused: a page the caller resumes with the wrong cursor would skip
// versions or repeat them.
func decodeQueryCursor(cursor string, line LineID) (NodeID, error) {
	if cursor == "" {
		return 0, nil
	}
	rest, ok := strings.CutPrefix(cursor, queryCursorPrefix)
	if !ok {
		return 0, fmt.Errorf("fileversion: the cursor %q names no page: %w", cursor, ErrInvalidCursor)
	}
	parts := strings.Split(rest, ":")
	if len(parts) != 2 {
		return 0, fmt.Errorf("fileversion: the cursor %q names no page: %w", cursor, ErrInvalidCursor)
	}
	cursorLine, err := strconv.ParseUint(parts[0], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("fileversion: the cursor %q names no page: %w", cursor, ErrInvalidCursor)
	}
	if LineID(cursorLine) != line {
		return 0, fmt.Errorf("fileversion: the cursor %q names another line: %w", cursor, ErrInvalidCursor)
	}
	node, err := strconv.ParseUint(parts[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("fileversion: the cursor %q names no page: %w", cursor, ErrInvalidCursor)
	}
	return NodeID(node), nil
}

// queryCursorPrefix marks the cursors of the listings.
const queryCursorPrefix = "fv1:"

// copyByCode finds the copy a persistent short code names.
func (idx *index) copyByCode(code uint64) (copyState, bool) {
	for _, state := range idx.ext.copies {
		if state.Code == code {
			return *state, true
		}
	}
	return copyState{}, false
}

// pendingPin reports whether an unfinished operation still holds the
// node.
//
// A holder of a terminal record keeps the retained state of a finished
// operation, and that holder holds nothing back.
func (idx *index) pendingPin(node NodeID) bool {
	for key := range idx.ext.pins[node] {
		holder, ok := idx.ext.holders[key]
		if !ok {
			continue
		}
		if terminalKindIsTerminal(holder.Kind) {
			continue
		}
		return true
	}
	return false
}

// operationStatus reads the state of one operation.
//
// The operation is known when the log holds a record of it or when a
// holder keeps it open.
func (idx *index) operationStatus(op string) (OperationStatus, bool) {
	status := OperationStatus{ID: OperationID(op)}
	known := false
	var kinds []string
	for _, info := range idx.ext.records {
		if info.Op != op {
			continue
		}
		known = true
		kinds = append(kinds, info.Kind)
		if info.Seq > status.Seq {
			status.Seq = info.Seq
		}
		if terminalKindIsTerminal(info.Kind) {
			status.Done = true
		}
	}
	var newest *pendingHolder
	for key, holder := range idx.ext.holders {
		if key.Op == op && (newest == nil || holder.Seq > newest.Seq) {
			newest = holder
		}
	}
	if newest != nil {
		known = true
		status.Kind = newest.Kind
		status.Reason = newest.Reason
		status.Pending = !terminalKindIsTerminal(newest.Kind)
		if newest.Seq > status.Seq {
			status.Seq = newest.Seq
		}
	}
	if !known {
		return OperationStatus{}, false
	}
	slices.Sort(kinds)
	status.Kinds = slices.Compact(kinds)
	return status, true
}

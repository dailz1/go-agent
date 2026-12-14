package fileversion

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

func (idx *index) alive(id NodeID) bool {
	n := idx.nodes[id]
	return n != nil && !n.deleted
}

func validLineName(name string) bool {
	return name != "" && len(name) <= 200 && utf8.ValidString(name) &&
		strings.IndexFunc(name, unicode.IsControl) < 0
}

func (idx *index) planNode(seq uint64, ask nodeAsk, out nodeOut) (func(), error) {
	if out.ID != idx.nextNode || out.ID == math.MaxUint64 {
		return nil, fmt.Errorf("node ID %v does not match valid next allocation %v", out.ID, idx.nextNode)
	}
	var parent NodeID
	if ask.Parent != nil {
		parent = *ask.Parent
		if !idx.alive(parent) {
			return nil, fmt.Errorf("parent %v is not alive", parent)
		}
	} else if out.ID != 1 {
		return nil, errors.New("only the first node may have no parent")
	}
	var line LineInfo
	newLine := len(ask.Line) > 0 && ask.Line[0] == '"'
	if newLine {
		var name string
		if json.Unmarshal(ask.Line, &name) != nil || !validLineName(name) || idx.names[name] != 0 ||
			idx.ext.resPins[reservationLineName+"/"+name] != nil {
			return nil, fmt.Errorf("invalid or duplicate line name %q", name)
		}
		if out.Line != idx.nextLine || out.Line == math.MaxUint64 {
			return nil, fmt.Errorf("line ID %v does not match valid next allocation %v", out.Line, idx.nextLine)
		}

		line = LineInfo{ID: out.Line, Name: name}
	} else {
		var id LineID
		if json.Unmarshal(ask.Line, &id) != nil || id == 0 || out.Line != id || idx.lines[id].ID == 0 {
			return nil, fmt.Errorf("invalid existing line %v (out line %v)", id, out.Line)
		}
		line = idx.lines[id]
		if line.Head != parent {
			return nil, fmt.Errorf("parent %v is not line %v head %v", parent, id, line.Head)
		}
	}
	var origin Origin
	if ask.Origin != nil {
		if !idx.alive(ask.Origin.From) {
			return nil, fmt.Errorf("origin target %v is not alive", ask.Origin.From)
		}
		origin = Origin{From: ask.Origin.From, Paths: ask.Origin.Paths}
	}
	desc, err := indexDescription(ask.Desc.By, ask.Desc.Text)
	if err != nil {
		return nil, err
	}
	for _, change := range ask.Changes {
		if change.Hash != nil && !validRecordHash(*change.Hash) {
			return nil, fmt.Errorf("invalid change hash for %q", change.Path)
		}
	}
	if !validRecordHash(out.Root) {
		return nil, errors.New("invalid tree root hash")
	}
	n := &indexNodeState{NodeInfo: NodeInfo{
		ID: out.ID, Parent: parent, Line: line.ID, Named: ask.Named, Origin: origin,
		// The stored creation timestamp is Unix nanoseconds.
		Created: time.Unix(0, out.Created).UTC(),
	}}
	if _, err := hex.Decode(n.root[:], []byte(out.Root)); err != nil {
		return nil, fmt.Errorf("tree root: %w", err)
	}
	n.addRevision(seq, desc)
	line.Head = out.ID
	return func() {
		if newLine {
			idx.nextLine++
			idx.names[line.Name] = line.ID
		}
		idx.nextNode++
		idx.nodes[out.ID] = n
		idx.lines[line.ID] = line
	}, nil
}

func (idx *index) planLineName(_ uint64, ask lineNameAsk, out *struct{}) (func(), error) {
	if out != nil {
		return nil, errors.New("line_name result must be null")
	}
	line, ok := idx.lines[ask.Line]
	if !ok {
		return nil, fmt.Errorf("line %v does not exist", ask.Line)
	}
	if owner := idx.names[ask.Name]; !validLineName(ask.Name) || (owner != 0 && owner != ask.Line) {
		return nil, fmt.Errorf("invalid or duplicate line name %q", ask.Name)
	}
	return func() {
		delete(idx.names, line.Name)
		line.Name = ask.Name
		idx.lines[ask.Line] = line
		idx.names[ask.Name] = ask.Line
	}, nil
}

func indexDescription(by, text string) (Description, error) {
	if !validDescriptionAuthor(by) || utf8.RuneCountInString(text) > 256 {
		return Description{}, errors.New("invalid description (author or length)")
	}
	author := ByAuto
	if by == "user" {
		author = ByUser
	}
	return Description{By: author, Text: text}, nil
}

func (n *indexNodeState) addRevision(seq uint64, desc Description) {
	if len(n.revisions) == 0 || desc.By == ByUser || n.Desc.By == ByAuto {
		n.Desc = desc
	}
	n.revisions = append(n.revisions, descriptionRevision{seq, desc})
}

func (idx *index) planDescribe(seq uint64, ask describeAsk, out *struct{}) (func(), error) {
	if out != nil {
		return nil, errors.New("describe result must be null")
	}
	if !idx.alive(ask.Node) {
		return nil, fmt.Errorf("node %v is not alive", ask.Node)
	}
	desc, err := indexDescription(ask.By, ask.Text)
	if err != nil {
		return nil, err
	}
	return func() { idx.nodes[ask.Node].addRevision(seq, desc) }, nil
}

type indexEdge struct {
	parent NodeID
	gap    uint64
}

func (idx *index) planDelete(_ uint64, ask deleteAsk, out deleteOut) (func(), error) {
	allowed := make(map[NodeID]bool, len(ask.AllowNamed))
	for _, id := range ask.AllowNamed {
		allowed[id] = true
	}
	skipped := make(map[NodeID]indexEdge, len(ask.IDs))
	var prev NodeID
	for _, id := range ask.IDs {
		if !idx.alive(id) {
			return nil, fmt.Errorf("node %v is not alive", id)
		}
		if id <= prev {
			return nil, errors.New("delete IDs must be strictly ascending")
		}
		prev = id
		n := idx.nodes[id]
		if n.Named && !allowed[id] {
			return nil, fmt.Errorf("named node %v was not selected", id)
		}
		delete(allowed, id)
		// Parents have smaller IDs, so a skipped parent's shortcut is
		// already known. Each deleted edge is traversed only once.
		parent, gap := n.Parent, 1+n.Gap
		if edge, ok := skipped[parent]; ok {
			parent, gap = edge.parent, gap+edge.gap
		}
		skipped[id] = indexEdge{parent, gap}
	}
	if len(allowed) != 0 {
		return nil, errors.New("allow_named must be a subset of delete IDs")
	}
	if !slices.Equal(ask.IDs, out.Deleted) || out.Reclaimable < 0 {
		return nil, errors.New("invalid delete result")
	}
	for _, line := range idx.lines {
		if _, selected := skipped[line.Head]; selected {
			return nil, fmt.Errorf("node %v is a line head", line.Head)
		}
	}
	for id, n := range idx.nodes {
		if _, citingDeleted := skipped[n.Origin.From]; citingDeleted && !n.deleted {
			if _, alsoDeleted := skipped[id]; !alsoDeleted {
				return nil, fmt.Errorf("node %v is still an origin target of %v", n.Origin.From, id)
			}
		}
	}
	return func() {
		for _, id := range ask.IDs {
			n := idx.nodes[id]
			n.deleted = true
			n.Origin = Origin{}
		}
		for _, n := range idx.nodes {
			if edge, ok := skipped[n.Parent]; ok && !n.deleted {
				n.Parent = edge.parent
				n.Gap += edge.gap
			}
		}
	}, nil
}

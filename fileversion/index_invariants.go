package fileversion

import (
	"errors"
	"fmt"
)

func (idx *index) checkInvariants() error {
	if idx.nextNode != NodeID(len(idx.nodes))+1 || idx.nextLine != LineID(len(idx.lines))+1 {
		return errors.New("allocation high-water marks do not include every committed ID")
	}
	for id, line := range idx.lines {
		head := idx.nodes[line.Head]
		if id == 0 || id >= idx.nextLine || line.ID != id || head == nil || head.deleted || head.Line != id ||
			!validLineName(line.Name) || idx.names[line.Name] != id {
			return fmt.Errorf("invalid line or head: %v", line)
		}
	}
	if len(idx.names) != len(idx.lines) {
		return errors.New("line names do not match line table")
	}
	for id, n := range idx.nodes {
		if id == 0 || id >= idx.nextNode || n.ID != id || idx.lines[n.Line].ID == 0 {
			return fmt.Errorf("invalid node allocation or line: %v", id)
		}
		// Strictly decreasing parent IDs preclude cycles, and requiring
		// each parent to be live makes the live graph a forest.
		if !n.deleted && n.Parent != 0 && (n.Parent >= id || !idx.alive(n.Parent)) {
			return fmt.Errorf("invalid live parent %v of %v", n.Parent, id)
		}
		if from := n.Origin.From; from != 0 && (n.deleted || from >= id || !idx.alive(from)) {
			return fmt.Errorf("invalid origin %v of %v", from, id)
		}
		// Gap is unsigned; it also cannot exceed the number of IDs
		// strictly between the parent (possibly 0) and child.
		if n.Parent >= id || n.Gap >= uint64(id-n.Parent) {
			return fmt.Errorf("invalid gap on edge %v to %v", n.Parent, id)
		}
		if err := n.checkDescription(idx.seq); err != nil {
			return err
		}
	}
	if uint64(len(idx.receipts)) != idx.seq {
		return errors.New("receipt count does not match folded records")
	}
	seen := make([]bool, len(idx.receipts))
	for _, r := range idx.receipts {
		if r.seq == 0 || r.seq > idx.seq || seen[r.seq-1] || len(r.ask) == 0 || len(r.out) == 0 {
			return fmt.Errorf("invalid receipt at seq %d", r.seq)
		}
		seen[r.seq-1] = true
	}
	return nil
}

func (n *indexNodeState) checkDescription(lastSeq uint64) error {
	var seq uint64
	var user, auto *descriptionRevision
	for i := range n.revisions {
		r := &n.revisions[i]
		if r.seq <= seq || r.seq > lastSeq {
			return fmt.Errorf("invalid description revision seq %d for %v", r.seq, n.ID)
		}
		seq = r.seq
		switch r.desc.By {
		case ByUser:
			user = r
		case ByAuto:
			auto = r
		default:
			return fmt.Errorf("invalid description author for %v", n.ID)
		}
	}
	if user == nil {
		user = auto
	}
	if user == nil || user.desc != n.Desc {
		return fmt.Errorf("invalid effective description for %v", n.ID)
	}
	return nil
}

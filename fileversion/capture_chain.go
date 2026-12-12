package fileversion

import (
	"encoding/hex"
	"fmt"
	"time"
)

// The chain one applied record installs.
//
// The applied record is the final transaction of a capture: it creates the
// nodes the chain needs, advances the selected line, moves the binding
// and performs the transfers in one frame. The pre-image P, the tool image
// K and the visible image are either installed by this record or reused
// from an earlier one.
//
// The nodes are allocated in the order of the chain, so every parent is
// older than its child and the line points at the last node of the chain
// once the frame is durable.

// captureAuthor is the author of the descriptions the capture installs.
// The capture writes them, so they are automatic revisions.
const captureAuthor = "auto"

// captureDesc builds the description of a node the capture installs.
//
// An empty author means the capture wrote the description itself, so the
// revision is an automatic one.
func captureDesc(by, text string) (Description, error) {
	if by == "" {
		by = captureAuthor
	}
	return indexDescription(by, text)
}

// appliedNode is one node the applied record installs.
type appliedNode struct {
	// id is the node the record allocates.
	id NodeID

	// parent is the node it hangs on.
	parent NodeID

	// tree is the tree digest of its content.
	tree string

	// desc is the description revision it carries.
	desc Description

	// state is the projection of the node.
	state *indexNodeState
}

// appliedChain is the chain one applied record installs.
type appliedChain struct {
	// nodes are the new nodes, in the order of the chain.
	nodes []appliedNode

	// line is the line the chain is on.
	line LineID

	// head is the node the line points at after the record.
	head NodeID
}

// installs reports whether the chain creates the node.
func (c appliedChain) installs(node NodeID) bool {
	for _, n := range c.nodes {
		if n.id == node {
			return true
		}
	}
	return false
}

// appliedChainOf works out the chain one applied record installs.
//
// The pre-image comes from the preparation that pinned it, so the record
// does not have to name its tree twice. The shared line head is compared
// with the head the capture prepared from inside this frame: a head that
// moved is refused here and the caller keeps the capture pending.
func (idx *index) appliedChainOf(r record, ask *AppliedAsk, out *AppliedOut) (appliedChain, error) {
	chain := appliedChain{line: out.Line}
	if ask.PreImage == 0 {
		return chain, fmt.Errorf("the applied result names no pre-image")
	}
	prepared, ok := idx.preparedAskOf(ask.CaptureOp)
	if !ok {
		return chain, fmt.Errorf("the preparation %q is not in the log", ask.CaptureOp)
	}
	line, ok := idx.lines[out.Line]
	if !ok {
		return chain, fmt.Errorf("the line %v does not exist", out.Line)
	}
	if line.Head != ask.Head {
		return chain, fmt.Errorf("the line head is %v, not %v: an explicit branch or a rebind is required",
			line.Head, ask.Head)
	}
	allocated := out.NewNodes
	next := 0
	// The pre-image P: the head itself when the pre-image equals it, a
	// new node otherwise.
	preTree := prepared.PreImage.Tree
	preDesc, err := captureDesc(captureAuthor, prepared.PreImage.DescriptionText)
	if err != nil {
		return chain, err
	}
	if ask.PreImage == ask.Head {
		preTree = idx.nodes[ask.Head].root.String()
	} else {
		if next >= len(allocated) || allocated[next] != ask.PreImage {
			return chain, fmt.Errorf("the pre-image %v is not the next node the record allocates", ask.PreImage)
		}
		next++
	}
	// The tool node K: the pre-image when the verified image equals it, a
	// new node otherwise.
	toolDesc, err := captureDesc(ask.ToolImage.DescriptionBy, ask.ToolImage.DescriptionText)
	if err != nil {
		return chain, err
	}
	if ask.K == ask.PreImage {
		if ask.ToolImage.Tree != preTree {
			return chain, fmt.Errorf("the tool image reuses the pre-image but holds another tree")
		}
	} else {
		if next >= len(allocated) || allocated[next] != ask.K {
			return chain, fmt.Errorf("the tool node %v is not the next node the record allocates", ask.K)
		}
		next++
	}
	// The visible image: the tool node when the observation equals it, a
	// new node otherwise.
	visibleDesc, err := captureDesc(ask.VisibleImage.DescriptionBy, ask.VisibleImage.DescriptionText)
	if err != nil {
		return chain, err
	}
	if ask.VisibleImage.Kind == "existing" {
		if ask.VisibleImage.NodeID != ask.K {
			return chain, fmt.Errorf("the visible image %v is not the tool node", ask.VisibleImage.NodeID)
		}
		if ask.VisibleImage.Tree != ask.ToolImage.Tree {
			return chain, fmt.Errorf("the visible image reuses the tool node but holds another tree")
		}
	} else {
		if next >= len(allocated) || allocated[next] != ask.VisibleImage.NodeID {
			return chain, fmt.Errorf("the visible image %v is not the next node the record allocates",
				ask.VisibleImage.NodeID)
		}
		next++
	}
	if next != len(allocated) {
		return chain, fmt.Errorf("the record allocates %d nodes but the chain needs %d", len(allocated), next)
	}
	chain.nodes, err = appliedChainNodes(r, ask, chain.line, preTree, preDesc, toolDesc, visibleDesc)
	if err != nil {
		return chain, err
	}
	chain.head = ask.VisibleImage.NodeID
	return chain, nil
}

// appliedChainNodes builds the node states of the chain.
func appliedChainNodes(r record, ask *AppliedAsk, line LineID, preTree string,
	preDesc, toolDesc, visibleDesc Description) ([]appliedNode, error) {
	nodes := []appliedNode{}
	if ask.PreImage != ask.Head {
		nodes = append(nodes, appliedNode{
			id: ask.PreImage, parent: ask.Head, tree: preTree, desc: preDesc,
		})
	}
	if ask.K != ask.PreImage {
		nodes = append(nodes, appliedNode{
			id: ask.K, parent: ask.PreImage, tree: ask.ToolImage.Tree, desc: toolDesc,
		})
	}
	if ask.VisibleImage.Kind != "existing" {
		nodes = append(nodes, appliedNode{
			id: ask.VisibleImage.NodeID, parent: ask.K,
			tree: ask.VisibleImage.Tree, desc: visibleDesc,
		})
	}
	for i := range nodes {
		if !validRecordHash(nodes[i].tree) {
			return nil, fmt.Errorf("the tree root of node %v is not a hash", nodes[i].id)
		}
		state := &indexNodeState{NodeInfo: NodeInfo{
			ID: nodes[i].id, Parent: nodes[i].parent, Line: line,
			Created: time.Unix(0, timeNow().UnixNano()).UTC(),
		}}
		if _, err := hex.Decode(state.root[:], []byte(nodes[i].tree)); err != nil {
			return nil, fmt.Errorf("the tree root of node %v: %w", nodes[i].id, err)
		}
		state.addRevision(r.Seq, nodes[i].desc)
		nodes[i].state = state
	}
	return nodes, nil
}

// preparedAskOf returns the preparation of a capture operation.
func (idx *index) preparedAskOf(op OperationID) (*PreparedAsk, bool) {
	r, ok := idx.receipts[receiptKey{string(op), "prepared"}]
	if !ok {
		return nil, false
	}
	var ask PreparedAsk
	if err := decodeCanonicalShape(r.ask, &ask); err != nil {
		return nil, false
	}
	return &ask, true
}

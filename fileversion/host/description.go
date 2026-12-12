package host

// The description of a managed round.
//
// A round leaves a description behind on the node it installed: the node
// the round-end scan committed. The description names the input the user
// gave and the first sentence the model produced.
//
// The final sentence is never invented. A reply that was cut short, an
// interrupted run and a cancelled read-only resume contribute none, and
// the description falls back to the recorded status, the recorded input
// and the recorded difference of the round.
//
// The description is an automatic revision. The core keeps a user
// revision over an automatic one, so a description the user wrote
// survives the round.
//
// The tool facts of the description are the net change of the tools: the
// first verified old state and the last verified new state of every path
// they touched. The observed tree of the workspace is not the change of
// the tools, because it also carries the edits the user made by hand.

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
)

// descriptionLimit is the number of code points one part of a
// description takes. The core refuses a longer description.
const descriptionLimit = 256

// netChange is the net change of the tools of one round.
//
// The change runs from the first verified old state to the last verified
// new state: a path the tools wrote and wrote back keeps its old state
// and is no change of the round.
//
// The observed tree of the workspace is not the change of the tools: it
// also carries the edits the user made by hand, and the description of a
// round never claims them.
type netChange struct {
	mu sync.Mutex

	// states holds the state of every path the tools wrote.
	states map[string]netChangeState
}

// netChangeState is the state of one path across the round.
type netChangeState struct {
	// old is the state the path held before the first write of the round.
	old fileversion.FileState

	// current is the state the path holds after the last write.
	current fileversion.FileState
}

// record notes one verified write of the round.
//
// A refused write and a directory control step change no file, so they
// are no change of the round.
func (n *netChange) record(receipt fileversion.WriteReceipt) {
	if !receipt.Verified() || receipt.New == nil || receipt.IsControlStep() {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.states == nil {
		n.states = make(map[string]netChangeState)
	}
	state, known := n.states[receipt.Path]
	if !known {
		state.old = receipt.Old
	}
	state.current = *receipt.New
	n.states[receipt.Path] = state
}

// paths returns the paths the tools of the round changed, sorted.
//
// A path the tools wrote and wrote back is no change: its first old state
// and its last new state are the same.
func (n *netChange) paths() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	paths := make([]string, 0, len(n.states))
	for path, state := range n.states {
		if sameFileState(state.old, state.current) {
			continue
		}
		paths = append(paths, path)
	}
	slices.Sort(paths)
	return paths
}

// sameFileState reports whether two states of a path are the same.
func sameFileState(a, b fileversion.FileState) bool {
	if a.Type != b.Type || a.Size != b.Size || a.Mode != b.Mode {
		return false
	}
	if a.Blob == nil || b.Blob == nil {
		return a.Blob == nil && b.Blob == nil
	}
	return *a.Blob == *b.Blob
}

// DescriptionInput is the input of one description.
type DescriptionInput struct {
	// Input is the input of the round.
	Input string

	// Class is the exit class of the round.
	Class string

	// Reply is the final reply of the kernel, when it produced one.
	Reply *agent.DoneEvent

	// Status is the recorded status of the round.
	Status string

	// ToolFacts are the paths the tools of the round changed.
	ToolFacts []string

	// Observed are the paths the round found changed outside the agent.
	Observed []string
}

// Description is what one round leaves behind.
type Description struct {
	// Text is the description text of the round.
	Text string

	// FinalSentence is the first sentence of the final reply. It is
	// empty for a truncated reply, an interrupted run and a cancelled
	// read-only resume.
	FinalSentence string

	// InputPrefix is the bounded prefix of the input of the round.
	InputPrefix string

	// InputTruncated reports that the input did not fit the prefix.
	InputTruncated bool

	// ToolFacts are the paths the tools of the round changed.
	ToolFacts []string

	// Observed are the paths the round found changed outside the agent.
	Observed []string
}

// DescribeRound builds the description of one round.
//
// The input of the round takes its first 256 code points. The final
// reply contributes its first sentence, and only a successful and
// untruncated reply contributes one: the helper of the exit path owns
// that rule, and a truncated, an interrupted and a cancelled read-only
// resume invent no sentence.
//
// A round without a final sentence falls back to the recorded status, the
// recorded input and the recorded difference of the round: the
// description never claims more than the run recorded.
func DescribeRound(in DescriptionInput) Description {
	prefix := truncateCodePoints(in.Input, descriptionLimit)
	description := Description{
		InputPrefix:    prefix,
		InputTruncated: utf8.RuneCountInString(in.Input) > descriptionLimit,
		FinalSentence:  finalSentence(in.Reply, in.Class),
		ToolFacts:      slices.Clone(in.ToolFacts),
		Observed:       slices.Clone(in.Observed),
	}
	if description.FinalSentence != "" {
		description.Text = joinDescription(description.FinalSentence, prefix)
		return description
	}
	description.Text = joinDescription(in.Status, prefix, strings.Join(description.ToolFacts, ", "))
	return description
}

// truncateCodePoints takes the first code points of one text.
//
// The bound counts code points and not bytes, so a multi-byte character
// costs one.
func truncateCodePoints(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit])
}

// joinDescription joins the parts of a description and bounds the result.
//
// The description fits the code points the core accepts, so a
// description is never refused for its length.
func joinDescription(parts ...string) string {
	var text strings.Builder
	for _, part := range parts {
		if part == "" {
			continue
		}
		if text.Len() > 0 {
			text.WriteString("\n")
		}
		text.WriteString(part)
	}
	return truncateCodePoints(text.String(), descriptionLimit)
}

// describeRound leaves the description of the round behind.
//
// The description goes on the nodes the round created: the opening node,
// the nodes the captures installed and the node the round-end scan
// committed. A node the round inherited keeps the description it has.
func (r *Run) describeRound(ctx context.Context, class string) Description {
	r.mu.Lock()
	saved := r.savepoint.Saved
	roundEnd := r.savepoint.Node
	reply := r.reply
	nodes := append([]fileversion.NodeID(nil), r.roundNodes...)
	r.mu.Unlock()
	if !saved {
		return Description{}
	}
	start, err := r.barrier.wait(ctx)
	if err != nil {
		return Description{}
	}
	status, err := r.session.Status(ctx)
	if err != nil {
		r.setSaveError(err)
		return Description{}
	}
	description := DescribeRound(DescriptionInput{
		Input:     r.request.Input,
		Class:     class,
		Reply:     reply,
		Status:    fmt.Sprintf("copy=%s generation=%d line=%d", status.Copy, status.Generation, status.Line),
		ToolFacts: r.net.paths(),
		Observed:  start.Manual,
	})
	if description.Text == "" {
		return description
	}
	for _, node := range append(nodes, start.Node, roundEnd) {
		if err := r.describeNode(ctx, node, description.Text); err != nil {
			r.setSaveError(err)
		}
	}
	return description
}

// describeNode appends the automatic description of the round to one
// node.
//
// The description is an automatic revision: the core keeps a user
// revision over an automatic one, so a description the user wrote
// survives the round.
//
// A node the round did not create is left alone: the description of the
// round belongs to the nodes the round made, and the inherited nodes keep
// the description they have.
func (r *Run) describeNode(ctx context.Context, node fileversion.NodeID, text string) error {
	if node == 0 || text == "" {
		return nil
	}
	r.mu.Lock()
	inherited := node <= r.base.NodeID
	r.mu.Unlock()
	if inherited {
		return nil
	}
	operation := fileversion.OperationID(string(r.obligationOf()) + ":describe:" +
		strconv.FormatUint(uint64(node), 10))
	return r.session.withProject(func() error {
		return r.session.workspace.Describe(ctx, operation, node, fileversion.ByAuto, text)
	})
}

// rememberRoundNode records a node the round created.
//
// A node the round did not create is not remembered: the description of
// the round goes on the nodes the round made.
func (r *Run) rememberRoundNode(node fileversion.NodeID) {
	if node == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if node <= r.base.NodeID {
		return
	}
	r.roundNodes = append(r.roundNodes, node)
}

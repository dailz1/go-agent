package main

// The approval flow of the owner.
//
// The kernel asks the owner through one callback for every call that
// needs an approval, and the host hands the owner the preview of the call
// first: the approved paths, the edit list the round-start scan captured,
// the unattributed paths, the copy, the generation, the source version and
// the plan digest, every path escaped. The example renders the exact plan
// of the call: for every path the old state comes from the trusted read
// of the run (the same read the approved rows were built from, never a
// stat of the live tree), and the new state from what the call would
// write — the content of an edit, or the size of the path in the target
// version of a switch. The captured manual edits are shown before the
// question, and one line of the console decides: "y" approves and
// anything else refuses. A call the owner does not approve writes
// nothing: the write service refuses a write that carries no grant.
//
// The write-back of a staged run is the host's own channel: the kernel is
// never asked a second time. The plan names every path the staged run
// changed and the scope it ran under, and the owner decides it the same
// way.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/fileversion/host"
	"github.com/dailz1/go-agent/tool"
)

// console is the terminal of the owner: the lines the owner types and
// the text the example prints.
type console struct {
	// in reads the lines of the owner.
	in *bufio.Reader

	// out receives the text of the example and the questions.
	out io.Writer
}

// newConsole returns a console over the input and the output.
func newConsole(in io.Reader, out io.Writer) *console {
	return &console{in: bufio.NewReader(in), out: out}
}

// printf prints one text of the example.
func (c *console) printf(format string, args ...any) {
	fmt.Fprintf(c.out, format, args...)
}

// readLine reads one line of the owner without its end of line.
//
// An input that ended answers the end of the file: the owner left.
func (c *console) readLine() (string, error) {
	line, err := c.in.ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// planSource is where the exact plan of a call is read from.
type planSource interface {
	// readPath is the trusted read of the run: the state of the path
	// the approved rows were built from.
	readPath(ctx context.Context, path string) (fileversion.UpdateRead, error)

	// manifest is the file list of a version of the repository.
	manifest(ctx context.Context, node fileversion.NodeID) ([]fileversion.ManifestEntry, error)
}

// approver is the approval flow of the owner over the console.
type approver struct {
	// console is the terminal of the owner.
	console *console

	// plan is where the exact plan of the call in flight is read from;
	// the loop binds the run before the round starts.
	plan planSource

	mu sync.Mutex

	// preview is the preview of the call in flight.
	preview *host.Preview

	// asked names the tools the owner was asked about, in order.
	asked []string

	// writebacks counts the write-back plans the owner was asked about.
	writebacks int
}

// newApprover returns the approval flow over the console.
func newApprover(c *console) *approver {
	return &approver{console: c}
}

// bind hands the approver the source the plan of the calls is read from.
func (a *approver) bind(plan planSource) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.plan = plan
}

// Preview receives the preview of one approval request before the owner
// confirms it.
func (a *approver) Preview(preview host.Preview) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.preview = &preview
}

// Approval decides one tool call that asks for an approval.
//
// The preview the host handed over is the plan of the call; the
// arguments of the call say what the new state of each path would be.
// The owner reads the plan and the captured manual edits, then answers.
func (a *approver) Approval(info tool.ToolInfo, args json.RawMessage) bool {
	a.mu.Lock()
	a.asked = append(a.asked, info.Name)
	preview, plan := a.preview, a.plan
	a.preview = nil
	a.mu.Unlock()
	if preview == nil {
		return false
	}
	a.console.printf("%s", approvalPlan(context.Background(), *preview, args, plan))
	if len(preview.Manual) > 0 {
		a.console.printf("captured manual edits before this call (they stay in the tree):\n")
		for _, path := range preview.Manual {
			a.console.printf("  %s\n", path)
		}
	}
	a.console.printf("approve %s? [y/N] ", info.Name)
	answer, err := a.console.readLine()
	if err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(answer), "y")
}

// Writeback decides one concrete net write-back plan of a staged run.
func (a *approver) Writeback(plan host.WritebackPlan) bool {
	a.mu.Lock()
	a.writebacks++
	a.mu.Unlock()
	a.console.printf("%s", plan.String())
	a.console.printf("approve the write-back? [y/N] ")
	answer, err := a.console.readLine()
	if err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(answer), "y")
}

// askedTools names the tools the owner was asked about, in order.
func (a *approver) askedTools() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.asked...)
}

// planCall is the parsed view of the arguments of a call that changes
// paths: the content an edit writes, and the target version a switch or
// a rollback moves a path to.
type planCall struct {
	// path is the path an edit writes or a rollback names, empty for a
	// switch of the whole tree.
	path string

	// content is the complete new content of the path of an edit.
	content string

	// node is the target version of a switch, in its display form.
	node string
}

// parsePlanCall reads the arguments of an edit or a switch call.
func parsePlanCall(args json.RawMessage) planCall {
	var call planCall
	if path, content, err := parseEditArgs(args); err == nil && path != "" {
		call.path, call.content = path, content
		return call
	}
	var raw struct {
		Node string `json:"node"`
		Path string `json:"path"`
	}
	_ = json.Unmarshal(args, &raw)
	call.node, call.path = raw.Node, raw.Path
	return call
}

// approvalPlan renders the exact plan of one call from its preview, its
// arguments and the trusted read of the run. Every path the text carries
// is escaped by the host already.
//
// A target of the preview is either a path (a known-target call) or a
// sealed row of a switch, which the host renders as the path, two
// spaces and the actions the row admits. The old state of every path is
// the trusted read of the run, and the new state is what the call would
// write: the content of the edit, the size in the target version of a
// switch, or the old state itself for an approved path the call leaves
// alone.
func approvalPlan(ctx context.Context, p host.Preview, args json.RawMessage, plan planSource) string {
	var out strings.Builder
	fmt.Fprintf(&out, "tool: %s  registration: %s\n", p.Tool, p.Registration)
	fmt.Fprintf(&out, "copy: %s  generation: %d\n", p.Copy, p.Generation)
	fmt.Fprintf(&out, "source: line %d node %d", uint64(p.Source.LineID), uint64(p.Source.NodeID))
	if p.Target != (fileversion.VersionRef{}) {
		fmt.Fprintf(&out, "  target: line %d node %d", uint64(p.Target.LineID), uint64(p.Target.NodeID))
	}
	out.WriteString("\n")
	fmt.Fprintf(&out, "plan digest: %s  expires: %s\n", p.Plan, p.Expires.UTC().Format("2006-01-02T15:04:05Z"))
	call := parsePlanCall(args)
	listed := map[string]bool{}
	for _, target := range p.Targets {
		path, actions := splitSealedRow(target)
		listed[path] = true
		fmt.Fprintf(&out, "  %s\n", renderRow(ctx, plan, call, path, actions))
	}
	if call.path != "" && !listed[call.path] {
		fmt.Fprintf(&out, "  %s\n", renderRow(ctx, plan, call, call.path, ""))
	}
	fmt.Fprintf(&out, "arguments (%d bytes): %s\n", p.ArgBytes, p.Args)
	return out.String()
}

// splitSealedRow splits a sealed row of a switch preview into its path
// and the actions the row admits. A plain path admits whatever the
// trusted read finds.
func splitSealedRow(target string) (string, string) {
	if path, actions, found := strings.Cut(target, "  "); found {
		return path, actions
	}
	return target, ""
}

// renderRow is one path of the plan: its action, the size of its old
// state from the trusted read, and the size of its new state from the
// call.
func renderRow(ctx context.Context, plan planSource, call planCall, path, actions string) string {
	action, oldSize, newSize := actions, "?", "?"
	if plan != nil {
		read, err := plan.readPath(ctx, path)
		switch {
		case err != nil:
			if action == "" {
				action = "replace (unreadable: " + err.Error() + ")"
			}
		case read.Absent:
			oldSize = "0"
			if action == "" {
				action = "create"
			}
		default:
			oldSize = strconv.FormatUint(read.Credential.State.Size, 10)
			if action == "" {
				action = "replace"
				if read.Credential.State.Type == "directory" {
					action = "replace (directory)"
				}
			}
		}
	} else if action == "" {
		action = "replace"
	}
	switch {
	case call.path == path && call.content != "":
		newSize = strconv.Itoa(len(call.content))
	case call.node != "" && (call.path == "" || call.path == path):
		newSize = sizeInVersion(ctx, plan, call.node, path)
	case oldSize != "?":
		newSize = oldSize
	}
	return fmt.Sprintf("%s: %s  old %s bytes  new %s bytes", path, action, oldSize, newSize)
}

// sizeInVersion is the size of a path in a version of the repository.
func sizeInVersion(ctx context.Context, plan planSource, node, path string) string {
	if plan == nil {
		return "?"
	}
	target, err := parseVersionRef(node)
	if err != nil {
		return "?"
	}
	entries, err := plan.manifest(ctx, target)
	if err != nil {
		return "?"
	}
	for _, entry := range entries {
		if entry.Path == path {
			return strconv.FormatUint(entry.Size, 10)
		}
	}
	return "0 (absent in the target)"
}

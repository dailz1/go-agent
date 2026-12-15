package main

// The approval flow of the owner.
//
// The kernel asks the owner through one callback for every call that
// needs an approval, and the host hands the owner the preview of the call
// first: the approved paths, the edit list the round-start scan captured,
// the unattributed paths, the copy, the generation, the source version and
// the plan digest, every path escaped. The example renders the exact plan
// from the preview and the arguments — the paths, the action each path
// admits, the size of the old and of the new state, the source and the
// target version — shows the captured manual edits before the question,
// and reads one line of the console: "y" approves and anything else
// refuses. A call the owner does not approve writes nothing: the write
// service refuses a write that carries no grant.
//
// The write-back of a staged run is the host's own channel: the kernel is
// never asked a second time. The plan names every path the staged run
// changed and the scope it ran under, and the owner decides it the same
// way.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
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

// approver is the approval flow of the owner over the console.
type approver struct {
	// console is the terminal of the owner.
	console *console

	// root is the managed directory the paths of a plan are relative to.
	root string

	mu sync.Mutex

	// preview is the preview of the call in flight.
	preview *host.Preview

	// asked names the tools the owner was asked about, in order.
	asked []string

	// writebacks counts the write-back plans the owner was asked about.
	writebacks int
}

// newApprover returns the approval flow over the console.
func newApprover(c *console, root string) *approver {
	return &approver{console: c, root: root}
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
	preview := a.preview
	a.preview = nil
	a.mu.Unlock()
	if preview == nil {
		return false
	}
	a.console.printf("%s", approvalPlan(*preview, args, a.root))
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
	return slices.Clone(a.asked)
}

// approvalPlan renders the exact plan of one call from its preview and
// its arguments. Every path the text carries is escaped by the host
// already; the arguments are read for the size of the new state alone.
func approvalPlan(preview host.Preview, args json.RawMessage, root string) string {
	var out strings.Builder
	fmt.Fprintf(&out, "tool: %s  registration: %s\n", preview.Tool, preview.Registration)
	fmt.Fprintf(&out, "copy: %s  generation: %d\n", preview.Copy, preview.Generation)
	fmt.Fprintf(&out, "source: line %d node %d", uint64(preview.Source.LineID), uint64(preview.Source.NodeID))
	if preview.Target != (fileversion.VersionRef{}) {
		fmt.Fprintf(&out, "  target: line %d node %d", uint64(preview.Target.LineID), uint64(preview.Target.NodeID))
	}
	out.WriteString("\n")
	fmt.Fprintf(&out, "plan digest: %s  expires: %s\n", preview.Plan, preview.Expires.UTC().Format("2006-01-02T15:04:05Z"))
	newSizes := newSizeOfArgs(args)
	for _, path := range preview.Targets {
		action, oldSize := liveState(root, path)
		fmt.Fprintf(&out, "  %s: %s  old %d bytes  new %d bytes\n", path, action, oldSize, newSizes[path])
	}
	fmt.Fprintf(&out, "arguments (%d bytes): %s\n", preview.ArgBytes, preview.Args)
	return out.String()
}

// newSizeOfArgs reads the size of the new state of every path the
// arguments of an edit call name. The arguments of any other tool name
// no size.
func newSizeOfArgs(args json.RawMessage) map[string]int64 {
	path, content, err := parseEditArgs(args)
	if err != nil {
		return nil
	}
	return map[string]int64{path: int64(len(content))}
}

// liveState reports the action a path admits and the size of its old
// state: a path the managed directory holds is replaced, and a path it
// does not hold is created.
func liveState(root, path string) (string, int64) {
	info, err := os.Stat(filepath.Join(root, filepath.FromSlash(path)))
	if err != nil {
		return "create", 0
	}
	if info.IsDir() {
		return "replace (directory)", 0
	}
	return "replace", info.Size()
}

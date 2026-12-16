package host

// The doubles of the registration and the policy layer.
//
// A tool records what it was asked to do, the capabilities answer
// without touching the filesystem, and the provider answers the model
// calls of a test with a fixed script.

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"sync"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/tool"
)

// fakeTool is a tool that records its executions and the operation it
// was given.
type fakeTool struct {
	name        string
	description string

	mu        sync.Mutex
	executed  int
	operation *Operation
}

// Info describes the tool.
func (f *fakeTool) Info() tool.ToolInfo {
	return tool.ToolInfo{Name: f.name, Description: f.description}
}

// Execute records the execution and reads the operation out of the
// context.
func (f *fakeTool) Execute(ctx context.Context, _ json.RawMessage) (*tool.ToolResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.executed++
	if op, err := OperationFromContext(ctx); err == nil {
		f.operation = op
	}
	return tool.NewTextResult("done"), nil
}

// runs reports how often the tool ran.
func (f *fakeTool) runs() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.executed
}

// lastOperation returns the operation of the last execution.
func (f *fakeTool) lastOperation() *Operation {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.operation
}

// fakeStopper is a stopping capability that answers at once.
type fakeStopper struct{}

// VerifyStop answers with an empty proof.
func (fakeStopper) VerifyStop(context.Context, fileversion.OperationID) (fileversion.StopProof, error) {
	return fileversion.StopProof{}, nil
}

// fakeStager is a staging capability that offers a writable copy.
type fakeStager struct{}

// Probe reports a writable copy.
func (fakeStager) Probe(context.Context, fileversion.Requirements) fileversion.Capability {
	return fileversion.Capability{Mode: fileversion.ModeWritable}
}

// Create creates no stage: the tests of this layer never enter one.
func (fakeStager) Create(context.Context, fileversion.Preimage, fileversion.Mode) (*fileversion.Stage, error) {
	return nil, nil
}

// fakeWriteGate records the writes it was asked to run.
type fakeWriteGate struct {
	mu     sync.Mutex
	writes []string
}

// Write records the path of the write.
func (g *fakeWriteGate) Write(_ context.Context, path string, _ []byte) (fileversion.WriteReceipt, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.writes = append(g.writes, path)
	return fileversion.WriteReceipt{}, nil
}

// paths returns the recorded writes.
func (g *fakeWriteGate) paths() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.writes...)
}

// scriptProvider answers the model calls of a test with a fixed script.
type scriptProvider struct {
	mu    sync.Mutex
	turns []llm.Message
	next  int
}

// Name names the provider.
func (p *scriptProvider) Name() string { return "host_test" }

// Chat answers the next scripted turn.
func (p *scriptProvider) Chat(_ context.Context, _ []llm.Message, _ []tool.ToolInfo, _ ...llm.Option) (*llm.Message, *llm.Usage, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.next >= len(p.turns) {
		return nil, nil, fmt.Errorf("host_test: the scripted provider has no turn %d", p.next)
	}
	turn := p.turns[p.next]
	p.next++
	return &turn, &llm.Usage{}, nil
}

// ChatStream refuses to stream, so the agent asks Chat instead.
func (p *scriptProvider) ChatStream(context.Context, []llm.Message, []tool.ToolInfo, ...llm.Option) (iter.Seq2[llm.Chunk, error], error) {
	return nil, llm.ErrStreamingNotSupported
}

// extractor names no target: the tests that need targets supply their
// own.
func extractor(json.RawMessage) ([]string, error) { return nil, nil }

// noWorkspacePolicy is the policy of a tool that never touches the
// workspace.
func noWorkspacePolicy() Policy {
	return Policy{Access: NoWorkspace, MaxOutputBytes: 1024}
}

// readOnlyPolicy is the policy of a tool that reads the workspace.
func readOnlyPolicy() Policy {
	return Policy{Access: ReadOnly, MaxOutputBytes: 1024}
}

// knownTargetsPolicy is the policy of a tool that writes the paths it
// names.
func knownTargetsPolicy(targets ...string) Policy {
	return Policy{
		Access:         KnownTargets,
		Targets:        func(json.RawMessage) ([]string, error) { return targets, nil },
		MaxOutputBytes: 1024,
		Stopper:        fakeStopper{},
		Writes:         &fakeWriteGate{},
	}
}

// unknownWritesPolicy is the policy of a tool whose write set is
// unknown.
func unknownWritesPolicy() Policy {
	return Policy{
		Access:         UnknownWrites,
		MaxOutputBytes: 1024,
		Stopper:        fakeStopper{},
		Stager:         fakeStager{},
		Writes:         &fakeWriteGate{},
	}
}

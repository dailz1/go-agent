package host

// The fixture of the managed run.
//
// The fixture is the real surface: a real repository, a real registered
// copy, a real bound thread and a real session store. The provider answers
// the model calls of a test and can hold them, so a test observes that the
// round-start scan and the kernel call overlap.

import (
	"context"
	"encoding/json"
	"iter"
	"slices"
	"sync"
	"testing"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/tool"
)

// runProvider answers the model calls of a test.
type runProvider struct {
	// gate holds the calls until the test releases them.
	gate chan struct{}

	// entered is closed when the first call arrives.
	entered chan struct{}

	mu       sync.Mutex
	calls    int
	messages []llm.Message
	once     sync.Once
}

// newRunProvider builds the provider of the fixture.
func newRunProvider() *runProvider {
	return &runProvider{entered: make(chan struct{})}
}

// Name names the provider.
func (p *runProvider) Name() string { return "host_run_test" }

// Chat answers the call with one text message.
func (p *runProvider) Chat(ctx context.Context, messages []llm.Message, _ []tool.ToolInfo, _ ...llm.Option) (*llm.Message, *llm.Usage, error) {
	p.mu.Lock()
	p.calls++
	p.messages = slices.Clone(messages)
	p.mu.Unlock()
	p.once.Do(func() { close(p.entered) })
	if p.gate != nil {
		select {
		case <-p.gate:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	return ptrMessage(llm.AssistantMessage("done")), &llm.Usage{}, nil
}

// ChatStream refuses to stream, so the agent asks Chat instead.
func (p *runProvider) ChatStream(context.Context, []llm.Message, []tool.ToolInfo, ...llm.Option) (iter.Seq2[llm.Chunk, error], error) {
	return nil, llm.ErrStreamingNotSupported
}

// callCount reports how many model calls arrived.
func (p *runProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// lastMessages returns the messages of the last model call.
func (p *runProvider) lastMessages() []llm.Message {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.messages)
}

// ptrMessage returns the address of one message.
func ptrMessage(message llm.Message) *llm.Message { return &message }

// runFixture is a session over a registered copy and a bound thread.
type runFixture struct {
	*sessionFixture

	// session is the managed session of the fixture.
	session *Session

	// provider answers the model calls of the fixture.
	provider *runProvider

	// owned is the session store the session borrows.
	owned *OwnedStore

	// node is the committed version the copy shows.
	node fileversion.NodeID

	// line is the line the copy shows.
	line fileversion.LineID
}

// newRunFixture builds the fixture of the managed run.
func newRunFixture(t *testing.T) *runFixture {
	t.Helper()
	return newRunFixtureWith(t)
}

// wrapDurableStore is a seam of the fixture: a test wraps the durable store
// of the session (to observe or refuse a sync) before the session opens.
var wrapDurableStore func(DurableStore) DurableStore

// newRunFixtureWith builds the fixture of the managed run with the agent
// options the caller hands in.
//
// The options of the caller are the options of the session: the mandatory
// options of a managed session are installed after them.
func newRunFixtureWith(t *testing.T, options ...agent.Option) *runFixture {
	t.Helper()
	f := newSessionFixture(t)
	owned := f.ownStore(t, f.store)
	if wrapDurableStore != nil {
		owned.Store = wrapDurableStore(owned.Store)
	}
	provider := newRunProvider()
	config := f.config(owned)
	config.Provider = provider
	config.Approval = func(tool.ToolInfo, json.RawMessage) bool { return true }
	config.AgentOptions = options
	session, err := Open(t.Context(), config)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = session.Close(t.Context()) })
	handle, err := fileversion.Open(t.Context(), f.repo)
	if err != nil {
		t.Fatalf("fileversion.Open: %v", err)
	}
	t.Cleanup(func() { _ = handle.Close() })
	first := qaCommitNode(t, t.Context(), handle, "run:node-1", fileversion.NodeRequest{
		NewLine: "main",
		Changes: []fileversion.Change{{Path: "a.txt", Src: fileversion.Source{Data: []byte("one")}}},
	})
	registry, err := fileversion.OpenRootRegistry(f.registry)
	if err != nil {
		t.Fatalf("fileversion.OpenRootRegistry: %v", err)
	}
	registration, ok := registry.LookupRoot(f.work)
	if !ok {
		t.Fatal("the managed directory is not registered")
	}
	qaAppend(t, t.Context(), handle, "run:project", &fileversion.ProjectOpenAsk{
		Project: "proj-1", MetaProjectID: "meta-1", ShortRadix: 36, ShortWidth: 6,
	}, &fileversion.ProjectOpenOut{AtUTCns: 1})
	qaAppend(t, t.Context(), handle, "run:copy", &fileversion.CopyRegisterAsk{
		Project: "proj-1", CopyID: "copy-1", Registration: &registration,
		ScopeHash: "scope-1", Visibility: "online",
		InitialV:      fileversion.VersionRef{LineID: first.Line, NodeID: first.ID},
		BaselineImage: fileversion.NodeImage{Kind: "existing", NodeID: first.ID},
	}, &fileversion.CopyRegisterOut{
		AtUTCns: 2, NewCopyCodes: []uint64{1}, Generation: 1, CopyCode: 1,
		Node: first.ID, Line: first.Line,
	})
	if err := registry.RegisterCopy(t.Context(), registration.RegistrationID, "copy-1"); err != nil {
		t.Fatalf("RegisterCopy: %v", err)
	}
	qaAppend(t, t.Context(), handle, "run:bind", &fileversion.BindAsk{
		Project: "proj-1",
		Effect: fileversion.BindEffect{
			Reason: "register", CopyID: "copy-1", NewR: registration, NewGeneration: 1,
			NewV:   fileversion.VersionRef{LineID: first.Line, NodeID: first.ID},
			Thread: fileversion.ThreadRef{StoreNamespace: "ns-1", ThreadID: "th-1"},
			ExpectedAfter: fileversion.Expectation{
				CopyID: "copy-1", ExpectedLine: first.Line,
				ExpectedGeneration: 1, AnchorNode: first.ID,
			},
		},
	}, &fileversion.BindOut{AtUTCns: 3, Generation: 1})
	qaAppend(t, t.Context(), handle, "run:bind-other", &fileversion.BindAsk{
		Project: "proj-1",
		Effect: fileversion.BindEffect{
			Reason: "register", CopyID: "copy-1", NewR: registration, NewGeneration: 1,
			NewV:   fileversion.VersionRef{LineID: first.Line, NodeID: first.ID},
			Thread: fileversion.ThreadRef{StoreNamespace: "ns-1", ThreadID: "th-2"},
			ExpectedAfter: fileversion.Expectation{
				CopyID: "copy-1", ExpectedLine: first.Line,
				ExpectedGeneration: 1, AnchorNode: first.ID,
			},
		},
	}, &fileversion.BindOut{AtUTCns: 4, Generation: 1})
	writeRunFile(t, f.work, "a.txt", "one")
	return &runFixture{
		sessionFixture: f, session: session, provider: provider,
		owned: owned, node: first.ID, line: first.Line,
	}
}

// ledger reads the ledger of the project of the fixture.
func (f *runFixture) ledger(t *testing.T) fileversion.LedgerState {
	t.Helper()
	state, err := f.session.ledger.ReadLedger(t.Context())
	if err != nil {
		t.Fatalf("ReadLedger: %v", err)
	}
	return state
}

// head returns the line head the copy shows.
func (f *runFixture) head(t *testing.T) fileversion.NodeID {
	t.Helper()
	handle, err := fileversion.Open(t.Context(), f.repo)
	if err != nil {
		t.Fatalf("fileversion.Open: %v", err)
	}
	defer handle.Close()
	lines, err := handle.Lines(t.Context())
	if err != nil {
		t.Fatalf("Lines: %v", err)
	}
	for _, line := range lines {
		if line.ID == f.line {
			return line.Head
		}
	}
	return 0
}

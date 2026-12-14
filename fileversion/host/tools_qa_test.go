package host

// The manual quality assurance of the model-facing query tools.
//
// The walk is over the real surfaces: a real session store is owned, the
// session is opened over a real repository and a real registered copy,
// a real run takes the seat, and the model of the run calls the query
// tools of the host. Every step prints what an observer can see.
//
// The model is scripted: it pages through the versions, reads a file
// with a byte limit, resolves the environment line of the round and asks
// for the operation behind the lookup code of a notice.

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/tool"
)

// The environment line of a round is four segments of six characters.
var environmentLine = regexp.MustCompile(`\b[0-9A-Z]{6}/[0-9A-Z]{6}/[0-9A-Z]{6}/[0-9A-Z]{6}\b`)

// The cursor of a listing is reported in the result of the listing.
var listingCursor = regexp.MustCompile(`next cursor "([^"]+)"`)

// queryQaProvider is the scripted model of the walk.
//
// The plan of the provider is one tool call per model call: the pages of
// the listing, the read with its byte limit, the resolution of the
// environment line and the lookup of the operation. The provider reads
// the cursor and the environment line out of the messages the kernel
// built, so the walk is the walk of a model and not of a test.
type queryQaProvider struct {
	// project is the project the lookup code of the notice is derived
	// for.
	project string

	// readNode is the version the read asks for.
	readNode fileversion.NodeID

	// path is the path the read asks for.
	path string

	mu sync.Mutex

	// calls are the messages of every model call, in order.
	calls [][]llm.Message
}

// Name names the provider.
func (p *queryQaProvider) Name() string { return "host_query_qa" }

// Chat answers the model call with the next planned tool call.
func (p *queryQaProvider) Chat(_ context.Context, messages []llm.Message, _ []tool.ToolInfo,
	_ ...llm.Option) (*llm.Message, *llm.Usage, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, messages)
	switch len(p.calls) {
	case 1:
		return qaToolCall("list_versions", `{"limit":2}`), &llm.Usage{}, nil
	case 2:
		cursor := qaListingCursor(messages)
		return qaToolCall("list_versions", `{"limit":2,"cursor":`+qaQuote(cursor)+`}`), &llm.Usage{}, nil
	case 3:
		return qaToolCall("read_version",
			`{"node":"`+p.readNode.String()+`","path":`+qaQuote(p.path)+`,"limit":8}`), &llm.Usage{}, nil
	case 4:
		line := qaEnvironment(messages)
		return qaToolCall("resolve_version_ids", `{"code":`+qaQuote(line)+`}`), &llm.Usage{}, nil
	case 5:
		code := fileversion.NoticeCode(p.project, fileversion.OperationID("qa:copy"))
		return qaToolCall("version_operation", `{"operation":`+qaQuote(code)+`}`), &llm.Usage{}, nil
	default:
		return qaText("the versions are read"), &llm.Usage{}, nil
	}
}

// ChatStream refuses to stream, so the agent asks Chat instead.
func (p *queryQaProvider) ChatStream(context.Context, []llm.Message, []tool.ToolInfo,
	...llm.Option) (iter.Seq2[llm.Chunk, error], error) {
	return nil, llm.ErrStreamingNotSupported
}

// qaToolCall answers a model call with one tool call.
func qaToolCall(name, input string) *llm.Message {
	message := llm.AssistantToolCallMessage(&llm.ToolUseBlock{
		ID: "qa-" + name, Name: name, Input: json.RawMessage(input),
	})
	return &message
}

// qaText answers a model call with a text message.
func qaText(text string) *llm.Message {
	message := llm.AssistantMessage(text)
	return &message
}

// qaQuote renders one text as a JSON string.
func qaQuote(text string) string {
	encoded, err := json.Marshal(text)
	if err != nil {
		return `""`
	}
	return string(encoded)
}

// qaListingCursor reads the cursor of the last listing result.
func qaListingCursor(messages []llm.Message) string {
	match := listingCursor.FindStringSubmatch(qaLastResult(messages))
	if match == nil {
		return ""
	}
	return match[1]
}

// qaEnvironment reads the environment line of the round out of the
// messages the kernel built.
func qaEnvironment(messages []llm.Message) string {
	for _, message := range messages {
		for _, block := range message.Content {
			text, ok := block.(*llm.TextBlock)
			if !ok {
				continue
			}
			if match := environmentLine.FindString(text.Text); match != "" {
				return match
			}
		}
	}
	return ""
}

// qaTextOf reads the text of an assistant message.
func qaTextOf(message llm.Message) string {
	var out strings.Builder
	for _, block := range message.Content {
		if text, ok := block.(*llm.TextBlock); ok {
			out.WriteString(text.Text)
		}
	}
	return out.String()
}

// qaLastResult reads the content of the last tool result of the
// messages.
func qaLastResult(messages []llm.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		for j := len(messages[i].Content) - 1; j >= 0; j-- {
			result, ok := messages[i].Content[j].(*llm.ToolResultBlock)
			if !ok {
				continue
			}
			return result.Content
		}
	}
	return ""
}

// TestQAQueryToolsWalkTheRealSurface walks the real surface of the
// query tools and prints every step.
//
// The walk covers the four tools of the row: the listing pages through
// the line, the read stops at its byte limit with a resume position,
// the resolution turns the environment line back into the identity it
// names, and the operation query resolves the lookup code of a notice.
func TestQAQueryToolsWalkTheRealSurface(t *testing.T) {
	f := newSessionFixture(t)
	owned := f.ownStore(t, f.store)
	provider := &queryQaProvider{project: "proj-1", path: "a.txt"}
	config := f.config(owned)
	config.Provider = provider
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
	first := qaCommitNode(t, t.Context(), handle, "qa:node-1", fileversion.NodeRequest{
		NewLine: "main",
		Changes: []fileversion.Change{{Path: "a.txt", Src: fileversion.Source{Data: []byte("one")}}},
	})
	// Three more versions follow the first one, so the listing of the
	// line has more than one page.
	parent := first.ID
	for i := range 3 {
		result := qaCommitNode(t, t.Context(), handle, fmt.Sprintf("qa:node-%d", i+2), fileversion.NodeRequest{
			Line: first.Line, Parent: parent,
			Changes: []fileversion.Change{{
				Path: "a.txt", Src: fileversion.Source{Data: []byte("the quick brown fox jumps over the lazy dog")},
			}},
		})
		parent = result.ID
	}
	registry, err := fileversion.OpenRootRegistry(f.registry)
	if err != nil {
		t.Fatalf("fileversion.OpenRootRegistry: %v", err)
	}
	registration, ok := registry.LookupRoot(f.work)
	if !ok {
		t.Fatal("the managed directory is not registered")
	}
	qaAppend(t, t.Context(), handle, "qa:project", &fileversion.ProjectOpenAsk{
		Project: "proj-1", MetaProjectID: "meta-1", ShortRadix: 36, ShortWidth: 6,
	}, &fileversion.ProjectOpenOut{AtUTCns: 1})
	qaAppend(t, t.Context(), handle, "qa:copy", &fileversion.CopyRegisterAsk{
		Project: "proj-1", CopyID: "copy-1", Registration: &registration,
		ScopeHash: "scope-1", Visibility: "online",
		InitialV:      fileversion.VersionRef{LineID: first.Line, NodeID: parent},
		BaselineImage: fileversion.NodeImage{Kind: "existing", NodeID: parent},
	}, &fileversion.CopyRegisterOut{
		AtUTCns: 2, NewCopyCodes: []uint64{1}, Generation: 1, CopyCode: 1,
		Node: parent, Line: first.Line,
	})
	if err := registry.RegisterCopy(t.Context(), registration.RegistrationID, "copy-1"); err != nil {
		t.Fatalf("RegisterCopy: %v", err)
	}
	qaAppend(t, t.Context(), handle, "qa:bind", &fileversion.BindAsk{
		Project: "proj-1",
		Effect: fileversion.BindEffect{
			Reason: "register", CopyID: "copy-1", NewR: registration, NewGeneration: 1,
			NewV:   fileversion.VersionRef{LineID: first.Line, NodeID: parent},
			Thread: fileversion.ThreadRef{StoreNamespace: "ns-1", ThreadID: "th-1"},
			ExpectedAfter: fileversion.Expectation{
				CopyID: "copy-1", ExpectedLine: first.Line,
				ExpectedGeneration: 1, AnchorNode: parent,
			},
		},
	}, &fileversion.BindOut{AtUTCns: 3, Generation: 1})
	provider.readNode = parent
	writeRunFile(t, f.work, "a.txt", "the quick brown fox jumps over the lazy dog")

	fmt.Printf("== the copy %q of the thread %q shows the version %v\n", "copy-1", "th-1", parent)
	run, err := session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-qa"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	result, err := run.Run(t.Context())
	if err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	fmt.Printf("== the run ended with %d tool calls and the answer %q\n",
		result.ToolCalls, qaTextOf(result.Message))
	provider.mu.Lock()
	calls := provider.calls
	provider.mu.Unlock()
	for i, messages := range calls {
		fmt.Printf("== model call %d\n", i+1)
		for _, message := range messages {
			for _, block := range message.Content {
				text, ok := block.(*llm.TextBlock)
				if !ok {
					continue
				}
				if line := environmentLine.FindString(text.Text); line != "" {
					fmt.Printf("   the environment line is %q\n", line)
					break
				}
			}
		}
		for _, line := range strings.Split(qaLastResult(messages), "\n") {
			fmt.Printf("   %s\n", line)
		}
	}
	// The transcript is what an observer sees, so the walk holds the
	// facts it claims: the listing pages to the end of the line, the
	// read stops at its byte limit with a resume position, the
	// resolution names the identity of the environment line, and the
	// operation query names the operation of the notice.
	transcript := qaTranscript(calls)
	for _, want := range []string{
		"more versions follow, next cursor",
		"end of the line",
		"truncated: 8 of 43 bytes, resume at offset 8",
		"copy copy-1",
		"generation 1, line 1",
		"operation qa:copy",
	} {
		if !strings.Contains(transcript, want) {
			t.Fatalf("the transcript holds no %q:\n%s", want, transcript)
		}
	}
}

// qaTranscript joins the results of the model calls into one text.
func qaTranscript(calls [][]llm.Message) string {
	var out strings.Builder
	for _, messages := range calls {
		out.WriteString(qaLastResult(messages))
		out.WriteString("\n")
	}
	return out.String()
}

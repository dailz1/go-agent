package main

// The fixture of the example's tests: a managed directory with one file,
// the repository, the root registry and the session store beside it, and
// a scripted provider that answers the model calls of a test in order.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/fileversion/host"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/tool"
)

// scriptedProvider answers the model calls of a test from a script.
//
// The provider answers Chat alone and refuses to stream, so the kernel
// asks Chat. It records the tools the first call announced, and a test
// may hold the calls until it releases them.
type scriptedProvider struct {
	// answers are the messages the calls return, in order.
	answers []llm.Message

	// gate holds every call until it is closed; nil holds nothing.
	gate chan struct{}

	// entered is closed when the first call arrives.
	entered chan struct{}

	mu        sync.Mutex
	calls     int
	announced []string
}

// newScriptedProvider returns a provider that answers with the messages.
func newScriptedProvider(answers ...llm.Message) *scriptedProvider {
	return &scriptedProvider{answers: answers, entered: make(chan struct{})}
}

// Name names the provider.
func (p *scriptedProvider) Name() string { return "fileversion_example_test" }

// Chat answers one call with the next message of the script.
func (p *scriptedProvider) Chat(ctx context.Context, _ []llm.Message, tools []tool.ToolInfo, _ ...llm.Option) (*llm.Message, *llm.Usage, error) {
	p.mu.Lock()
	p.calls++
	if p.calls == 1 {
		for _, info := range tools {
			p.announced = append(p.announced, info.Name)
		}
	}
	index := p.calls - 1
	p.mu.Unlock()
	closeOnce(p.entered)
	if p.gate != nil {
		select {
		case <-p.gate:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if index >= len(p.answers) {
		return nil, nil, llm.ErrStreamingNotSupported
	}
	answer := p.answers[index]
	return &answer, &llm.Usage{}, nil
}

// ChatStream refuses to stream, so the kernel asks Chat.
func (p *scriptedProvider) ChatStream(context.Context, []llm.Message, []tool.ToolInfo, ...llm.Option) (iter.Seq2[llm.Chunk, error], error) {
	return nil, llm.ErrStreamingNotSupported
}

// announcedTools names the tools the first call announced.
func (p *scriptedProvider) announcedTools() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.announced...)
}

// hold makes every call wait until the returned release runs.
func (p *scriptedProvider) hold() (release func()) {
	p.gate = make(chan struct{})
	var once sync.Once
	return func() { once.Do(func() { close(p.gate) }) }
}

// closeOnce closes a channel exactly once.
func closeOnce(ch chan struct{}) {
	select {
	case <-ch:
	default:
		close(ch)
	}
}

// toolCall is one assistant message that announces one tool call.
func toolCall(id, name, input string) llm.Message {
	return llm.AssistantToolCallMessage(&llm.ToolUseBlock{ID: id, Name: name, Input: json.RawMessage(input)})
}

// incompressible returns n characters of high-entropy text: the object
// store compresses a blob when it helps, and a quota test needs bytes
// that stay over the quota after the compression.
func incompressible(n int) string {
	var out strings.Builder
	seed := []byte("fileversion-example-quota")
	for out.Len() < n {
		digest := sha256.Sum256(seed)
		seed = digest[:]
		out.WriteString(base64.StdEncoding.EncodeToString(digest[:]))
	}
	return out.String()[:n]
}

// exampleFixture is a managed directory with its repository, registry
// and store, and the provider of a test.
type exampleFixture struct {
	// settings are the run settings of the fixture.
	settings runSettings

	// provider answers the model calls.
	provider *scriptedProvider
}

// newFixture builds the fixture with one file "a.txt" in the managed
// directory and the quota of the repository.
func newFixture(t *testing.T, quota int64, answers ...llm.Message) *exampleFixture {
	t.Helper()
	root := t.TempDir()
	settings := runSettings{
		Workspace: filepath.Join(root, "work"), Repository: filepath.Join(root, "repository"),
		Registry: filepath.Join(root, "roots.json"), Store: filepath.Join(root, "store"),
		Project: "proj", Copy: "copy", Thread: "th", Quota: quota, MaxIterations: 8,
	}
	if err := settings.prepare(); err != nil {
		t.Fatalf("prepare the settings: %v", err)
	}
	if err := os.WriteFile(filepath.Join(settings.Workspace, "a.txt"), []byte("one"), 0o644); err != nil {
		t.Fatalf("write the first file: %v", err)
	}
	if _, err := bootstrapProject(t.Context(), settings.project()); err != nil {
		t.Fatalf("bootstrapProject: %v", err)
	}
	return &exampleFixture{settings: settings, provider: newScriptedProvider(answers...)}
}

// serve runs the command over the fixture with the lines of the owner.
func (f *exampleFixture) serve(t *testing.T, input string) (int, string) {
	t.Helper()
	var out bytes.Buffer
	code := serve(t.Context(), f.settings, f.provider, strings.NewReader(input), &out)
	return code, out.String()
}

// open assembles the session of the fixture over a console.
func (f *exampleFixture) open(t *testing.T, input string) (*example, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	example, err := assemble(t.Context(), f.settings, f.provider, newConsole(strings.NewReader(input), &out))
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	t.Cleanup(func() { _ = example.close(t.Context(), newConsole(strings.NewReader(""), &out)) })
	return example, &out
}

// repository opens the version repository of the fixture.
func (f *exampleFixture) repository(t *testing.T) *fileversion.Store {
	t.Helper()
	handle, err := fileversion.Open(t.Context(), f.settings.Repository)
	if err != nil {
		t.Fatalf("open the repository: %v", err)
	}
	t.Cleanup(func() { _ = handle.Close() })
	return handle
}

// versions lists the versions of every line of the repository, in order.
func versions(t *testing.T, handle *fileversion.Store) []string {
	t.Helper()
	lines, err := handle.Lines(t.Context())
	if err != nil {
		t.Fatalf("Lines: %v", err)
	}
	var out []string
	for _, line := range lines {
		entries, err := handle.Timeline(t.Context(), line.ID)
		if err != nil {
			t.Fatalf("Timeline: %v", err)
		}
		for _, entry := range entries {
			out = append(out, entry.Node.String())
		}
	}
	return out
}

// addDeletableVersion opens a second line from the first version with
// two nodes of its own, so the first node of that line is an old version
// the protection rules let the owner delete.
func addDeletableVersion(t *testing.T, handle *fileversion.Store) {
	t.Helper()
	ctx := t.Context()
	second, err := handle.CommitNode(ctx, "test:other-1", fileversion.NodeRequest{
		NewLine: "other", Parent: 1,
		Changes: []fileversion.Change{inlineChange("c.txt", "three")},
	})
	if err != nil {
		t.Fatalf("CommitNode other-1: %v", err)
	}
	if _, err := handle.CommitNode(ctx, "test:other-2", fileversion.NodeRequest{
		Line: second.Line, Parent: second.ID,
		Changes: []fileversion.Change{inlineChange("d.txt", "four")},
	}); err != nil {
		t.Fatalf("CommitNode other-2: %v", err)
	}
}

// inlineChange is one change with inline content and its content hash.
func inlineChange(path, content string) fileversion.Change {
	return fileversion.Change{Path: path, Src: fileversion.Source{Data: []byte(content)}, Hash: blobHash([]byte(content)), Mode: 0o644}
}

// the five version tools the session freezes with the registrations of
// the caller.
var versionToolNames = []string{"list_versions", "read_version", "resolve_version_ids", "version_operation", "switch_version"}

// theOperation is an operation the tests hand a tool directly.
func theOperation(id string, targets []string, write host.WriteGate) *host.Operation {
	return &host.Operation{Registration: host.Registration{ID: id}, Targets: targets, Write: write}
}

// openRepository opens a version repository for a test.
func openRepository(t *testing.T, path string) (*fileversion.Store, error) {
	t.Helper()
	handle, err := fileversion.Open(t.Context(), path)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = handle.Close() })
	return handle, nil
}

// openWorkspace opens the workspace of project settings for a test.
func openWorkspace(t *testing.T, s projectSettings) (*fileversion.Workspace, error) {
	t.Helper()
	workspace, err := fileversion.OpenWorkspace(t.Context(), fileversion.WorkspaceConfig{
		RepositoryPath: s.RepositoryPath, RootRegistryPath: s.RootRegistryPath, WorkspacePath: s.WorkspacePath,
		Project: s.Project, StoreNamespace: s.StoreNamespace, ThreadID: s.ThreadID,
	})
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = workspace.Close() })
	return workspace, nil
}

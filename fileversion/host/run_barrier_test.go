package host

// The tests of the shared round-start barrier.
//
// The barrier is the one result every consumer of a run reads: the
// approval preview, the Pre check and the caller of WaitStart.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/tool"
)

// TestBarrierCompletesOnceOnError checks that a failed barrier stays
// failed and that it is closed exactly once.
func TestBarrierCompletesOnceOnError(t *testing.T) {
	barrier := newStartBarrier()
	barrier.complete(StartResult{}, errors.New("the round-start scan failed"))
	barrier.complete(StartResult{Node: 7, Line: 3}, nil)
	result, err := barrier.wait(t.Context())
	if err == nil {
		t.Fatal("the failed barrier turned green")
	}
	if result.Node != 0 {
		t.Fatalf("the failed barrier published the node %v", result.Node)
	}
}

// TestOpeningBarrierIsSharedAndRetainsEdits checks that the approval and
// the reader of the result wait for the published result, that they read
// the same one, and that the edits the scan found survive in it.
func TestOpeningBarrierIsSharedAndRetainsEdits(t *testing.T) {
	f := newRunFixture(t)
	// A manual edit outside the agent: the scan finds it.
	writeRunFile(t, f.work, "b.txt", "manual")
	entered := make(chan struct{})
	release := make(chan struct{})
	restore := scanWorkspace
	scanWorkspace = func(ctx context.Context, w *fileversion.Workspace, seat *fileversion.Seat, req fileversion.ScanRequest) (fileversion.ScanResult, error) {
		result, err := restore(ctx, w, seat, req)
		close(entered)
		<-release
		return result, err
	}
	t.Cleanup(func() { scanWorkspace = restore })

	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-6"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	started := make(chan struct{})
	go func() {
		defer close(started)
		for range run.Stream(t.Context()) {
		}
	}()
	<-entered

	// The approval must not be woken before the result is published.
	approved := make(chan bool, 1)
	go func() {
		approved <- run.Approval(tool.ToolInfo{Name: "writer"}, json.RawMessage(`{}`))
	}()
	select {
	case value := <-approved:
		t.Fatalf("the approval was woken before the result was published: %v", value)
	case <-time.After(time.Second):
	}
	// The reader of the result waits for the same publication.
	read := make(chan StartResult, 1)
	go func() {
		result, _ := run.WaitStart(t.Context())
		read <- result
	}()
	select {
	case result := <-read:
		t.Fatalf("the reader saw the result %v before it was published", result)
	case <-time.After(time.Second):
	}

	<-f.provider.entered
	close(release)
	select {
	case <-approved:
	case <-time.After(30 * time.Second):
		t.Fatal("the approval was never woken")
	}
	result, err := run.WaitStart(t.Context())
	if err != nil {
		t.Fatalf("WaitStart: %v", err)
	}
	if result.Node == 0 {
		t.Fatal("the published result carries no node")
	}
	if !slices.Contains(result.Manual, "b.txt") {
		t.Fatalf("the published result lost the edits of the scan: %v", result.Manual)
	}
	<-started
}

// writeRunFile writes one file of the managed root.
func writeRunFile(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

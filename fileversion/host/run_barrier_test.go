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
//
// The order is built with channels: the scan reports that it settled, the
// approval reports that it was answered, and the reader hands over the
// result it read. The approval can only be answered with the decision of
// the owner after the result was published, so an answer that arrives
// earlier carries no published result at all.
func TestOpeningBarrierIsSharedAndRetainsEdits(t *testing.T) {
	f := newRunFixture(t)
	// A manual edit outside the agent: the scan finds it.
	writeRunFile(t, f.work, "b.txt", "manual")
	entered := make(chan struct{})
	release := make(chan struct{})
	events := make(chan string, 2)
	restore := scanWorkspace
	scanWorkspace = func(ctx context.Context, w *fileversion.Workspace, seat *fileversion.Seat, req fileversion.ScanRequest) (fileversion.ScanResult, error) {
		result, err := restore(ctx, w, seat, req)
		close(entered)
		<-release
		events <- "scan"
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

	// The approval is asked before the result is published: it waits for
	// the publication and is answered with the decision of the owner.
	approved := make(chan bool, 1)
	go func() {
		value := run.Approval(tool.ToolInfo{Name: "writer"}, json.RawMessage(`{}`))
		events <- "approval"
		approved <- value
	}()
	// The reader of the result waits for the same publication.
	read := make(chan StartResult, 1)
	go func() {
		result, _ := run.WaitStart(t.Context())
		read <- result
	}()

	<-f.provider.entered
	close(release)
	first, second := awaitEvent(t, events), awaitEvent(t, events)
	if first != "scan" || second != "approval" {
		t.Fatalf("the approval was answered before the scan settled: %q then %q", first, second)
	}
	if !awaitApproval(t, approved) {
		t.Fatal("the approval was answered with the refusal of the host")
	}
	result := awaitStart(t, read)
	if result.Node == 0 {
		t.Fatal("the published result carries no node")
	}
	if !slices.Contains(result.Manual, "b.txt") {
		t.Fatalf("the published result lost the edits of the scan: %v", result.Manual)
	}
	<-started
}

// awaitEvent waits for the next event of the order.
func awaitEvent(t *testing.T, events <-chan string) string {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(30 * time.Second):
		t.Fatal("the order of the run never arrived")
		return ""
	}
}

// awaitApproval waits for the answer of the approval.
func awaitApproval(t *testing.T, approved <-chan bool) bool {
	t.Helper()
	select {
	case value := <-approved:
		return value
	case <-time.After(30 * time.Second):
		t.Fatal("the approval was never answered")
		return false
	}
}

// awaitStart waits for the result the reader of the barrier read.
func awaitStart(t *testing.T, read <-chan StartResult) StartResult {
	t.Helper()
	select {
	case result := <-read:
		return result
	case <-time.After(30 * time.Second):
		t.Fatal("the reader of the result never got one")
		return StartResult{}
	}
}

// writeRunFile writes one file of the managed root.
func writeRunFile(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

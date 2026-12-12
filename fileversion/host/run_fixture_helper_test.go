package host

// The helpers of the fixture of the managed run.
//
// The helpers move the copy, settle a thread and hold a thread busy, so a
// test observes the refusal of a stale expectation, the read-only
// snapshot of a settled thread and the refusal of a busy thread.

import (
	"context"
	"testing"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/tool"
)

// moveCopy moves the copy of the fixture to another line, so the
// expectation of the thread is stale.
func (f *runFixture) moveCopy(t *testing.T) {
	t.Helper()
	handle, err := fileversion.Open(t.Context(), f.repo)
	if err != nil {
		t.Fatalf("fileversion.Open: %v", err)
	}
	defer handle.Close()
	other := qaCommitNode(t, t.Context(), handle, "run:node-2", fileversion.NodeRequest{
		NewLine: "other", Parent: f.node,
		Changes: []fileversion.Change{{Path: "c.txt", Src: fileversion.Source{Data: []byte("three")}}},
	})
	registry, err := fileversion.OpenRootRegistry(f.registry)
	if err != nil {
		t.Fatalf("fileversion.OpenRootRegistry: %v", err)
	}
	registration, ok := registry.LookupRoot(f.work)
	if !ok {
		t.Fatal("the managed directory is not registered")
	}
	if _, err := f.session.workspace.TransferBinding(t.Context(), fileversion.BindingTransfer{
		Project: "proj-1", CopyID: "copy-1",
		Thread:       fileversion.ThreadRef{StoreNamespace: "ns-1", ThreadID: "th-2"},
		Cause:        fileversion.BindCauseLineSwitch,
		Expectation:  fileversion.Expectation{CopyID: "copy-1", ExpectedLine: f.line, ExpectedGeneration: 1},
		Registration: registration,
		Version:      fileversion.VersionRef{LineID: other.Line, NodeID: other.ID},
		Operation:    "run:bind:switch",
	}); err != nil {
		t.Fatalf("TransferBinding: %v", err)
	}
}

// settleThread leaves a settled and cancelled thread behind.
func (f *runFixture) settleThread(t *testing.T) {
	t.Helper()
	provider := newRunProvider()
	provider.gate = make(chan struct{})
	managed := agent.New(provider, tool.NewRegistry(), agent.WithStore(f.owned.Store))
	ctx, cancel := context.WithCancel(t.Context())
	stream, err := managed.RunStream(ctx, "hello", agent.WithThread("th-1"))
	if err != nil {
		t.Fatalf("RunStream: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range stream {
		}
	}()
	<-provider.entered
	cancel()
	<-done
	target, err := managed.SettlementTarget(t.Context(), "th-1")
	if err != nil {
		t.Fatalf("SettlementTarget: %v", err)
	}
	if err := managed.SettleThread(t.Context(), *target); err != nil {
		t.Fatalf("SettleThread: %v", err)
	}
}

// holdThread keeps the thread busy until the test ends.
func (f *runFixture) holdThread(t *testing.T) {
	t.Helper()
	provider := newRunProvider()
	provider.gate = make(chan struct{})
	managed := agent.New(provider, tool.NewRegistry(), agent.WithStore(f.owned.Store))
	stream, err := managed.RunStream(t.Context(), "hello", agent.WithThread("th-1"))
	if err != nil {
		t.Fatalf("RunStream: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range stream {
		}
	}()
	<-provider.entered
	t.Cleanup(func() {
		close(provider.gate)
		<-done
	})
}

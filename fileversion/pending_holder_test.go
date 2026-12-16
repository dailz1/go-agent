package fileversion

import (
	"errors"
	"slices"
	"testing"
)

// Every pending holder keeps a node alive until it is released. The tests
// below walk the same four steps for each holder: the deletion is refused,
// the log stays as it is, a reopened repository still knows the holder and
// the deletion is allowed only after the release.

// holderCase is one pending holder and the chain that reaches it.
type holderCase struct {
	// name is the name of the case.
	name string

	// kind is the kind of the holder record.
	kind string

	// op is the operation of the holder record.
	op string

	// node is the node the holder pins.
	node NodeID

	// build appends the chain that reaches the holder.
	build func(t *testing.T, f *operationFixture)
}

// holderCases are the pending holders of the catalog.
var holderCases = []holderCase{
	{
		name: "prepared", kind: "prepared", op: "op:prepare", node: 0,
		build: func(t *testing.T, f *operationFixture) {
			f.prepareWith(t, "op:prepare", f.first.ID)
		},
	},
	{
		name: "backup_line_pending", kind: "backup_line_pending", op: "op:backup", node: 0,
		build: func(t *testing.T, f *operationFixture) {
			f.prepareWith(t, "op:prepare", f.second.ID)
			f.backupPending(t, "op:backup", f.first.ID)
		},
	},
	{
		name: "restore_prepared", kind: "restore_prepared", op: "op:restore", node: 0,
		build: func(t *testing.T, f *operationFixture) {
			f.switchRequest(t, "op:switch", f.second.ID)
			f.restorePrepared(t, "op:restore", f.first.ID)
		},
	},
	{
		name: "switch_request", kind: "switch_request", op: "op:switch", node: 0,
		build: func(t *testing.T, f *operationFixture) {
			f.switchRequest(t, "op:switch", f.first.ID)
		},
	},
	{
		name: "dir_intent", kind: "dir_intent", op: "op:dir-intent", node: 0,
		build: func(t *testing.T, f *operationFixture) {
			f.switchRequest(t, "op:switch", f.second.ID)
			f.dirIntent(t, "op:dir-intent", f.first.ID)
		},
	},
	{
		name: "redirect_freeze", kind: "redirect_freeze", op: "op:redirect", node: 0,
		build: func(t *testing.T, f *operationFixture) {
			f.redirectFreeze(t, "op:redirect", f.first.ID)
		},
	},
	{
		name: "save_prepared", kind: "save_prepared", op: "op:save-prepared", node: 0,
		build: func(t *testing.T, f *operationFixture) {
			f.programChain(t, "op:attach", "op:dirty", "op:save", "inPlace")
			f.savePrepared(t, "op:save-prepared", f.first.ID)
		},
	},
	{
		name: "load_intent", kind: "load_intent", op: "op:load", node: 0,
		build: func(t *testing.T, f *operationFixture) {
			f.switchRequest(t, "op:switch", f.second.ID)
			f.restorePrepared(t, "op:restore", f.second.ID)
			f.loadIntent(t, "op:load", f.first.ID)
		},
	},
}

func TestPendingHoldersRefuseDeleteUntilRelease(t *testing.T) {
	for _, tc := range holderCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newOperationFixture(t)
			tc.build(t, f)
			node := tc.node
			if node == 0 {
				node = f.first.ID
			}

			before := deleteRecordCount(t, f.store)
			_, err := f.store.Delete(t.Context(), "op:delete-"+tc.name,
				DeleteRequest{Nodes: []NodeID{node}})
			if !errors.Is(err, ErrProtected) {
				t.Fatalf("the deletion of the pinned node returned %v, not ErrProtected", err)
			}
			t.Logf("%s: the deletion is refused with %v", tc.name, err)
			if after := deleteRecordCount(t, f.store); after != before {
				t.Fatalf("the refused deletion wrote %d frames", after-before)
			}
			t.Logf("%s: the log still holds %d records", tc.name, before)

			reopened := reopen(t, f)
			kinds := pendingHolderKinds(t, reopened)
			if !slices.Contains(kinds, tc.kind) {
				t.Fatalf("the reopened repository holds %v, not a %s", kinds, tc.kind)
			}
			t.Logf("%s: the reopened repository holds %v", tc.name, kinds)

			ref := holderRef(t, f.store, tc.op, tc.kind)
			appendRecord(t, f.store, "op:release-"+tc.name, &RetainedReleaseAsk{
				Project: operationProject, HoldRef: ref, UserDecisionID: "decision-1",
			}, &RetainedReleaseOut{AtUTCns: 50})

			if _, err := f.store.Delete(t.Context(), "op:delete-after-"+tc.name,
				DeleteRequest{Nodes: []NodeID{node}}); err != nil {
				t.Fatalf("the deletion after the release returned %v", err)
			}
			t.Logf("%s: the release frees the node for the deletion", tc.name)
		})
	}
}

// TestPendingPreparationPinsTheProgramNode holds the program node a
// preparation names: a node a pending preparation names cannot be deleted.
func TestPendingPreparationPinsTheProgramNode(t *testing.T) {
	f := newOperationFixture(t)
	prepare := f.preparedAskWith(f.second.ID, f.treeFirst)
	prepare.LastPairedProgramNode = &f.first.ID
	appendRecord(t, f.store, "op:prepare", prepare, &PreparedOut{
		AtUTCns: 4, SpareLine: 900, Node: f.second.ID,
	})
	if _, err := f.store.Delete(t.Context(), "op:delete-program",
		DeleteRequest{Nodes: []NodeID{f.first.ID}}); !errors.Is(err, ErrProtected) {
		t.Fatalf("the deletion of the program node returned %v, not ErrProtected", err)
	}
}

// TestPendingBindingPinsTheThreadAnchor holds the thread anchor a binding
// names: a node a binding names cannot be deleted.
func TestPendingBindingPinsTheThreadAnchor(t *testing.T) {
	f := newOperationFixture(t)
	bind, out := f.bindAsk()
	bind.Effect.ExpectedAfter.AnchorNode = f.first.ID
	appendRecord(t, f.store, "op:bind-anchor", bind, out)
	if _, err := f.store.Delete(t.Context(), "op:delete-anchor",
		DeleteRequest{Nodes: []NodeID{f.first.ID}}); !errors.Is(err, ErrProtected) {
		t.Fatalf("the deletion of the thread anchor returned %v, not ErrProtected", err)
	}
}

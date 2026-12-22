package fileversion

// The tests of the single-file rollback.
//
// The tests below cover the result of a rollback: a child of the saved
// source with exactly the selected path taken from the donor and the
// origin that names the donor; the equal entry as a checked no-write that
// still makes the result; the donor kept alive by the origin of a living
// result; the two refusals of a line that moved, before the request and
// after the writes; the resume after a cut between the write and the
// commit; and the bound on the description of a long path.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// rollbackFixture is a managed switch fixture with a donor line: the donor
// holds a.txt="donor-a" and b.txt="donor-b" below the head, and the site
// holds a.txt="three" (dirty) and b.txt="hand-b" (a hand edit).
type rollbackFixture struct {
	*switchFixture
	donor VersionRef
	hook  func()
}

func newRollbackFixture(t *testing.T) *rollbackFixture {
	t.Helper()
	f, _, _ := newManagedSwitchFixture(t, "clean")
	writeFile(t, f.root, "b.txt", "hand-b")
	return &rollbackFixture{switchFixture: f, donor: donorWith(t, f, "donor", []Change{
		blobChange("a.txt", "donor-a", 0o644), blobChange("b.txt", "donor-b", 0o644),
	})}
}

// request builds the rollback request of the fixture for one path from one
// donor.
func (f *rollbackFixture) request(op OperationID, donor VersionRef, path string) RollbackRequest {
	return RollbackRequest{
		Operation:  op,
		Seat:       f.seat,
		Obligation: f.obligation,
		Owner:      f.owner,
		Copy:       f.state,
		Thread:     ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
		Base:       f.base,
		Donor:      donor,
		Path:       path,
		FrontEnd:   "ui",
		Rules:      Scope{MaxFileBytes: 1 << 20, MaxFiles: 256, MaxDepth: 8, MaxTotalBytes: 1 << 24},
		SaveOp:     "op:save",
	}
}

// approve is the approval front end of the fixture: it approves the exact
// plan with the fixture's consent, grant, capacity and limits. A hook runs
// after the plan and before the approval when the test sets one.
func (f *rollbackFixture) approve(plan SwitchPlan) (RollbackApproval, error) {
	if f.hook != nil {
		f.hook()
	}
	consent, grant := f.approval(plan)
	return RollbackApproval{Consent: consent, Grant: grant, Capacity: f.capacity, Limits: f.limits}, nil
}

// rollback rolls one file back under the fixture's approval.
func (f *rollbackFixture) rollback(op OperationID, donor VersionRef, path string) (RollbackResult, error) {
	return f.seat.RollbackFile(f.t.Context(), f.request(op, donor, path), f.approve)
}

// planScope is the frozen scope of the fixture's requests.
func (f *rollbackFixture) planScope(t *testing.T) ScanScope {
	t.Helper()
	scope, err := f.workspace.FrozenScope(f.request("op:scope", f.donor, "a.txt").Rules, nil)
	requireOK(t, err)
	return scope
}

// rollbackAsModel rolls one file back as a model rollback: the consent is
// the model's, it carries the grant and the call, and the frame binds the
// direct request. A model rollback queues no notice.
func (f *rollbackFixture) rollbackAsModel(op OperationID, donor VersionRef, path string, guard RequestAttempt) (RollbackResult, error) {
	req := f.request(op, donor, path)
	req.FrontEnd = "model"
	return f.seat.RollbackFile(f.t.Context(), req, func(plan SwitchPlan) (RollbackApproval, error) {
		approval, err := f.approve(plan)
		if err != nil {
			return approval, err
		}
		// The direct request rides in the write grant, the consent's
		// grant and the call: the guard only repeats it.
		approval.Grant.Request = guard
		grant := approval.Grant
		approval.Consent.Principal = "model"
		approval.Consent.ModelGrant = &grant
		approval.Consent.Call = &ToolCall{CallID: "call-1", RegistrationID: "rollback", ToolName: "rollback", Request: guard}
		approval.Guard = &guard
		return approval, nil
	})
}

// manifestOfNode lists the entries of one node by path.
func manifestOfNode(t *testing.T, f *switchFixture, node NodeID) map[string]Entry {
	t.Helper()
	entries, err := f.store.Manifest(t.Context(), node)
	requireOK(t, err)
	out := make(map[string]Entry, len(entries))
	for _, entry := range entries {
		out[entry.Path] = entry.Entry
	}
	return out
}

// requireRollbackReceipt holds the receipt contract of a rollback: N hangs
// on P with the donor and the one path as its origin, every other entry of
// N is the entry of P, and the entry of N at the path is the entry of the
// donor, an absence included.
func requireRollbackReceipt(t *testing.T, f *switchFixture, result RollbackResult, plan SwitchPlan, donor VersionRef, path string) {
	t.Helper()
	if result.Source != plan.Source || result.Node == 0 || result.Node == plan.Source {
		t.Fatalf("the receipt names the source %v and the result %v, want the saved source %v and a new node", result.Source, result.Node, plan.Source)
	}
	node, err := f.store.Node(t.Context(), result.Node)
	requireOK(t, err)
	if node.Parent != plan.Source {
		t.Fatalf("the result %v hangs on %v, want the saved source %v", result.Node, node.Parent, plan.Source)
	}
	if node.Origin.From != donor.NodeID || !slices.Equal(node.Origin.Paths, []string{path}) {
		t.Fatalf("the result %v cites %+v, want the donor %v with [%s]", result.Node, node.Origin, donor.NodeID, path)
	}
	source, result_ := manifestOfNode(t, f, plan.Source), manifestOfNode(t, f, result.Node)
	donorEntries, err := f.store.Manifest(t.Context(), donor.NodeID)
	requireOK(t, err)
	var want Entry
	inDonor := false
	for _, entry := range donorEntries {
		if entry.Path == path {
			want, inDonor = entry.Entry, true
		}
	}
	for name, entry := range source {
		if name == path {
			continue
		}
		if got, ok := result_[name]; !ok || got != entry {
			t.Fatalf("the result changed %q: got %+v held %+v", name, got, entry)
		}
	}
	for name := range result_ {
		if _, ok := source[name]; !ok && name != path {
			t.Fatalf("the result adds %q, which the saved source does not hold", name)
		}
	}
	got, held := result_[path]
	switch {
	case inDonor && !held:
		t.Fatalf("the result lacks %q, want the donor's entry %+v", path, want)
	case !inDonor && held:
		t.Fatalf("the result holds %q as %+v, want the donor's absence", path, got)
	case inDonor && held && got != want:
		t.Fatalf("the result holds %q as %+v, want the donor's entry %+v", path, got, want)
	}
}

// requireNoRollbackRequest holds that nothing of a rollback was recorded:
// no request and no source save.
func requireNoRollbackRequest(t *testing.T, f *switchFixture, op string) {
	t.Helper()
	if countRecords(t, f.store, "switch_request") != 0 || countRecords(t, f.store, "boundary_saved") != 0 {
		t.Fatalf("the refused rollback %q left records behind", op)
	}
	f.requireNoSwitchRequest(t, op)
}

// TestRollbackParentPDonorSAndOnlySelectedPath covers the happy path: the
// working tree at P with a hand-edited b, a taken back from the donor. The
// result hangs on P, a is the donor's a, b is still the hand edit, the head
// of the line moves from P to N, and the description names the donor and
// the path. The refusals around it: a donor that holds nothing at the path
// removes the file instead of emptying it, a directory at the path is
// refused in either tree, a copy on a fixed node is told to create a new
// line first, a live file that is not the saved source's entry refuses the
// write, and nothing at the path in both trees is nothing to take back.
func TestRollbackParentPDonorSAndOnlySelectedPath(t *testing.T) {
	ctx := t.Context()
	t.Run("a taken from the donor keeps the hand-edited sibling", func(t *testing.T) {
		f := newRollbackFixture(t)
		result, err := f.rollback("op:rb", f.donor, "a.txt")
		requireOK(t, err)
		if result.Resumed {
			t.Fatal("a fresh rollback reported a resume")
		}
		if got := f.siteContent(t, "a.txt"); got != "donor-a" {
			t.Fatalf("the site holds a.txt=%q, want the donor's", got)
		}
		if got := f.siteContent(t, "b.txt"); got != "hand-b" {
			t.Fatalf("the site holds b.txt=%q, want the hand edit", got)
		}
		if head := head5(t, f.switchFixture); head != result.Node {
			t.Fatalf("the head of the line is %v, want the result %v", head, result.Node)
		}
		if result.Description != fmt.Sprintf("从 v%d 取回 a.txt", f.donor.NodeID) {
			t.Fatalf("the description is %q", result.Description)
		}
		node, err := f.store.Node(ctx, result.Node)
		requireOK(t, err)
		if node.Desc != (Description{By: ByAuto, Text: result.Description}) {
			t.Fatalf("the result carries %+v, want the rollback's description", node.Desc)
		}
		if frame := rollbackFrame(t, f.switchFixture, "op:rb"); frame.VisibleI.DescriptionText != result.Description {
			t.Fatalf("the published frame carries the description %q, want %q", frame.VisibleI.DescriptionText, result.Description)
		}
		if copy := copyOfLedger(t, f.switchFixture); copy.Generation != 2 || copy.Node != result.Node {
			t.Fatalf("the ledger shows the copy at generation %d at %v", copy.Generation, copy.Node)
		}
		if len(result.Writes) != 1 || result.Writes[0].Path != "a.txt" || result.Writes[0].Action != writeActionReplace {
			t.Fatalf("the rollback wrote %v, want one replace of a.txt", result.Writes)
		}
		plan := SwitchPlan{Source: result.Source}
		requireRollbackReceipt(t, f.switchFixture, result, plan, f.donor, "a.txt")
		if got := manifestOfNode(t, f.switchFixture, result.Node)["b.txt"]; got.Hash != contentHash([]byte("hand-b")) {
			t.Fatalf("the result holds b.txt as %+v, want the hand edit", got)
		}
	})
	t.Run("a model rollback binds its direct request and queues no notice", func(t *testing.T) {
		f := newRollbackFixture(t)
		req := f.request("op:rb", f.donor, "a.txt")
		req.FrontEnd = "model"
		guard := RequestAttempt{HostRunNo: 1, Thread: req.Thread, Round: 1, Attempt: 1}
		_, err := f.seat.RollbackFile(ctx, req, func(plan SwitchPlan) (RollbackApproval, error) {
			approval, err := f.approve(plan)
			if err != nil {
				return approval, err
			}
			// The direct request rides in the write grant, the consent's
			// grant and the call: the guard only repeats it.
			approval.Grant.Request = guard
			grant := approval.Grant
			approval.Consent.Principal = "model"
			approval.Consent.ModelGrant = &grant
			approval.Consent.Call = &ToolCall{CallID: "call-1", RegistrationID: "rollback", ToolName: "rollback", Request: guard}
			approval.Guard = &guard
			return approval, nil
		})
		requireOK(t, err)
		if result := committedOut(t, f.switchFixture, "op:rb:commit"); result.Generation != 2 {
			t.Fatalf("the committed generation is %d", result.Generation)
		}
		commits, _ := commitRecords(t, f.switchFixture)
		if ask := commits["op:rb:commit"]; ask.Bind.GuardQ == nil || *ask.Bind.GuardQ != guard || ask.Bind.Outbox != nil {
			t.Fatalf("the frame binds %+v and queues %+v, want the direct request and no notice", ask.Bind.GuardQ, ask.Bind.Outbox)
		}
	})
	t.Run("a missing entry in the donor removes the file", func(t *testing.T) {
		f := newRollbackFixture(t)
		donor := donorWith(t, f.switchFixture, "empty", []Change{
			{Path: "a.txt", Delete: true}, blobChange("c.txt", "kept", 0o644),
		})
		result, err := f.rollback("op:rb", donor, "a.txt")
		requireOK(t, err)
		if got := f.siteOrAbsent(t, "a.txt"); got != "ABS" {
			t.Fatalf("the site holds a.txt=%q, want it gone", got)
		}
		if _, err := os.Lstat(filepath.Join(f.root, "a.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a.txt is still on the disk: %v", err)
		}
		requireRollbackReceipt(t, f.switchFixture, result, SwitchPlan{Source: result.Source}, donor, "a.txt")
		if _, err := os.Lstat(filepath.Join(f.root, "c.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the rollback brought the donor's c.txt along: %v", err)
		}
	})
	t.Run("a directory at the path is refused in the donor and in the source", func(t *testing.T) {
		for _, where := range []string{"donor", "source"} {
			t.Run(where, func(t *testing.T) {
				f := newRollbackFixture(t)
				donor := f.donor
				if where == "donor" {
					donor = donorWith(t, f.switchFixture, "dir-donor", []Change{blobChange("dir/f.txt", "under", 0o644)})
				} else {
					writeFile(t, f.root, "dir/f.txt", "site")
					donor = donorWith(t, f.switchFixture, "dir-source", []Change{blobChange("dir/f.txt", "donor", 0o644)})
				}
				_, err := f.rollback("op:rb", donor, "dir")
				if !errors.Is(err, ErrUnsupportedPathType) {
					t.Fatalf("the rollback of a directory returned %v, want ErrUnsupportedPathType", err)
				}
				if countRecords(t, f.store, "restore_prepared") != 0 || countRecords(t, f.store, "actual_write") != 0 {
					t.Fatal("the refused rollback prepared or wrote")
				}
				if where == "source" && f.siteContent(t, "dir/f.txt") != "site" {
					t.Fatal("the refused rollback touched the directory")
				}
			})
		}
	})
	t.Run("a copy on a fixed node of the past creates a new line first", func(t *testing.T) {
		f := newRollbackFixture(t)
		moved := commitNode(t, f.store, "op:other-copy", NodeRequest{
			Line: f.line, Parent: f.base.NodeID, Changes: []Change{blobChange("c.txt", "winner", 0o644)},
		})
		_, err := f.rollback("op:rb", f.donor, "a.txt")
		if !errors.Is(err, ErrLineAdvanced) {
			t.Fatalf("the rollback under a moved head returned %v, want ErrLineAdvanced", err)
		}
		requireNoRollbackRequest(t, f.switchFixture, "op:rb")
		if head := head5(t, f.switchFixture); head != moved.ID {
			t.Fatalf("the refused rollback moved the head to %v", head)
		}
	})
	t.Run("a live file that is not the saved source's entry refuses the write", func(t *testing.T) {
		f := newRollbackFixture(t)
		// The hand edit lands after the boundary save and before the
		// approval: the live a is no longer the entry the save read.
		f.hook = func() { writeFile(t, f.root, "a.txt", "edited-after-the-save") }
		_, err := f.rollback("op:rb", f.donor, "a.txt")
		if !errors.Is(err, ErrStaleRead) {
			t.Fatalf("the rollback over a changed file returned %v, want ErrStaleRead", err)
		}
		if countRecords(t, f.store, "restore_prepared") != 0 || countRecords(t, f.store, "actual_write") != 0 {
			t.Fatal("the refused rollback prepared or wrote")
		}
		if got := f.siteContent(t, "a.txt"); got != "edited-after-the-save" {
			t.Fatalf("the refused rollback changed a.txt to %q", got)
		}
	})
	t.Run("a path outside the frozen scope is refused before the request", func(t *testing.T) {
		f := newRollbackFixture(t)
		req := f.request("op:rb", f.donor, "a.txt")
		req.Rules.Excludes = []string{"a.txt"}
		_, err := f.seat.RollbackFile(ctx, req, f.approve)
		if !errors.Is(err, ErrUnsupportedPathType) {
			t.Fatalf("the rollback of an excluded path returned %v, want ErrUnsupportedPathType", err)
		}
		requireNoRollbackRequest(t, f.switchFixture, "op:rb")
	})
}

// TestRollbackEqualEntryZeroWrites covers the entry that is already equal:
// the donor's a is the a the working tree holds. The rollback writes
// nothing, and it still makes the result: a child of the saved source with
// the same tree, the origin of the donor, the head of the line moved to it
// and the generation grown once.
func TestRollbackEqualEntryZeroWrites(t *testing.T) {
	f := newRollbackFixture(t)
	donor := donorWith(t, f.switchFixture, "equal", []Change{blobChange("a.txt", "three", 0o644)})
	before, err := os.Stat(filepath.Join(f.root, "a.txt"))
	requireOK(t, err)
	result, err := f.rollback("op:rb", donor, "a.txt")
	requireOK(t, err)
	if len(result.Writes) != 0 || countRecords(t, f.store, "actual_write") != 0 {
		t.Fatalf("the equal entry wrote %v (%d receipts)", result.Writes, countRecords(t, f.store, "actual_write"))
	}
	after, err := os.Stat(filepath.Join(f.root, "a.txt"))
	requireOK(t, err)
	if !os.SameFile(before, after) || before.ModTime() != after.ModTime() {
		t.Fatal("the equal entry touched the file")
	}
	if result.Node == 0 || result.Node == result.Source || result.Generation != 2 {
		t.Fatalf("the receipt names the result %v of the source %v at generation %d", result.Node, result.Source, result.Generation)
	}
	node, err := f.store.Node(t.Context(), result.Node)
	requireOK(t, err)
	if node.Parent != result.Source || node.Origin.From != donor.NodeID || !slices.Equal(node.Origin.Paths, []string{"a.txt"}) {
		t.Fatalf("the result %+v lost its parent or its origin", node)
	}
	if manifestOf(t, f.switchFixture, nodeTreeHash(t, f.store, result.Node)) != manifestOf(t, f.switchFixture, nodeTreeHash(t, f.store, result.Source)) {
		t.Fatal("the equal entry changed the tree")
	}
	if head := head5(t, f.switchFixture); head != result.Node {
		t.Fatalf("the head of the line is %v, want the result %v", head, result.Node)
	}
}

// TestRollbackNoWriteOriginRetentionAndForkFromDonor covers the equal entry
// and the donor it cites: the rollback writes nothing and still makes the
// result with the origin; the cited donor cannot be deleted and a sweep
// keeps its bytes; and an explicit branch started from the result's origin
// locates the donor and carries the donor's content, the sibling included.
func TestRollbackNoWriteOriginRetentionAndForkFromDonor(t *testing.T) {
	ctx := t.Context()
	f := newRollbackFixture(t)
	donor := donorWith(t, f.switchFixture, "eq2", []Change{
		blobChange("a.txt", "three", 0o644), blobChange("b.txt", "old-donor", 0o644),
	})
	commitNode(t, f.store, "op:next", NodeRequest{
		Line: donor.LineID, Parent: donor.NodeID, Changes: []Change{blobChange("b.txt", "new", 0o644)},
	})
	result, err := f.rollback("op:rb", donor, "a.txt")
	requireOK(t, err)
	if len(result.Writes) != 0 || countRecords(t, f.store, "actual_write") != 0 || result.Generation != 2 {
		t.Fatalf("the equal entry wrote %v (%d receipts) at generation %d", result.Writes, countRecords(t, f.store, "actual_write"), result.Generation)
	}
	node, err := f.store.Node(ctx, result.Node)
	requireOK(t, err)
	if node.Parent != result.Source || node.Origin.From != donor.NodeID || !slices.Equal(node.Origin.Paths, []string{"a.txt"}) {
		t.Fatalf("the result %+v lost its parent or its origin", node)
	}
	if manifestOfNode(t, f.switchFixture, result.Node)["b.txt"].Hash != contentHash([]byte("hand-b")) {
		t.Fatal("the equal rollback took the sibling from the donor")
	}
	if _, err := f.store.Delete(ctx, "gate:delete", DeleteRequest{Nodes: []NodeID{donor.NodeID}}); !errors.Is(err, ErrProtected) {
		t.Fatalf("deleting the cited donor returned %v, want a protected refusal", err)
	}
	if _, err := f.store.Sweep(ctx); err != nil {
		t.Fatalf("the sweep returned %v", err)
	}
	if got := manifestOfNode(t, f.switchFixture, donor.NodeID); len(got) == 0 || got["b.txt"].Hash != contentHash([]byte("old-donor")) {
		t.Fatalf("the cited donor did not survive the sweep: %v", got)
	}
	// An explicit branch from the origin locates the donor: the new line
	// hangs on S and holds S's content, the sibling included.
	fork := commitNode(t, f.store, "gate:branch", NodeRequest{NewLine: "from-origin", Parent: node.Origin.From})
	if fork.Line == f.line || fork.ID == 0 {
		t.Fatalf("the branch from the origin landed on %v", fork.Line)
	}
	forkNode, err := f.store.Node(ctx, fork.ID)
	requireOK(t, err)
	if forkNode.Parent != donor.NodeID {
		t.Fatalf("the branch from the origin hangs on %v, want the donor %v", forkNode.Parent, donor.NodeID)
	}
	forked := manifestOfNode(t, f.switchFixture, fork.ID)
	if forked["b.txt"].Hash != contentHash([]byte("old-donor")) || forked["a.txt"].Hash != contentHash([]byte("three")) {
		t.Fatalf("the branch from the origin holds %v, want the donor's content", forked)
	}
}

// TestRollbackLostRacePublishesTheBackupCandidate covers the rollback that
// loses its line after its writes: the candidate is installed and pinned as
// the backup branch, the separate boundary scan runs, and the terminal frame
// publishes the reserved line, the binding and the generation; the edits
// that landed after the race go into a child of the candidate, the receipt
// still names the candidate, and the winner keeps the source line. A failed
// boundary scan leaves the candidate on its reserved line, the winner
// untouched and the copy where it was, and a retry publishes the same
// candidate.
func TestRollbackLostRacePublishesTheBackupCandidate(t *testing.T) {
	ctx := t.Context()
	t.Run("the loser is published on the reserved line and the later edits go into a child", func(t *testing.T) {
		f := newRollbackFixture(t)
		var winner NodeID
		seam := rollbackBeforeCommit
		t.Cleanup(func() { rollbackBeforeCommit = seam })
		rollbackBeforeCommit = func() {
			head, err := f.workspace.LineHead(ctx, f.line)
			requireOK(t, err)
			winner = commitNode(t, f.store, "op:other-copy", NodeRequest{
				Line: f.line, Parent: head, Changes: []Change{blobChange("c.txt", "winner", 0o644)},
			}).ID
			writeFile(t, f.root, "b.txt", "newer")
		}
		result, err := f.rollback("op:rb", f.donor, "a.txt")
		requireOK(t, err)
		if !result.Forked {
			t.Fatal("the rollback that lost its line reported no fork")
		}
		if head := head5(t, f.switchFixture); head != winner {
			t.Fatalf("the head of the source line is %v, want the winner %v", head, winner)
		}
		if countRecords(t, f.store, "backup_line_pending") != 1 || countRecords(t, f.store, "applied") != 1 {
			t.Fatalf("%d pending records and %d frames", countRecords(t, f.store, "backup_line_pending"), countRecords(t, f.store, "applied"))
		}
		// The receipt names N: a real node on the reserved line, a child of
		// the saved source with the donor as its origin and the rollback's
		// description, holding the pinned candidate's tree.
		pinned := rollbackPinnedCandidate(t, f.switchFixture, "op:rb")
		n, err := f.store.Node(ctx, result.ResultNode)
		requireOK(t, err)
		if result.ResultNode == 0 || result.ResultNode == result.Source || n.Parent != result.Source ||
			n.Origin.From != f.donor.NodeID || !slices.Equal(n.Origin.Paths, []string{"a.txt"}) {
			t.Fatalf("the receipt names %+v, want a child of the saved source taken from the donor", n)
		}
		if nodeTreeHash(t, f.store, n.ID) != pinned.Tree {
			t.Fatalf("the published candidate is not the pinned one: %s, want %s", nodeTreeHash(t, f.store, n.ID), pinned.Tree)
		}
		if n.Line != result.Line || n.Desc.Text != fmt.Sprintf("从 v%d 取回 a.txt", f.donor.NodeID) {
			t.Fatalf("the candidate sits on line %v with the description %q", n.Line, n.Desc.Text)
		}
		if result.Generation != 2 || result.Line == f.line || result.Node == 0 {
			t.Fatalf("the receipt names line %v at node %v, generation %d, want the reserved line at generation 2", result.Line, result.Node, result.Generation)
		}
		// The edits that landed after the race are a child of the candidate;
		// the copy shows that child on the reserved line.
		bound, err := f.store.Node(ctx, result.Node)
		requireOK(t, err)
		if bound.Parent != n.ID {
			t.Fatalf("the copy is bound to %v (parent %v), want a child of the candidate %v", result.Node, bound.Parent, n.ID)
		}
		shown := manifestOfNode(t, f.switchFixture, result.Node)
		if shown["a.txt"].Hash != contentHash([]byte("donor-a")) || shown["b.txt"].Hash != contentHash([]byte("newer")) {
			t.Fatalf("the published child holds %v, want the donor's a and the later b", shown)
		}
		if copy := copyOfLedger(t, f.switchFixture); copy.Generation != 2 || copy.Line != result.Line || copy.Node != result.Node {
			t.Fatalf("the ledger shows the copy at generation %d on line %v at %v", copy.Generation, copy.Line, copy.Node)
		}
		ledger, err := f.workspace.ReadLedger(ctx)
		requireOK(t, err)
		for _, holder := range ledger.Pending {
			if strings.HasPrefix(holder.Op, "op:rb") {
				t.Fatalf("the published fork still holds %s %q as pending work", holder.Kind, holder.Op)
			}
		}
		// The candidate is a real root: a sweep keeps its tree.
		hash, err := parseHash(pinned.Tree)
		requireOK(t, err)
		if _, err := f.store.Sweep(ctx); err != nil {
			t.Fatalf("the sweep returned %v", err)
		}
		if _, err := os.Stat(f.store.objectPath(hash)); err != nil {
			t.Fatalf("the sweep took the candidate's tree: %v", err)
		}
		// A retry answers with the published result and publishes nothing again.
		rollbackBeforeCommit = nil
		again, err := f.rollback("op:rb", f.donor, "a.txt")
		requireOK(t, err)
		if !again.Forked || again.ResultNode != n.ID || again.Node != result.Node || again.Generation != 2 {
			t.Fatalf("the retry answered %+v, want the published fork", again)
		}
		if countRecords(t, f.store, "backup_line_pending") != 1 || countRecords(t, f.store, "applied") != 1 {
			t.Fatalf("the retry published again: %d pending records, %d frames", countRecords(t, f.store, "backup_line_pending"), countRecords(t, f.store, "applied"))
		}
	})
	t.Run("a failed boundary scan leaves the candidate retrievable and the winner untouched", func(t *testing.T) {
		f := newRollbackFixture(t)
		var winner NodeID
		seam, tree := rollbackBeforeCommit, openLiveTree
		t.Cleanup(func() { rollbackBeforeCommit, openLiveTree = seam, tree })
		rollbackBeforeCommit = func() {
			head, err := f.workspace.LineHead(ctx, f.line)
			requireOK(t, err)
			winner = commitNode(t, f.store, "op:other-copy", NodeRequest{
				Line: f.line, Parent: head, Changes: []Change{blobChange("c.txt", "winner", 0o644)},
			}).ID
			openLiveTree = func(string) (liveTree, error) { return nil, errors.New("the boundary scan could not open the tree") }
		}
		_, err := f.rollback("op:rb", f.donor, "a.txt")
		if err == nil || !strings.Contains(err.Error(), "boundary scan could not open") {
			t.Fatalf("the rollback under a failed boundary scan returned %v, want the scan's failure", err)
		}
		openLiveTree = tree
		if countRecords(t, f.store, "backup_line_pending") != 1 || countRecords(t, f.store, "applied") != 0 {
			t.Fatalf("%d pending records and %d frames", countRecords(t, f.store, "backup_line_pending"), countRecords(t, f.store, "applied"))
		}
		k := rollbackPinnedBranch(t, f.switchFixture, "op:rb")
		if k == 0 || k == f.base.NodeID {
			t.Fatalf("the pending branch pins %v, want the installed candidate", k)
		}
		candidate, err := f.store.Node(ctx, k)
		requireOK(t, err)
		if candidate.Parent == 0 || candidate.Origin.From != f.donor.NodeID {
			t.Fatalf("the installed candidate is %+v", candidate)
		}
		if head := head5(t, f.switchFixture); head != winner {
			t.Fatalf("the failed scan moved the source line to %v, want the winner %v", head, winner)
		}
		if copy := copyOfLedger(t, f.switchFixture); copy.Generation != 1 || copy.Node != f.base.NodeID {
			t.Fatalf("the failed scan moved the copy to generation %d at %v", copy.Generation, copy.Node)
		}
		// The retry repeats the scan alone and publishes the same candidate.
		rollbackBeforeCommit = nil
		result, err := f.rollback("op:rb", f.donor, "a.txt")
		requireOK(t, err)
		if !result.Forked || result.ResultNode != k || result.Generation != 2 {
			t.Fatalf("the retry published %+v, want the pinned candidate %v", result, k)
		}
		if countRecords(t, f.store, "backup_line_pending") != 1 || countRecords(t, f.store, "applied") != 1 {
			t.Fatalf("the retry wrote %d pending records and %d frames, want 1 and 1", countRecords(t, f.store, "backup_line_pending"), countRecords(t, f.store, "applied"))
		}
	})
}

// rollbackFrame returns the switch_commit frame of a rollback operation.
func rollbackFrame(t *testing.T, f *switchFixture, op string) SwitchCommitAsk {
	t.Helper()
	commits, _ := commitRecords(t, f)
	ask, ok := commits[op+":commit"]
	if !ok {
		t.Fatalf("the rollback %q has no commit frame", op)
	}
	return ask
}

// rollbackPinnedBranch returns the after-image the pending branch of a
// rollback operation pinned.
func rollbackPinnedBranch(t *testing.T, f *switchFixture, op string) NodeID {
	t.Helper()
	var found []BackupLinePendingAsk
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		for key, stored := range idx.receipts {
			if stored.kind != "backup_line_pending" {
				continue
			}
			var ask BackupLinePendingAsk
			if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
				return err
			}
			t.Logf("backup_line_pending %s/%s: captureOp=%q owner=%q k=%v spare=%v", key.op, key.step, ask.CaptureOp, ask.OwnerKind, ask.K, ask.SpareLine)
			found = append(found, ask)
		}
		return nil
	}))
	for _, ask := range found {
		if ask.CaptureOp == OperationID(op+":prepare") {
			return ask.K
		}
	}
	t.Fatalf("the rollback %q has no pending branch among %d", op, len(found))
	return 0
}

// rollbackPinnedCandidate returns the private candidate the preparation of
// a rollback operation pinned.
func rollbackPinnedCandidate(t *testing.T, f *switchFixture, op string) NodeImage {
	t.Helper()
	var ask RestorePreparedAsk
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		return decodeCanonicalShape(idx.receipts[receiptKey{op + ":prepare", "restore_prepared"}].ask, &ask)
	}))
	if ask.ResultI == nil {
		t.Fatal("the preparation pins no candidate")
	}
	return *ask.ResultI
}

// TestRollbackCutAfterWritingResult covers the cut between the write of a
// and the commit of the result. After the reopen the rollback resumes from
// the log: the saved source is not scanned again, the durable receipt of a
// answers for the write, only a is checked against the result, and the
// same candidate is published as a child of P with the donor as its origin.
func TestRollbackCutAfterWritingResult(t *testing.T) {
	ctx := t.Context()
	f := newRollbackFixture(t)
	// The first attempt planned and applied the rollback and stopped there:
	// the write of a is durable, the result is not committed.
	req := f.request("op:rb", f.donor, "a.txt")
	plan, err := f.seat.PlanSwitch(ctx, req.switchRequest())
	requireOK(t, err)
	apply := f.applyRequest(plan)
	outcome, err := f.seat.ApplySwitch(ctx, apply)
	requireOK(t, err)
	if !outcome.Prepared || len(outcome.Writes) != 1 {
		t.Fatalf("fixture: the first attempt prepared %t with %d writes", outcome.Prepared, len(outcome.Writes))
	}
	pinned := rollbackPinnedCandidate(t, f.switchFixture, "op:rb")
	saves := countRecords(t, f.store, "boundary_saved")
	requireOK(t, f.seat.Release(ctx))
	requireOK(t, f.workspace.Close())
	// A hand edit lands on the site while nobody is bound to it.
	writeFile(t, f.root, "b.txt", "edited-while-down")
	reopened, err := OpenWorkspace(ctx, WorkspaceConfig{
		RepositoryPath: f.repo, RootRegistryPath: f.registryPath, WorkspacePath: f.root,
		Project: operationProject, StoreNamespace: "ns", ThreadID: "th-1",
	})
	requireOK(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	seat, err := reopened.Acquire(ctx, AdmissionRequest{
		CopyID: "copy-1", Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}, Mode: "write",
	})
	requireOK(t, err)
	t.Cleanup(func() { _ = seat.Release(ctx) })
	req.Seat = seat
	f.seat = seat
	f.workspace = reopened
	result, err := seat.RollbackFile(ctx, req, f.approve)
	requireOK(t, err)
	if !result.Resumed {
		t.Fatal("the resumed rollback did not report the resume")
	}
	if result.Source != plan.Source || result.Node == 0 || result.Generation != 2 {
		t.Fatalf("the resumed receipt names the source %v, the result %v and generation %d", result.Source, result.Node, result.Generation)
	}
	requireRollbackReceipt(t, f.switchFixture, result, plan, f.donor, "a.txt")
	if again := rollbackPinnedCandidate(t, f.switchFixture, "op:rb"); again.Tree != pinned.Tree {
		t.Fatalf("the resume published another candidate than the pinned one: %+v, want %+v", again, pinned)
	}
	if got := manifestOf(t, f.switchFixture, pinned.Tree); got != "[a.txt=donor-a(7) b.txt=hand-b(6)]" {
		t.Fatalf("the published candidate is %s, want the saved source with a.txt replaced", got)
	}
	if got := f.siteContent(t, "b.txt"); got != "edited-while-down" {
		t.Fatalf("the resume rewrote the sibling: b.txt=%q", got)
	}
	if countRecords(t, f.store, "boundary_saved") != saves || countRecords(t, f.store, "restore_prepared") != 1 ||
		countRecords(t, f.store, "actual_write") != 1 || countRecords(t, f.store, "switch_commit") != 1 {
		t.Fatalf("the resume rescanned or rewrote: %d saves, %d preparations, %d writes, %d commits",
			countRecords(t, f.store, "boundary_saved"), countRecords(t, f.store, "restore_prepared"),
			countRecords(t, f.store, "actual_write"), countRecords(t, f.store, "switch_commit"))
	}
	if head := head5(t, f.switchFixture); head != result.Node {
		t.Fatalf("the head of the line is %v, want the result %v", head, result.Node)
	}
	node, err := f.store.Node(ctx, result.Node)
	requireOK(t, err)
	if node.Desc.Text != fmt.Sprintf("从 v%d 取回 a.txt", f.donor.NodeID) {
		t.Fatalf("the resumed result carries the description %q", node.Desc.Text)
	}
}

// TestRollbackLongPathDescriptionBounded covers the description of a long
// path: the rollback of a legal path is never refused because its
// description does not fit, the description stays within 256 code points
// without cutting a multi-byte character, and the origin keeps the whole
// path byte for byte.
func TestRollbackLongPathDescriptionBounded(t *testing.T) {
	ctx := t.Context()
	component := strings.Repeat("c", 130)
	multi := strings.Repeat("é", 120)
	d70, e70, f70, g70, h70 := strings.Repeat("d", 70), strings.Repeat("e", 70), strings.Repeat("f", 70),
		strings.Repeat("g", 70), strings.Repeat("h", 70)
	cases := []struct {
		name    string
		path    string
		cut     bool
		display string
	}{
		{"two long components", component + "/" + component, true, ""},
		{"three long multi-byte components", multi + "/" + multi + "/" + multi, true, ""},
		{"five components lose their middle", strings.Join([]string{d70, e70, f70, g70, h70}, "/"), false, d70 + "/" + e70 + "/…/" + h70},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newRollbackFixture(t)
			donor := donorWith(t, f.switchFixture, "long", []Change{blobChange(c.path, "far", 0o644)})
			result, err := f.rollback("op:rb", donor, c.path)
			requireOK(t, err)
			prefix := fmt.Sprintf("从 v%d 取回 ", donor.NodeID)
			if !utf8.ValidString(result.Description) || utf8.RuneCountInString(result.Description) > maxDescriptionCodePoints {
				t.Fatalf("the description is %d code points of valid UTF-8 %t", utf8.RuneCountInString(result.Description), utf8.ValidString(result.Description))
			}
			if !strings.HasPrefix(result.Description, prefix) {
				t.Fatalf("the description %q does not name the donor", result.Description)
			}
			display := strings.TrimPrefix(result.Description, prefix)
			if c.cut {
				if !strings.HasSuffix(display, "…") || utf8.RuneCountInString(result.Description) != maxDescriptionCodePoints {
					t.Fatalf("the long path %d code points long was not cut to the bound: %q", utf8.RuneCountInString(c.path), display)
				}
				if kept := strings.TrimSuffix(display, "…"); kept != "" && !strings.HasPrefix(c.path, kept) {
					t.Fatalf("the display %q is not the head of the path by whole code points", display)
				}
			} else if display != c.display {
				t.Fatalf("the display is %q, want %q", display, c.display)
			}
			node, err := f.store.Node(ctx, result.Node)
			requireOK(t, err)
			if len(node.Origin.Paths) != 1 || node.Origin.Paths[0] != c.path {
				t.Fatalf("the origin keeps %q, want the whole path", node.Origin.Paths)
			}
			if got := f.siteContent(t, c.path); got != "far" {
				t.Fatalf("the site holds %q", got)
			}
		})
	}
	t.Run("a path that fits keeps its components", func(t *testing.T) {
		f := newRollbackFixture(t)
		donor := donorWith(t, f.switchFixture, "short", []Change{blobChange("notes/deep/a.txt", "short", 0o644)})
		result, err := f.rollback("op:rb", donor, "notes/deep/a.txt")
		requireOK(t, err)
		if want := fmt.Sprintf("从 v%d 取回 notes/deep/a.txt", donor.NodeID); result.Description != want {
			t.Fatalf("the description is %q, want %q", result.Description, want)
		}
	})
	t.Run("the display rule", func(t *testing.T) {
		cases := []struct {
			path   string
			budget int
			want   string
		}{
			{"a/b.txt", 20, "a/b.txt"},
			{"a/b/c/d.txt", 20, "a/b/c/d.txt"},
			{"a/b/c/d/e.txt", 13, "a/b/c/d/e.txt"},
			{"a/b/c/d/e.txt", 12, "a/b/…/e.txt"},
			{"a/b/c/d.txt", 8, "a/b/…/d…"},
			{"éééééééééé", 10, "éééééééééé"},
			{"éééééééééé", 5, "éééé…"},
			{"éééééééééé", 1, "…"},
			{"aaaa/bbbb/cccc/dddd/eeee", 24, "aaaa/bbbb/cccc/dddd/eeee"},
			{"aaaa/bbbb/cccc/dddd/eeee", 17, "aaaa/bbbb/…/eeee"},
			{"aaaa/bbbb/cccc/dddd/eeee", 13, "aaaa/bbbb/…/…"},
			{"aaaa/bbbb/cccc/dddd/eeee", 11, "aaaa/bbbb/…"},
			{"aaaa/bbbb/cccc/dddd/eeee", 6, "aaaa/…"},
		}
		for _, c := range cases {
			if got := rollbackDisplayPath(c.path, c.budget); got != c.want || !utf8.ValidString(got) {
				t.Fatalf("rollbackDisplayPath(%q, %d) = %q, want %q", c.path, c.budget, got, c.want)
			}
		}
	})
}

// TestRollbackReadsOnlyTheSelectedPathFromTheDonor covers the reads of a
// rollback: after the boundary save only p is looked up in the donor and in
// the saved source. An object of the donor's sibling that is not there does
// not stop the rollback of p, and nothing of the donor but p is read.
func TestRollbackReadsOnlyTheSelectedPathFromTheDonor(t *testing.T) {
	ctx := t.Context()
	f := newRollbackFixture(t)
	// The donor's sibling object is taken away once the plan is recorded
	// and before the approval: the application and the commit that follow
	// read the donor by the selected path alone, so nothing misses it.
	path := f.store.objectPath(manifestOfNode(t, f.switchFixture, f.donor.NodeID)["b.txt"].Hash)
	f.hook = func() { requireOK(t, os.Rename(path, path+".held")) }
	t.Cleanup(func() { _ = os.Rename(path+".held", path) })
	result, err := f.rollback("op:rb", f.donor, "a.txt")
	requireOK(t, err)
	// The rows of the plan are built from the donor's selected path alone
	// as well: read again with the sibling still away, they name a.txt only.
	req := f.request("op:rows", f.donor, "a.txt")
	req.Operation = "op:rb"
	plan, err := f.seat.PlanSwitch(ctx, req.switchRequest())
	requireOK(t, err)
	target, err := f.workspace.switchTargetEntries(ctx, plan)
	requireOK(t, err)
	rows, err := f.workspace.buildSwitchRows(ctx, f.seat, plan, target)
	requireOK(t, err)
	if len(target) != 1 || target[0].Path != "a.txt" || len(rows) != 1 || rows[0].path != "a.txt" {
		t.Fatalf("the plan reads %v and builds %v, want a.txt alone", target, rows)
	}
	// The sibling comes back before the fixture's handle reads the store.
	requireOK(t, os.Rename(path+".held", path))
	f.hook = nil
	requireRollbackReceipt(t, f.switchFixture, result, SwitchPlan{Source: result.Source}, f.donor, "a.txt")
	if got := f.siteContent(t, "a.txt"); got != "donor-a" {
		t.Fatalf("the site holds a.txt=%q", got)
	}
	if got := f.siteContent(t, "b.txt"); got != "hand-b" {
		t.Fatalf("the site holds b.txt=%q, want the hand edit", got)
	}
}

// TestRollbackDescriptionIsRightFromTheStart covers the description of the
// result: the exact text from the first revision on, in the private
// candidate and in the published frame, shortened only when it does not
// fit. A retry after the frame, or after a cut between the preparation and
// the frame, answers with the committed or the same candidate and never
// leaves the result without its description.
func TestRollbackDescriptionIsRightFromTheStart(t *testing.T) {
	ctx := t.Context()
	p := "x/y/z/a.md"
	t.Run("a fitting path is kept whole and the frame carries the text", func(t *testing.T) {
		f := newRollbackFixture(t)
		donor := donorWith(t, f.switchFixture, "four", []Change{blobChange(p, "new-value", 0o750), blobChange("b.txt", "not-me", 0o644)})
		result, err := f.rollback("op:desc", donor, p)
		requireOK(t, err)
		want := fmt.Sprintf("从 v%d 取回 x/y/z/a.md", donor.NodeID)
		node, err := f.store.Node(ctx, result.Node)
		requireOK(t, err)
		if result.Description != want || node.Desc != (Description{By: ByAuto, Text: want}) {
			t.Fatalf("the description is %q and the node carries %+v, want %q", result.Description, node.Desc, want)
		}
		if frame := rollbackFrame(t, f.switchFixture, "op:desc"); frame.VisibleI.DescriptionText != want {
			t.Fatalf("the published frame carries %q, want %q", frame.VisibleI.DescriptionText, want)
		}
		if countRecords(t, f.store, "describe") != 0 {
			t.Fatalf("%d describe records followed the frame", countRecords(t, f.store, "describe"))
		}
		info, err := os.Stat(filepath.Join(f.root, p))
		requireOK(t, err)
		if info.Mode().Perm() != 0o750 {
			t.Fatalf("the file holds mode %o, want the donor's 750", info.Mode().Perm())
		}
	})
	t.Run("a retry after the frame answers with the committed result", func(t *testing.T) {
		f := newRollbackFixture(t)
		req := f.request("op:commit", f.donor, "a.txt")
		plan, err := f.seat.PlanSwitch(ctx, req.switchRequest())
		requireOK(t, err)
		apply := f.applyRequest(plan)
		outcome, err := f.seat.ApplySwitch(ctx, apply)
		requireOK(t, err)
		committed, err := f.seat.CommitSwitch(ctx, commitRequest(f.switchFixture, plan, outcome, apply))
		requireOK(t, err)
		before, err := f.store.Node(ctx, committed.Node)
		requireOK(t, err)
		again, err := f.rollback(req.Operation, f.donor, req.Path)
		requireOK(t, err)
		after, err := f.store.Node(ctx, committed.Node)
		requireOK(t, err)
		if before.Desc.Text == "" || before.Desc != after.Desc || again.Node != committed.Node || again.ResultNode != committed.Node {
			t.Fatalf("the retry answered %+v; the description went from %+v to %+v", again, before.Desc, after.Desc)
		}
		if countRecords(t, f.store, "switch_commit") != 1 || copyOfLedger(t, f.switchFixture).Generation != 2 {
			t.Fatalf("the retry committed again: %d frames, generation %d", countRecords(t, f.store, "switch_commit"), copyOfLedger(t, f.switchFixture).Generation)
		}
	})
	t.Run("a cut before the frame publishes the same described candidate", func(t *testing.T) {
		f := newRollbackFixture(t)
		req := f.request("op:cut", f.donor, "a.txt")
		plan, err := f.seat.PlanSwitch(ctx, req.switchRequest())
		requireOK(t, err)
		_, err = f.seat.ApplySwitch(ctx, f.applyRequest(plan))
		requireOK(t, err)
		pinned := rollbackPinnedCandidate(t, f.switchFixture, "op:cut")
		want := fmt.Sprintf("从 v%d 取回 a.txt", f.donor.NodeID)
		if pinned.DescriptionText != want {
			t.Fatalf("the private candidate carries the description %q, want %q", pinned.DescriptionText, want)
		}
		result, err := f.rollback(req.Operation, f.donor, req.Path)
		requireOK(t, err)
		if !result.Resumed || result.Node == 0 {
			t.Fatalf("the resumed rollback answered %+v", result)
		}
		node, err := f.store.Node(ctx, result.Node)
		requireOK(t, err)
		if node.Desc.Text != want || nodeTreeHash(t, f.store, node.ID) != pinned.Tree {
			t.Fatalf("the resumed result carries %q and the tree %s", node.Desc.Text, nodeTreeHash(t, f.store, node.ID))
		}
	})
}

// TestRollbackEqualAbsenceAndPreparedRetry covers the equal absence and
// the retries that start from a preparation that is already durable: a
// path absent from both trees is an equal absence that still makes the
// result with zero writes; an equal regular entry resumes without a write;
// an entry that was prepared but not written is written with the donor's
// bytes and mode.
func TestRollbackEqualAbsenceAndPreparedRetry(t *testing.T) {
	ctx := t.Context()
	t.Run("a path absent from both trees is an equal absence", func(t *testing.T) {
		f := newRollbackFixture(t)
		requireOK(t, os.Remove(filepath.Join(f.root, "a.txt")))
		donor := donorWith(t, f.switchFixture, "nothing", []Change{{Path: "a.txt", Delete: true}, blobChange("c.txt", "donor-c", 0o644)})
		result, err := f.rollback("op:rb", donor, "a.txt")
		requireOK(t, err)
		node, err := f.store.Node(t.Context(), result.Node)
		requireOK(t, err)
		if result.Node == 0 || result.Node == result.Source || node.Parent != result.Source || node.Origin.From != donor.NodeID ||
			!slices.Equal(node.Origin.Paths, []string{"a.txt"}) || result.Generation != 2 {
			t.Fatalf("the equal absence produced %+v at generation %d, want a child of the saved source with the donor as its origin", node, result.Generation)
		}
		if len(result.Writes) != 0 || countRecords(t, f.store, "actual_write") != 0 {
			t.Fatalf("the equal absence wrote %v", result.Writes)
		}
		if nodeTreeHash(t, f.store, result.Node) != nodeTreeHash(t, f.store, result.Source) {
			t.Fatal("the equal absence changed the tree")
		}
		if _, err := os.Lstat(filepath.Join(f.root, "a.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the equal absence created a.txt: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(f.root, "c.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the equal absence brought the donor's c.txt along: %v", err)
		}
	})
	t.Run("a prepared equal entry resumes without a write", func(t *testing.T) {
		f := newRollbackFixture(t)
		donor := donorWith(t, f.switchFixture, "eq", []Change{blobChange("a.txt", "three", 0o644)})
		req := f.request("op:eq", donor, "a.txt")
		plan, err := f.seat.PlanSwitch(ctx, req.switchRequest())
		requireOK(t, err)
		outcome, err := f.seat.ApplySwitch(ctx, f.applyRequest(plan))
		requireOK(t, err)
		if len(outcome.Writes) != 0 {
			t.Fatalf("fixture: the equal entry wrote %v", outcome.Writes)
		}
		result, err := f.rollback(req.Operation, donor, req.Path)
		requireOK(t, err)
		if !result.Resumed || result.Node == 0 || result.Node == result.Source || result.Generation != 2 || len(result.Writes) != 0 ||
			countRecords(t, f.store, "actual_write") != 0 {
			t.Fatalf("the resumed equal entry answered %+v with %d writes", result, countRecords(t, f.store, "actual_write"))
		}
		node, err := f.store.Node(ctx, result.Node)
		requireOK(t, err)
		if node.Origin.From != donor.NodeID || node.Parent != result.Source {
			t.Fatalf("the resumed result is %+v", node)
		}
	})
	t.Run("a prepared unwritten entry is written with the donor's bytes and mode", func(t *testing.T) {
		f := newRollbackFixture(t)
		req := f.request("op:prepare", f.donor, "a.txt")
		plan, err := f.seat.PlanSwitch(ctx, req.switchRequest())
		requireOK(t, err)
		apply := f.applyRequest(plan)
		target, err := f.workspace.verifySwitchTarget(ctx, plan.Target.NodeID)
		requireOK(t, err)
		rows, err := f.workspace.switchRowsFromPlan(ctx, plan, target)
		requireOK(t, err)
		reservations, err := f.workspace.reserveSwitchCapacity(ctx, apply, rows, nil)
		requireOK(t, err)
		_, err = f.workspace.commitRestorePrepared(ctx, apply, rows, reservations, nil)
		requireOK(t, err)
		result, err := f.rollback(req.Operation, f.donor, req.Path)
		requireOK(t, err)
		if !result.Resumed || result.Node == 0 || result.Node == result.Source || result.Generation != 2 || len(result.Writes) != 1 {
			t.Fatalf("the resumed entry answered %+v with %d writes", result, len(result.Writes))
		}
		if got := f.siteContent(t, "a.txt"); got != "donor-a" {
			t.Fatalf("the resumed entry wrote a.txt=%q, want the donor's bytes", got)
		}
		requireRollbackReceipt(t, f.switchFixture, result, plan, f.donor, "a.txt")
	})
}

// lineIDs lists the IDs of the lines a store lists.
func lineIDs(lines []LineInfo) []LineID {
	ids := make([]LineID, 0, len(lines))
	for _, line := range lines {
		ids = append(ids, line.ID)
	}
	slices.Sort(ids)
	return ids
}

// rollbackThreadExpectation returns the expectation a ledger records for one thread.
func rollbackThreadExpectation(ledger LedgerState, thread ThreadRef) (Expectation, bool) {
	for _, summary := range ledger.Threads {
		if summary.Namespace == thread.StoreNamespace && summary.ThreadID == thread.ThreadID {
			return summary.Expectation, true
		}
	}
	return Expectation{}, false
}

// TestRollbackLostRaceKeepsTheSpareLinePrivateUntilTheFrame covers the
// pending branch of a rollback that lost its line and then failed its
// boundary scan: the candidate is a node that stays retrievable and pinned,
// but the reserved spare line is not published before the terminal frame -
// it is not listed, nobody commits on it, the copy stays where it was and
// the winner keeps its head. The retry publishes the line once, with the
// pinned candidate and not one rebuilt from the p of today. One step later
// a peer may commit on the published line, and a further retry answers from
// the frame without replacing that head.
func TestRollbackLostRaceKeepsTheSpareLinePrivateUntilTheFrame(t *testing.T) {
	ctx := t.Context()
	f := newRollbackFixture(t)
	before, err := f.store.Lines(ctx)
	requireOK(t, err)
	var winner NodeID
	seam, tree := rollbackBeforeCommit, openLiveTree
	t.Cleanup(func() { rollbackBeforeCommit, openLiveTree = seam, tree })
	rollbackBeforeCommit = func() {
		head, err := f.workspace.LineHead(ctx, f.line)
		requireOK(t, err)
		winner = commitNode(t, f.store, "op:other-copy", NodeRequest{
			Line: f.line, Parent: head, Changes: []Change{blobChange("c.txt", "winner", 0o644)},
		}).ID
		openLiveTree = func(string) (liveTree, error) { return nil, errors.New("the boundary scan could not open the tree") }
	}
	_, err = f.rollback("op:rb", f.donor, "a.txt")
	if err == nil || !strings.Contains(err.Error(), "boundary scan could not open") {
		t.Fatalf("the rollback under a failed boundary scan returned %v, want the scan's failure", err)
	}
	openLiveTree = tree
	rollbackBeforeCommit = nil
	// The candidate is a node, retrievable and pinned, on a line nobody can
	// see or write: the store lists what it listed before, and a commit on
	// the reserved line is refused.
	k := rollbackPinnedBranch(t, f.switchFixture, "op:rb")
	candidate, err := f.store.Node(ctx, k)
	requireOK(t, err)
	after, err := f.store.Lines(ctx)
	requireOK(t, err)
	if !slices.Equal(lineIDs(before), lineIDs(after)) {
		t.Fatalf("the failed scan published a line: before %v after %v", before, after)
	}
	if _, err := f.store.CommitNode(ctx, "op:peer", NodeRequest{
		Line: candidate.Line, Parent: k, Changes: []Change{blobChange("peer", "peer", 0o644)},
	}); err == nil {
		t.Fatalf("a peer committed on the unpublished spare line %v", candidate.Line)
	}
	if _, err := f.store.Delete(ctx, "op:delete-candidate", DeleteRequest{Nodes: []NodeID{k}}); !errors.Is(err, ErrProtected) {
		t.Fatalf("deleting the pinned candidate returned %v, want a protected refusal", err)
	}
	if copy := copyOfLedger(t, f.switchFixture); copy.Generation != 1 || copy.Node != f.base.NodeID {
		t.Fatalf("the failed scan moved the copy to generation %d at %v", copy.Generation, copy.Node)
	}
	if head := head5(t, f.switchFixture); head != winner {
		t.Fatalf("the failed scan moved the source line to %v, want the winner %v", head, winner)
	}
	// Today's p changes and the tree is swept: the retry publishes the
	// pinned candidate as it was, never one rebuilt from the p of today.
	pinned := rollbackPinnedCandidate(t, f.switchFixture, "op:rb")
	writeFile(t, f.root, "a.txt", "today")
	if _, err := f.store.Sweep(ctx); err != nil {
		t.Fatalf("the sweep returned %v", err)
	}
	result, err := f.rollback("op:rb", f.donor, "a.txt")
	requireOK(t, err)
	if !result.Forked || result.ResultNode != k || result.Generation != 2 || result.Line != candidate.Line {
		t.Fatalf("the retry published %+v, want the pinned candidate %v on the reserved line %v", result, k, candidate.Line)
	}
	if nodeTreeHash(t, f.store, k) != pinned.Tree {
		t.Fatal("the retry rebuilt the candidate from the p of today")
	}
	lines, err := f.store.Lines(ctx)
	requireOK(t, err)
	var spare *LineInfo
	for i := range lines {
		if lines[i].ID == result.Line {
			spare = &lines[i]
		}
	}
	if spare == nil || spare.Head != result.Node || spare.Name == "" {
		t.Fatalf("the published spare is %+v, want the head at %v", spare, result.Node)
	}
	if copy := copyOfLedger(t, f.switchFixture); copy.Generation != 2 || copy.Line != result.Line || copy.Node != result.Node {
		t.Fatalf("the ledger shows the copy at generation %d on line %v at %v", copy.Generation, copy.Line, copy.Node)
	}
	if head := head5(t, f.switchFixture); head != winner {
		t.Fatalf("the retry moved the source line to %v, want the winner %v", head, winner)
	}
	if countRecords(t, f.store, "backup_line_pending") != 1 || countRecords(t, f.store, "applied") != 1 {
		t.Fatalf("%d pending records and %d frames, want 1 and 1", countRecords(t, f.store, "backup_line_pending"), countRecords(t, f.store, "applied"))
	}
	// One step later: a peer commits on the published line, and a further
	// retry answers from the frame without replacing that head.
	peer, err := f.store.CommitNode(ctx, "op:peer", NodeRequest{
		Line: result.Line, Parent: result.Node, Changes: []Change{blobChange("peer", "peer", 0o644)},
	})
	requireOK(t, err)
	again, err := f.rollback("op:rb", f.donor, "a.txt")
	requireOK(t, err)
	if again.Node != result.Node || again.ResultNode != k || !again.Forked {
		t.Fatalf("the retry after the peer's commit answered %+v, want the published fork", again)
	}
	if head, err := f.workspace.LineHead(ctx, result.Line); err != nil || head != peer.ID {
		t.Fatalf("the spare line's head is %v (%v), want the peer's %v", head, err, peer.ID)
	}
}

// TestRollbackLostRaceBindsTheActorAndQueuesTheNotice covers the frame that
// publishes a rollback that lost its line: the copy and the expectation of
// the thread that asked move together, and a UI rollback queues its notice
// in the same frame - one notice, found by the delivery lane's fold, with
// the facts of the binding it landed in; a retry queues nothing again. A
// model rollback moves the expectation and queues no notice.
func TestRollbackLostRaceBindsTheActorAndQueuesTheNotice(t *testing.T) {
	ctx := t.Context()
	thread := ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}
	race := func(t *testing.T, f *rollbackFixture) {
		seam := rollbackBeforeCommit
		t.Cleanup(func() { rollbackBeforeCommit = seam })
		rollbackBeforeCommit = func() {
			head, err := f.workspace.LineHead(ctx, f.line)
			requireOK(t, err)
			commitNode(t, f.store, "op:other-copy", NodeRequest{
				Line: f.line, Parent: head, Changes: []Change{blobChange("c.txt", "winner", 0o644)},
			})
			writeFile(t, f.root, "b.txt", "newer")
		}
	}
	t.Run("a UI fork moves the expectation and queues its notice in the frame", func(t *testing.T) {
		f := newRollbackFixture(t)
		race(t, f)
		result, err := f.rollback("op:rb", f.donor, "a.txt")
		requireOK(t, err)
		if !result.Forked {
			t.Fatal("the rollback that lost its line reported no fork")
		}
		ledger, err := f.workspace.ReadLedger(ctx)
		requireOK(t, err)
		want := Expectation{CopyID: "copy-1", ExpectedLine: result.Line, ExpectedGeneration: 2, AnchorNode: result.Node}
		if got, ok := rollbackThreadExpectation(ledger, thread); !ok || got != want {
			t.Fatalf("the thread expects %+v (%t), want %+v", got, ok, want)
		}
		if copy := copyOfLedger(t, f.switchFixture); copy.Generation != 2 || copy.Line != result.Line || copy.Node != result.Node {
			t.Fatalf("the ledger shows the copy at generation %d on line %v at %v", copy.Generation, copy.Line, copy.Node)
		}
		id := string(ChildOperationID("op:rb", "ui-notice", 0))
		if !slices.Equal(ledger.Notifications, []string{id}) {
			t.Fatalf("the notices are %v, want [%s]", ledger.Notifications, id)
		}
		copy := copyOfLedger(t, f.switchFixture)
		var frame noticeFrame
		requireOK(t, f.store.withReadIndex(ctx, func(idx *index) error {
			if frames := idx.outboxStateOf().frames; len(frames) != 1 {
				return fmt.Errorf("the delivery lane folds %d notice frames, want 1", len(frames))
			}
			var err error
			frame, err = idx.noticeFrameOf(RecordRef{Op: "op:rb:prepare:applied", Step: "applied"})
			return err
		}))
		item := frame.item
		if item.OperationID != "op:rb" || item.Thread != thread || item.CopyID != "copy-1" || item.Generation != 2 ||
			item.OldLine != f.line || item.NewLine != result.Line || item.TargetNode != f.donor.NodeID || item.ChangedCount != 1 ||
			item.NotificationID != id || item.TemplateVersion != switchNoticeTemplate {
			t.Fatalf("the notice holds %+v", item)
		}
		if text, err := renderSwitchNotice(operationProject, copy.Code, &item); err != nil || text != item.ExactText {
			t.Fatalf("the notice text %q does not render from its facts: %v", item.ExactText, err)
		}
		if countRecords(t, f.store, "applied") != 1 {
			t.Fatalf("%d frames landed", countRecords(t, f.store, "applied"))
		}
		// A retry answers from the frame and queues nothing again.
		rollbackBeforeCommit = nil
		again, err := f.rollback("op:rb", f.donor, "a.txt")
		requireOK(t, err)
		if again.Node != result.Node || !again.Forked {
			t.Fatalf("the retry answered %+v, want the published fork", again)
		}
		ledger, err = f.workspace.ReadLedger(ctx)
		requireOK(t, err)
		if !slices.Equal(ledger.Notifications, []string{id}) || countRecords(t, f.store, "applied") != 1 {
			t.Fatalf("the retry queued %v with %d frames", ledger.Notifications, countRecords(t, f.store, "applied"))
		}
		// One step later: the delivery lane hands the notice over exactly
		// once and the queue is empty afterwards.
		calls := 0
		deliver := func(ctx context.Context, queued OutboxItem) (DeliveryReceipt, error) {
			calls++
			if queued.NotificationID != id || queued.ExactText != item.ExactText {
				t.Fatalf("the callback received %+v, want the notice of the frame", queued)
			}
			return noticeReceipt(queued, "q-fork"), nil
		}
		delivered, err := f.workspace.DeliverNext(ctx, DeliveryRequest{CopyID: "copy-1", Namespace: "ns"}, deliver)
		requireOK(t, err)
		if delivered.Outcome != DeliveryDone || delivered.Head == nil || delivered.Head.Notice.NotificationID != id || calls != 1 {
			t.Fatalf("the delivery of the fork's notice is %+v after %d calls", delivered, calls)
		}
		empty, err := f.workspace.DeliverNext(ctx, DeliveryRequest{CopyID: "copy-1", Namespace: "ns"}, deliver)
		requireOK(t, err)
		if empty.Outcome != DeliveryEmpty || calls != 1 {
			t.Fatalf("a second delivery is %+v after %d calls, want an empty queue", empty, calls)
		}
	})
	t.Run("a notice that does not name the binding is refused before the frame", func(t *testing.T) {
		f := newRollbackFixture(t)
		race(t, f)
		// The scan fails once: the candidate is pinned, and the frame is
		// still to come. A frame that carries a notice naming another
		// generation, another thread or a count the log does not prove is
		// refused whole, and the branch stays pending for the real frame.
		tree := openLiveTree
		rollbackBeforeCommit = func() {
			head, err := f.workspace.LineHead(ctx, f.line)
			requireOK(t, err)
			commitNode(t, f.store, "op:other-copy", NodeRequest{
				Line: f.line, Parent: head, Changes: []Change{blobChange("c.txt", "winner", 0o644)},
			})
			openLiveTree = func(string) (liveTree, error) { return nil, errors.New("the boundary scan could not open the tree") }
		}
		_, err := f.rollback("op:rb", f.donor, "a.txt")
		if err == nil || !strings.Contains(err.Error(), "boundary scan could not open") {
			t.Fatalf("the rollback under a failed boundary scan returned %v", err)
		}
		openLiveTree = tree
		rollbackBeforeCommit = nil
		k := rollbackPinnedBranch(t, f.switchFixture, "op:rb")
		id := string(ChildOperationID("op:rb", "ui-notice", 0))
		base := OutboxItem{
			OperationID: "op:rb", Thread: thread, CopyID: "copy-1", Generation: 2,
			OldLine: f.line, NewLine: 3, TargetNode: f.donor.NodeID, ChangedCount: 1,
			TemplateVersion: switchNoticeTemplate, NotificationID: id,
		}
		for _, c := range []struct {
			name   string
			mutate func(*OutboxItem)
		}{
			{"another generation", func(n *OutboxItem) { n.Generation = 3 }},
			{"another thread", func(n *OutboxItem) { n.Thread = ThreadRef{StoreNamespace: "ns", ThreadID: "th-2"} }},
			{"another line", func(n *OutboxItem) { n.NewLine = f.line }},
			{"a count the log does not prove", func(n *OutboxItem) { n.ChangedCount = 2 }},
			{"a key not derived from its destination", func(n *OutboxItem) { n.IdempotencyKey = "k" }},
		} {
			bad := base
			c.mutate(&bad)
			bad.IdempotencyKey = switchNoticeKey(operationProject, bad.Thread, bad.NotificationID)
			if c.name == "a key not derived from its destination" {
				bad.IdempotencyKey = "k"
			}
			bad.ExactText, err = renderSwitchNotice(operationProject, copyOfLedger(t, f.switchFixture).Code, &bad)
			requireOK(t, err)
			_, err = f.workspace.ForkLateConflict(ctx, LateForkRequest{
				Seat: f.seat, CaptureOp: "op:rb:prepare", Copy: f.state, Scope: f.planScope(t), Outcome: "completed", Notice: &bad,
			})
			if err == nil {
				t.Fatalf("a notice naming %s landed in the frame", c.name)
			}
			if countRecords(t, f.store, "applied") != 0 || copyOfLedger(t, f.switchFixture).Generation != 1 {
				t.Fatalf("a refused frame left %d frames at generation %d", countRecords(t, f.store, "applied"), copyOfLedger(t, f.switchFixture).Generation)
			}
		}
		// The real frame still publishes the pinned candidate.
		result, err := f.rollback("op:rb", f.donor, "a.txt")
		requireOK(t, err)
		if !result.Forked || result.ResultNode != k || countRecords(t, f.store, "applied") != 1 {
			t.Fatalf("the retry published %+v, want the pinned candidate %v once", result, k)
		}
	})
	t.Run("a model fork moves the expectation and queues no notice", func(t *testing.T) {
		f := newRollbackFixture(t)
		race(t, f)
		guard := RequestAttempt{HostRunNo: 1, Thread: thread, Round: 1, Attempt: 1}
		result, err := f.rollbackAsModel("op:rb", f.donor, "a.txt", guard)
		requireOK(t, err)
		if !result.Forked {
			t.Fatal("the model rollback that lost its line reported no fork")
		}
		ledger, err := f.workspace.ReadLedger(ctx)
		requireOK(t, err)
		want := Expectation{CopyID: "copy-1", ExpectedLine: result.Line, ExpectedGeneration: 2, AnchorNode: result.Node}
		if got, ok := rollbackThreadExpectation(ledger, thread); !ok || got != want {
			t.Fatalf("the thread expects %+v (%t), want %+v", got, ok, want)
		}
		if len(ledger.Notifications) != 0 {
			t.Fatalf("a model fork queued %v", ledger.Notifications)
		}
	})
}

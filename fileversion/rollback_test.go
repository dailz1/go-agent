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
			grant := approval.Grant
			approval.Consent.Principal = "model"
			approval.Consent.ModelGrant = &grant
			approval.Consent.Call = &ToolCall{CallID: "call-1", RegistrationID: "rollback", ToolName: "rollback"}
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
	t.Run("nothing at the path in both trees is nothing to take back", func(t *testing.T) {
		f := newRollbackFixture(t)
		requireOK(t, os.Remove(filepath.Join(f.root, "a.txt")))
		donor := donorWith(t, f.switchFixture, "nothing", []Change{{Path: "a.txt", Delete: true}})
		_, err := f.rollback("op:rb", donor, "a.txt")
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "nothing to take back") {
			t.Fatalf("the rollback of nothing returned %v, want an invalid request that says so", err)
		}
		if countRecords(t, f.store, "restore_prepared") != 0 || countRecords(t, f.store, "actual_write") != 0 {
			t.Fatal("the refused rollback prepared or wrote")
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

// TestRollbackNoWriteOriginRetentionAndForkFromDonor covers what keeps the
// donor alive and where the result sits: a donor that a living result
// cites cannot be deleted, so a sweep cannot take its bytes while the
// result lives; and the result forks the source line forward from the
// saved source, never the donor's line.
func TestRollbackNoWriteOriginRetentionAndForkFromDonor(t *testing.T) {
	ctx := t.Context()
	f := newRollbackFixture(t)
	// The donor is a node below the head of its own line, so nothing but
	// the origin of the result keeps it.
	donor := donorWith(t, f.switchFixture, "cited", []Change{blobChange("a.txt", "cited-a", 0o644)})
	later := commitNode(t, f.store, "op:donor-later", NodeRequest{
		Line: donor.LineID, Parent: donor.NodeID, Changes: []Change{blobChange("z.txt", "later", 0o644)},
	})
	if head := head5(t, f.switchFixture); head == later.ID {
		t.Fatal("fixture: the donor line is the source line")
	}
	result, err := f.rollback("op:rb", donor, "a.txt")
	requireOK(t, err)
	_, err = f.store.Delete(ctx, "op:delete-donor", DeleteRequest{Nodes: []NodeID{donor.NodeID}})
	var refused *DeleteRefusedError
	if !errors.As(err, &refused) || !errors.Is(err, ErrProtected) {
		t.Fatalf("deleting the cited donor returned %v, want a protected refusal", err)
	}
	if _, err := f.store.Sweep(ctx); err != nil {
		t.Fatalf("the sweep returned %v", err)
	}
	if got := f.siteContent(t, "a.txt"); got != "cited-a" {
		t.Fatalf("the site holds a.txt=%q", got)
	}
	node, err := f.store.Node(ctx, result.Node)
	requireOK(t, err)
	if node.Line != f.line || node.Parent != result.Source || node.Origin.From != donor.NodeID {
		t.Fatalf("the result %+v sits on another line than the source or hangs on the donor", node)
	}
	donorLine, err := f.store.Timeline(ctx, donor.LineID)
	requireOK(t, err)
	for _, hop := range donorLine {
		if hop.Node == result.Node {
			t.Fatalf("the result %v is on the donor's line %v", result.Node, donor.LineID)
		}
	}
	if donorLine[0].Node != later.ID {
		t.Fatalf("the donor's line %v starts at %v, want %v", donor.LineID, donorLine[0].Node, later.ID)
	}
}

// TestRollbackRacePinsCandidateBeforeBackupBoundary covers the two moments
// another copy can advance the source line. Before the request the
// rollback refuses and records nothing. After the writes the commit
// refuses: the winner keeps the head, the copy stays where it was, the
// write stays real, and the preparation keeps the saved source, the donor
// and the private candidate pinned. A retry refuses the same way without a
// second preparation, the candidate is never rebuilt from the p of today,
// and the pinned tree still reads back as it was pinned.
func TestRollbackRacePinsCandidateBeforeBackupBoundary(t *testing.T) {
	ctx := t.Context()
	t.Run("a line that moved before the request refuses and records nothing", func(t *testing.T) {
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
		if got := f.siteContent(t, "a.txt"); got != "three" {
			t.Fatalf("the refused rollback changed a.txt to %q", got)
		}
	})
	t.Run("a line that moved after the writes refuses the commit and keeps the candidate", func(t *testing.T) {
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
		}
		_, err := f.rollback("op:rb", f.donor, "a.txt")
		if !errors.Is(err, ErrLineAdvanced) || !strings.Contains(err.Error(), "lost the line") {
			t.Fatalf("the rollback that lost the line returned %v, want ErrLineAdvanced", err)
		}
		if head := head5(t, f.switchFixture); head != winner {
			t.Fatalf("the head of the line is %v, want the winner %v", head, winner)
		}
		if copy := copyOfLedger(t, f.switchFixture); copy.Generation != 1 || copy.Node != f.base.NodeID {
			t.Fatalf("the losing rollback moved the copy to generation %d at %v", copy.Generation, copy.Node)
		}
		if got := f.siteContent(t, "a.txt"); got != "donor-a" {
			t.Fatalf("the write of the losing rollback vanished: a.txt=%q", got)
		}
		requireNoCommit(t, f.switchFixture)
		pinned := rollbackPinnedCandidate(t, f.switchFixture, "op:rb")
		if pinned.Parent == 0 || pinned.Origin == nil || pinned.Origin.NodeID != f.donor.NodeID ||
			!slices.Equal(pinned.Origin.Paths, []string{"a.txt"}) || pinned.Tree == "" {
			t.Fatalf("the preparation pins %+v, want a child of the saved source taken from the donor at a.txt", pinned)
		}
		ledger, err := f.workspace.ReadLedger(ctx)
		requireOK(t, err)
		var holders []string
		for _, holder := range ledger.Pending {
			holders = append(holders, holder.Kind)
		}
		if !slices.Contains(holders, "restore_prepared") || !slices.Contains(holders, "switch_request") {
			t.Fatalf("the losing rollback released its pins: pending %v", holders)
		}
		// The saved source stays pinned after the winner moved the line past
		// it: it still cannot go.
		_, err = f.store.Delete(ctx, "op:delete-source", DeleteRequest{Nodes: []NodeID{pinned.Parent}})
		var pinnedRefusal *DeleteRefusedError
		if !errors.As(err, &pinnedRefusal) || !errors.Is(err, ErrProtected) {
			t.Fatalf("deleting the saved source of the pending rollback returned %v, want a protected refusal", err)
		}
		if manifestOf(t, f.switchFixture, pinned.Tree) != "[a.txt=donor-a(7) b.txt=hand-b(6)]" {
			t.Fatalf("the pinned candidate is not the saved source with a.txt replaced: %s", manifestOf(t, f.switchFixture, pinned.Tree))
		}
		// Today's p changes: a retry must answer with the pinned candidate,
		// never one derived from the file of today, and refuse the same way.
		writeFile(t, f.root, "a.txt", "today")
		rollbackBeforeCommit = nil
		_, err = f.rollback("op:rb", f.donor, "a.txt")
		if !errors.Is(err, ErrLineAdvanced) {
			t.Fatalf("the retry returned %v, want ErrLineAdvanced", err)
		}
		if again := rollbackPinnedCandidate(t, f.switchFixture, "op:rb"); again.Tree != pinned.Tree || again.Parent != pinned.Parent {
			t.Fatalf("the retry rebuilt the candidate: %+v, want %+v", again, pinned)
		}
		if countRecords(t, f.store, "restore_prepared") != 1 || countRecords(t, f.store, "actual_write") != 1 {
			t.Fatalf("the retry prepared or wrote again: %d preparations, %d writes",
				countRecords(t, f.store, "restore_prepared"), countRecords(t, f.store, "actual_write"))
		}
		if got := f.siteContent(t, "a.txt"); got != "today" {
			t.Fatalf("the retry rewrote a.txt to %q", got)
		}
	})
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
			{"a/b/c/d.txt", 20, "a/b/…/d.txt"},
			{"a/b/c/d.txt", 8, "a/b/…/d…"},
			{"éééééééééé", 5, "éééé…"},
			{"éééééééééé", 1, "…"},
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

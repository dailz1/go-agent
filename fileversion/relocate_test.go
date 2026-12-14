package fileversion

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The tests of the relocation lane: a renamed directory moves its
// registration, a directory on another object migrates only under three
// proofs, a copied directory becomes an independent copy only on an
// explicit registration, a cut leaves one registration, and pending
// work never follows a marker.

type relocateFixture struct {
	*workspaceFixture
	thread ThreadRef
	rules  Scope
}

func newRelocateFixture(t *testing.T) *relocateFixture {
	t.Helper()
	f := newWorkspaceFixture(t)
	requireOK(t, os.WriteFile(filepath.Join(f.root, "a.txt"), []byte("two"), 0o644))
	return &relocateFixture{
		workspaceFixture: f,
		thread:           ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"},
		rules:            Scope{MaxFileBytes: 1 << 20, MaxFiles: 256, MaxDepth: 8, MaxTotalBytes: 1 << 24},
	}
}

// request builds the request of one relocation of copy-1 at generation
// one, confirmed by a decision named after the operation.
func (f *relocateFixture) request(op OperationID, kind, destination string) RelocateRequest {
	return RelocateRequest{
		Operation:      op,
		Kind:           kind,
		Copy:           CopyState{CopyID: "copy-1", RegistrationID: f.workspace.Registration().RegistrationID, Generation: 1},
		Thread:         f.thread,
		Destination:    destination,
		ConfirmationID: "decision-" + string(op),
		Rules:          f.rules,
	}
}

// copyTree copies a directory with its marker, the way cp -a would.
func copyRootTree(t *testing.T, src, dst string) {
	t.Helper()
	requireOK(t, os.Mkdir(dst, 0o755))
	requireOK(t, filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			if rel != "." {
				return os.Mkdir(target, 0o755)
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode().Perm())
	}))
}

// snapshotTree lists the user files of a root by relative path and
// content. The marker is not user content.
func snapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	requireOK(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "." || d.Name() == rootMarkerName {
			return nil
		}
		if d.IsDir() {
			out[rel+"/"] = "dir"
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[rel] = string(data)
		return nil
	}))
	return out
}

func markerOf(t *testing.T, root string) string {
	t.Helper()
	id, _, _, err := readMarkerState(root)
	requireOK(t, err)
	return id
}

// ledgerCopy reads the folded state of a copy.
func ledgerCopy(t *testing.T, f *relocateFixture, copyID string) copyState {
	t.Helper()
	var state copyState
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		found, ok := idx.ext.copies[copyID]
		if !ok {
			return errors.New("copy " + copyID + " is not registered")
		}
		state = *found
		return nil
	}))
	return state
}

func threadExpectation(t *testing.T, f *relocateFixture, thread ThreadRef) Expectation {
	t.Helper()
	var recorded Expectation
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		recorded = idx.ext.threads[threadKey(thread)]
		return nil
	}))
	return recorded
}

func holdersOf(t *testing.T, f *relocateFixture) []pendingHolder {
	t.Helper()
	var holders []pendingHolder
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		holders = idx.pendingHolders()
		return nil
	}))
	slices.SortFunc(holders, func(a, b pendingHolder) int { return strings.Compare(a.Op, b.Op) })
	return holders
}

func countHolders(holders []pendingHolder, kind string) int {
	n := 0
	for _, holder := range holders {
		if holder.Kind == kind {
			n++
		}
	}
	return n
}

// openWorkspaceExpect opens a workspace and requires the outcome.
func openWorkspaceExpect(t *testing.T, f *relocateFixture, path string, wantErr error) *Workspace {
	t.Helper()
	w, err := OpenWorkspace(t.Context(), WorkspaceConfig{
		RepositoryPath: f.repo, RootRegistryPath: f.registryPath, WorkspacePath: path,
		Project: operationProject, StoreNamespace: "ns", ThreadID: "th-1",
	})
	if wantErr == nil {
		requireOK(t, err)
		t.Cleanup(func() { _ = w.Close() })
		return w
	}
	requireError(t, err, wantErr)
	return nil
}

// openDuty records an open duty with an established, unexited run on
// copy-1: a writer the ledger knows about.
func openDuty(t *testing.T, f *relocateFixture, op string) {
	t.Helper()
	state := CopyState{CopyID: "copy-1", RegistrationID: f.workspace.Registration().RegistrationID, Generation: 1}
	appendRecord(t, f.store, op, &BoundaryOpenAsk{
		Project: operationProject, Obligation: ObligationID("ob-" + op), Purpose: "switchSource",
		Copy: state, Version: VersionRef{LineID: f.line, NodeID: f.node},
		Thread: &f.thread, Owner: Owner{HolderID: "holder-reloc", ClaimEpoch: 1}, SaveOp: "op:save", LoadOp: "op:load",
	}, &BoundaryOpenOut{AtUTCns: 10, NewRunNos: []uint64{1}, HostRunNo: 1})
	var start RecordRef
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		info := idx.ext.records[recordKey(op, "boundary_open")]
		start = RecordRef{Seq: info.Seq, Op: op, Step: "boundary_open"}
		return nil
	}))
	appendRecord(t, f.store, op+":established", &RunEstablishedAsk{
		Project: operationProject, Obligation: ObligationID("ob-" + op), StartRef: start, Witness: "directRequest", KernelRunID: "run-1",
	}, &RunEstablishedOut{AtUTCns: 11})
}

// pendingRestore records a switch request and its preparation on
// copy-1 without a commit: a restore a recovery would have to finish.
func pendingRestore(t *testing.T, f *relocateFixture, op string) {
	t.Helper()
	state := CopyState{CopyID: "copy-1", RegistrationID: f.workspace.Registration().RegistrationID, Generation: 1}
	thread := f.thread
	appendRecord(t, f.store, op, &SwitchRequestAsk{
		Project: operationProject,
		Base: SwitchBase{
			Registration: f.workspace.Registration(), Copy: state, Thread: thread,
			Expectation: Expectation{CopyID: "copy-1", ExpectedLine: f.line, ExpectedGeneration: 1, AnchorNode: f.node},
			Version:     VersionRef{LineID: f.line, NodeID: f.node}, Attachment: "attached",
			Owner: Owner{HolderID: "holder-reloc", ClaimEpoch: 1}, ScopeHash: "scope-1",
		},
		Selection: Selection{Action: switchActionWhole, Route: switchRouteHistory, TargetV: VersionRef{LineID: f.line, NodeID: f.parentNode(t)}},
	}, &SwitchRequestOut{AtUTCns: 20, RequestID: "req-" + op})
	var source RecordRef
	var nextLine LineID
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		info := idx.ext.records[recordKey(op, "switch_request")]
		source = RecordRef{Seq: info.Seq, Op: op, Step: "switch_request"}
		nextLine = idx.nextLine
		return nil
	}))
	appendRecord(t, f.store, op+":prepare", &RestorePreparedAsk{
		Project: operationProject, SourceRef: source, OldG: 1, NewG: 2, P: f.node,
		Selection: Selection{Action: switchActionWhole, Route: switchRouteHistory, TargetV: VersionRef{LineID: f.line, NodeID: f.parentNode(t)}},
		Seal:      PlanSeal{PlanID: "plan-" + op},
	}, &RestorePreparedOut{AtUTCns: 21, SpareLine: nextLine, NewLine: nextLine + 1})
}

func TestRelocateMoveKeepsCopyAndRaisesGeneration(t *testing.T) {
	f := newRelocateFixture(t)
	before := snapshotTree(t, f.root)
	marker := markerOf(t, f.root)
	old := f.workspace.Registration()
	moved := filepath.Join(filepath.Dir(f.root), "moved")
	requireOK(t, os.Rename(f.root, moved))

	result, err := f.workspace.Relocate(t.Context(), f.request("op:relocate", RelocateMove, moved))
	requireOK(t, err)
	if result.Kind != RelocateMove || result.Copy.CopyID != "copy-1" || result.Copy.Generation != 2 {
		t.Fatalf("the move installed %+v", result)
	}
	if result.Registration.RegistrationID == old.RegistrationID {
		t.Fatal("the move kept the old registration")
	}
	if result.Registration.CanonicalPath != moved || result.Registration.PersistentRootHandle != old.PersistentRootHandle ||
		result.Registration.MarkerID != marker || result.Registration.FsID != old.FsID {
		t.Fatalf("the candidate registration is %+v", result.Registration)
	}
	if result.Version != (VersionRef{LineID: f.line, NodeID: f.node}) {
		t.Fatalf("the move changed the version to %+v", result.Version)
	}
	if result.Marker != nil {
		t.Fatal("a move wrote a marker")
	}
	if result.Authorization.Kind != "" {
		t.Fatalf("a move carried a marker authorization: %+v", result.Authorization)
	}
	if !reflect.DeepEqual(snapshotTree(t, moved), before) || markerOf(t, moved) != marker {
		t.Fatal("the move changed the tree or the marker")
	}
	if result.Expectation != (Expectation{CopyID: "copy-1", ExpectedLine: f.line, ExpectedGeneration: 2, AnchorNode: f.node}) {
		t.Fatalf("the thread expectation is %+v", result.Expectation)
	}
	if threadExpectation(t, f, f.thread) != result.Expectation {
		t.Fatal("the ledger holds another expectation than the result")
	}
	state := ledgerCopy(t, f, "copy-1")
	if state.Generation != 2 || state.Registration != result.Registration || state.Line != f.line || state.Node != f.node {
		t.Fatalf("the ledger holds %+v", state)
	}
	if reg, ok := f.registry.LookupRoot(moved); !ok || reg.RegistrationID != result.Registration.RegistrationID {
		t.Fatalf("the registry does not know the moved root: %+v %v", reg, ok)
	}
	if _, ok := f.registry.LookupRoot(f.root); ok {
		t.Fatal("the registry still knows the old path")
	}
	if n := countHolders(holdersOf(t, f), "rehome_prepared"); n != 0 {
		t.Fatalf("%d preparations still hold references", n)
	}
	if countRecords(t, f.store, "rehome_prepared") != 1 || countRecords(t, f.store, "rehome_commit") != 1 ||
		countRecords(t, f.store, "write_intent") != 0 {
		t.Fatal("the move left another record than its two frames")
	}

	// The new location opens and seats the copy at generation two.
	w := openWorkspaceExpect(t, f, moved, nil)
	if w.Registration() != result.Registration {
		t.Fatalf("the workspace opened %+v", w.Registration())
	}
	seat, err := w.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Thread: f.thread, Expect: &result.Expectation})
	requireOK(t, err)
	requireOK(t, seat.Release(t.Context()))

	// The retired registration cannot be used even if its old path
	// returns with the old marker.
	requireOK(t, os.MkdirAll(f.root, 0o755))
	requireOK(t, os.WriteFile(filepath.Join(f.root, rootMarkerName), []byte(marker), 0o600))
	openWorkspaceExpect(t, f, f.root, ErrRootOverlap)

	// The same operation answers with the relocation it committed and
	// writes nothing.
	again, err := f.workspace.Relocate(t.Context(), f.request("op:relocate", RelocateMove, moved))
	requireOK(t, err)
	if !reflect.DeepEqual(again, result) {
		t.Fatalf("the retry answered %+v, the first call %+v", again, result)
	}
	if countRecords(t, f.store, "rehome_prepared") != 1 || countRecords(t, f.store, "rehome_commit") != 1 {
		t.Fatal("the retry wrote a record")
	}
}

func TestRelocateMoveRefusesBeforeTheOldNameIsGoneAndTheCopyIsFree(t *testing.T) {
	f := newRelocateFixture(t)
	other := filepath.Join(filepath.Dir(f.root), "other")
	copyRootTree(t, f.root, other)
	records := countRecords(t, f.store, "rehome_prepared") + countRecords(t, f.store, "rehome_commit")

	// A copied marker alone moves nothing: the destination is another
	// object while the registered name still exists.
	_, err := f.workspace.Relocate(t.Context(), f.request("op:relocate", RelocateMove, other))
	requireError(t, err, ErrRootChanged)

	// Without a confirmation nothing moves.
	req := f.request("op:relocate", RelocateMove, other)
	req.ConfirmationID = ""
	_, err = f.workspace.Relocate(t.Context(), req)
	requireError(t, err, ErrApprovalRequired)

	// A copy the caller seated is owned by a run: the relocation is
	// refused, and a free lock is never read as a stopped writer.
	seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Thread: f.thread})
	requireOK(t, err)
	moved := filepath.Join(filepath.Dir(f.root), "moved")
	requireOK(t, os.Rename(f.root, moved))
	_, err = f.workspace.Relocate(t.Context(), f.request("op:relocate", RelocateMove, moved))
	requireError(t, err, ErrBusy)
	requireOK(t, seat.Release(t.Context()))

	// A stale generation is refused.
	req = f.request("op:relocate", RelocateMove, moved)
	req.Copy.Generation = 2
	_, err = f.workspace.Relocate(t.Context(), req)
	requireError(t, err, ErrGenerationChanged)

	// A destination that carries another marker is refused.
	requireOK(t, os.WriteFile(filepath.Join(moved, rootMarkerName), []byte("0123456789abcdef0123456789abcdef"), 0o600))
	_, err = f.workspace.Relocate(t.Context(), f.request("op:relocate", RelocateMove, moved))
	requireError(t, err, ErrRootChanged)

	if n := countRecords(t, f.store, "rehome_prepared") + countRecords(t, f.store, "rehome_commit"); n != records {
		t.Fatalf("a refused relocation wrote %d records", n-records)
	}
	if state := ledgerCopy(t, f, "copy-1"); state.Generation != 1 || state.Registration != f.workspace.Registration() {
		t.Fatalf("a refused relocation changed the ledger: %+v", state)
	}
}

func TestRelocateCopyRegistersIndependentCopy(t *testing.T) {
	f := newRelocateFixture(t)
	other := filepath.Join(filepath.Dir(f.root), "other")
	copyRootTree(t, f.root, other)
	requireOK(t, os.WriteFile(filepath.Join(other, "extra.txt"), []byte("extra"), 0o644))
	originalTree := snapshotTree(t, f.root)
	otherTree := snapshotTree(t, other)
	originalMarker := markerOf(t, f.root)
	original := f.workspace.Registration()

	// Two directories with the same marker and different physical
	// identities share no writable registration: the copy cannot be
	// opened as a root before the explicit registration, and copy-1
	// cannot be seated over it.
	openWorkspaceExpect(t, f, other, ErrRootOverlap)

	req := f.request("op:register", RelocateCopy, other)
	req.SourceV = VersionRef{LineID: f.line, NodeID: f.node}
	req.NewT = &ThreadRef{StoreNamespace: "ns", ThreadID: "th-copy"}
	result, err := f.workspace.Relocate(t.Context(), req)
	requireOK(t, err)
	if result.Kind != RelocateCopy || result.Copy.Generation != 1 || !strings.HasPrefix(result.Copy.CopyID, "r-") {
		t.Fatalf("the copy installed %+v", result.Copy)
	}
	newID := result.Copy.CopyID
	if result.Registration.RegistrationID == original.RegistrationID || result.Registration.CanonicalPath != other ||
		result.Registration.PersistentRootHandle == original.PersistentRootHandle || result.Registration.MarkerID == originalMarker {
		t.Fatalf("the copy shares the original registration: %+v", result.Registration)
	}
	if markerOf(t, other) != result.Registration.MarkerID || markerOf(t, f.root) != originalMarker {
		t.Fatal("the marker endpoints are not the fresh one and the original one")
	}
	if result.Version.LineID == f.line || result.Version.NodeID == f.node {
		t.Fatalf("the copy shows the original line: %+v", result.Version)
	}
	// The differences are kept: the baseline shows the actual content.
	manifest, err := f.store.Manifest(t.Context(), result.Version.NodeID)
	requireOK(t, err)
	baseline := map[string]string{}
	for _, entry := range manifest {
		baseline[entry.Path] = "present"
	}
	for path, content := range otherTree {
		if path == "a.txt" && content != "two" || path == "extra.txt" && content != "extra" {
			t.Fatalf("the destination content changed: %q=%q", path, content)
		}
		if _, ok := baseline[path]; !ok {
			t.Fatalf("the baseline omits %q", path)
		}
	}
	// The original is untouched: tree, marker, ledger and registry.
	if !reflect.DeepEqual(snapshotTree(t, f.root), originalTree) {
		t.Fatal("the copy relocation changed the original tree")
	}
	if state := ledgerCopy(t, f, "copy-1"); state.Generation != 1 || state.Registration != original {
		t.Fatalf("the copy relocation changed the original ledger state: %+v", state)
	}
	if reg, ok := f.registry.LookupRoot(f.root); !ok || reg.RegistrationID != original.RegistrationID {
		t.Fatal("the copy relocation changed the original registration")
	}
	if threadExpectation(t, f, f.thread) != (Expectation{CopyID: "copy-1", ExpectedLine: f.line, ExpectedGeneration: 1, AnchorNode: f.node}) {
		t.Fatal("the copy relocation moved the acting thread's expectation")
	}
	if threadExpectation(t, f, *req.NewT) != (Expectation{CopyID: newID, ExpectedLine: result.Version.LineID, ExpectedGeneration: 1, AnchorNode: result.Version.NodeID}) {
		t.Fatal("the new thread holds another expectation")
	}
	if state := ledgerCopy(t, f, newID); state.Visibility != copyVisibilityOnline || state.Registration != result.Registration ||
		state.Node != result.Version.NodeID || state.Line != result.Version.LineID {
		t.Fatalf("the new copy is %+v", state)
	}
	// The marker went through the common writer under the tagged
	// relocation authorization with the preparation as its parent.
	if result.Marker == nil || !result.Marker.Verified() || result.Marker.Action != writeActionReplace || result.Marker.Path != rootMarkerName {
		t.Fatalf("the marker receipt is %+v", result.Marker)
	}
	if result.Authorization.Kind != authorizationRelocationMarker || result.Authorization.ParentRef != result.PrepareRef ||
		result.Authorization.RelocationMarker == nil || *result.Authorization.RelocationMarker != result.PrepareRef ||
		result.Authorization.ModelGrant != nil || result.Authorization.ModelCall != nil {
		t.Fatalf("the authorization is %+v", result.Authorization)
	}
	if countRecords(t, f.store, "write_intent") != 1 || countRecords(t, f.store, "actual_write") != 1 ||
		countRecords(t, f.store, "copy_register") != 2 || countRecords(t, f.store, "rehome_commit") != 1 {
		t.Fatal("the copy left another write than the marker's")
	}
	if n := countHolders(holdersOf(t, f), "rehome_prepared"); n != 0 {
		t.Fatalf("%d preparations still hold references", n)
	}
	// The new copy seats at its location; copy-1 is refused there
	// because it belongs to another root; the original still seats.
	w := openWorkspaceExpect(t, f, other, nil)
	seat, err := w.Acquire(t.Context(), AdmissionRequest{CopyID: newID, Thread: *req.NewT, Expect: &result.Expectation})
	requireOK(t, err)
	requireOK(t, seat.Release(t.Context()))
	_, err = w.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Thread: f.thread})
	requireError(t, err, ErrRootChanged)
	seat, err = f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Thread: f.thread})
	requireOK(t, err)
	requireOK(t, seat.Release(t.Context()))
}

func TestMoveCopyMigrationIdentityAndFencing(t *testing.T) {
	t.Run("copied marker alone", func(t *testing.T) {
		f := newRelocateFixture(t)
		other := filepath.Join(filepath.Dir(f.root), "other")
		copyRootTree(t, f.root, other)
		// A move over another object is refused on the identity.
		_, err := f.workspace.Relocate(t.Context(), f.request("op:relocate", RelocateMove, other))
		requireError(t, err, ErrRootChanged)
		// A migration of a copy whose registered name still exists is
		// refused: the old name is not demonstrably absent.
		req := f.request("op:migrate", RelocateMigrate, other)
		req.SoleSource = true
		_, err = f.workspace.Relocate(t.Context(), req)
		requireError(t, err, ErrRootChanged)
		// An explicit registration without a confirmation is refused.
		req = f.request("op:register", RelocateCopy, other)
		req.SourceV = VersionRef{LineID: f.line, NodeID: f.node}
		req.ConfirmationID = ""
		_, err = f.workspace.Relocate(t.Context(), req)
		requireError(t, err, ErrApprovalRequired)
		if countRecords(t, f.store, "rehome_prepared") != 0 {
			t.Fatal("a refused relocation left a preparation")
		}
	})
	t.Run("move over another object with the old name gone", func(t *testing.T) {
		f := newRelocateFixture(t)
		other := migrateTree(t, f)
		// The old name is absent and the destination carries the marker,
		// but it is another object: a move needs the same physical
		// identity, whatever the absence proves.
		_, err := f.workspace.Relocate(t.Context(), f.request("op:relocate", RelocateMove, other))
		requireError(t, err, ErrRootChanged)
		if countRecords(t, f.store, "rehome_prepared") != 0 {
			t.Fatal("a move over another object left a preparation")
		}
	})
	t.Run("migration without sole source", func(t *testing.T) {
		f := newRelocateFixture(t)
		other := migrateTree(t, f)
		req := f.request("op:migrate", RelocateMigrate, other)
		req.SoleSource = false
		_, err := f.workspace.Relocate(t.Context(), req)
		requireError(t, err, ErrApprovalRequired)
		if countRecords(t, f.store, "rehome_prepared") != 0 {
			t.Fatal("a migration without the sole-source confirmation left a preparation")
		}
	})
	t.Run("migration with other contents", func(t *testing.T) {
		f := newRelocateFixture(t)
		other := migrateTree(t, f)
		requireOK(t, os.WriteFile(filepath.Join(other, "extra.txt"), []byte("extra"), 0o644))
		before := snapshotTree(t, other)
		req := f.request("op:migrate", RelocateMigrate, other)
		req.SoleSource = true
		_, err := f.workspace.Relocate(t.Context(), req)
		requireError(t, err, ErrWriteConflict)
		if !reflect.DeepEqual(snapshotTree(t, other), before) {
			t.Fatal("the refused migration changed the destination")
		}
		if _, err := os.Lstat(f.root); !errors.Is(err, fs.ErrNotExist) {
			t.Fatal("the refused migration recreated the old name")
		}
		if countRecords(t, f.store, "rehome_prepared") != 0 {
			t.Fatal("a refused migration left a preparation")
		}
	})
	t.Run("migration with an old writer", func(t *testing.T) {
		f := newRelocateFixture(t)
		other := migrateTree(t, f)
		openDuty(t, f, "op:writer")
		req := f.request("op:migrate", RelocateMigrate, other)
		req.SoleSource = true
		_, err := f.workspace.Relocate(t.Context(), req)
		requireError(t, err, ErrStopPending)
		if countRecords(t, f.store, "rehome_prepared") != 0 {
			t.Fatal("a migration over a live writer left a preparation")
		}
		// The duty's evidence stays: nothing was settled or disposed.
		if countRecords(t, f.store, "run_established") != 1 || countRecords(t, f.store, "boundary_open") != 1 {
			t.Fatal("the refusal touched the duty's records")
		}
	})
	t.Run("migration accepts no old credential", func(t *testing.T) {
		f := newRelocateFixture(t)
		other := migrateTree(t, f)
		req := f.request("op:migrate", RelocateMigrate, other)
		req.SoleSource = true
		req.ConfirmationID = "decision-once"
		first, err := f.workspace.Relocate(t.Context(), req)
		requireOK(t, err)
		again := filepath.Join(filepath.Dir(f.root), "again")
		requireOK(t, os.Rename(other, again))
		req = f.request("op:migrate-again", RelocateMigrate, again)
		req.SoleSource = true
		req.Copy.Generation = first.Copy.Generation
		req.ConfirmationID = "decision-once"
		_, err = f.workspace.Relocate(t.Context(), req)
		requireError(t, err, ErrApprovalStale)
		if countRecords(t, f.store, "rehome_prepared") != 1 {
			t.Fatal("the second relocation left a preparation")
		}
	})
	t.Run("migration with three proofs", func(t *testing.T) {
		f := newRelocateFixture(t)
		other := migrateTree(t, f)
		before := snapshotTree(t, other)
		oldMarker := markerOf(t, other)
		old := f.workspace.Registration()
		req := f.request("op:migrate", RelocateMigrate, other)
		req.SoleSource = true
		result, err := f.workspace.Relocate(t.Context(), req)
		requireOK(t, err)
		if result.Copy.CopyID != "copy-1" || result.Copy.Generation != 2 || result.Version != (VersionRef{LineID: f.line, NodeID: f.node}) {
			t.Fatalf("the migration installed %+v", result)
		}
		if result.Registration.RegistrationID == old.RegistrationID || result.Registration.MarkerID == oldMarker ||
			result.Registration.PersistentRootHandle == old.PersistentRootHandle {
			t.Fatalf("the migration kept the old identity: %+v", result.Registration)
		}
		if markerOf(t, other) != result.Registration.MarkerID || !reflect.DeepEqual(snapshotTree(t, other), before) {
			t.Fatal("the migration changed the tree or left the copied marker")
		}
		if result.Marker == nil || !result.Marker.Verified() || result.Authorization.Kind != authorizationRelocationMarker {
			t.Fatalf("the marker write is %+v", result.Marker)
		}
		if _, ok := f.registry.LookupRoot(f.root); ok {
			t.Fatal("the registry still knows the retired registration's path")
		}
		w := openWorkspaceExpect(t, f, other, nil)
		seat, err := w.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Thread: f.thread, Expect: &result.Expectation})
		requireOK(t, err)
		requireOK(t, seat.Release(t.Context()))
	})
}

// migrateTree makes the destination of a migration: the tree copied to
// another object with its marker, and the registered name removed, the
// way mv across filesystems leaves it.
func migrateTree(t *testing.T, f *relocateFixture) string {
	t.Helper()
	other := filepath.Join(filepath.Dir(f.root), "other")
	copyRootTree(t, f.root, other)
	requireOK(t, os.RemoveAll(f.root))
	return other
}

func TestRelocationNeverDeletesOrCopiesUserFiles(t *testing.T) {
	f := newRelocateFixture(t)
	// A copy whose destination lacks a file of the source: the baseline
	// records the difference and the file is not copied in.
	other := filepath.Join(filepath.Dir(f.root), "other")
	copyRootTree(t, f.root, other)
	requireOK(t, os.Remove(filepath.Join(other, "a.txt")))
	requireOK(t, os.WriteFile(filepath.Join(other, "extra.txt"), []byte("extra"), 0o644))
	before := snapshotTree(t, other)
	req := f.request("op:register", RelocateCopy, other)
	req.SourceV = VersionRef{LineID: f.line, NodeID: f.node}
	result, err := f.workspace.Relocate(t.Context(), req)
	requireOK(t, err)
	after := snapshotTree(t, other)
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("the copy relocation changed the destination: %v -> %v", before, after)
	}
	manifest, err := f.store.Manifest(t.Context(), result.Version.NodeID)
	requireOK(t, err)
	seen := map[string]bool{}
	for _, entry := range manifest {
		seen[entry.Path] = true
	}
	if seen["a.txt"] || !seen["extra.txt"] {
		t.Fatalf("the baseline is %v, not the actual content", seen)
	}
	if snapshotTree(t, f.root)["a.txt"] != "two" {
		t.Fatal("the copy relocation touched the original")
	}

	// A move deletes nothing: the moved tree is the old one.
	moved := filepath.Join(filepath.Dir(f.root), "moved")
	original := snapshotTree(t, f.root)
	requireOK(t, os.Rename(f.root, moved))
	req2 := f.request("op:relocate", RelocateMove, moved)
	req2.Copy.Generation = 1
	if _, err := f.workspace.Relocate(t.Context(), req2); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(snapshotTree(t, moved), original) {
		t.Fatal("the move changed the tree")
	}
	if _, err := os.Lstat(f.root); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("the move created something at the old name")
	}
}

// cutRelocateAfter cuts the lane after the stage until the test restores it.
func cutRelocateAfter(stage string) func() {
	previous := relocateFault
	relocateFault = func(at string) error {
		if at == stage {
			return errors.New("power cut")
		}
		return nil
	}
	return func() { relocateFault = previous }
}

func TestRelocationCutLeavesOneRegistration(t *testing.T) {
	t.Run("move cut after the preparation", func(t *testing.T) {
		f := newRelocateFixture(t)
		moved := filepath.Join(filepath.Dir(f.root), "moved")
		requireOK(t, os.Rename(f.root, moved))
		restore := cutRelocateAfter(relocateStagePrepared)
		defer restore()
		_, err := f.workspace.Relocate(t.Context(), f.request("op:relocate", RelocateMove, moved))
		requireError(t, err, ErrRecoveryRequired)
		// The old registration is still the official one, and the new
		// one is not opened: the moved root is the registered object
		// under another name, which the registry refuses.
		if state := ledgerCopy(t, f, "copy-1"); state.Generation != 1 {
			t.Fatalf("the cut committed the generation: %+v", state)
		}
		openWorkspaceExpect(t, f, moved, ErrRootOverlap)
		if countHolders(holdersOf(t, f), "rehome_prepared") != 1 {
			t.Fatal("the preparation holds nothing after the cut")
		}
		// A second relocation of the same copy waits for the pending one.
		_, err = f.workspace.Relocate(t.Context(), f.request("op:relocate-2", RelocateMove, moved))
		requireError(t, err, ErrRecoveryRequired)
		// The retry reconciles at the prepared candidate and commits.
		restore()
		result, err := f.workspace.Relocate(t.Context(), f.request("op:relocate", RelocateMove, moved))
		requireOK(t, err)
		if result.Copy.Generation != 2 || countRecords(t, f.store, "rehome_prepared") != 1 || countRecords(t, f.store, "rehome_commit") != 1 {
			t.Fatalf("the retry wrote another frame: %+v", result)
		}
		openWorkspaceExpect(t, f, moved, nil)
	})
	t.Run("copy cut after the marker", func(t *testing.T) {
		f := newRelocateFixture(t)
		other := filepath.Join(filepath.Dir(f.root), "other")
		copyRootTree(t, f.root, other)
		restore := cutRelocateAfter(relocateStageMarker)
		defer restore()
		req := f.request("op:register", RelocateCopy, other)
		req.SourceV = VersionRef{LineID: f.line, NodeID: f.node}
		_, err := f.workspace.Relocate(t.Context(), req)
		requireError(t, err, ErrRecoveryRequired)
		// The marker alone opens nothing: the new copy is registered
		// to the candidate and unpublished, so no seat takes it; the
		// original copy still seats at its root.
		if markerOf(t, other) == markerOf(t, f.root) {
			t.Fatal("the cut came before the marker write")
		}
		newID := relocateCopyID(req)
		if state := ledgerCopy(t, f, newID); state.Visibility != copyVisibilityUnpublished || state.Generation != 1 {
			t.Fatalf("the cut published the new copy: %+v", state)
		}
		w := openWorkspaceExpect(t, f, other, nil)
		_, err = w.Acquire(t.Context(), AdmissionRequest{CopyID: newID, Thread: f.thread})
		requireError(t, err, ErrRootChanged)
		_, err = w.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Thread: f.thread})
		requireError(t, err, ErrRootChanged)
		seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Thread: f.thread})
		requireOK(t, err)
		requireOK(t, seat.Release(t.Context()))
		// The retry does not repeat the marker write and commits.
		restore()
		result, err := f.workspace.Relocate(t.Context(), req)
		requireOK(t, err)
		if result.Copy.CopyID != newID || result.Copy.Generation != 1 || countRecords(t, f.store, "write_intent") != 1 ||
			countRecords(t, f.store, "rehome_commit") != 1 {
			t.Fatalf("the retry wrote another frame: %+v", result)
		}
		if state := ledgerCopy(t, f, newID); state.Visibility != copyVisibilityOnline {
			t.Fatalf("the new copy is %+v", state)
		}
		w2 := openWorkspaceExpect(t, f, other, nil)
		seat, err = w2.Acquire(t.Context(), AdmissionRequest{CopyID: newID, Thread: f.thread, Expect: &result.Expectation})
		requireOK(t, err)
		requireOK(t, seat.Release(t.Context()))
	})
	t.Run("move cut after the commit", func(t *testing.T) {
		f := newRelocateFixture(t)
		moved := filepath.Join(filepath.Dir(f.root), "moved")
		requireOK(t, os.Rename(f.root, moved))
		restore := cutRelocateAfter(relocateStageCommit)
		defer restore()
		_, err := f.workspace.Relocate(t.Context(), f.request("op:relocate", RelocateMove, moved))
		requireError(t, err, ErrRecoveryRequired)
		// The frame landed and the registry still knows the old
		// registration: the moved root is the registered object under
		// another name, which the registry refuses, so the new
		// registration is not usable until the retry publishes it.
		if state := ledgerCopy(t, f, "copy-1"); state.Generation != 2 {
			t.Fatalf("the terminal frame did not land: %+v", state)
		}
		openWorkspaceExpect(t, f, moved, ErrRootOverlap)
		restore()
		result, err := f.workspace.Relocate(t.Context(), f.request("op:relocate", RelocateMove, moved))
		requireOK(t, err)
		if result.Copy.Generation != 2 || countRecords(t, f.store, "rehome_commit") != 1 {
			t.Fatalf("the retry wrote another frame: %+v", result)
		}
		openWorkspaceExpect(t, f, moved, nil)
	})
	t.Run("move cut after the registry", func(t *testing.T) {
		f := newRelocateFixture(t)
		moved := filepath.Join(filepath.Dir(f.root), "moved")
		requireOK(t, os.Rename(f.root, moved))
		restore := cutRelocateAfter(relocateStageRegistry)
		defer restore()
		_, err := f.workspace.Relocate(t.Context(), f.request("op:relocate", RelocateMove, moved))
		requireError(t, err, ErrRecoveryRequired)
		openWorkspaceExpect(t, f, moved, nil)
		restore()
		result, err := f.workspace.Relocate(t.Context(), f.request("op:relocate", RelocateMove, moved))
		requireOK(t, err)
		if result.Copy.Generation != 2 || result.CommitRef.Seq == 0 || countRecords(t, f.store, "rehome_commit") != 1 {
			t.Fatalf("the retry wrote another frame: %+v", result)
		}
	})
}

func TestPendingRecoveryDoesNotFollowMarker(t *testing.T) {
	f := newRelocateFixture(t)
	pendingRestore(t, f, "op:switch")
	before := holdersOf(t, f)
	other := filepath.Join(filepath.Dir(f.root), "other")
	copyRootTree(t, f.root, other)
	copiedMarker := markerOf(t, other)

	// A pending restore of the copy refuses the relocation of its
	// registration: it would have to follow the new pathname. Nothing
	// is settled or disposed on the way out.
	_, err := f.workspace.Relocate(t.Context(), f.request("op:relocate", RelocateMove, other))
	requireError(t, err, ErrRecoveryRequired)
	migrate := f.request("op:migrate", RelocateMigrate, other)
	migrate.SoleSource = true
	_, err = f.workspace.Relocate(t.Context(), migrate)
	requireError(t, err, ErrRecoveryRequired)
	// The copy registration opens a line, and the pending preparation
	// holds the next line IDs: the copy waits for it too.
	req := f.request("op:register", RelocateCopy, other)
	req.SourceV = VersionRef{LineID: f.line, NodeID: f.node}
	_, err = f.workspace.Relocate(t.Context(), req)
	requireError(t, err, ErrBusy)
	if countRecords(t, f.store, "rehome_prepared") != 0 || countRecords(t, f.store, "copy_register") != 1 {
		t.Fatal("a refused relocation left a record")
	}
	if !reflect.DeepEqual(holdersOf(t, f), before) || markerOf(t, other) != copiedMarker {
		t.Fatal("a refused relocation touched the pending restore or the destination")
	}

	// The user disposes of the pending restore explicitly at its
	// registration; only then does the copy registration proceed, and
	// the new copy holds nothing of the disposed restore.
	var owner RecordRef
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		info := idx.ext.records[recordKey("op:switch", "switch_request")]
		owner = RecordRef{Seq: info.Seq, Op: "op:switch", Step: "switch_request"}
		return nil
	}))
	appendRecord(t, f.store, "op:cancel", &OperationCancelAsk{
		Project: operationProject, OwnerRef: owner, DecisionID: "decision-cancel", Reason: "relocated",
	}, &OperationCancelOut{AtUTCns: 30})
	result, err := f.workspace.Relocate(t.Context(), req)
	requireOK(t, err)
	for _, holder := range holdersOf(t, f) {
		if holder.Kind == "restore_prepared" || holder.Kind == "switch_request" {
			t.Fatalf("the disposed restore %q still holds references", holder.Op)
		}
		if holder.Kind == "rehome_prepared" {
			t.Fatal("the copy relocation left its preparation pending")
		}
	}
	if state := ledgerCopy(t, f, "copy-1"); state.Registration != f.workspace.Registration() || state.Generation != 1 {
		t.Fatalf("the copy relocation moved the original: %+v", state)
	}
	if result.Copy.CopyID == "copy-1" || markerOf(t, f.root) != copiedMarker {
		t.Fatalf("the copy relocation changed the original: %+v", result.Copy)
	}
}

func TestRelocationAuthorizationIsTheTaggedMarker(t *testing.T) {
	prepared := RecordRef{Seq: 7, Op: "op:relocate", Step: "rehome_prepared"}
	base := WriteAuthorization{Kind: authorizationRelocationMarker, ParentRef: prepared, RelocationMarker: &prepared}
	requireOK(t, checkRelocationAuthorization(base, prepared))

	directory := base
	directory.Kind = authorizationDirectoryMarker
	err := checkRelocationAuthorization(directory, prepared)
	requireError(t, err, ErrApprovalRequired)

	other := base
	ref := prepared
	ref.Seq++
	other.RelocationMarker = &ref
	err = checkRelocationAuthorization(other, prepared)
	requireError(t, err, ErrApprovalStale)

	forged := base
	forged.ModelGrant = &Grant{GrantID: "model"}
	err = checkRelocationAuthorization(forged, prepared)
	requireError(t, err, ErrInvalid)

	ui := base
	ui.UIRef = &ref
	err = checkRelocationAuthorization(ui, prepared)
	requireError(t, err, ErrInvalid)
}

func TestRelocatePreparedRefusesAStaleCopyState(t *testing.T) {
	f := newRelocateFixture(t)
	registration := f.workspace.Registration()
	marker := FileState{Type: fileTypeRegular, Size: 32, Mode: 0o600}
	ask := &RehomePreparedAsk{
		Project: operationProject, Kind: RelocateMove,
		OldR:   registration,
		OldC:   CopyState{CopyID: "copy-1", RegistrationID: registration.RegistrationID, Generation: 2},
		OldV:   VersionRef{LineID: f.line, NodeID: f.node},
		ActorT: f.thread,
		OldE:   Expectation{CopyID: "copy-1", ExpectedLine: f.line, ExpectedGeneration: 1, AnchorNode: f.node},
		CandidateR: Registration{RegistrationID: "reg-fresh", CanonicalPath: "/tmp/moved", FsID: "dev:1",
			HandleType: "dir", PersistentRootHandle: "1:2", MarkerID: registration.MarkerID},
		DestCopyID: "copy-1", ConfirmationID: "decision-stale", OldMarkerF: marker, NewMarkerF: marker,
	}
	_, _, err := f.store.AppendOperation(t.Context(), "op:stale", ask, &RehomePreparedOut{AtUTCns: 50})
	if err == nil || !strings.Contains(err.Error(), "generation 1") {
		t.Fatalf("a preparation naming a stale copy state was accepted: %v", err)
	}
	if countRecords(t, f.store, "rehome_prepared") != 0 {
		t.Fatal("the stale preparation landed")
	}
}

func TestRelocateCommitInstallsACopiedCopyAtGenerationOne(t *testing.T) {
	f := newRelocateFixture(t)
	other := filepath.Join(filepath.Dir(f.root), "other")
	copyRootTree(t, f.root, other)
	req := f.request("op:register", RelocateCopy, other)
	req.SourceV = VersionRef{LineID: f.line, NodeID: f.node}
	restore := cutRelocateAfter(relocateStageMarker)
	_, err := f.workspace.Relocate(t.Context(), req)
	requireError(t, err, ErrRecoveryRequired)
	restore()
	var prepared RehomePreparedAsk
	var preparedRef RecordRef
	var state copyState
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		info := idx.ext.records[recordKey("op:register", "rehome_prepared")]
		preparedRef = RecordRef{Seq: info.Seq, Op: "op:register", Step: "rehome_prepared"}
		if err := decodeCanonicalShape(idx.receipts[receiptKey{"op:register", "rehome_prepared"}].ask, &prepared); err != nil {
			return err
		}
		state = *idx.ext.copies[prepared.DestCopyID]
		return nil
	}))
	commit := func(generation uint64) *RehomeCommitAsk {
		return &RehomeCommitAsk{
			Project: operationProject, PrepareRef: preparedRef, CandidateR: prepared.CandidateR,
			MarkerCheck:     EndCheck{Direction: "forward", ObservationTree: prepared.BaselineI.Tree, RootRegistrationID: prepared.CandidateR.RegistrationID},
			ContentCheckRef: preparedRef,
			Bind: BindPlus{
				Reason: BindCauseRegister, CopyID: prepared.DestCopyID, OldR: &prepared.OldR, NewR: prepared.CandidateR,
				OldGeneration: &prepared.OldC.Generation, NewGeneration: generation, OldV: &prepared.OldV,
				NewV: VersionRef{LineID: state.Line, NodeID: state.Node}, Thread: *prepared.NewT,
				ExpectedAfter: Expectation{CopyID: prepared.DestCopyID, ExpectedLine: state.Line, ExpectedGeneration: generation, AnchorNode: state.Node},
				DecisionID:    prepared.ConfirmationID,
			},
			LineEffect: LineEffect{Kind: "newReservedLine", Line: state.Line, Name: prepared.NewLineName, Head: state.Node, NewHead: state.Node},
		}
	}
	_, _, err = f.store.AppendOperation(t.Context(), "op:register:commit", commit(2), &RehomeCommitOut{AtUTCns: 60, Generation: 2})
	if err == nil || !strings.Contains(err.Error(), "generation 1") {
		t.Fatalf("a copied copy was committed at generation 2: %v", err)
	}
	if countRecords(t, f.store, "rehome_commit") != 0 {
		t.Fatal("the refused commit landed")
	}
	result, err := f.workspace.Relocate(t.Context(), req)
	requireOK(t, err)
	if result.Copy.Generation != 1 || ledgerCopy(t, f, result.Copy.CopyID).Visibility != copyVisibilityOnline {
		t.Fatalf("the lane committed the copy at %+v", result.Copy)
	}
}

func TestSameMarkerDifferentIdentityNoSharedWritableRegistration(t *testing.T) {
	f := newRelocateFixture(t)
	other := filepath.Join(filepath.Dir(f.root), "other")
	copyRootTree(t, f.root, other)
	if markerOf(t, other) != markerOf(t, f.root) {
		t.Fatal("the copy does not carry the same marker")
	}
	// Before the explicit registration the copy is no root: the registry
	// refuses the marker of a registered root on another object.
	openWorkspaceExpect(t, f, other, ErrRootOverlap)
	req := f.request("op:register", RelocateCopy, other)
	req.SourceV = VersionRef{LineID: f.line, NodeID: f.node}
	result, err := f.workspace.Relocate(t.Context(), req)
	requireOK(t, err)
	// After it, copy-1 is bound to the original root and the new copy to
	// its own: neither seats at the other's location.
	w := openWorkspaceExpect(t, f, other, nil)
	_, err = w.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Thread: f.thread})
	requireError(t, err, ErrRootChanged)
	seat, err := w.Acquire(t.Context(), AdmissionRequest{CopyID: result.Copy.CopyID, Thread: f.thread})
	requireOK(t, err)
	requireOK(t, seat.Release(t.Context()))
	_, err = f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: result.Copy.CopyID, Thread: f.thread})
	requireError(t, err, ErrRootChanged)
}

package fileversion

import (
	"errors"
	"slices"
	"testing"
)

// The typed operation records need a repository with versions, a registered
// copy and an open obligation. The fixture below builds that shape once.

const operationProject = "proj"

// programObligation is the boundary duty of the resident program.
const programObligation ObligationID = "ob-program"

// operationFixture is a repository with two versions on one line, a
// registered copy and an open obligation.
type operationFixture struct {
	store      *Store
	root       string
	first      NodeResult
	second     NodeResult
	treeFirst  string
	treeSecond string
	copyID     string
	obligation ObligationID

	// obligationAsk is the ask of the open obligation, so a test can
	// replay it.
	obligationAsk *ObligationOpenAsk
}

// newOperationFixture builds the fixture and returns it.
func newOperationFixture(t *testing.T) *operationFixture {
	t.Helper()
	f := newNodeFixture(t)
	f.openProject(t)
	f.registerCopy(t)
	f.bindCopy(t)
	f.openObligation(t)
	return f
}

// newNodeFixture builds a repository with two versions on one line and no
// record of the catalog yet.
func newNodeFixture(t *testing.T) *operationFixture {
	t.Helper()
	s := logRepo(t, osFS{})
	f := &operationFixture{store: s, root: s.root, copyID: "copy-1", obligation: "ob-1"}
	f.first = commitNode(t, s, "op:node-1", NodeRequest{
		NewLine: "main", Changes: []Change{blobChange("a.txt", "one", 0o644)},
	})
	f.second = commitNode(t, s, "op:node-2", NodeRequest{
		Line: f.first.Line, Parent: f.first.ID, Changes: []Change{blobChange("a.txt", "two", 0o644)},
	})
	f.treeFirst = nodeTreeHash(t, s, f.first.ID)
	f.treeSecond = nodeTreeHash(t, s, f.second.ID)
	return f
}

// nodeTreeHash returns the tree hash of a node.
func nodeTreeHash(t *testing.T, s *Store, id NodeID) string {
	t.Helper()
	node := s.idx.nodes[id]
	if node == nil {
		t.Fatalf("node %v is not in the projection", id)
	}
	return node.root.String()
}

// appendRecord appends one typed record and fails the test on any error.
func appendRecord(t *testing.T, s *Store, op string, ask RecordAsk, out RecordOut) RecordOut {
	t.Helper()
	result, executed, err := s.AppendOperation(t.Context(), op, ask, out)
	requireOK(t, err)
	if !executed {
		t.Fatalf("the operation %q was not executed", op)
	}
	return result
}

// reopen opens a second handle on the repository of the fixture.
func reopen(t *testing.T, f *operationFixture) *Store {
	t.Helper()
	s, err := Open(t.Context(), f.root)
	requireOK(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// pendingHolderKinds lists the kinds of the pending holds of a store.
func pendingHolderKinds(t *testing.T, s *Store) []string {
	t.Helper()
	var kinds []string
	requireOK(t, s.withReadIndex(t.Context(), func(idx *index) error {
		for _, holder := range idx.pendingHolders() {
			kinds = append(kinds, holder.Kind)
		}
		slices.Sort(kinds)
		return nil
	}))
	return kinds
}

// holderRef returns the reference of the record of an operation.
func holderRef(t *testing.T, s *Store, op, kind string) RecordRef {
	t.Helper()
	info, ok := s.idx.ext.records[recordKey(op, kind)]
	if !ok {
		t.Fatalf("the operation %q has no %s record", op, kind)
	}
	return RecordRef{Seq: info.Seq, Op: op, Step: kind}
}

// projectOpenAsk is the ask and the result of the capture ledger.
func (f *operationFixture) projectOpenAsk() (*ProjectOpenAsk, *ProjectOpenOut) {
	return &ProjectOpenAsk{
		Project: operationProject, MetaProjectID: "meta-1", ShortRadix: 36, ShortWidth: 6,
	}, &ProjectOpenOut{AtUTCns: 1}
}

// openProject opens the capture ledger of the project.
func (f *operationFixture) openProject(t *testing.T) {
	t.Helper()
	ask, out := f.projectOpenAsk()
	appendRecord(t, f.store, "op:project", ask, out)
}

// copyRegisterAsk is the ask and the result of the copy registration.
func (f *operationFixture) copyRegisterAsk() (*CopyRegisterAsk, *CopyRegisterOut) {
	ask := &CopyRegisterAsk{
		Project:       operationProject,
		CopyID:        f.copyID,
		Registration:  &Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"},
		ScopeHash:     "scope-1",
		Visibility:    "online",
		InitialV:      VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
		BaselineImage: NodeImage{Kind: "existing", NodeID: f.second.ID, Tree: f.treeSecond},
	}
	out := &CopyRegisterOut{
		AtUTCns: 2, NewCopyCodes: []uint64{1}, Generation: 1, CopyCode: 1,
		Node: f.second.ID, Line: f.second.Line,
	}
	return ask, out
}

// registerCopy registers the copy of the fixture.
func (f *operationFixture) registerCopy(t *testing.T) {
	t.Helper()
	ask, out := f.copyRegisterAsk()
	appendRecord(t, f.store, "op:copy", ask, out)
}

// bindAsk is the ask and the result of the binding of the copy.
func (f *operationFixture) bindAsk() (*BindAsk, *BindOut) {
	return &BindAsk{
		Project: operationProject,
		Effect: BindEffect{
			Reason: "register", CopyID: f.copyID,
			NewR:          Registration{RegistrationID: "reg-1", CanonicalPath: "/tmp/work", FsID: "fs-1", HandleType: "dir"},
			NewGeneration: 1,
			NewV:          VersionRef{LineID: f.second.Line, NodeID: f.second.ID},
			Thread:        f.thread(),
			ExpectedAfter: Expectation{CopyID: f.copyID, ExpectedLine: f.second.Line, ExpectedGeneration: 1, AnchorNode: f.second.ID},
		},
	}, &BindOut{AtUTCns: 2, Generation: 1}
}

// bindCopy binds the copy of the fixture to the version it shows.
func (f *operationFixture) bindCopy(t *testing.T) {
	t.Helper()
	ask, out := f.bindAsk()
	appendRecord(t, f.store, "op:bind", ask, out)
}

// planRows returns the rows of the plan of the fixture.
func (f *operationFixture) planRows() []PlanRow {
	return []PlanRow{{
		Path: "a.txt", AllowedActions: []string{"replace"},
		ExpectedF:   FileState{Type: "regular", Blob: blobPtr(contentHash([]byte("one")).String()), Size: 3, Mode: 0o644},
		MaxNewBytes: 1024,
	}}
}

// planSeal returns the seal of the plan of the fixture.
func (f *operationFixture) planSeal() PlanSeal {
	rows := f.planRows()
	return PlanSeal{
		PlanID: "plan-1", PartCount: 1, RowCount: uint64(len(rows)),
		Digest: planPartDigest(rows),
	}
}

// copyState returns the copy of the fixture.
func (f *operationFixture) copyState() CopyState {
	return CopyState{CopyID: f.copyID, RegistrationID: "reg-1", Generation: 1}
}

// currentCopy returns the copy the ledger holds right now.
//
// The catalog binds the copy more than once, so a record of a later case
// names the copy of the ledger and not the one the fixture started with.
func (f *operationFixture) currentCopy(t *testing.T) CopyState {
	t.Helper()
	var out CopyState
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error {
		state, ok := idx.ext.copies[f.copyID]
		if !ok {
			return errors.New("the copy of the fixture is not registered")
		}
		out = CopyState{
			CopyID:         state.CopyID,
			RegistrationID: state.Registration.RegistrationID,
			Generation:     state.Generation,
		}
		return nil
	}))
	return out
}

// thread returns the thread of the fixture.
func (f *operationFixture) thread() ThreadRef {
	return ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}
}

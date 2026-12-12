package host

// The tests of the pending-capture restore and the owed accounting of a
// managed session.
//
// A prepared record that no Post could settle stays with the run, and the
// session keeps count of it: the Close of the session names the records
// it still owes. Every path that leaves such a record behind is pinned
// here: the capture that fails to settle, the three paths of the sealing
// that fail, the settle that ends an owed record and the count the Close
// reports.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/tool"
)

// owedTool is the writer of the fixture.
//
// The tool runs and may write through the write gate of its operation, so
// a fixture that writes nothing leaves a capture that never started.
type owedTool struct {
	mu       sync.Mutex
	executes int
	writes   int

	// write reports that the tool changes the managed root.
	write bool
}

// Info announces the tool.
func (t *owedTool) Info() tool.ToolInfo {
	return tool.ToolInfo{
		Name:             "writer",
		Description:      "writes one path of the managed root",
		RequiresApproval: true,
	}
}

// Execute runs the tool and, when the fixture writes, changes the root
// through the write gate of the operation.
func (t *owedTool) Execute(ctx context.Context, _ json.RawMessage) (*tool.ToolResult, error) {
	t.mu.Lock()
	t.executes++
	t.mu.Unlock()
	if t.write {
		op, err := OperationFromContext(ctx)
		if err != nil {
			return tool.NewErrorResult("the call ran without an operation: %v", err), nil
		}
		receipt, err := op.Write.Write(ctx, "a.txt", []byte("two"))
		if err != nil {
			return tool.NewErrorResult("the write of the call failed: %v", err), nil
		}
		if !receipt.Verified() {
			return tool.NewErrorResult("the write of the call was not verified: %s", receipt.Status), nil
		}
		t.mu.Lock()
		t.writes++
		t.mu.Unlock()
	}
	return tool.NewTextResult("done"), nil
}

// owedStopper proves that the writers of a call stopped.
//
// The fixture shapes the proof of the stop: the proof may fail, it may
// name no seal and it may claim a writer that really ran.
type owedStopper struct {
	mu   sync.Mutex
	asks int

	// failFirst is the number of the first asks that fail.
	failFirst int

	// failAll reports that every ask fails.
	failAll bool

	// noSeal reports that the proof names no seal.
	noSeal bool

	// joined reports that the proof claims a writer that really ran.
	joined bool

	// blob is the content object the proof of a joined writer names.
	blob string

	// onAsk observes every ask of the stop.
	onAsk func(ask int)
}

// VerifyStop answers with the proof of the stop.
func (s *owedStopper) VerifyStop(_ context.Context, op fileversion.OperationID) (fileversion.StopProof, error) {
	s.mu.Lock()
	s.asks++
	ask := s.asks
	s.mu.Unlock()
	if s.onAsk != nil {
		s.onAsk(ask)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failAll || ask <= s.failFirst {
		return fileversion.StopProof{}, fmt.Errorf("the writers of %q did not stop", op)
	}
	proof := fileversion.StopProof{
		Stop: fileversion.StopEvidence{
			Method: "test", IssuerID: "host-owed-test", InstanceID: "test-1",
			ExecutionDomain: "test", ArmID: string(op), OperationID: op,
		},
		Disposition: fileversion.DispositionNeverStarted,
		SealID:      "seal-owed",
	}
	if s.joined {
		proof.Disposition = fileversion.DispositionJoined
		proof.LastWriteOrdinal = 1
		proof.ReceiptBlob = s.blob
	}
	if s.noSeal {
		proof.SealID = ""
	}
	return proof, nil
}

// owedFixture is a managed session with one registered writer.
type owedFixture struct {
	*sessionFixture

	// session is the managed session of the fixture.
	session *Session

	// tool is the registered writer of the fixture.
	tool *owedTool

	// stopper is the stopping capability of the policy.
	stopper *owedStopper
}

// newOwedFixture builds the fixture of the owed accounting.
func newOwedFixture(t *testing.T, live *owedTool, stopper *owedStopper) *owedFixture {
	t.Helper()
	f := newSessionFixture(t)
	owned := f.ownStore(t, f.store)
	policy := Policy{
		Access:         KnownTargets,
		Targets:        func(json.RawMessage) ([]string, error) { return []string{"a.txt"}, nil },
		MaxOutputBytes: 1024,
		Stopper:        stopper,
		Writes:         &fakeWriteGate{},
	}
	provider := &approvalProvider{name: "writer", args: json.RawMessage(`{"path":"a.txt"}`)}
	config := f.config(owned)
	config.Provider = provider
	config.Registrations = []Registration{{ID: "reg-owed", Tool: live, Policy: policy}}
	config.Approval = func(tool.ToolInfo, json.RawMessage) bool { return true }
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
	first := qaCommitNode(t, t.Context(), handle, "owed:node-1", fileversion.NodeRequest{
		NewLine: "main",
		Changes: []fileversion.Change{{Path: "a.txt", Src: fileversion.Source{Data: []byte("one")}}},
	})
	registry, err := fileversion.OpenRootRegistry(f.registry)
	if err != nil {
		t.Fatalf("fileversion.OpenRootRegistry: %v", err)
	}
	registration, ok := registry.LookupRoot(f.work)
	if !ok {
		t.Fatal("the managed directory is not registered")
	}
	qaAppend(t, t.Context(), handle, "owed:project", &fileversion.ProjectOpenAsk{
		Project: "proj-1", MetaProjectID: "meta-1", ShortRadix: 36, ShortWidth: 6,
	}, &fileversion.ProjectOpenOut{AtUTCns: 1})
	qaAppend(t, t.Context(), handle, "owed:copy", &fileversion.CopyRegisterAsk{
		Project: "proj-1", CopyID: "copy-1", Registration: &registration,
		ScopeHash: "scope-1", Visibility: "online",
		InitialV:      fileversion.VersionRef{LineID: first.Line, NodeID: first.ID},
		BaselineImage: fileversion.NodeImage{Kind: "existing", NodeID: first.ID},
	}, &fileversion.CopyRegisterOut{
		AtUTCns: 2, NewCopyCodes: []uint64{1}, Generation: 1, CopyCode: 1,
		Node: first.ID, Line: first.Line,
	})
	if err := registry.RegisterCopy(t.Context(), registration.RegistrationID, "copy-1"); err != nil {
		t.Fatalf("RegisterCopy: %v", err)
	}
	qaAppend(t, t.Context(), handle, "owed:bind", &fileversion.BindAsk{
		Project: "proj-1",
		Effect: fileversion.BindEffect{
			Reason: "register", CopyID: "copy-1", NewR: registration, NewGeneration: 1,
			NewV:   fileversion.VersionRef{LineID: first.Line, NodeID: first.ID},
			Thread: fileversion.ThreadRef{StoreNamespace: "ns-1", ThreadID: "th-1"},
			ExpectedAfter: fileversion.Expectation{
				CopyID: "copy-1", ExpectedLine: first.Line,
				ExpectedGeneration: 1, AnchorNode: first.ID,
			},
		},
	}, &fileversion.BindOut{AtUTCns: 3, Generation: 1})
	writeRunFile(t, f.work, "a.txt", "one")
	return &owedFixture{sessionFixture: f, session: session, tool: live, stopper: stopper}
}

// startRun starts the managed run of the fixture.
func (f *owedFixture) startRun(t *testing.T, ctx context.Context) *Run {
	t.Helper()
	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "hello", HostRequestID: "req-owed"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	return run
}

// owedCapturesOf reports how many prepared records the session counts as
// owed.
func owedCapturesOf(session *Session) int {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.owedCaptures
}

// owedRecordsOf reports how many prepared records the Close of the
// session says the session still owes.
//
// The second result reports whether the Close names prepared records at
// all: a Close that refuses for another reason names none.
func owedRecordsOf(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	const marker = "still owes "
	index := strings.Index(err.Error(), marker)
	if index < 0 {
		return 0, false
	}
	rest := err.Error()[index+len(marker):]
	count := 0
	if _, scanErr := fmt.Sscanf(rest, "%d prepared records", &count); scanErr != nil {
		return 0, false
	}
	return count, true
}

// TestPostCaptureFailureLeavesPendingWork checks that a capture that
// does not settle leaves its prepared record with the run.
//
// The Post of a call that fails to apply its capture is a hard error, and
// the prepared record of the call is not lost: the run still holds it and
// the session still owes it.
func TestPostCaptureFailureLeavesPendingWork(t *testing.T) {
	f := newOwedFixture(t, &owedTool{}, &owedStopper{noSeal: true})
	run := f.startRun(t, t.Context())
	_, err := run.Run(t.Context())
	if err == nil {
		t.Fatal("the run succeeded although the capture did not settle")
	}
	if !strings.Contains(err.Error(), "did not settle") {
		t.Fatalf("the run failed with %v, want the failure of the capture", err)
	}
	// The record is still there: the run owns it.
	handle, exposed := run.PendingCapture()
	if !exposed {
		t.Fatal("the prepared record of the failed call was dropped")
	}
	if handle.Operation == "" {
		t.Fatal("the pending record carries no operation")
	}
	// The session owes exactly this record. The finishing work of the
	// run fails to seal the record as well, and that failure is the one
	// under test.
	_, _ = run.WaitSaved(t.Context())
	count, mentioned := owedRecordsOf(f.session.Close(t.Context()))
	if !mentioned {
		t.Fatal("the close of the session names no prepared record, want the record it owes")
	}
	if count != 1 {
		t.Fatalf("the close of the session names %d prepared records, want exactly one", count)
	}
}

// TestSealFailurePathsMarkTheRecordOwed checks that every path of the
// sealing that fails leaves the record owed.
//
// A call that was admitted and then cancelled never reached its Post. The
// sealing of that record fails in three ways: the stop cannot be proven,
// the writer really ran and the seal of the preparation is refused. Every
// one of them leaves the record with the run and the session owes it.
func TestSealFailurePathsMarkTheRecordOwed(t *testing.T) {
	cases := []struct {
		name    string
		stopper *owedStopper
	}{
		{name: "the stop of the sealing fails", stopper: &owedStopper{failAll: true}},
		{name: "the writer really ran", stopper: &owedStopper{joined: true}},
		{name: "the seal of the preparation is refused", stopper: &owedStopper{noSeal: true}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			f := newOwedFixture(t, &owedTool{}, testCase.stopper)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			restore := hookStep
			hookStep = func(step string) {
				if step == "pre" {
					cancel()
				}
			}
			t.Cleanup(func() { hookStep = restore })
			run := f.startRun(t, ctx)
			if _, err := run.Run(ctx); err == nil {
				t.Fatal("the cancelled run reported no failure")
			}
			// The sealing of the record failed, and that failure is the
			// one under test.
			_, _ = run.WaitSaved(t.Context())
			// The record is still with the run.
			if _, exposed := run.PendingCapture(); !exposed {
				t.Fatal("the prepared record of the cancelled call was dropped")
			}
			// The session owes exactly this record.
			count, mentioned := owedRecordsOf(f.session.Close(t.Context()))
			if !mentioned {
				t.Fatal("the close of the session names no prepared record, want the record it owes")
			}
			if count != 1 {
				t.Fatalf("the close of the session names %d prepared records, want exactly one", count)
			}
		})
	}
}

// TestPostSuccessSettlesTheRecord checks that a record that was owed is
// settled when the sealing of the run succeeds.
//
// The Post of a call that cannot prove its stop leaves the record owed.
// The finishing work of the run seals that record later, and the seal
// settles it: the session owes nothing afterwards.
func TestPostSuccessSettlesTheRecord(t *testing.T) {
	f := newOwedFixture(t, &owedTool{}, &owedStopper{failFirst: 1})
	run := f.startRun(t, t.Context())
	if _, err := run.Run(t.Context()); err == nil {
		t.Fatal("the run succeeded although the stop was not proven")
	}
	if _, err := run.WaitSaved(t.Context()); err != nil {
		t.Fatalf("the finishing work of the run failed: %v", err)
	}
	// The seal settled the record: the run holds nothing.
	if _, exposed := run.PendingCapture(); exposed {
		t.Fatal("the settled record is still with the run")
	}
	// The session owes nothing: the Close names no prepared record.
	count, mentioned := owedRecordsOf(f.session.Close(t.Context()))
	if mentioned {
		t.Fatalf("the close of the session names %d prepared records, want none", count)
	}
}

// TestCloseReportsTheOwedCount checks that the Close of the session names
// the records it still owes.
//
// The Close refuses with ErrPendingWork for an outstanding obligation as
// well, so the count of the prepared records has to be read from the Close
// itself: a session that owes a record names it, a session that owes
// none names no prepared record.
func TestCloseReportsTheOwedCount(t *testing.T) {
	// A session that owes a prepared record names it.
	f := newOwedFixture(t, &owedTool{}, &owedStopper{failAll: true})
	// The count of the session is read while the finishing work asks
	// for the stop: the Post of the failed call has marked the record by
	// then, and the count the Close reports comes from that mark.
	counted := []int{}
	f.stopper.onAsk = func(ask int) {
		if ask == 2 {
			counted = append(counted, owedCapturesOf(f.session))
		}
	}
	run := f.startRun(t, t.Context())
	if _, err := run.Run(t.Context()); err == nil {
		t.Fatal("the run succeeded although the stop was not proven")
	}
	// The sealing of the record failed, and that failure is the one
	// under test.
	_, _ = run.WaitSaved(t.Context())
	err := f.session.Close(t.Context())
	if !errors.Is(err, fileversion.ErrPendingWork) {
		t.Fatalf("the close of the session returned %v, want ErrPendingWork", err)
	}
	count, mentioned := owedRecordsOf(err)
	if !mentioned {
		t.Fatalf("the close of the session returned %v, want the count of the records it owes", err)
	}
	if count != 1 {
		t.Fatalf("the close of the session names %d prepared records, want exactly one", count)
	}
	if len(counted) != 1 {
		t.Fatalf("the finishing work asked for the stop %d times, want once", len(counted))
	}
	if counted[0] != 1 {
		t.Fatalf("the session counted %d owed records after the failed call, want one", counted[0])
	}

	// A session that owes no prepared record names none.
	other := newOwedFixture(t, &owedTool{}, &owedStopper{})
	otherRun := other.startRun(t, t.Context())
	if _, err := otherRun.Run(t.Context()); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	if _, err := otherRun.WaitSaved(t.Context()); err != nil {
		t.Fatalf("the finishing work of the run failed: %v", err)
	}
	if count, mentioned := owedRecordsOf(other.session.Close(t.Context())); mentioned {
		t.Fatalf("the close of the session names %d prepared records, want none", count)
	}
}

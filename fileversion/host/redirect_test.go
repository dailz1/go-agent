package host

// The tests of the redirect lane of the session.
//
// The fixture is the real surface: a real repository, a real registered
// copy, a real bound thread, a real session store and the real kernel
// settlement. The provider of a test holds the model call until the test
// releases it or the redirect stops the run. A proof store records the
// records the lane confirmed, can refuse the sync and can cut the context
// of the caller right after a sync; the seams of the lane record the
// kernel calls and cut the call at a durable boundary, so the retry
// continues from the stage its records reached.

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/store"
)

// trace is one ordered list of events of a test.
type trace struct {
	mu     sync.Mutex
	events []string
}

func (tr *trace) add(event string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.events = append(tr.events, event)
}

func (tr *trace) list() []string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return slices.Clone(tr.events)
}

func (tr *trace) count(prefix string) int {
	n := 0
	for _, event := range tr.list() {
		if strings.HasPrefix(event, prefix) {
			n++
		}
	}
	return n
}

// redirectProofStore records the confirmations of the lane and can refuse
// the sync, before it or after it ran.
type redirectProofStore struct {
	DurableStore

	// synced holds the records SyncThreadRecord was asked to confirm.
	synced []store.Record

	// syncErr makes SyncThreadRecord fail with this error before the sync.
	syncErr error

	// failAfterSync makes SyncThreadRecord run the real sync and then
	// fail with this error, as a directory chain that cannot be synced
	// after the file landed would.
	failAfterSync error

	// trace receives "sync:<id>" for every confirmed record.
	trace *trace
}

func (p *redirectProofStore) SyncThreadRecord(ctx context.Context, thread string, rec store.Record) error {
	if p.syncErr != nil {
		return p.syncErr
	}
	if err := p.DurableStore.SyncThreadRecord(ctx, thread, rec); err != nil {
		return err
	}
	p.synced = append(p.synced, rec)
	if p.trace != nil {
		p.trace.add("sync:" + rec.ID)
	}
	return p.failAfterSync
}

// Close closes the wrapped store when it is closable: the wrapper must not
// hide the handle, or a reopened fixture finds the first instance still
// registered.
func (p *redirectProofStore) Close() error {
	if closer, ok := p.DurableStore.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// cancelStore is the proof store of the redirect tests with the cut after
// a sync: the cut ends the context of the caller right after the n-th
// successful sync, as a crash between the session sync and the project
// acknowledgement.
type cancelStore struct {
	*redirectProofStore

	// afterSync cuts after the n-th successful sync.
	afterSync int
	cut       context.CancelFunc
	syncs     int
}

func (c *cancelStore) SyncThreadRecord(ctx context.Context, thread string, rec store.Record) error {
	err := c.redirectProofStore.SyncThreadRecord(ctx, thread, rec)
	if err == nil && c.afterSync > 0 {
		c.syncs++
		if c.syncs == c.afterSync && c.cut != nil {
			c.cut()
		}
	}
	return err
}

// failStartStore refuses to forward the run_started record of the kernel
// once, after the wrapper of the session wrote its expectation: the
// expectation then stands without the row.
type failStartStore struct {
	DurableStore
	fail sync.Once
}

func (s *failStartStore) Append(ctx context.Context, thread string, expected int64, records ...store.Record) (int64, error) {
	for _, record := range records {
		if record.Kind != store.KindRunStarted {
			continue
		}
		refused := false
		s.fail.Do(func() { refused = true })
		if refused {
			return 0, errors.New("the run_started record did not land")
		}
	}
	return s.DurableStore.Append(ctx, thread, expected, records...)
}

// redirectFixture is a run fixture whose provider holds the model call.
type redirectFixture struct {
	*runFixture

	// t is the test of the fixture.
	t *testing.T

	// proofs records the confirmations of the lane.
	proofs *cancelStore

	// trace records the kernel calls, the confirmations and the durable
	// boundaries, in order.
	trace *trace

	// tokens are the tokens the lane handed the kernel, in order.
	tokens []agent.SettlementToken

	// hold blocks the lane at atStage until the test releases it.
	hold    chan struct{}
	atStage string
}

// newRedirectFixture builds the fixture and installs its seams.
func newRedirectFixture(t *testing.T, inner func(DurableStore) DurableStore) *redirectFixture {
	t.Helper()
	f := &redirectFixture{trace: &trace{}, hold: make(chan struct{}), t: t}
	previous := wrapDurableStore
	wrapDurableStore = func(raw DurableStore) DurableStore {
		if inner != nil {
			raw = inner(raw)
		}
		f.proofs = &cancelStore{redirectProofStore: &redirectProofStore{DurableStore: raw, trace: f.trace}}
		return f.proofs
	}
	f.runFixture = newRunFixtureWith(t)
	wrapDurableStore = previous
	f.provider.gate = make(chan struct{})
	previousSettle, previousSeam := settleThread, redirectSeam
	settleThread = func(ctx context.Context, a *agent.Agent, token agent.SettlementToken) error {
		if run := f.session.currentRun(); run != nil && !run.joined() {
			f.trace.add("settle-before-join")
		}
		f.trace.add("settle:" + token.RunID + ":" + fmtHead(token.ExpectedHead))
		f.tokens = append(f.tokens, token)
		return previousSettle(ctx, a, token)
	}
	redirectSeam = func(stage string) {
		f.trace.add("seam:" + stage)
		if f.atStage == stage {
			<-f.hold
		}
	}
	previousStop := runStopped
	runStopped = func(*Run) { f.trace.add("stop") }
	t.Cleanup(func() { settleThread, redirectSeam, runStopped = previousSettle, previousSeam, previousStop })
	return f
}

// holdFirstScan holds the first round-start scan of the fixture until the
// test releases it, so the finishing work of a run cannot complete.
func (f *redirectFixture) holdFirstScan() (entered chan struct{}, release chan struct{}) {
	previous := scanWorkspace
	entered, release = make(chan struct{}), make(chan struct{})
	var once sync.Once
	scanWorkspace = func(ctx context.Context, w *fileversion.Workspace, seat *fileversion.Seat, req fileversion.ScanRequest) (fileversion.ScanResult, error) {
		once.Do(func() { close(entered); <-release })
		return previous(ctx, w, seat, req)
	}
	f.t.Cleanup(func() { scanWorkspace = previous })
	return entered, release
}

// fmtHead renders a head for the trace.
func fmtHead(head int64) string {
	return strings.TrimSpace(strings.ReplaceAll(time.Duration(head).String(), "ns", "")) + "#" + itoa(head)
}

// itoa renders an integer without a locale.
func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	digits := ""
	for n > 0 {
		digits = string(rune('0'+n%10)) + digits
		n /= 10
	}
	return digits
}

// start begins one run in the background and waits until its model call
// arrived. The returned channel receives the result error of the run.
func (f *redirectFixture) start(t *testing.T, request string) (*Run, <-chan error) {
	t.Helper()
	run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: request, HostRequestID: request})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	return run, f.launch(run)
}

// launch runs the run in the background and waits until its model call
// arrived.
func (f *redirectFixture) launch(run *Run) <-chan error {
	calls := f.provider.callCount()
	done := f.launchNoWait(run)
	waitFor(f.t, func() bool { return f.provider.callCount() > calls })
	return done
}

// launchNoWait runs the run in the background without waiting for its
// model call.
func (f *redirectFixture) launchNoWait(run *Run) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := run.Run(context.Background())
		done <- err
	}()
	return done
}

// redirect calls the entry on the context of the test.
func (f *redirectFixture) redirect(t *testing.T) OperationStatus {
	t.Helper()
	status, err := f.session.CancelAndRedirect(t.Context(), RedirectRequest{Thread: "th-1"})
	if err != nil {
		t.Fatalf("CancelAndRedirect: %v", err)
	}
	return status
}

// redirectIn calls the entry on the context the test holds.
func (f *redirectFixture) redirectIn(ctx context.Context, t *testing.T) (OperationStatus, error) {
	t.Helper()
	return f.session.CancelAndRedirect(ctx, RedirectRequest{Thread: "th-1"})
}

// state reads the redirect of the duty of the session.
func (f *redirectFixture) state(t *testing.T) fileversion.RedirectState {
	t.Helper()
	duty, err := f.session.openDuty(t.Context())
	if err != nil {
		t.Fatalf("openDuty: %v", err)
	}
	if duty == nil {
		t.Fatalf("the thread has no open duty")
	}
	state, frozen, err := f.session.workspace.RedirectOfDuty(t.Context(), duty.Obligation)
	if err != nil {
		t.Fatalf("RedirectOfDuty: %v", err)
	}
	if !frozen {
		t.Fatalf("the duty %q is not frozen", duty.Obligation)
	}
	return state
}

// history reads the whole log of the thread of the session.
func (f *redirectFixture) history(t *testing.T) []store.Record {
	t.Helper()
	records, err := f.session.store.Store.History(t.Context(), "th-1", 0)
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	return records
}

// kinds lists the kinds of the records of the history.
func kinds(records []store.Record) []string {
	out := make([]string, 0, len(records))
	for _, record := range records {
		out = append(out, record.Kind)
	}
	return out
}

// records lists the typed operation records of the project log.
func (f *redirectFixture) records(t *testing.T) []fileversion.RecordEntry {
	t.Helper()
	handle, err := fileversion.Open(t.Context(), f.repo)
	if err != nil {
		t.Fatalf("fileversion.Open: %v", err)
	}
	defer handle.Close()
	entries, err := handle.Records(t.Context())
	if err != nil {
		t.Fatalf("Records: %v", err)
	}
	return entries
}

// countKind counts the records of a kind.
func countKind(entries []fileversion.RecordEntry, kind string) int {
	n := 0
	for _, entry := range entries {
		if entry.Kind == kind {
			n++
		}
	}
	return n
}

// requireDone fails unless the status is done at D with no error.
func requireDone(t *testing.T, status OperationStatus, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("the redirect returned %v", err)
	}
	if !status.Done || status.Err != nil {
		t.Fatalf("the redirect stopped before D: done=%v err=%v", status.Done, status.Err)
	}
}

// requireReport fails unless the status stopped before D with the report.
func requireReport(t *testing.T, status OperationStatus, err error, report string, sentinel error) {
	t.Helper()
	if err != nil {
		t.Fatalf("the redirect returned %v", err)
	}
	if status.Done {
		t.Fatalf("the redirect completed, want a stop with %q", report)
	}
	if status.Err == nil || !strings.Contains(status.Err.Error(), report) || !errors.Is(status.Err, sentinel) {
		t.Fatalf("the redirect stopped with %v, want the report %q (%v)", status.Err, report, sentinel)
	}
}

// waitFor polls a condition with a bound; a condition that never holds
// fails the test.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("the condition never held")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// ctxErr returns the error of the context the invocation runs on.
func (r *Run) ctxErr() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.streamCtx == nil {
		return nil
	}
	return r.streamCtx.Err()
}

// dropToken removes the credential the kernel copied, as a host that
// never observed the exit callback would hold none.
func (r *Run) dropToken() {
	r.mu.Lock()
	r.token = nil
	r.mu.Unlock()
}

// recordedToken reads the token the run_exit record of the duty kept.
func (f *redirectFixture) recordedToken(t *testing.T, state fileversion.RedirectState) fileversion.SessionToken {
	t.Helper()
	owner := state.Owner
	ref, err := f.session.workspace.ExitOf(t.Context(), state.Obligation, owner)
	if err != nil {
		t.Fatalf("ExitOf: %v", err)
	}
	exit, err := f.session.workspace.RunExitOf(t.Context(), ref)
	if err != nil {
		t.Fatalf("RunExitOf: %v", err)
	}
	token, err := fileversion.DecodeSessionToken(exit.ExitToken)
	if err != nil {
		t.Fatalf("DecodeSessionToken: %v", err)
	}
	return token
}

// TestRedirectFreezeLinearizesAllHostWrites checks that the freeze is
// durable before the original context is signalled, that a frozen thread
// admits no host write (no resume, no new run) and that a retried
// redirect returns the progress of the first one.
func TestRedirectFreezeLinearizesAllHostWrites(t *testing.T) {
	f := newRedirectFixture(t, nil)
	run, runDone := f.start(t, "linearize")
	// The lane holds at "joined": the freeze is durable, the run was
	// stopped and joined, and nothing after the join happened yet.
	f.atStage = "joined"
	var status OperationStatus
	var err error
	done := make(chan struct{})
	go func() {
		status, err = f.redirectIn(context.Background(), t)
		close(done)
	}()
	waitFor(t, func() bool { return f.trace.count("seam:joined") == 1 })
	// The freeze frame is durable and the run was stopped after it.
	if state := f.state(t); state.Stage != fileversion.RedirectStageW || state.Freeze.Op == "" {
		t.Fatalf("the redirect is at stage %q with the freeze %v, want W with a freeze record", state.Stage, state.Freeze)
	}
	if run.ctxErr() == nil {
		t.Fatal("the original context was not signalled after the freeze")
	}
	events := f.trace.list()
	if f.trace.count("seam:W") != 1 || slices.Index(events, "seam:W") < 0 || slices.Index(events, "stop") < slices.Index(events, "seam:W") {
		t.Fatalf("the trace is %v, want the freeze boundary before the stop", events)
	}
	// A frozen thread admits no host write: a resume and a second run
	// are refused without entering the kernel, and the seat stays.
	if _, err := f.session.ResumeThread(t.Context(), "th-1"); !errors.Is(err, fileversion.ErrFrozen) && !errors.Is(err, fileversion.ErrBusy) {
		t.Fatalf("the resume of a frozen thread returned %v, want a freeze or seat refusal", err)
	}
	second, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "second", HostRequestID: "second"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	if _, err := second.Run(context.Background()); !errors.Is(err, fileversion.ErrBusy) {
		t.Fatalf("the second run returned %v, want ErrBusy from the kept seat", err)
	}
	// A retried redirect while the first one is frozen returns the
	// progress of the same redirect: no second freeze.
	retry := make(chan OperationStatus, 1)
	go func() {
		s, _ := f.redirectIn(context.Background(), t)
		retry <- s
	}()
	close(f.hold)
	<-done
	requireDone(t, status, err)
	if s := <-retry; !s.Done {
		t.Fatalf("the retried redirect stopped before D: %v", s.Err)
	}
	if freezes := countKind(f.records(t), "redirect_freeze"); freezes != 1 {
		t.Fatalf("the ledger holds %d redirect_freeze records, want one", freezes)
	}
	if err := <-runDone; err == nil {
		t.Fatal("the stopped run returned nil, want the cancellation")
	}
	history := f.history(t)
	if got := kinds(history); !slices.Contains(got, store.KindRunCancelled) {
		t.Fatalf("the thread holds %v, want the run_cancelled record", got)
	}
	if facts := f.session.LastRedirect(); facts.Stage != fileversion.RedirectStageD || facts.Origin != fileversion.RedirectOriginalCancel {
		t.Fatalf("the facts are %+v, want D by originalCancel", facts)
	}
	// After D the seat is free: the next run of the thread starts.
	third, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "third", HostRequestID: "third"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	thirdDone := f.launch(third)
	waitFor(t, func() bool { return len(f.history(t)) > len(history) })
	close(f.provider.gate)
	if err := <-thirdDone; err != nil {
		t.Fatalf("the third run returned %v", err)
	}
}

// TestRedirectKillEitherSideOfOriginalToken cuts the lane before and
// after the token record and checks that the retry settles with the token
// the run_exit record kept: never one reconstructed from the thread, never
// a refreshed head, never before the join, and never followed by a resume.
func TestRedirectKillEitherSideOfOriginalToken(t *testing.T) {
	t.Run("cut before the token record", func(t *testing.T) {
		f := newRedirectFixture(t, nil)
		_, _ = f.start(t, "kill-w")
		ctx, cancel := context.WithCancel(context.Background())
		previous := redirectSeam
		redirectSeam = func(stage string) {
			previous(stage)
			if stage == "joined" {
				cancel()
			}
		}
		status, err := f.redirectIn(ctx, t)
		if err != nil {
			t.Fatalf("the cut redirect returned %v", err)
		}
		if status.Done || f.trace.count("settle:") != 0 || countKind(f.records(t), "redirect_token") != 0 {
			t.Fatalf("the cut redirect done=%v settles=%v: the stage W wrote no token and settled nothing", status.Done, f.trace.count("settle:"))
		}
		redirectSeam = previous
		state := f.state(t)
		if state.Stage != fileversion.RedirectStageW {
			t.Fatalf("the redirect is at %q, want W", state.Stage)
		}
		recorded := f.recordedToken(t, state)
		requireDone(t, f.redirect(t), nil)
		if f.trace.count("settle-before-join") != 0 {
			t.Fatal("the retry settled before the run was joined")
		}
		if len(f.tokens) != 1 || f.tokens[0] != (agent.SettlementToken{ThreadID: recorded.ThreadID, RunID: recorded.RunID, ExpectedHead: recorded.ExpectedHead}) {
			t.Fatalf("the retry settled with %v, want the token the run_exit record kept %+v", f.tokens, recorded)
		}
		if facts := f.session.LastRedirect(); facts.CancelConfirmed.Seq != uint64(recorded.ExpectedHead) {
			t.Fatalf("the confirmed record is %+v, want the row at the token's head %d", facts.CancelConfirmed, recorded.ExpectedHead)
		}
	})
	t.Run("cut after the token record", func(t *testing.T) {
		f := newRedirectFixture(t, nil)
		_, _ = f.start(t, "kill-p")
		ctx, cancel := context.WithCancel(context.Background())
		previous := redirectSeam
		redirectSeam = func(stage string) {
			previous(stage)
			if stage == fileversion.RedirectStageP {
				cancel()
			}
		}
		status, err := f.redirectIn(ctx, t)
		if err != nil {
			t.Fatalf("the cut redirect returned %v", err)
		}
		redirectSeam = previous
		if status.Done || f.trace.count("settle:") != 0 || countKind(f.records(t), "redirect_token") != 1 {
			t.Fatalf("the cut redirect done=%v settles=%d: stage P wrote one token and settled nothing", status.Done, f.trace.count("settle:"))
		}
		state := f.state(t)
		if state.Stage != fileversion.RedirectStageP || state.Token == nil {
			t.Fatalf("the redirect is at %q, want P with its token", state.Stage)
		}
		recorded := state.Token.OriginalToken
		requireDone(t, f.redirect(t), nil)
		if len(f.tokens) != 1 || f.tokens[0] != (agent.SettlementToken{ThreadID: recorded.ThreadID, RunID: recorded.RunID, ExpectedHead: recorded.ExpectedHead}) {
			t.Fatalf("the retry settled with %v, want the stored token %+v", f.tokens, recorded)
		}
		if len(f.proofs.synced) != 1 || f.proofs.synced[0].Seq != recorded.ExpectedHead {
			t.Fatalf("the lane confirmed %v, want the run_cancelled row at the token's head %d", f.proofs.synced, recorded.ExpectedHead)
		}
	})
	t.Run("a moved head is a conflict, never a refreshed token", func(t *testing.T) {
		f := newRedirectFixture(t, nil)
		_, _ = f.start(t, "kill-conflict")
		ctx, cancel := context.WithCancel(context.Background())
		previous := redirectSeam
		redirectSeam = func(stage string) {
			previous(stage)
			if stage == fileversion.RedirectStageP {
				cancel()
			}
		}
		if _, err := f.redirectIn(ctx, t); err != nil {
			t.Fatalf("the cut redirect returned %v", err)
		}
		redirectSeam = previous
		state := f.state(t)
		recorded := state.Token.OriginalToken
		// The head of the thread moves past the token: a late steering
		// input lands behind the cancelled run.
		if _, err := f.session.managed.EnqueueInputWithID(t.Context(), "th-1", "late", "late"); err != nil {
			t.Fatalf("EnqueueInputWithID: %v", err)
		}
		status := f.redirect(t)
		requireReport(t, status, nil, ReportNeedsDecision, fileversion.ErrRedirectNeedsDecision)
		if got := kinds(f.history(t)); slices.Contains(got, store.KindRunCancelled) {
			t.Fatal("the retry settled the thread although the head moved past the token")
		}
		for _, token := range f.tokens {
			if token.RunID != recorded.RunID || token.ExpectedHead != recorded.ExpectedHead {
				t.Fatalf("the retry handed the kernel %v, want the stored token %+v", token, recorded)
			}
		}
	})
	t.Run("no automatic resume", func(t *testing.T) {
		f := newRedirectFixture(t, nil)
		_, _ = f.start(t, "kill-resume")
		requireDone(t, f.redirect(t), nil)
		history := f.history(t)
		cancelled := slices.Index(kinds(history), store.KindRunCancelled)
		if cancelled < 0 {
			t.Fatal("the thread holds no run_cancelled record")
		}
		for _, record := range history[cancelled+1:] {
			if record.Kind == store.KindRunStarted {
				t.Fatalf("the thread holds a run start after the cancellation: %v", kinds(history))
			}
		}
		if duties := countKind(f.records(t), "obligation_open"); duties != 1 {
			t.Fatalf("the ledger holds %d duties after the redirect, want only the redirected one: a resume opened another", duties)
		}
	})
	t.Run("settle only after the join", func(t *testing.T) {
		f := newRedirectFixture(t, nil)
		entered, release := f.holdFirstScan()
		_, _ = f.start(t, "kill-join")
		<-entered
		statusCh := make(chan OperationStatus, 1)
		go func() {
			st, _ := f.redirectIn(context.Background(), t)
			statusCh <- st
		}()
		waitFor(t, func() bool { return f.trace.count("seam:W") == 1 })
		// The run is stopped but its finishing work cannot complete while
		// the scan is held: the lane waits and settles nothing.
		if f.trace.count("settle:") != 0 || f.trace.count("seam:joined") != 0 {
			t.Fatalf("the lane settled %d times and joined %d times before the run finished", f.trace.count("settle:"), f.trace.count("seam:joined"))
		}
		close(release)
		requireDone(t, <-statusCh, nil)
		if f.trace.count("settle-before-join") != 0 {
			t.Fatal("the lane settled before the run was joined")
		}
	})
	t.Run("a moved head before the token record is a conflict too", func(t *testing.T) {
		f := newRedirectFixture(t, nil)
		_, _ = f.start(t, "kill-conflict-w")
		ctx, cancel := context.WithCancel(context.Background())
		previous := redirectSeam
		redirectSeam = func(stage string) {
			previous(stage)
			if stage == "joined" {
				cancel()
			}
		}
		if _, err := f.redirectIn(ctx, t); err != nil {
			t.Fatalf("the cut redirect returned %v", err)
		}
		redirectSeam = previous
		if f.state(t).Stage != fileversion.RedirectStageW || countKind(f.records(t), "redirect_token") != 0 {
			t.Fatalf("the cut left the redirect at %q with %d tokens", f.state(t).Stage, countKind(f.records(t), "redirect_token"))
		}
		recorded := f.recordedToken(t, f.state(t))
		if _, err := f.session.managed.EnqueueInputWithID(t.Context(), "th-1", "late-w", "late-w"); err != nil {
			t.Fatalf("EnqueueInputWithID: %v", err)
		}
		requireReport(t, f.redirect(t), nil, ReportNeedsDecision, fileversion.ErrRedirectNeedsDecision)
		if slices.Contains(kinds(f.history(t)), store.KindRunCancelled) {
			t.Fatal("the retry settled the thread with a token that was not the recorded one")
		}
		for _, token := range f.tokens {
			if token.ExpectedHead != recorded.ExpectedHead {
				t.Fatalf("the retry handed the kernel the head %d, want the recorded head %d", token.ExpectedHead, recorded.ExpectedHead)
			}
		}
	})
}

// TestRedirectNaturalAndNeverStartedNeedOriginalEvidence checks the two
// exceptions: a natural end confirms the terminal record of this
// invocation before the project confirmation, and a never-established
// invocation is proved from the sealed launch domain, the missing start
// expectation and the admission baseline. Another run's Done, a terminal
// text declaration, a missing callback, an empty history behind a start
// expectation and an admitted writer prove nothing.
func TestRedirectNaturalAndNeverStartedNeedOriginalEvidence(t *testing.T) {
	t.Run("natural end confirms the terminal row before S", func(t *testing.T) {
		f := newRedirectFixture(t, nil)
		// The lane holds at W: the freeze is durable and the stop was not
		// signalled yet, so the model answers and the kernel writes its
		// own terminal while the run is frozen.
		f.atStage = fileversion.RedirectStageW
		run, runDone := f.start(t, "natural")
		statusCh := make(chan OperationStatus, 1)
		go func() {
			st, _ := f.redirectIn(context.Background(), t)
			statusCh <- st
		}()
		waitFor(t, func() bool { return f.trace.count("seam:W") == 1 })
		close(f.provider.gate)
		if err := <-runDone; err != nil {
			t.Fatalf("the natural run returned %v", err)
		}
		terminal, ok := run.expectationOf(fileversion.SessionRoleTerminal)
		if !ok {
			t.Fatal("the wrapper recorded no terminal expectation for the run")
		}
		close(f.hold)
		requireDone(t, <-statusCh, nil)
		if facts := f.session.LastRedirect(); facts.Origin != fileversion.RedirectNatural || facts.TerminalConfirmed.RecordID != terminal.id {
			t.Fatalf("the facts are %+v, want a natural confirmation of the record %q", facts, terminal.id)
		}
		events := f.trace.list()
		sync := slices.Index(events, "sync:"+terminal.id)
		if sync < 0 || slices.Index(events, "seam:S") < sync {
			t.Fatalf("the trace is %v, want the terminal sync before the S boundary", events)
		}
		if len(f.proofs.synced) != 1 || f.proofs.synced[0].Kind != store.KindAgentEvent || int(f.proofs.synced[0].Schema) != terminal.schema {
			t.Fatalf("the lane confirmed %v, want the agent_event of the terminal expectation", f.proofs.synced)
		}
	})
	t.Run("another run's Done proves nothing", func(t *testing.T) {
		f := newRedirectFixture(t, nil)
		f.provider.gate = nil
		_, firstDone := f.start(t, "first")
		if err := <-firstDone; err != nil {
			t.Fatalf("the first run returned %v", err)
		}
		previous := keepExitToken
		keepExitToken = func() bool { return false }
		t.Cleanup(func() { keepExitToken = previous })
		f.provider.gate = make(chan struct{})
		second, _ := f.start(t, "second")
		status := f.redirect(t)
		requireReport(t, status, nil, ReportNeedsDecision, fileversion.ErrRedirectNeedsDecision)
		if f.trace.count("settle:") != 0 || len(f.proofs.synced) != 0 {
			t.Fatalf("the lane settled %d times and confirmed %v on the strength of another run's Done", f.trace.count("settle:"), f.proofs.synced)
		}
		if got := kinds(f.history(t)); slices.Contains(got, store.KindRunCancelled) {
			t.Fatal("the second run was cancelled without its token")
		}
		if second.establishedNow() && countKind(f.records(t), "redirect_confirmed") != 0 {
			t.Fatal("the lane confirmed the redirect without evidence")
		}
	})
	t.Run("a terminal text declaration is not a terminal record", func(t *testing.T) {
		declared := store.Record{Kind: store.KindRoundDeclared, Payload: []byte(`{"kind":"terminal_text","message":{"role":"assistant"}}`)}
		if _, lifecycle := lifecycleRole(declared); lifecycle {
			t.Fatal("a terminal_text declaration counts as the natural terminal of the invocation")
		}
		done := store.Record{Kind: store.KindAgentEvent, Payload: []byte(`{"type":"done","version":1}`)}
		if role, lifecycle := lifecycleRole(done); !lifecycle || role != fileversion.SessionRoleTerminal {
			t.Fatalf("the Done envelope has the role %q lifecycle=%v, want the terminal role", role, lifecycle)
		}
	})
}

// TestRedirectNeverStartedNeedsPositiveEvidence checks the proof of a
// never-established invocation: the sealed launch domain, no start
// expectation, no start since the admission baseline. A start expectation
// whose row is missing is ambiguous and needs a decision.
func TestRedirectNeverStartedNeedsPositiveEvidence(t *testing.T) {
	t.Run("no start expectation proves it", func(t *testing.T) {
		f := newRedirectFixture(t, nil)
		// The start expectation is held before it is written, so the
		// freeze lands while the kernel is still opening the session;
		// released, it fails and the run never enters the session.
		reached, gate := make(chan struct{}), make(chan struct{})
		previous := beforeExpectation
		beforeExpectation = func(ctx context.Context, record store.Record) error {
			close(reached)
			<-gate
			return errors.New("the session expectation did not land")
		}
		t.Cleanup(func() { beforeExpectation = previous })
		f.atStage = fileversion.RedirectStageW
		run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "never", HostRequestID: "never"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		runDone := f.launchNoWait(run)
		<-reached
		statusCh := make(chan OperationStatus, 1)
		go func() {
			st, _ := f.redirectIn(context.Background(), t)
			statusCh <- st
		}()
		waitFor(t, func() bool { return f.trace.count("seam:W") == 1 })
		close(gate)
		if err := <-runDone; err == nil {
			t.Fatal("the run that never entered the session returned nil")
		}
		close(f.hold)
		requireDone(t, <-statusCh, nil)
		if facts := f.session.LastRedirect(); facts.Origin != fileversion.RedirectNeverEstablished {
			t.Fatalf("the facts are %+v, want a never-established confirmation", facts)
		}
		if f.trace.count("settle:") != 0 || len(f.proofs.synced) != 0 {
			t.Fatalf("the lane settled %d times and confirmed %v for a run that never started", f.trace.count("settle:"), f.proofs.synced)
		}
		entries := f.records(t)
		if countKind(entries, "obligation_finish") != 1 || countKind(entries, "session_expect") != 0 || countKind(entries, "run_exit") != 0 {
			t.Fatalf("the never-established duty did not close with its completion: %v", entries)
		}
	})
	t.Run("a start expectation without its row is ambiguous", func(t *testing.T) {
		f := newRedirectFixture(t, func(raw DurableStore) DurableStore { return &failStartStore{DurableStore: raw} })
		reached, gate := make(chan struct{}), make(chan struct{})
		previous := beforeExpectation
		beforeExpectation = func(ctx context.Context, record store.Record) error {
			close(reached)
			<-gate
			return nil
		}
		t.Cleanup(func() { beforeExpectation = previous })
		f.atStage = fileversion.RedirectStageW
		run, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "ambiguous", HostRequestID: "ambiguous"})
		if err != nil {
			t.Fatalf("NewRun: %v", err)
		}
		runDone := f.launchNoWait(run)
		<-reached
		statusCh := make(chan OperationStatus, 1)
		go func() {
			st, _ := f.redirectIn(context.Background(), t)
			statusCh <- st
		}()
		waitFor(t, func() bool { return f.trace.count("seam:W") == 1 })
		close(gate)
		if err := <-runDone; err == nil {
			t.Fatal("the run whose start did not land returned nil")
		}
		close(f.hold)
		requireReport(t, <-statusCh, nil, ReportNeedsDecision, fileversion.ErrRedirectNeedsDecision)
		if entries := f.records(t); countKind(entries, "redirect_confirmed") != 0 || countKind(entries, "session_expect") != 1 {
			t.Fatalf("an expectation without its row was taken for a proof: %v", entries)
		}
	})
}

// TestSettlementConfirmsExactOriginalSlotAndNamespace checks that the lane
// confirms the row at the token's expected head (the next assignable
// sequence, not the one before), with the run_cancelled kind, schema 2 and
// the -cancel ID, from the session's own store: a second store with the
// same thread name is never consulted.
func TestSettlementConfirmsExactOriginalSlotAndNamespace(t *testing.T) {
	f := newRedirectFixture(t, nil)
	_, _ = f.start(t, "slot")
	requireDone(t, f.redirect(t), nil)
	// The duty closed at D: the redirect is read through the thread; the
	// session's own store is the only one the lane consulted.
	states, err := f.session.workspace.RedirectsOfThread(t.Context(), f.session.threadRef())
	if err != nil || len(states) == 0 {
		t.Fatalf("RedirectsOfThread: %v %v", states, err)
	}
	token := states[0].Token.OriginalToken
	history := f.history(t)
	head := token.ExpectedHead
	if head < 1 || int64(len(history)) <= head {
		t.Fatalf("the token head %d is outside the history of %d records", head, len(history))
	}
	if history[head-1].Kind == store.KindRunCancelled {
		t.Fatalf("the record before the head is already a run_cancelled record: %v", kinds(history))
	}
	if len(f.proofs.synced) != 1 {
		t.Fatalf("the lane confirmed %v, want exactly one record", f.proofs.synced)
	}
	row := f.proofs.synced[0]
	if row.Seq != head || row.Kind != store.KindRunCancelled || row.Schema != store.SchemaV2 || row.ID != token.RunID+"-cancel" {
		t.Fatalf("the lane confirmed %+v, want the run_cancelled row of schema 2 with the ID %q at the head %d", row, token.RunID+"-cancel", head)
	}
}

// TestFullUnsyncedSessionRowCannotAdvanceProject checks that a complete
// session row the sync did not confirm advances nothing on the project
// side: the cancellation stays in P without its confirmation, and the
// notice stays the head of its queue without its acknowledgement.
func TestFullUnsyncedSessionRowCannotAdvanceProject(t *testing.T) {
	t.Run("cancel", func(t *testing.T) {
		f := newRedirectFixture(t, nil)
		_, _ = f.start(t, "unsynced")
		f.proofs.syncErr = errors.New("the directory chain cannot be synced")
		requireReport(t, f.redirect(t), nil, ReportSettlementUnconfirmed, fileversion.ErrRedirectSettlementUnconfirmed)
		entries := f.records(t)
		if countKind(entries, "redirect_token") != 1 || countKind(entries, "redirect_confirmed") != 0 {
			t.Fatalf("the project advanced past an unconfirmed row: %v", entries)
		}
		if !slices.Contains(kinds(f.history(t)), store.KindRunCancelled) {
			t.Fatal("the run_cancelled row is not complete in the log")
		}
		f.proofs.syncErr = nil
		requireDone(t, f.redirect(t), nil)
		events := f.trace.list()
		if f.trace.count("sync:") == 0 || slices.Index(events, "seam:S") < slices.IndexFunc(events, func(e string) bool { return strings.HasPrefix(e, "sync:") }) {
			t.Fatalf("the retry confirmed nothing before S: %v", events)
		}
		if countKind(f.records(t), "redirect_confirmed") != 1 {
			t.Fatal("the retry did not confirm exactly once")
		}
	})
	t.Run("notice", func(t *testing.T) {
		previous := wrapDurableStore
		var proofs *redirectProofStore
		wrapDurableStore = func(raw DurableStore) DurableStore {
			proofs = &redirectProofStore{DurableStore: raw}
			return proofs
		}
		n := newNoticeFixture(t)
		wrapDurableStore = previous
		proofs.syncErr = errors.New("the directory chain cannot be synced")
		report, err := n.session.DeliverPending(t.Context())
		if err != nil {
			t.Fatalf("DeliverPending: %v", err)
		}
		if report.Blocked == nil || report.Blocked.Reason != fileversion.PauseConfirmationFailed {
			t.Fatalf("the delivery reported %+v, want a pause for an unconfirmed queue record", report)
		}
		if acks := countKind(noticeRecords(t, n), "outbox_ack"); acks != 0 {
			t.Fatalf("the project holds %d acknowledgements for an unconfirmed row", acks)
		}
		proofs.syncErr = nil
		report, err = n.session.RetryNotifications(t.Context())
		if err != nil {
			t.Fatalf("RetryNotifications: %v", err)
		}
		if len(report.Delivered) != 2 || report.Blocked != nil {
			t.Fatalf("the retry delivered %+v with the block %+v, want both notices", report.Delivered, report.Blocked)
		}
		if acks := countKind(noticeRecords(t, n), "outbox_ack"); acks != 2 {
			t.Fatalf("the project holds %d acknowledgements, want two", acks)
		}
	})
}

// noticeRecords lists the typed operation records of the project of a
// notice fixture.
func noticeRecords(t *testing.T, n *noticeFixture) []fileversion.RecordEntry {
	t.Helper()
	entries, err := n.handle.Records(t.Context())
	if err != nil {
		t.Fatalf("Records: %v", err)
	}
	return entries
}

// TestCrashAfterSessionSyncBeforeProjectAck checks the gap between the
// session sync and the project acknowledgement: the confirmation is
// never appended before the sync, a retry confirms the same record again
// with the same token or key, and the acknowledgement lands exactly once.
func TestCrashAfterSessionSyncBeforeProjectAck(t *testing.T) {
	t.Run("cancel", func(t *testing.T) {
		f := newRedirectFixture(t, nil)
		_, _ = f.start(t, "gap")
		ctx, cancel := context.WithCancel(context.Background())
		f.proofs.afterSync, f.proofs.cut = 1, cancel
		status, err := f.redirectIn(ctx, t)
		if err != nil {
			t.Fatalf("the cut redirect returned %v", err)
		}
		if status.Done || countKind(f.records(t), "redirect_confirmed") != 0 || len(f.proofs.synced) != 1 {
			t.Fatalf("done=%v confirmed=%d synced=%v: the cut after the sync appended the acknowledgement early", status.Done,
				countKind(f.records(t), "redirect_confirmed"), f.proofs.synced)
		}
		f.proofs.afterSync = 0
		requireDone(t, f.redirect(t), nil)
		if countKind(f.records(t), "redirect_confirmed") != 1 || len(f.tokens) != 2 || f.tokens[0] != f.tokens[1] {
			t.Fatalf("the retry confirmed %d times with the tokens %v, want one confirmation and one token", countKind(f.records(t), "redirect_confirmed"), f.tokens)
		}
	})
	t.Run("notice", func(t *testing.T) {
		previous := wrapDurableStore
		var proofs *redirectProofStore
		wrapDurableStore = func(raw DurableStore) DurableStore {
			proofs = &redirectProofStore{DurableStore: raw}
			return proofs
		}
		n := newNoticeFixture(t)
		wrapDurableStore = previous
		proofs.failAfterSync = errors.New("the directory chain cannot be synced")
		report, err := n.session.DeliverPending(t.Context())
		if err != nil {
			t.Fatalf("DeliverPending: %v", err)
		}
		if report.Blocked == nil || len(proofs.synced) != 1 {
			t.Fatalf("the delivery reported %+v after %d syncs, want a pause after one synced row", report, len(proofs.synced))
		}
		proofs.failAfterSync = nil
		if _, err := n.session.RetryNotifications(t.Context()); err != nil {
			t.Fatalf("RetryNotifications: %v", err)
		}
		history, err := n.session.store.Store.History(t.Context(), "th-1", 0)
		if err != nil {
			t.Fatalf("History: %v", err)
		}
		queued := 0
		for _, record := range history {
			if record.Kind == store.KindInputQueued && record.Payload != nil {
				queued++
			}
		}
		if acks := countKind(noticeRecords(t, n), "outbox_ack"); acks != 2 || queued != 1 {
			t.Fatalf("the retry left %d acknowledgements and %d queue rows for th-1, want two and one", acks, queued)
		}
	})
}

// TestRedirectFinishRequiresOpeningEndAndCurrentOwner checks the file side
// in S: the seat stays until the completion frame although the run is
// done, the end scan is a scan of its own even for a run without tools,
// and the opening is never reused as the end.
func TestRedirectFinishRequiresOpeningEndAndCurrentOwner(t *testing.T) {
	f := newRedirectFixture(t, nil)
	run, _ := f.start(t, "finish")
	f.atStage = fileversion.RedirectStageS
	done := make(chan OperationStatus, 1)
	go func() {
		st, _ := f.redirectIn(context.Background(), t)
		done <- st
	}()
	waitFor(t, func() bool { return f.trace.count("seam:S") == 1 })
	if !run.joined() {
		t.Fatal("the run was not joined at S")
	}
	second, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "second", HostRequestID: "second"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	bounded, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := second.Run(bounded); !errors.Is(err, fileversion.ErrBusy) {
		t.Fatalf("a second run reached the seat at S: %v, want ErrBusy", err)
	}
	close(f.hold)
	requireDone(t, <-done, nil)
	var scans []string
	for _, entry := range f.records(t) {
		if entry.Kind == "scan_result" {
			scans = append(scans, entry.Op)
		}
	}
	if len(scans) != 2 || scans[0] == scans[1] || !strings.HasSuffix(scans[1], ":end") {
		t.Fatalf("the project holds the scans %v, want a distinct opening and end scan", scans)
	}
	if facts := f.session.LastRedirect(); !facts.Savepoint.Saved {
		t.Fatalf("the file side committed %+v, want a saved savepoint", facts.Savepoint)
	}
}

// TestInspectThenSettleDecisionOwnTargetOnly checks the explicit decision
// after an inspection: the decision records its own exact target, never
// fills the original token, and a target that moved on to a successor
// authorizes nothing.
func TestInspectThenSettleDecisionOwnTargetOnly(t *testing.T) {
	f := newRedirectFixture(t, nil)
	previous := keepExitToken
	keepExitToken = func() bool { return false }
	t.Cleanup(func() { keepExitToken = previous })
	_, _ = f.start(t, "decide")
	ctx, cancel := context.WithCancel(context.Background())
	cut := redirectSeam
	redirectSeam = func(stage string) {
		cut(stage)
		if stage == "joined" {
			cancel()
		}
	}
	if _, err := f.redirectIn(ctx, t); err != nil {
		t.Fatalf("the cut redirect returned %v", err)
	}
	redirectSeam = cut
	inspection, err := f.session.InspectSettlement(t.Context())
	if err != nil {
		t.Fatalf("InspectSettlement: %v", err)
	}
	if inspection.Target == nil || inspection.OriginalToken != nil || inspection.Stage != fileversion.RedirectStageW {
		t.Fatalf("the inspection is %+v, want the incomplete run at W with no token", inspection)
	}
	status, err := f.session.SettleInspected(t.Context(), SettlementDecision{DecisionID: "decision-1", Expected: *inspection.Target, Choice: fileversion.DecisionSettleInspectedRun})
	requireDone(t, status, err)
	states, err := f.session.workspace.RedirectsOfThread(t.Context(), f.session.threadRef())
	if err != nil || len(states) != 1 {
		t.Fatalf("RedirectsOfThread: %v %v", states, err)
	}
	if states[0].Token != nil || states[0].Confirmed == nil || states[0].Confirmed.Origin != fileversion.RedirectDecisionCancel || states[0].Confirmed.DecisionID != "decision-1" {
		t.Fatalf("the redirect is %+v, want a decision cancellation without an original token", states[0])
	}
	decision, err := f.session.workspace.RedirectDecision(t.Context(), states[0].RedirectID, "decision-1")
	if err != nil || decision.ExactTarget != inspection.Target.Encode() {
		t.Fatalf("the decision is %+v (%v), want the inspected tuple %s", decision, err, inspection.Target.Encode())
	}
	if f.trace.count("settle:") != 1 || f.tokens[0].ExpectedHead != inspection.Target.ExpectedHead {
		t.Fatalf("the decision settled with %v, want its own target %v", f.tokens, inspection.Target)
	}
	// A successor run moved the thread on: a decision for the old tuple
	// authorizes nothing.
	f.provider.gate = nil
	third, err := f.session.NewRun(RunRequest{ThreadID: "th-1", Input: "third", HostRequestID: "third"})
	if err != nil {
		t.Fatalf("NewRun: %v", err)
	}
	if err := <-f.launch(third); err != nil {
		t.Fatalf("the third run returned %v", err)
	}
	f.provider.gate = make(chan struct{})
	fourth, _ := f.start(t, "fourth")
	statusCh := make(chan OperationStatus, 1)
	go func() {
		st, _ := f.redirectIn(context.Background(), t)
		statusCh <- st
	}()
	waitFor(t, func() bool { return f.trace.count("seam:joined") == 2 })
	close(f.provider.gate)
	requireReport(t, <-statusCh, nil, ReportNeedsDecision, fileversion.ErrRedirectNeedsDecision)
	if _, err := f.session.SettleInspected(t.Context(), SettlementDecision{DecisionID: "decision-2", Expected: *inspection.Target, Choice: fileversion.DecisionSettleInspectedRun}); !errors.Is(err, fileversion.ErrRedirectConflict) {
		t.Fatalf("the decision for the old tuple returned %v, want the conflict of a moved-on target", err)
	}
	if decisions := countKind(f.records(t), "redirect_decision"); decisions != 1 {
		t.Fatalf("the ledger holds %d decisions, want only the first", decisions)
	}
	if fourth.establishedNow() && countKind(f.records(t), "run_cancelled") != 0 && slices.Contains(kinds(f.history(t))[len(kinds(f.history(t)))-1:], store.KindRunCancelled) {
		t.Fatal("the stale decision settled the successor")
	}
}

// TestRestartAtEachDurableStage cuts the lane at each durable stage and
// checks the action and the report of the retry: W without evidence needs
// a decision and neither resumes nor runs anything; P retries the exact
// tuple, parks a real conflict and keeps an unconfirmed settlement in P;
// S never settles or runs again; D returns the completion with no second
// save.
func TestRestartAtEachDurableStage(t *testing.T) {
	cutAt := func(t *testing.T, f *redirectFixture, stage string) OperationStatus {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		previous := redirectSeam
		redirectSeam = func(at string) {
			previous(at)
			if at == stage {
				cancel()
			}
		}
		status, err := f.redirectIn(ctx, t)
		if err != nil {
			t.Fatalf("the cut at %s returned %v", stage, err)
		}
		redirectSeam = previous
		return status
	}
	t.Run("W", func(t *testing.T) {
		f := newRedirectFixture(t, nil)
		previous := keepExitToken
		keepExitToken = func() bool { return false }
		t.Cleanup(func() { keepExitToken = previous })
		_, _ = f.start(t, "restart-w")
		status := cutAt(t, f, fileversion.RedirectStageW)
		if status.Done || f.state(t).Stage != fileversion.RedirectStageW {
			t.Fatalf("the cut at W left done=%v stage=%q", status.Done, f.state(t).Stage)
		}
		requireReport(t, f.redirect(t), nil, ReportNeedsDecision, fileversion.ErrRedirectNeedsDecision)
		if f.trace.count("settle:") != 0 {
			t.Fatal("the retry at W settled without the token or an exception")
		}
		starts := 0
		for _, kind := range kinds(f.history(t)) {
			if kind == store.KindRunStarted {
				starts++
			}
		}
		if starts != 1 {
			t.Fatalf("the thread holds %d run starts after the retry, want the one of the cancelled run", starts)
		}
	})
	t.Run("P", func(t *testing.T) {
		f := newRedirectFixture(t, nil)
		_, _ = f.start(t, "restart-p")
		status := cutAt(t, f, fileversion.RedirectStageP)
		if status.Done || f.state(t).Stage != fileversion.RedirectStageP || f.trace.count("settle:") != 0 {
			t.Fatalf("the cut at P left done=%v stage=%q settles=%d", status.Done, f.state(t).Stage, f.trace.count("settle:"))
		}
		// An I/O failure of the confirmation keeps P and reports it.
		f.proofs.syncErr = errors.New("the directory chain cannot be synced")
		requireReport(t, f.redirect(t), nil, ReportSettlementUnconfirmed, fileversion.ErrRedirectSettlementUnconfirmed)
		if f.state(t).Stage != fileversion.RedirectStageP {
			t.Fatalf("the unconfirmed settlement moved the redirect to %q", f.state(t).Stage)
		}
		f.proofs.syncErr = nil
		requireDone(t, f.redirect(t), nil)
		if len(f.tokens) != 2 || f.tokens[0] != f.tokens[1] {
			t.Fatalf("the retries settled with %v, want the exact stored tuple twice", f.tokens)
		}
	})
	t.Run("S", func(t *testing.T) {
		f := newRedirectFixture(t, nil)
		_, _ = f.start(t, "restart-s")
		status := cutAt(t, f, fileversion.RedirectStageS)
		if status.Done || f.state(t).Stage != fileversion.RedirectStageS || f.trace.count("settle:") != 1 {
			t.Fatalf("the cut at S left done=%v stage=%q settles=%d", status.Done, f.state(t).Stage, f.trace.count("settle:"))
		}
		requireDone(t, f.redirect(t), nil)
		if f.trace.count("settle:") != 1 || countKind(f.records(t), "obligation_finish") != 1 {
			t.Fatalf("the retry at S settled %d times and finished %d times, want one each", f.trace.count("settle:"), countKind(f.records(t), "obligation_finish"))
		}
	})
	t.Run("D", func(t *testing.T) {
		f := newRedirectFixture(t, nil)
		_, _ = f.start(t, "restart-d")
		requireDone(t, f.redirect(t), nil)
		settles, finishes := f.trace.count("settle:"), countKind(f.records(t), "obligation_finish")
		requireDone(t, f.redirect(t), nil)
		if f.trace.count("settle:") != settles || countKind(f.records(t), "obligation_finish") != finishes {
			t.Fatalf("the retry at D settled or saved again: %d settles, %d finishes", f.trace.count("settle:"), countKind(f.records(t), "obligation_finish"))
		}
	})
}

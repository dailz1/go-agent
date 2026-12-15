package fileversion

// The tests of the redirect lane at the version layer.
//
// The fixture is a workspace over a registered copy and a bound thread. A
// run duty is opened through the workspace with its seat; the start
// expectation, the establishment and the exit with the original token are
// recorded as the host records them; the lane then walks the freeze, the
// token, the decision and the confirmation, and every record that drifts
// from the facts the freeze recorded is refused.

import (
	"errors"
	"strings"
	"testing"
)

// redirectChain is a run duty with its start expectation, its
// establishment and its exit.
type redirectChain struct {
	f     *workspaceFixture
	seat  *Seat
	duty  RunObligation
	start RecordRef
	exit  RecordRef
	token SessionToken
}

// newRedirectChain opens the run duty of the fixture.
func newRedirectChain(t *testing.T, established bool) *redirectChain {
	t.Helper()
	f := newWorkspaceFixture(t)
	thread := ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}
	seat, err := f.workspace.Acquire(t.Context(), AdmissionRequest{CopyID: "copy-1", Thread: thread, Mode: "write"})
	requireOK(t, err)
	t.Cleanup(func() { _ = seat.Release(t.Context()) })
	copyState := CopyState{CopyID: "copy-1", RegistrationID: f.workspace.Registration().RegistrationID, Generation: 1}
	base := VersionRef{LineID: f.line, NodeID: f.node}
	duty, err := f.workspace.BeginRun(t.Context(), RunObligationRequest{
		Operation: "ob:run", Seat: seat, Obligation: "ob-run", Thread: thread, Copy: copyState, Version: base,
		Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, Mode: "managed", ThreadHead: base,
		PrepareOp: OpeningOperation("ob-run"), SaveOp: SaveOperation("ob-run"), InputPrefix: "hello",
	})
	requireOK(t, err)
	c := &redirectChain{f: f, seat: seat, duty: duty, token: SessionToken{ThreadID: "th-1", RunID: "run-1", ExpectedHead: 7}}
	if !established {
		return c
	}
	c.start, err = f.workspace.RecordSessionExpect(t.Context(), SessionExpectRequest{
		Obligation: duty.Obligation, HostRunNo: duty.HostRunNo, Thread: thread, Role: SessionRoleStart,
		KernelRunID: "run-1", RecordID: "run-1-start", Kind: "run_started", Schema: 2, PayloadSHA256: "start-digest",
	})
	requireOK(t, err)
	_, err = f.workspace.RecordExecution(t.Context(), ExecutionRecord{
		Operation: "ob-run:established", Obligation: duty.Obligation, Kind: "established", Owner: duty.Owner,
		Start: duty.Start, Witness: "directRequest", KernelRunID: "run-1-start",
	})
	requireOK(t, err)
	_, err = f.workspace.RecordExecution(t.Context(), ExecutionRecord{
		Operation: "ob-run:exit:1", Obligation: duty.Obligation, Kind: "exit", Owner: duty.Owner,
		ExitClass: "cancelled", ExitToken: c.token.Encode(), LastC: copyState,
	})
	requireOK(t, err)
	c.exit, err = f.workspace.ExitOf(t.Context(), duty.Obligation, duty.Owner)
	requireOK(t, err)
	return c
}

// copy returns the copy state of the chain.
func (c *redirectChain) copy() CopyState {
	return CopyState{CopyID: "copy-1", RegistrationID: c.f.workspace.Registration().RegistrationID, Generation: 1}
}

// thread returns the thread of the chain.
func (c *redirectChain) thread() ThreadRef {
	return ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}
}

// freeze lands the freeze of the chain.
func (c *redirectChain) freeze(t *testing.T) RedirectState {
	t.Helper()
	state, err := c.f.workspace.FreezeRedirect(t.Context(), RedirectFreezeRequest{
		Operation: "rd-1:freeze", RedirectID: "rd-1", Seat: c.seat, Obligation: c.duty.Obligation, HostRunNo: c.duty.HostRunNo,
		Thread: c.thread(), Owner: c.duty.Owner, SourceC: c.copy(), SourceV: c.duty.Version,
		OpeningOp: OpeningOperation(c.duty.Obligation), SaveOp: SaveOperation(c.duty.Obligation), KernelRunID: "run-1",
	})
	requireOK(t, err)
	return state
}

// TestRedirectFreezeNeedsTheExactOpenDuty checks the freeze: the frame
// wants the open duty, its thread, its holder and its host run, the retry
// of the same freeze returns the progress, and another redirect for the
// same duty is refused.
func TestRedirectFreezeNeedsTheExactOpenDuty(t *testing.T) {
	c := newRedirectChain(t, true)
	state := c.freeze(t)
	if state.Stage != RedirectStageW || !state.Frozen || state.Freeze.Op != "rd-1:freeze" {
		t.Fatalf("the freeze left %+v, want W frozen with its record", state)
	}
	if frozen, ok, err := c.f.workspace.RedirectOfDuty(t.Context(), c.duty.Obligation); err != nil || !ok || frozen.RedirectID != "rd-1" {
		t.Fatalf("RedirectOfDuty: %+v %v %v, want the frozen redirect", frozen, ok, err)
	}
	if !threadFrozen(t, c.f, c.thread()) {
		t.Fatal("the thread is not frozen after the freeze")
	}
	// The retry of the same request returns the progress and writes
	// nothing.
	again := c.freeze(t)
	if again.Freeze != state.Freeze {
		t.Fatalf("the retry wrote a second freeze: %+v", again)
	}
	refusals := []struct {
		name string
		ask  *RedirectFreezeAsk
	}{
		{"another holder", &RedirectFreezeAsk{
			Project: operationProject, RedirectID: "rd-3", Obligation: c.duty.Obligation, HostRunNo: c.duty.HostRunNo,
			Thread: c.thread(), Owner: Owner{HolderID: "holder-2", ClaimEpoch: 1}, SourceC: c.copy(), SaveOp: SaveOperation(c.duty.Obligation), Stage: RedirectStageW, Frozen: true,
		}},
		{"another thread for a run duty", &RedirectFreezeAsk{
			Project: operationProject, RedirectID: "rd-4", Obligation: c.duty.Obligation, HostRunNo: c.duty.HostRunNo,
			Thread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-2"}, Owner: c.duty.Owner, SourceC: c.copy(), SaveOp: SaveOperation(c.duty.Obligation), Stage: RedirectStageW, Frozen: true,
		}},
	}
	for _, refusal := range refusals {
		_, _, err := c.f.store.AppendOperation(t.Context(), refusal.ask.RedirectID+":freeze", refusal.ask, &RedirectFreezeOut{AtUTCns: 90})
		if err == nil {
			t.Fatalf("%s was frozen", refusal.name)
		}
	}
	// A freeze recorded unfrozen freezes nothing: the marker another lane
	// leaves for its refusal cases holds neither the duty nor the thread.
	appendRecord(t, c.f.store, "rd-5:freeze", &RedirectFreezeAsk{
		Project: operationProject, RedirectID: "rd-5", Obligation: c.duty.Obligation, HostRunNo: c.duty.HostRunNo,
		Thread: c.thread(), Owner: c.duty.Owner, SourceC: c.copy(), SaveOp: SaveOperation(c.duty.Obligation), Stage: RedirectStageW, Frozen: false,
	}, &RedirectFreezeOut{AtUTCns: 91})
	view, err := c.f.workspace.Redirect(t.Context(), "rd-5")
	requireOK(t, err)
	if view.Frozen || view.Stage != RedirectStageW {
		t.Fatalf("an unfrozen freeze is frozen: %+v", view)
	}
	// Another redirect for the same open duty is refused at the workspace
	// entry, with the conflict class.
	other := c.freezeRequest()
	other.Operation, other.RedirectID = "rd-2:freeze", "rd-2"
	if _, err := c.f.workspace.FreezeRedirect(t.Context(), other); !errors.Is(err, ErrRedirectConflict) {
		t.Fatalf("another redirect for the frozen duty returned %v, want the conflict", err)
	}
}

// threadFrozen reads whether a freeze that did not complete holds the
// thread, under the read lock of the store.
func threadFrozen(t *testing.T, f *workspaceFixture, thread ThreadRef) bool {
	t.Helper()
	var frozen bool
	requireOK(t, f.store.withReadIndex(t.Context(), func(idx *index) error { frozen = switchThreadFrozen(idx, thread); return nil }))
	return frozen
}

// TestRedirectTokenIsTheRecordedExit checks that the token record accepts
// the credential the run_exit record of this duty kept and refuses a
// reconstructed one, an exit of another shape and a start that is no
// start.
func TestRedirectTokenIsTheRecordedExit(t *testing.T) {
	c := newRedirectChain(t, true)
	c.freeze(t)
	base := RedirectTokenAsk{
		Project: operationProject, RedirectID: "rd-1", Obligation: c.duty.Obligation, Thread: c.thread(),
		HostRunNo: c.duty.HostRunNo, StartRef: c.start, LastC: c.copy(), Owner: c.duty.Owner,
		OriginalToken: c.token, ExitRef: c.exit, Stage: RedirectStageP, Frozen: true,
	}
	drift := func(name string, mutate func(ask *RedirectTokenAsk)) {
		t.Helper()
		ask := base
		mutate(&ask)
		if _, err := c.f.workspace.RecordRedirectToken(t.Context(), RedirectTokenRequest{
			Operation: OperationID("rd-1:token:" + name), RedirectID: ask.RedirectID, Obligation: ask.Obligation, Thread: ask.Thread,
			HostRunNo: ask.HostRunNo, StartRef: ask.StartRef, LastC: ask.LastC, Owner: ask.Owner,
			Token: ask.OriginalToken, ExitRef: ask.ExitRef, StopRefs: ask.StopRefs,
		}); err == nil {
			t.Fatalf("%s recorded a token", name)
		}
	}
	drift("a reconstructed token", func(ask *RedirectTokenAsk) { ask.OriginalToken.ExpectedHead++ })
	drift("a token of another thread", func(ask *RedirectTokenAsk) { ask.OriginalToken.ThreadID = "th-2" })
	drift("a start that is an exit", func(ask *RedirectTokenAsk) { ask.StartRef = c.exit })
	drift("a stale holder", func(ask *RedirectTokenAsk) { ask.Owner.ClaimEpoch = 2 })
	drift("an unfrozen token", func(ask *RedirectTokenAsk) { ask.Frozen = false })
	state, err := c.f.workspace.RecordRedirectToken(t.Context(), RedirectTokenRequest{
		Operation: "rd-1:token", RedirectID: "rd-1", Obligation: c.duty.Obligation, Thread: c.thread(),
		HostRunNo: c.duty.HostRunNo, StartRef: c.start, LastC: c.copy(), Owner: c.duty.Owner,
		Token: c.token, ExitRef: c.exit,
	})
	requireOK(t, err)
	if state.Stage != RedirectStageP || state.Token == nil || state.Token.OriginalToken != c.token {
		t.Fatalf("the token left %+v, want P with the recorded token", state)
	}
	// The retry returns the state and refuses a different tuple under the
	// same operation.
	if again, err := c.f.workspace.RecordRedirectToken(t.Context(), RedirectTokenRequest{
		Operation: "rd-1:token", RedirectID: "rd-1", Obligation: c.duty.Obligation, Thread: c.thread(),
		HostRunNo: c.duty.HostRunNo, StartRef: c.start, LastC: c.copy(), Owner: c.duty.Owner,
		Token: c.token, ExitRef: c.exit,
	}); err != nil || again.TokenRef != state.TokenRef {
		t.Fatalf("the retry of the token returned %+v %v", again, err)
	}
	drift("a second token under the first operation", func(ask *RedirectTokenAsk) { ask.OriginalToken.RunID = "run-9" })
}

// TestRedirectDecisionAndConfirmationNameTheirEvidence checks that a
// decision names the start of the run it was shown and supersedes the
// decision before it, and that a confirmation names the evidence of its
// origin: the token for an original cancellation, the terminal
// expectation for a natural end, the admission baseline for a
// never-established invocation.
func TestRedirectDecisionAndConfirmationNameTheirEvidence(t *testing.T) {
	c := newRedirectChain(t, true)
	c.freeze(t)
	_, err := c.f.workspace.RecordRedirectToken(t.Context(), RedirectTokenRequest{
		Operation: "rd-1:token", RedirectID: "rd-1", Obligation: c.duty.Obligation, Thread: c.thread(),
		HostRunNo: c.duty.HostRunNo, StartRef: c.start, LastC: c.copy(), Owner: c.duty.Owner,
		Token: c.token, ExitRef: c.exit,
	})
	requireOK(t, err)
	decision := RedirectDecisionRequest{
		Operation: "rd-1:decision:d1", DecisionID: "d1", RedirectID: "rd-1", Obligation: c.duty.Obligation,
		Thread: c.thread(), Owner: c.duty.Owner, LastC: c.copy(), StartRef: c.start,
		Choice: DecisionSettleInspectedRun, ExactTarget: c.token,
	}
	if _, err := c.f.workspace.RecordRedirectDecision(t.Context(), decision); err != nil {
		t.Fatalf("RecordRedirectDecision: %v", err)
	}
	for name, mutate := range map[string]func(*RedirectDecisionRequest){
		"a second decision that supersedes nothing": func(r *RedirectDecisionRequest) { r.Operation, r.DecisionID = "rd-1:decision:d2", "d2" },
		"a start that is an exit": func(r *RedirectDecisionRequest) {
			r.Operation, r.DecisionID = "rd-1:decision:d3", "d3"
			r.StartRef = c.exit
		},
		"a target of another thread": func(r *RedirectDecisionRequest) {
			r.Operation, r.DecisionID = "rd-1:decision:d4", "d4"
			r.ExactTarget.ThreadID = "th-2"
		},
		"an unknown choice": func(r *RedirectDecisionRequest) {
			r.Operation, r.DecisionID = "rd-1:decision:d5", "d5"
			r.Choice = "redirect"
		},
	} {
		request := decision
		mutate(&request)
		if _, err := c.f.workspace.RecordRedirectDecision(t.Context(), request); err == nil {
			t.Fatalf("%s was recorded", name)
		}
	}
	confirm := RedirectConfirmRequest{
		Operation: "rd-1:confirmed", RedirectID: "rd-1", Obligation: c.duty.Obligation, Thread: c.thread(),
		HostRunNo: c.duty.HostRunNo, Owner: c.duty.Owner, LastC: c.copy(), Origin: RedirectOriginalCancel,
		StartRef: &c.start, ExitRef: &c.exit,
	}
	for name, mutate := range map[string]func(*RedirectConfirmRequest){
		"a natural end without its terminal": func(r *RedirectConfirmRequest) { r.Operation, r.Origin = "rd-1:confirmed:n", RedirectNatural },
		"an exit the token did not record": func(r *RedirectConfirmRequest) {
			r.Operation = "rd-1:confirmed:e"
			other := c.start
			r.ExitRef = &other
		},
		"a never-established established run": func(r *RedirectConfirmRequest) {
			r.Operation, r.Origin = "rd-1:confirmed:nev", RedirectNeverEstablished
			r.ExitRef = nil
			baseline := c.duty.Start
			r.NoStartProof = &baseline
		},
		"a decision that was not recorded": func(r *RedirectConfirmRequest) {
			r.Operation, r.Origin, r.DecisionID = "rd-1:confirmed:d", RedirectDecisionCancel, "d9"
		},
	} {
		request := confirm
		mutate(&request)
		if _, err := c.f.workspace.ConfirmRedirect(t.Context(), request); err == nil {
			t.Fatalf("%s was confirmed", name)
		}
	}
	state, err := c.f.workspace.ConfirmRedirect(t.Context(), confirm)
	requireOK(t, err)
	if state.Stage != RedirectStageS || !state.Frozen || state.Confirmed == nil {
		t.Fatalf("the confirmation left %+v, want S frozen with its record", state)
	}
	// The finish of the frozen duty needs the completion: a frame without
	// it releases nothing, a completion of another holder is refused, and
	// the frame with it lifts the freeze in the same write.
	owner := c.duty.Owner
	finish := func(completion *RecordRef, who Owner) error {
		ask := &ObligationFinishAsk{
			Project: operationProject, Obligation: c.duty.Obligation, Owner: who, LastC: c.copy(),
			SaveOp: SaveOperation(c.duty.Obligation), Reason: FinishSaved, RedirectComplete: completion,
			OpeningRef:     &c.duty.Start,
			EndObservation: &Observation{BaseTree: c.f.tree, ResultTree: c.f.tree, ClassificationTree: c.f.tree, Window: ScanWindow{Attempt: 1, StartUTCns: 1, EndUTCns: 2, ElapsedNS: 1}},
			SessionProof:   &SessionRef{Thread: c.thread(), Seq: 7, RecordID: "run-1-cancel", Kind: "run_cancelled", Schema: 2, PayloadSHA256: "cancel-digest"},
		}
		_, _, err := c.f.store.AppendOperation(t.Context(), "ob-run:finish:1", ask, &ObligationFinishOut{AtUTCns: 95, Node: c.f.node, Line: c.f.line, Generation: 1})
		return err
	}
	// The fold of a refused frame reports the planner's reason under the
	// corrupt-log class, so the reason is read from the message.
	if err := finish(nil, owner); err == nil || !strings.Contains(err.Error(), "thread frozen") {
		t.Fatalf("a finish without the completion returned %v, want the freeze refusal", err)
	}
	stale := Owner{HolderID: "holder-0", ClaimEpoch: 0}
	if err := finish(&state.ConfirmedRef, stale); err == nil || !strings.Contains(err.Error(), "redirect conflict") {
		t.Fatalf("the completion of a stale holder returned %v, want the conflict", err)
	}
	requireOK(t, finish(&state.ConfirmedRef, owner))
	if frozen, ok, _ := c.f.workspace.RedirectOfDuty(t.Context(), c.duty.Obligation); ok {
		t.Fatalf("the duty is still frozen by %+v after the completion", frozen)
	}
	if threadFrozen(t, c.f, c.thread()) {
		t.Fatal("the thread is still frozen after the completion")
	}
	ledger, err := c.f.workspace.ReadLedger(t.Context())
	requireOK(t, err)
	for _, pending := range ledger.Pending {
		if pending.Kind == "redirect_freeze" {
			t.Fatalf("the freeze holder is still pending after the completion: %+v", ledger.Pending)
		}
	}
	view, err := c.f.workspace.Redirect(t.Context(), "rd-1")
	requireOK(t, err)
	if view.Stage != RedirectStageD || view.Frozen || view.Completion.Op == "" {
		t.Fatalf("the redirect is %+v, want D unfrozen with its completion", view)
	}
}

// TestRedirectNeverEstablishedCompletionLiftsFreeze checks the
// never-established origin end to end: the confirmation names the
// admission baseline of the duty, the duty closes with the completion and
// no node, and the thread is not frozen afterwards.
func TestRedirectNeverEstablishedCompletionLiftsFreeze(t *testing.T) {
	c := newRedirectChain(t, false)
	c.freeze(t)
	baseline := c.duty.Start
	state, err := c.f.workspace.ConfirmRedirect(t.Context(), RedirectConfirmRequest{
		Operation: "rd-1:confirmed", RedirectID: "rd-1", Obligation: c.duty.Obligation, Thread: c.thread(),
		HostRunNo: c.duty.HostRunNo, Owner: c.duty.Owner, LastC: c.copy(), Origin: RedirectNeverEstablished,
		NoStartProof: &baseline,
	})
	requireOK(t, err)
	if state.Stage != RedirectStageS {
		t.Fatalf("the confirmation left %+v, want S", state)
	}
	if err := c.f.workspace.CloseObligation(t.Context(), CloseObligationRequest{
		Operation: "ob-run:finish:1", Obligation: c.duty.Obligation, Owner: c.duty.Owner, LastC: c.copy(),
		SaveOp: SaveOperation(c.duty.Obligation), Reason: FinishCancelledReadOnlyResume, Redirect: &RedirectCompletion{RedirectID: "rd-1", Confirmed: state.ConfirmedRef},
	}); err == nil || !strings.Contains(err.Error(), "redirect conflict") {
		t.Fatalf("a read-only finish of a never-established duty returned %v, want the conflict", err)
	}
	requireOK(t, c.f.workspace.CloseObligation(t.Context(), CloseObligationRequest{
		Operation: "ob-run:finish:1", Obligation: c.duty.Obligation, Owner: c.duty.Owner, LastC: c.copy(),
		SaveOp: SaveOperation(c.duty.Obligation), Reason: FinishSetupNotEstablished, Redirect: &RedirectCompletion{RedirectID: "rd-1", Confirmed: state.ConfirmedRef},
	}))
	if threadFrozen(t, c.f, c.thread()) {
		t.Fatal("the thread is still frozen after the never-established completion")
	}
	view, err := c.f.workspace.Redirect(t.Context(), "rd-1")
	requireOK(t, err)
	if view.Stage != RedirectStageD || view.Frozen {
		t.Fatalf("the redirect is %+v, want D unfrozen", view)
	}
}

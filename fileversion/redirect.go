package fileversion

// The redirect lane: the durable freeze of a thread, the original kernel
// token, the confirmation that settles the work and the completion that
// unfreezes the thread.
//
// The lane has four stages. W freezes the thread and waits for the exit of
// its invocation; P holds the original kernel token and waits for the
// settlement; S is settled and waits for the save of the files; D is
// complete. The first three are frozen: no delivery, no configuration
// write and no new run reaches the thread, and the deletion and the
// recreation of the thread are refused. The freeze, the token, the decision
// and the confirmation are records of this lane; the completion is an
// effect of the obligation_finish frame that closes the duty, so there is
// no separate unfreeze write.
//
// Every transition checks the facts it can read in the ledger: the duty
// is open, the thread and the owner are the ones the freeze recorded, the
// token is the one the exit of this invocation recorded, and a confirmation
// names the record of the lane it relies on. The session evidence itself
// lives in the session store; the host confirms it there before it appends
// the confirmation here.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// The stages of a redirect.
const (
	// RedirectStageW: the thread is frozen and the invocation is joined.
	RedirectStageW = "W"

	// RedirectStageP: the original kernel token is durable; the
	// settlement of the invocation is not confirmed yet.
	RedirectStageP = "P"

	// RedirectStageS: the settlement is confirmed; the files are not
	// saved yet.
	RedirectStageS = "S"

	// RedirectStageD: the duty closed with the completion and the thread
	// is not frozen.
	RedirectStageD = "D"
)

// The origins of a confirmation: what evidence settled the work.
const (
	// RedirectOriginalCancel: the settlement of the original token wrote
	// the run_cancelled record and the host confirmed that exact record.
	RedirectOriginalCancel = "originalCancel"

	// RedirectDecisionCancel: a distinct user decision obtained its own
	// exact target; the settlement of that target was confirmed.
	RedirectDecisionCancel = "decisionCancel"

	// RedirectNatural: the invocation ended on its own; the host confirmed
	// the terminal record of this invocation.
	RedirectNatural = "natural"

	// RedirectNeverEstablished: the invocation never entered the session;
	// the host proved it from the sealed launch domain and the admission
	// baseline.
	RedirectNeverEstablished = "neverEstablished"

	// RedirectCancelledReadOnly: a read-only resume of an already
	// cancelled run was cancelled; nothing of it was executed.
	RedirectCancelledReadOnly = "cancelledReadOnly"

	// RedirectSettlement is the origin of a confirmation another lane
	// records for the cancelled session of a duty it hands off: the
	// confirmation itself settles the redirect, and the handoff lane
	// proceeds under the thread from there.
	RedirectSettlement = "settlement"
)

// The choices of a decision.
const (
	// DecisionSettleInspectedRun: the user saw the still-incomplete
	// original run and confirmed the settlement of that exact run.
	DecisionSettleInspectedRun = "settleInspectedRun"

	// DecisionQuarantineThread: the user keeps the old thread isolated;
	// the decision waives no session evidence.
	DecisionQuarantineThread = "quarantineThread"
)

// The roles of a session expectation.
const (
	// SessionRoleStart: the kernel proposed the run_started record of the
	// invocation.
	SessionRoleStart = "start"

	// SessionRoleTerminal: the kernel proposed the natural terminal of
	// the invocation: the agent_event with the Done envelope or the
	// run_closed record.
	SessionRoleTerminal = "terminal"
)

var (
	// ErrRedirectNeedsDecision is returned when the lane can neither
	// settle nor prove an exception: the restart of a frozen redirect
	// without the original token and without positive evidence needs a
	// new explicit decision of the user.
	ErrRedirectNeedsDecision = errors.New("fileversion: the redirect needs a new explicit recovery decision")

	// ErrRedirectSettlementUnconfirmed is returned when the settlement
	// or its confirmation did not reach the disk: the redirect stays in P.
	ErrRedirectSettlementUnconfirmed = errors.New("fileversion: the settlement is not confirmed on disk")

	// ErrRedirectConflict is returned when another redirect competes for
	// the same open duty, or when a record of the lane names facts that
	// are not the ones the freeze recorded.
	ErrRedirectConflict = errors.New("fileversion: redirect conflict")
)

// redirectRecord is one record of the lane as the log holds it.
type redirectRecord struct {
	ref RecordRef
	seq uint64
}

// redirectFreezeRecord is one redirect_freeze record.
type redirectFreezeRecord struct {
	redirectRecord
	ask RedirectFreezeAsk
}

// redirectTokenRecord is one redirect_token record.
type redirectTokenRecord struct {
	redirectRecord
	ask RedirectTokenAsk
}

// redirectDecisionRecord is one redirect_decision record.
type redirectDecisionRecord struct {
	redirectRecord
	ask RedirectDecisionAsk
}

// redirectConfirmedRecord is one redirect_confirmed record.
type redirectConfirmedRecord struct {
	redirectRecord
	ask RedirectConfirmedAsk
}

// redirectState is the redirect lane as the log holds it, folded from the
// receipts alone.
type redirectState struct {
	freezes      []redirectFreezeRecord
	tokens       map[string]redirectTokenRecord
	decisions    map[string][]redirectDecisionRecord
	confirmed    map[string]redirectConfirmedRecord
	completed    map[string]RecordRef
	expectations []sessionExpectRecord
	finishes     []finishRecord
}

// finishRecord is one obligation_finish frame that carries a completion.
type finishRecord struct {
	ref       RecordRef
	confirmed RecordRef
}

// sessionExpectRecord is one session_expect record.
type sessionExpectRecord struct {
	ref RecordRef
	seq uint64
	ask SessionExpectAsk
}

// redirectStateOf folds the redirect lane from the receipts.
func (idx *index) redirectStateOf() redirectState {
	state := redirectState{
		tokens:    map[string]redirectTokenRecord{},
		decisions: map[string][]redirectDecisionRecord{},
		confirmed: map[string]redirectConfirmedRecord{},
		completed: map[string]RecordRef{},
	}
	latest := map[string]bool{}
	for key, stored := range idx.receipts {
		ref := RecordRef{Seq: stored.seq, Op: key.op, Step: key.step}
		switch stored.kind {
		case "redirect_freeze":
			var ask RedirectFreezeAsk
			if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
				continue
			}
			state.freezes = append(state.freezes, redirectFreezeRecord{redirectRecord{ref, stored.seq}, ask})
		case "redirect_token":
			var ask RedirectTokenAsk
			if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
				continue
			}
			state.tokens[ask.RedirectID] = redirectTokenRecord{redirectRecord{ref, stored.seq}, ask}
		case "redirect_decision":
			var ask RedirectDecisionAsk
			if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
				continue
			}
			state.decisions[ask.RedirectID] = append(state.decisions[ask.RedirectID], redirectDecisionRecord{redirectRecord{ref, stored.seq}, ask})
			latest[ask.RedirectID] = true
		case "redirect_confirmed":
			var ask RedirectConfirmedAsk
			if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
				continue
			}
			state.confirmed[ask.RedirectID] = redirectConfirmedRecord{redirectRecord{ref, stored.seq}, ask}
		case "obligation_finish":
			var ask ObligationFinishAsk
			if err := decodeCanonicalShape(stored.ask, &ask); err != nil || ask.RedirectComplete == nil {
				continue
			}
			state.finishes = append(state.finishes, finishRecord{ref: ref, confirmed: *ask.RedirectComplete})
		case "dir_complete":
			// A directory completion that closes a frozen duty completes the
			// redirect of that duty in the same frame, as an obligation_finish
			// frame does.
			var ask DirCompleteAsk
			if err := decodeCanonicalShape(stored.ask, &ask); err != nil || ask.RedirectComplete == nil {
				continue
			}
			state.finishes = append(state.finishes, finishRecord{ref: ref, confirmed: *ask.RedirectComplete})
		case "session_expect":
			var ask SessionExpectAsk
			if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
				continue
			}
			state.expectations = append(state.expectations, sessionExpectRecord{ref, stored.seq, ask})
		}
	}
	// The completions resolve after the whole lane is folded: the map
	// above walks the receipts in no particular order. The decisions of a
	// redirect keep their log order, so the latest one is known.
	for id := range latest {
		decisions := state.decisions[id]
		slices.SortFunc(decisions, func(a, b redirectDecisionRecord) int { return cmp.Compare(a.seq, b.seq) })
		state.decisions[id] = decisions
	}
	for _, finish := range state.finishes {
		if confirmed, ok := state.confirmedOf(finish.confirmed); ok {
			state.completed[confirmed.ask.RedirectID] = finish.ref
		}
	}
	return state
}

// confirmedOf resolves a completion reference to the confirmation it
// names: the reference is the redirect_confirmed record of the redirect.
func (s redirectState) confirmedOf(ref RecordRef) (redirectConfirmedRecord, bool) {
	for id, confirmed := range s.confirmed {
		if confirmed.ref == ref || (ref.Seq == 0 && confirmed.ref.Op == ref.Op && confirmed.ref.Step == ref.Step) {
			return confirmed, true
		}
		_ = id
	}
	return redirectConfirmedRecord{}, false
}

// freezeOf returns the freeze of a redirect.
func (s redirectState) freezeOf(redirectID string) (redirectFreezeRecord, bool) {
	for _, freeze := range s.freezes {
		if freeze.ask.RedirectID == redirectID {
			return freeze, true
		}
	}
	return redirectFreezeRecord{}, false
}

// settled reports that a redirect no longer holds its duty or its thread:
// its completion frame landed. A confirmation, whatever its origin, only
// records the session outcome; the freeze stays until the matching finish.
func (s redirectState) settled(redirectID string) bool {
	_, done := s.completed[redirectID]
	return done
}

// frozenDuty returns the freeze that holds an open duty, if one does: a
// frozen freeze whose redirect did not settle.
func (s redirectState) frozenDuty(obligation ObligationID) (redirectFreezeRecord, bool) {
	for i := len(s.freezes) - 1; i >= 0; i-- {
		freeze := s.freezes[i]
		if freeze.ask.Obligation != obligation || !freeze.ask.Frozen {
			continue
		}
		if s.settled(freeze.ask.RedirectID) {
			continue
		}
		return freeze, true
	}
	return redirectFreezeRecord{}, false
}

// frozenThread reports whether a freeze that did not settle holds the
// thread.
func (s redirectState) frozenThread(thread ThreadRef) bool {
	for _, freeze := range s.freezes {
		if freeze.ask.Thread != thread || !freeze.ask.Frozen {
			continue
		}
		if !s.settled(freeze.ask.RedirectID) {
			return true
		}
	}
	return false
}

// stageOf derives the stage of a redirect from the records that followed
// its freeze.
func (s redirectState) stageOf(redirectID string) string {
	if _, done := s.completed[redirectID]; done {
		return RedirectStageD
	}
	if confirmed, ok := s.confirmed[redirectID]; ok {
		return confirmed.ask.Stage
	}
	if token, ok := s.tokens[redirectID]; ok {
		return token.ask.Stage
	}
	if freeze, ok := s.freezeOf(redirectID); ok {
		return freeze.ask.Stage
	}
	return ""
}

// expectationOf returns the session expectation of a duty with the role
// and the record ID, if the log holds one.
func (s redirectState) expectationOf(obligation ObligationID, role, recordID string) (sessionExpectRecord, bool) {
	for i := len(s.expectations) - 1; i >= 0; i-- {
		expect := s.expectations[i]
		if expect.ask.Obligation == obligation && expect.ask.Role == role &&
			(recordID == "" || expect.ask.RecordID == recordID) {
			return expect, true
		}
	}
	return sessionExpectRecord{}, false
}

// conflictFinishAdmitted reports whether a conflict-naming lane may
// finish under a frozen thread: exactly the proven conflict finish of the
// frozen stage. The request must name a recorded start conflict of the
// frozen duty, the duty must belong to the holder and the thread the
// request names, and the duty's redirect must have reached S with a
// confirmation that carries its proof. W and P stay closed to every
// lane, and a lane that names no conflict stays closed at S.
func conflictFinishAdmitted(idx *index, obligation ObligationID, owner Owner, thread ThreadRef, conflict *RecordRef) bool {
	if obligation == "" || conflict == nil {
		return false
	}
	state := idx.redirectStateOf()
	freeze, held := state.frozenDuty(obligation)
	if !held || freeze.ask.Owner != owner || freeze.ask.Thread != thread {
		return false
	}
	confirmed, ok := state.confirmed[freeze.ask.RedirectID]
	if !ok || confirmed.ask.Stage != RedirectStageS {
		return false
	}
	if confirmed.ask.TerminalRef == nil && confirmed.ask.NoStartProof == nil && confirmed.ask.ExitRef == nil {
		return false
	}
	info, err := idx.resolveRef(*conflict)
	if err != nil || info.Kind != "head_conflict" {
		return false
	}
	stored, ok := idx.receipts[receiptKey{conflict.Op, conflict.Step}]
	var ask HeadConflictAsk
	return ok && decodeCanonicalShape(stored.ask, &ask) == nil && ask.Obligation == obligation
}

// checkSwitchCommitFrozen refuses the commit of a switch under a frozen
// thread unless it is the proven conflict finish the plan and the
// application were admitted under. The thread of the plan is compared,
// never the key of the freeze: a redirect is keyed by its own ID. The
// adoption of an unapplied switch passes no conflict — a switch that
// answers a conflict lands only through its commit — so it stays closed.
func checkSwitchCommitFrozen(idx *index, plan SwitchPlan, conflict *RecordRef) error {
	if !switchThreadFrozen(idx, plan.Thread) {
		return nil
	}
	if conflictFinishAdmitted(idx, plan.Obligation, plan.Owner, plan.Thread, conflict) {
		return nil
	}
	return fmt.Errorf("fileversion: the thread %q is frozen: %w", plan.Thread.ThreadID, ErrPendingWork)
}

// redirectThreadFrozen reports whether a freeze that did not complete
// holds the thread. A completed redirect lifted its freeze in the frame
// that closed its duty.
func redirectThreadFrozen(idx *index, thread ThreadRef) bool {
	return idx.redirectStateOf().frozenThread(thread)
}

// RedirectState is the durable state of one redirect.
type RedirectState struct {
	// RedirectID names the redirect.
	RedirectID string

	// Obligation names the duty the redirect froze.
	Obligation ObligationID

	// Thread is the thread the redirect froze.
	Thread ThreadRef

	// HostRunNo is the host run number of the duty.
	HostRunNo uint64

	// Owner is the holder that committed the freeze.
	Owner Owner

	// SourceC is the copy the thread was on when the freeze landed.
	SourceC CopyState

	// SourceV is the version the thread was anchored at when the freeze
	// landed.
	SourceV VersionRef

	// Stage is one of W, P, S and D.
	Stage string

	// Frozen reports whether the thread is still frozen.
	Frozen bool

	// Freeze identifies the redirect_freeze record.
	Freeze RecordRef

	// Token is the redirect_token record, nil while none was recorded.
	Token *RedirectTokenAsk

	// TokenRef identifies the redirect_token record.
	TokenRef RecordRef

	// Confirmed is the redirect_confirmed record, nil while none was
	// recorded.
	Confirmed *RedirectConfirmedAsk

	// ConfirmedRef identifies the redirect_confirmed record.
	ConfirmedRef RecordRef

	// Completion identifies the obligation_finish frame that completed
	// the redirect, zero while the redirect is not complete.
	Completion RecordRef
}

// view folds the state of one redirect.
func (s redirectState) view(redirectID string) (RedirectState, bool) {
	freeze, ok := s.freezeOf(redirectID)
	if !ok {
		return RedirectState{}, false
	}
	state := RedirectState{
		RedirectID: redirectID,
		Obligation: freeze.ask.Obligation,
		Thread:     freeze.ask.Thread,
		HostRunNo:  freeze.ask.HostRunNo,
		Owner:      freeze.ask.Owner,
		SourceC:    freeze.ask.SourceC,
		SourceV:    freeze.ask.SourceV,
		Freeze:     freeze.ref,
	}
	state.Stage = s.stageOf(redirectID)
	state.Frozen = freeze.ask.Frozen && !s.settled(redirectID)
	if token, ok := s.tokens[redirectID]; ok {
		ask := token.ask
		state.Token, state.TokenRef = &ask, token.ref
	}
	if confirmed, ok := s.confirmed[redirectID]; ok {
		ask := confirmed.ask
		state.Confirmed, state.ConfirmedRef = &ask, confirmed.ref
	}
	state.Completion = s.completed[redirectID]
	return state, true
}

// Encode renders the token as the string the run_exit record keeps.
func (t SessionToken) Encode() string {
	raw, _ := json.Marshal(struct {
		ThreadID     string `json:"threadID"`
		RunID        string `json:"runID"`
		ExpectedHead int64  `json:"expectedHead"`
	}{t.ThreadID, t.RunID, t.ExpectedHead})
	return string(raw)
}

// DecodeSessionToken reads the token a run_exit record kept.
func DecodeSessionToken(encoded string) (SessionToken, error) {
	var token SessionToken
	if err := json.Unmarshal([]byte(encoded), &token); err != nil {
		return SessionToken{}, fmt.Errorf("fileversion: the exit token is not a token: %w", ErrInvalid)
	}
	return token, nil
}

// Redirect is the state of one redirect of the project.
func (w *Workspace) Redirect(ctx context.Context, redirectID string) (RedirectState, error) {
	var state RedirectState
	err := w.withProject(ctx, func(idx *index) error {
		view, ok := idx.redirectStateOf().view(redirectID)
		if !ok {
			return fmt.Errorf("fileversion: the redirect %q is unknown: %w", redirectID, ErrNotFound)
		}
		state = view
		return nil
	})
	if err != nil {
		return RedirectState{}, err
	}
	return state, nil
}

// RedirectsOfThread lists the redirects of a thread, newest freeze
// first.
func (w *Workspace) RedirectsOfThread(ctx context.Context, thread ThreadRef) ([]RedirectState, error) {
	var states []RedirectState
	err := w.withProject(ctx, func(idx *index) error {
		folded := idx.redirectStateOf()
		newest := make([]redirectFreezeRecord, 0, len(folded.freezes))
		for _, freeze := range folded.freezes {
			if freeze.ask.Thread == thread {
				newest = append(newest, freeze)
			}
		}
		slices.SortFunc(newest, func(a, b redirectFreezeRecord) int { return cmp.Compare(b.seq, a.seq) })
		for _, freeze := range newest {
			if view, ok := folded.view(freeze.ask.RedirectID); ok {
				states = append(states, view)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return states, nil
}

// RedirectOfDuty is the freeze that holds an open duty, if one does.
func (w *Workspace) RedirectOfDuty(ctx context.Context, obligation ObligationID) (RedirectState, bool, error) {
	var state RedirectState
	var frozen bool
	err := w.withProject(ctx, func(idx *index) error {
		folded := idx.redirectStateOf()
		freeze, ok := folded.frozenDuty(obligation)
		if !ok {
			return nil
		}
		state, frozen = folded.view(freeze.ask.RedirectID)
		return nil
	})
	if err != nil {
		return RedirectState{}, false, err
	}
	return state, frozen, nil
}

// SessionExpectRequest declares one session write the kernel proposed.
type SessionExpectRequest struct {
	// Obligation names the duty the invocation of the record belongs to.
	Obligation ObligationID

	// HostRunNo is the host run number of the duty.
	HostRunNo uint64

	// Thread is the thread the record belongs to.
	Thread ThreadRef

	// Role is start or terminal.
	Role string

	// KernelRunID is the kernel run the record belongs to.
	KernelRunID string

	// RecordID, Kind, Schema and PayloadSHA256 fingerprint the exact
	// record the kernel proposed: the identifier, the kind, the schema
	// and the digest of the raw payload.
	RecordID      string
	Kind          string
	Schema        uint64
	PayloadSHA256 string
}

// RecordSessionExpect declares the session write the kernel proposed for
// an admitted invocation. The record states an expectation, never a
// successful write or a terminal; its operation ID is a deterministic
// child of the duty, the role and the record ID, so the retry of the same
// proposal finds the same receipt.
func (w *Workspace) RecordSessionExpect(ctx context.Context, req SessionExpectRequest) (RecordRef, error) {
	if req.Obligation == "" || req.RecordID == "" {
		return RecordRef{}, fmt.Errorf("fileversion: the session expectation names no duty or record: %w", ErrInvalid)
	}
	op := ChildOperationID(OperationID(req.Obligation), "session-expect:"+req.Role+":"+req.RecordID, 0)
	ask := &SessionExpectAsk{
		Project: w.project, Obligation: req.Obligation, HostRunNo: req.HostRunNo,
		Thread: req.Thread, Role: req.Role, KernelRunID: req.KernelRunID,
		RecordID: req.RecordID, Kind: req.Kind, Schema: req.Schema, PayloadSHA256: req.PayloadSHA256,
	}
	var ref RecordRef
	err := w.withProject(ctx, func(idx *index) error {
		_, seq, err := w.appendRunRecord(op, "session_expect", ask, &SessionExpectOut{AtUTCns: timeNow().UnixNano()})
		if err != nil {
			return err
		}
		ref = RecordRef{Seq: seq, Op: string(op), Step: "session_expect"}
		return nil
	})
	if err != nil {
		return RecordRef{}, err
	}
	return ref, nil
}

// RedirectFreezeRequest freezes the open duty of a thread.
type RedirectFreezeRequest struct {
	// Operation is the host-issued operation ID of the freeze.
	Operation OperationID

	// RedirectID names the redirect.
	RedirectID string

	// Seat is the seat the current holder holds for the copy.
	Seat *Seat

	// Obligation names the open duty.
	Obligation ObligationID

	// HostRunNo is the host run number of the duty.
	HostRunNo uint64

	// Thread is the original thread of the duty.
	Thread ThreadRef

	// Owner is the current holder of the seat.
	Owner Owner

	// SourceC is the copy the thread is on.
	SourceC CopyState

	// SourceV is the version the thread is anchored at.
	SourceV VersionRef

	// OpeningOp is the operation ID of the opening of the duty.
	OpeningOp OperationID

	// SaveOp is the operation ID of the save the duty owed.
	SaveOp OperationID

	// StartRef names the resumed start of an active resume, nil for a
	// fresh invocation.
	StartRef *RecordRef

	// KernelRunID is the kernel run of the invocation, empty while it is
	// not proved.
	KernelRunID string
}

// FreezeRedirect freezes the open duty of a thread.
//
// The frame inserts the redirect and the freeze of the thread together: it
// keeps the duty, its original anchor and the thread reservation, and it
// forbids the deletion and the recreation of the thread. The seat, the
// copy and the generation are checked under the project lock, the duty
// must be open and belong to the thread and the holder, and no other
// redirect may hold the same duty. The retry of the same request returns
// the progress of the redirect and writes nothing.
func (w *Workspace) FreezeRedirect(ctx context.Context, req RedirectFreezeRequest) (RedirectState, error) {
	if !req.Operation.Valid() {
		return RedirectState{}, fmt.Errorf("fileversion: the freeze names no operation: %w", ErrInvalid)
	}
	if req.RedirectID == "" {
		return RedirectState{}, fmt.Errorf("fileversion: the freeze names no redirect: %w", ErrInvalid)
	}
	if req.Seat == nil {
		return RedirectState{}, fmt.Errorf("fileversion: the freeze has no seat: %w", ErrInvalid)
	}
	if err := req.Seat.checkLive(req.Seat, req.SourceC.CopyID); err != nil {
		return RedirectState{}, fmt.Errorf("fileversion: the freeze needs the live seat of the copy: %w", err)
	}
	ask := &RedirectFreezeAsk{
		Project: w.project, RedirectID: req.RedirectID, Obligation: req.Obligation,
		HostRunNo: req.HostRunNo, Thread: req.Thread, Owner: req.Owner,
		SourceC: req.SourceC, SourceV: req.SourceV, OpeningOp: req.OpeningOp, SaveOp: req.SaveOp,
		StartRef: req.StartRef, KernelRunID: req.KernelRunID, Stage: RedirectStageW, Frozen: true,
	}
	askBytes, err := encodeCanonical(ask)
	if err != nil {
		return RedirectState{}, fmt.Errorf("fileversion: encode the freeze ask: %w", err)
	}
	var state RedirectState
	err = w.withProject(ctx, func(idx *index) error {
		prior, err := idx.lookupReceipt(string(req.Operation), "redirect_freeze", "redirect_freeze", askBytes)
		if err != nil {
			return err
		}
		if prior.seq == 0 {
			if frozen, held := idx.redirectStateOf().frozenDuty(req.Obligation); held && frozen.ask.RedirectID != req.RedirectID {
				return fmt.Errorf("%w: the duty %q is held by the redirect %q; a request with another target or reason is a competing request: %w",
					ErrRedirectConflict, req.Obligation, frozen.ask.RedirectID, ErrPendingWork)
			}
			if _, _, err := w.appendRunRecord(req.Operation, "redirect_freeze", ask, &RedirectFreezeOut{AtUTCns: timeNow().UnixNano()}); err != nil {
				return err
			}
		}
		view, ok := idx.redirectStateOf().view(req.RedirectID)
		if !ok {
			return fmt.Errorf("fileversion: the redirect %q is unknown: %w", req.RedirectID, ErrNotFound)
		}
		state = view
		return nil
	})
	if err != nil {
		return RedirectState{}, err
	}
	return state, nil
}

// RedirectTokenRequest preserves the original exit credential of the
// invocation of a frozen duty.
type RedirectTokenRequest struct {
	// Operation is the host-issued operation ID of the token record.
	Operation OperationID

	// RedirectID names the redirect.
	RedirectID string

	// Obligation names the duty.
	Obligation ObligationID

	// Thread is the original thread.
	Thread ThreadRef

	// HostRunNo is the host run number of the duty.
	HostRunNo uint64

	// StartRef names the session_expect or run_established record that
	// proves the start of the invocation.
	StartRef RecordRef

	// LastC is the copy state the invocation left behind.
	LastC CopyState

	// Owner is the current holder of the seat.
	Owner Owner

	// Token is the token exactly as the run_exit record of this duty kept
	// it.
	Token SessionToken

	// ExitRef names that run_exit record.
	ExitRef RecordRef

	// StopRefs name the stop proofs of the writers that were joined.
	StopRefs []RecordRef
}

// RecordRedirectToken moves a redirect from W to P.
//
// The token must be the one the run_exit record of this duty kept: the
// record is the durable original credential, and a token collected from
// another invocation or reconstructed from the thread is refused. The
// start, the duty, the thread and the holder are the ones the freeze
// recorded.
func (w *Workspace) RecordRedirectToken(ctx context.Context, req RedirectTokenRequest) (RedirectState, error) {
	if !req.Operation.Valid() {
		return RedirectState{}, fmt.Errorf("fileversion: the token record names no operation: %w", ErrInvalid)
	}
	ask := &RedirectTokenAsk{
		Project: w.project, RedirectID: req.RedirectID, Obligation: req.Obligation, Thread: req.Thread,
		HostRunNo: req.HostRunNo, StartRef: req.StartRef, LastC: req.LastC, Owner: req.Owner,
		OriginalToken: req.Token, ExitRef: req.ExitRef, StopRefs: req.StopRefs,
		Stage: RedirectStageP, Frozen: true,
	}
	return w.appendRedirectStep(ctx, req.Operation, "redirect_token", ask, &RedirectTokenOut{AtUTCns: timeNow().UnixNano()}, req.RedirectID)
}

// RedirectDecisionRequest records one explicit decision of the user.
type RedirectDecisionRequest struct {
	// Operation is the host-issued operation ID of the decision.
	Operation OperationID

	// DecisionID is the immutable identifier of the decision.
	DecisionID string

	// RedirectID names the redirect the decision belongs to.
	RedirectID string

	// Obligation names the duty.
	Obligation ObligationID

	// Thread is the original thread.
	Thread ThreadRef

	// Owner is the current holder of the seat.
	Owner Owner

	// LastC is the copy state the user saw.
	LastC CopyState

	// StartRef names the start of the run the user was shown.
	StartRef RecordRef

	// Choice is settleInspectedRun or quarantineThread.
	Choice string

	// ExactTarget is the exact target the decision authorizes: the
	// settlement target the user confirmed, rendered as a token.
	ExactTarget SessionToken

	// SupersedesDecisionID names the decision this one replaces, empty
	// for the first decision.
	SupersedesDecisionID string
}

// RecordRedirectDecision persists a decision before the settlement it
// authorizes runs.
//
// The decision names the redirect, the duty, the thread and the holder of
// the freeze, and the start of the run the user was shown. Its target is
// its own: the record has no field for the original token, so a decision
// can never populate or revise it.
func (w *Workspace) RecordRedirectDecision(ctx context.Context, req RedirectDecisionRequest) (RedirectState, error) {
	if !req.Operation.Valid() {
		return RedirectState{}, fmt.Errorf("fileversion: the decision names no operation: %w", ErrInvalid)
	}
	ask := &RedirectDecisionAsk{
		Project: w.project, DecisionID: req.DecisionID, RedirectID: req.RedirectID, Obligation: req.Obligation,
		Thread: req.Thread, Owner: req.Owner, LastC: req.LastC, StartRef: req.StartRef,
		Choice: req.Choice, ExactTarget: req.ExactTarget.Encode(), SupersedesDecisionID: req.SupersedesDecisionID,
	}
	return w.appendRedirectStep(ctx, req.Operation, "redirect_decision", ask, &RedirectDecisionOut{AtUTCns: timeNow().UnixNano()}, req.RedirectID)
}

// RedirectConfirmRequest records the labelled evidence that settled the
// work and moves a redirect to S.
type RedirectConfirmRequest struct {
	// Operation is the host-issued operation ID of the confirmation.
	Operation OperationID

	// RedirectID names the redirect.
	RedirectID string

	// Obligation names the duty.
	Obligation ObligationID

	// Thread is the original thread.
	Thread ThreadRef

	// HostRunNo is the host run number of the duty.
	HostRunNo uint64

	// Owner is the current holder of the seat.
	Owner Owner

	// LastC is the copy state the settlement leaves behind.
	LastC CopyState

	// Origin is one of the five origins.
	Origin string

	// DecisionID names the decision a decisionCancel relies on.
	DecisionID string

	// StartRef names the start of the invocation, when it started.
	StartRef *RecordRef

	// TerminalRef names the session_expect record of the natural
	// terminal the host confirmed.
	TerminalRef *RecordRef

	// NoStartProof names the obligation_open record whose admission
	// baseline the proof of a never-established invocation used.
	NoStartProof *RecordRef

	// ExitRef names the run_exit record of the invocation.
	ExitRef *RecordRef

	// StopRefs name the stop proofs of the joined writers.
	StopRefs []RecordRef
}

// ConfirmRedirect moves a redirect to S.
//
// The confirmation stores the labelled evidence the host confirmed in the
// session store: an originalCancel relies on the token of the redirect, a
// decisionCancel on a recorded decision, a natural on the terminal
// expectation of the duty, a neverEstablished on the admission baseline
// of the duty, and a cancelledReadOnly on the same baseline for a duty
// that never established. The host confirms the session record before it
// calls this; the lane keeps every pin of the duty.
func (w *Workspace) ConfirmRedirect(ctx context.Context, req RedirectConfirmRequest) (RedirectState, error) {
	if !req.Operation.Valid() {
		return RedirectState{}, fmt.Errorf("fileversion: the confirmation names no operation: %w", ErrInvalid)
	}
	ask := &RedirectConfirmedAsk{
		Project: w.project, RedirectID: req.RedirectID, Obligation: req.Obligation, Thread: req.Thread,
		HostRunNo: req.HostRunNo, Owner: req.Owner, LastC: req.LastC, Origin: req.Origin, DecisionID: req.DecisionID,
		StartRef: req.StartRef, TerminalRef: req.TerminalRef, NoStartProof: req.NoStartProof,
		ExitRef: req.ExitRef, StopRefs: req.StopRefs, Stage: RedirectStageS, Frozen: true,
	}
	return w.appendRedirectStep(ctx, req.Operation, "redirect_confirmed", ask, &RedirectConfirmedOut{AtUTCns: timeNow().UnixNano()}, req.RedirectID)
}

// appendRedirectStep writes one record of the lane under the project lock
// and returns the state of the redirect afterwards. The retry of a matched
// record returns the state and writes nothing.
func (w *Workspace) appendRedirectStep(ctx context.Context, op OperationID, kind string, ask RecordAsk, out RecordOut, redirectID string) (RedirectState, error) {
	askBytes, err := encodeCanonical(ask)
	if err != nil {
		return RedirectState{}, fmt.Errorf("fileversion: encode the %s ask: %w", kind, err)
	}
	var state RedirectState
	err = w.withProject(ctx, func(idx *index) error {
		prior, err := idx.lookupReceipt(string(op), kind, kind, askBytes)
		if err != nil {
			return err
		}
		if prior.seq == 0 {
			if _, _, err := w.appendRunRecord(op, kind, ask, out); err != nil {
				return err
			}
		}
		view, ok := idx.redirectStateOf().view(redirectID)
		if !ok {
			return fmt.Errorf("fileversion: the redirect %q is unknown: %w", redirectID, ErrNotFound)
		}
		state = view
		return nil
	})
	if err != nil {
		return RedirectState{}, err
	}
	return state, nil
}

// ExpectationOf returns the latest session expectation of a duty with the
// role and, when given, the record ID, nil when the log holds none.
func (w *Workspace) ExpectationOf(ctx context.Context, obligation ObligationID, role, recordID string) (*SessionExpectAsk, error) {
	var found *SessionExpectAsk
	err := w.withProject(ctx, func(idx *index) error {
		if expect, ok := idx.redirectStateOf().expectationOf(obligation, role, recordID); ok {
			ask := expect.ask
			found = &ask
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return found, nil
}

// RunExitOf reads the run_exit record a reference names.
func (w *Workspace) RunExitOf(ctx context.Context, ref RecordRef) (RunExitAsk, error) {
	var ask RunExitAsk
	err := w.withProject(ctx, func(idx *index) error {
		info, err := idx.resolveRef(ref)
		if err != nil {
			return err
		}
		if info.Kind != "run_exit" {
			return fmt.Errorf("fileversion: the reference names a %s record, not a run_exit: %w", info.Kind, ErrInvalid)
		}
		stored, ok := idx.receipts[receiptKey{ref.Op, ref.Step}]
		if !ok {
			return fmt.Errorf("fileversion: the run_exit of operation %q is unknown: %w", ref.Op, ErrNotFound)
		}
		return decodeCanonicalShape(stored.ask, &ask)
	})
	if err != nil {
		return RunExitAsk{}, err
	}
	return ask, nil
}

// ExitOf resolves the run_exit record of a duty. The exit the current
// holder wrote is preferred; a successor that took the duty over reads the
// exit the previous holder wrote, by the duty and never by a token.
func (w *Workspace) ExitOf(ctx context.Context, obligation ObligationID, owner Owner) (RecordRef, error) {
	op := string(obligation) + ":exit:" + fmt.Sprint(owner.ClaimEpoch)
	var ref RecordRef
	err := w.withProject(ctx, func(idx *index) error {
		if info, err := idx.resolveRef(RecordRef{Op: op, Step: "run_exit"}); err == nil {
			ref = RecordRef{Seq: info.Seq, Op: op, Step: "run_exit"}
			return nil
		}
		found, err := idx.exitOf(obligation)
		if err != nil {
			return err
		}
		ref = found
		return nil
	})
	if err != nil {
		return RecordRef{}, err
	}
	return ref, nil
}

// exitOf finds the latest run_exit record of a duty, whatever holder
// wrote it.
func (idx *index) exitOf(obligation ObligationID) (RecordRef, error) {
	var found RecordRef
	for key, stored := range idx.receipts {
		if stored.kind != "run_exit" {
			continue
		}
		var ask RunExitAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil || ask.Obligation != obligation {
			continue
		}
		if ref := (RecordRef{Seq: stored.seq, Op: key.op, Step: key.step}); ref.Seq > found.Seq {
			found = ref
		}
	}
	if found.Op == "" {
		return RecordRef{}, fmt.Errorf("%w: the duty %q has no exit record", ErrNotFound, obligation)
	}
	return found, nil
}

// CommittedEndScan reads the end-of-round scan a duty committed: a
// matched scan is reused by a finish that resumes the file side, never
// repeated under the same operation.
func (w *Workspace) CommittedEndScan(ctx context.Context, obligation ObligationID) (ScanResultOut, VersionRef, bool, error) {
	var out ScanResultOut
	var base VersionRef
	found := false
	err := w.withProject(ctx, func(idx *index) error {
		op := string(obligation) + ":end"
		if _, err := idx.resolveRef(RecordRef{Op: op, Step: "scan_result"}); err != nil {
			return nil
		}
		stored, ok := idx.receipts[receiptKey{op, "scan_result"}]
		if !ok {
			return nil
		}
		var ask ScanResultAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			return err
		}
		if err := decodeCanonicalShape(stored.out, &out); err != nil {
			return err
		}
		base, found = ask.BaseV, true
		return nil
	})
	if err != nil {
		return ScanResultOut{}, VersionRef{}, false, err
	}
	return out, base, found, nil
}

// AdmissionOf reads the obligation_open record of a duty.
func (w *Workspace) AdmissionOf(ctx context.Context, obligation ObligationID) (ObligationOpenAsk, RecordRef, error) {
	var ask ObligationOpenAsk
	var ref RecordRef
	err := w.withProject(ctx, func(idx *index) error {
		duty, ok := idx.ext.obligations[string(obligation)]
		if !ok {
			return fmt.Errorf("%w: the duty %q is not open", ErrNotFound, obligation)
		}
		info, err := idx.resolveRef(RecordRef{Op: duty.Op, Step: "obligation_open"})
		if err != nil {
			return fmt.Errorf("%w: %w", ErrNotFound, err)
		}
		stored, ok := idx.receipts[receiptKey{duty.Op, "obligation_open"}]
		if !ok {
			return fmt.Errorf("%w: the admission of the duty %q is unknown", ErrNotFound, obligation)
		}
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			return err
		}
		ref = RecordRef{Seq: info.Seq, Op: duty.Op, Step: "obligation_open"}
		return nil
	})
	if err != nil {
		return ObligationOpenAsk{}, RecordRef{}, err
	}
	return ask, ref, nil
}

// DirtyVersionsOf lists the dirty versions a duty still owes.
func (w *Workspace) DirtyVersionsOf(ctx context.Context, obligation ObligationID) ([]uint64, error) {
	var versions []uint64
	err := w.withProject(ctx, func(idx *index) error {
		duty, ok := idx.ext.obligations[string(obligation)]
		if !ok {
			return fmt.Errorf("%w: the duty %q is not open", ErrNotFound, obligation)
		}
		for version := range duty.Dirty {
			versions = append(versions, version)
		}
		slices.Sort(versions)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return versions, nil
}

// WriterStopsOf lists the stop records of the writers a duty admitted:
// every prepared capture of the duty that stopped names its stopped
// record, and a capture that landed names none. A prepared capture with
// neither is a writer that is not known to have stopped.
func (w *Workspace) WriterStopsOf(ctx context.Context, obligation ObligationID) ([]RecordRef, error) {
	var stops []RecordRef
	err := w.withProject(ctx, func(idx *index) error {
		refs, err := idx.writerStopsOf(obligation)
		if err != nil {
			return err
		}
		stops = refs
		return nil
	})
	if err != nil {
		return nil, err
	}
	return stops, nil
}

// writerStopsOf is the fold behind WriterStopsOf.
func (idx *index) writerStopsOf(obligation ObligationID) ([]RecordRef, error) {
	var stops []RecordRef
	for key, stored := range idx.receipts {
		if stored.kind != "prepared" {
			continue
		}
		var prepared PreparedAsk
		if err := decodeCanonicalShape(stored.ask, &prepared); err != nil || prepared.Obligation != obligation {
			continue
		}
		stopOp := string(captureNodeOp(OperationID(key.op), "stopped"))
		if _, stopped := idx.receipts[receiptKey{stopOp, "stopped"}]; stopped {
			ref := RecordRef{Op: stopOp, Step: "stopped"}
			if info, err := idx.resolveRef(ref); err == nil {
				ref.Seq = info.Seq
			}
			stops = append(stops, ref)
			continue
		}
		landed := false
		for _, other := range idx.receipts {
			if other.kind != "applied" {
				continue
			}
			var ask AppliedAsk
			if decodeCanonicalShape(other.ask, &ask) == nil && ask.CaptureOp == OperationID(key.op) {
				landed = true
			}
		}
		if !landed {
			return nil, fmt.Errorf("fileversion: the capture %q of the duty %q is neither stopped nor landed: %w", key.op, obligation, ErrPendingWork)
		}
	}
	slices.SortFunc(stops, func(a, b RecordRef) int { return strings.Compare(a.Op, b.Op) })
	return stops, nil
}

// UnderProject runs fn with the real project lock of this handle held
// for the whole span: the context fn receives marks the hold, so the
// workspace calls fn makes run under the held lock instead of taking it
// again. The lock of the handle is the authority; a call from another
// goroutine without the marked context is refused as before.
func (w *Workspace) UnderProject(ctx context.Context, fn func(ctx context.Context) error) error {
	release, err := w.acquireProject(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := w.store.refresh(); err != nil {
		return err
	}
	return fn(context.WithValue(ctx, projectHeldKey{}, w))
}

// EstablishmentOf resolves the run_established record of a duty.
func (w *Workspace) EstablishmentOf(ctx context.Context, obligation ObligationID) (RecordRef, error) {
	op := string(obligation) + ":established"
	var ref RecordRef
	err := w.withProject(ctx, func(idx *index) error {
		info, err := idx.resolveRef(RecordRef{Op: op, Step: "run_established"})
		if err != nil {
			return fmt.Errorf("%w: %w", ErrNotFound, err)
		}
		ref = RecordRef{Seq: info.Seq, Op: op, Step: "run_established"}
		return nil
	})
	if err != nil {
		return RecordRef{}, err
	}
	return ref, nil
}

// SessionExpectation is one recorded session expectation of a duty.
type SessionExpectation struct {
	Ref RecordRef
	Ask SessionExpectAsk
}

// SessionExpectationsOf lists the session expectations of a duty by
// role, newest last.
func (w *Workspace) SessionExpectationsOf(ctx context.Context, obligation ObligationID) (map[string][]SessionExpectation, error) {
	out := map[string][]SessionExpectation{}
	err := w.withProject(ctx, func(idx *index) error {
		for _, expect := range idx.redirectStateOf().expectations {
			if expect.ask.Obligation != obligation {
				continue
			}
			out[expect.ask.Role] = append(out[expect.ask.Role], SessionExpectation{Ref: expect.ref, Ask: expect.ask})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// OriginalRunOf returns the kernel run the duty's invocation is: the run
// of its start expectation, else of its establishment, else the run of
// the start the admission resumed.
func (w *Workspace) OriginalRunOf(ctx context.Context, obligation ObligationID) (string, error) {
	var run string
	err := w.withProject(ctx, func(idx *index) error {
		folded := idx.redirectStateOf()
		if expect, ok := folded.expectationOf(obligation, SessionRoleStart, ""); ok {
			run = expect.ask.KernelRunID
			return nil
		}
		for _, stored := range idx.receipts {
			if stored.kind != "run_established" {
				continue
			}
			var ask RunEstablishedAsk
			if decodeCanonicalShape(stored.ask, &ask) == nil && ask.Obligation == obligation && ask.KernelRunID != "" {
				run = ask.KernelRunID
				return nil
			}
		}
		if admission, err := idx.admissionOf(obligation); err == nil && admission.ResumedStartRef != nil {
			if stored, ok := idx.receipts[receiptKey{admission.ResumedStartRef.Op, admission.ResumedStartRef.Step}]; ok {
				var expect SessionExpectAsk
				if decodeCanonicalShape(stored.ask, &expect) == nil {
					run = expect.KernelRunID
				}
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return run, nil
}

// LatestDecision reads the latest recorded decision of a redirect.
func (w *Workspace) LatestDecision(ctx context.Context, redirectID string) (RedirectDecisionAsk, bool, error) {
	var ask RedirectDecisionAsk
	var found bool
	err := w.withProject(ctx, func(idx *index) error {
		decisions := idx.redirectStateOf().decisions[redirectID]
		if len(decisions) > 0 {
			ask, found = decisions[len(decisions)-1].ask, true
		}
		return nil
	})
	if err != nil {
		return RedirectDecisionAsk{}, false, err
	}
	return ask, found, nil
}

// RedirectDecision reads one recorded decision of a redirect.
func (w *Workspace) RedirectDecision(ctx context.Context, redirectID, decisionID string) (RedirectDecisionAsk, error) {
	var ask RedirectDecisionAsk
	err := w.withProject(ctx, func(idx *index) error {
		decision, ok := idx.redirectStateOf().decisionOf(redirectID, decisionID)
		if !ok {
			return fmt.Errorf("fileversion: the decision %q of the redirect %q is not recorded: %w", decisionID, redirectID, ErrNotFound)
		}
		ask = decision.ask
		return nil
	})
	if err != nil {
		return RedirectDecisionAsk{}, err
	}
	return ask, nil
}

// RecordEntry is one typed operation record of the log as a listing
// shows it.
type RecordEntry struct {
	Seq  uint64
	Op   string
	Step string
	Kind string
}

// Records lists the typed operation records of the log in log order.
func (s *Store) Records(ctx context.Context) ([]RecordEntry, error) {
	var entries []RecordEntry
	err := s.withReadIndex(ctx, func(idx *index) error {
		ordered := make([]RecordEntry, 0, len(idx.receipts))
		for key, stored := range idx.receipts {
			ordered = append(ordered, RecordEntry{Seq: stored.seq, Op: key.op, Step: key.step, Kind: stored.kind})
		}
		slices.SortFunc(ordered, func(a, b RecordEntry) int { return cmp.Compare(a.Seq, b.Seq) })
		entries = ordered
		return nil
	})
	if err != nil {
		return nil, err
	}
	return entries, nil
}

// redirectCompleteOf renders the completion a finish frame carries.
func redirectCompleteOf(completion *RedirectCompletion) *RecordRef {
	if completion == nil {
		return nil
	}
	ref := completion.Confirmed
	return &ref
}

// RedirectCompletion is the effect that closes a frozen duty: the frame
// that carries it completes the redirect and lifts the freeze.
type RedirectCompletion struct {
	// RedirectID names the redirect the frame completes.
	RedirectID string

	// Confirmed identifies the redirect_confirmed record the frame
	// relies on.
	Confirmed RecordRef
}

// trimKernelRunID derives the kernel run ID from the identifier of a
// lifecycle record: run-start, run-done and run-closed all carry it.
func trimKernelRunID(recordID string) string {
	for _, suffix := range []string{"-start", "-done", "-closed"} {
		if id, ok := strings.CutSuffix(recordID, suffix); ok {
			return id
		}
	}
	return recordID
}

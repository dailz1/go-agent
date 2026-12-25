package fileversion

// The recovery lane: the ordered startup, the survey of the pending work,
// the advance of what the ledger settles on its own, and the explicit
// decisions the rest needs.
//
// The startup takes the locks in the order every entry shares: the session
// store's process ownership first (the host holds it before it opens the
// workspace), then the root registry lock, the copy locks in sorted copy
// order and the project lock. Under the project lock the registered root
// is verified and occupied, the storage core takes over and the ledger is
// folded in log order. A path lookup made before a seat exists is a hint
// alone. The survey reads the folded ledger and nothing else: it classifies
// every pending holder into a step, names the steps each one waits for and
// orders the steps by those prerequisites, never by the sequence of the
// records. The advance then runs the steps the file side can settle
// itself, each through the lane that owns it and outside the startup
// locks, and the survey runs again. What stays is reported with an
// immutable decision identifier and the state the decision has to restate.
//
// Nothing here replays a tool. An observation of the site establishes the
// current state of a path and never its author: a third state is published
// under the operation's name and the site is left as it is, and a receipt
// of an earlier write is never taken as proof of the bytes on the disk now.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
)

// The report strings of the lane. Each one names a different thing the
// owner has to do.
const (
	// ReportNeedsDecision: the step needs a new explicit recovery decision
	// of the user before anything may continue.
	ReportNeedsDecision = "需新的显式恢复决定"

	// ReportSettlementUnconfirmed: a settlement or its confirmation did
	// not reach the disk; the step stays where it is and is retried.
	ReportSettlementUnconfirmed = "结算尚未确认落盘"

	// ReportNotificationUnconfirmed: a notification was queued and its
	// delivery is not confirmed on disk.
	ReportNotificationUnconfirmed = "通知入队未确认落盘"

	// ReportProgramLoadPending: a program load is pending; the original
	// operation and the live target are rechecked before anything loads.
	ReportProgramLoadPending = "待决的程序加载"

	// ReportVersionLost: a resident version was lost; it shows as unsaved
	// until the user records its loss.
	ReportVersionLost = "丢失的驻留版本"

	// ReportThirdState: a path of the site holds a third state; the path
	// and the reason are shown and nothing overwrites it.
	ReportThirdState = "第三态"

	// ReportStopUnproved: a writer of the operation is not known to have
	// stopped; the step waits for its stop proof.
	ReportStopUnproved = "写者尚未证明停止"

	// ReportCandidateKept: a staged result is kept as a candidate until the
	// user decides; an incomplete synced file never imports as a success.
	ReportCandidateKept = "候选结果保留，等待显式决定"

	// ReportBranchPending: the second phase of a directory branch is
	// pending; the materialization of the recorded intent resumes it.
	ReportBranchPending = "待续的目录分线"

	// ReportRelocatePending: a relocation is pending; the recorded request
	// resumes it.
	ReportRelocatePending = "待续的搬迁"

	// ReportQuarantineRecorded: the latest recorded decision quarantines the
	// old thread; nothing settles or finishes until a new decision.
	ReportQuarantineRecorded = "已记录的隔离决定生效，等待新的显式决定"
)

// The kinds of explicit decisions. A decision identifier is derived from
// the kind, the operation and the expected state, so a retry of the same
// survey returns the same identifier and a changed state a new one.
const (
	DecisionRedirectSettle   = "redirect.settle"
	DecisionRestoreDirection = "restore.direction"
	DecisionRetainedRelease  = "retained.release"
	DecisionProgramLoss      = "program.loss"
	DecisionTakeoverImport   = "takeover.import"
	DecisionStartConflict    = "start.conflict"
	DecisionRedirectFinish   = "redirect.finish"
)

// The directions of a restore.
const (
	RestoreDirectionForward = "forward"
	RestoreDirectionReverse = "reverse"
)

// The sides of an observed row of a restore: the old state of the plan,
// the new state, both, a third state, or a type the lane cannot handle.
const (
	ObserveSideOld         = "old"
	ObserveSideNew         = "new"
	ObserveSideBoth        = "both"
	ObserveSideThird       = "third"
	ObserveSideUnsupported = "unsupported"
)

// RecoveryAction is what the lane does with one step.
type RecoveryAction string

const (
	// RecoveryAdvance: the lane settles the step itself.
	RecoveryAdvance RecoveryAction = "advance"

	// RecoveryDecide: the user decides; nothing moves until then.
	RecoveryDecide RecoveryAction = "decision"

	// RecoveryHold: the step waits for a prerequisite step and is
	// reported with the reason it waits.
	RecoveryHold RecoveryAction = "hold"

	// RecoveryPending: the step stays pending under its own lane; the
	// report names what is still outstanding.
	RecoveryPending RecoveryAction = "pending"
)

// RecoveryDecision is one explicit decision the recovery still needs.
type RecoveryDecision struct {
	// DecisionID is the immutable identifier: the same expected state
	// yields the same identifier, and a changed state yields another one.
	DecisionID string `json:"decisionID"`

	// Kind names the decision entry that records it.
	Kind string `json:"kind"`

	// Expected is the canonical rendering of the state the decision has to
	// restate; a decision against another state authorizes nothing.
	Expected string `json:"expected"`

	// Report names what the owner has to decide.
	Report string `json:"report"`

	// Paths are the paths the decision is about, such as the third states
	// of a restore.
	Paths []string `json:"paths,omitempty"`

	// Reasons are the per-path reasons, in the order of Paths.
	Reasons []string `json:"reasons,omitempty"`
}

// RecoveryStep is one unit of pending work as the survey found it.
type RecoveryStep struct {
	// Kind is the record kind that holds the work open.
	Kind string `json:"kind"`

	// Op names the operation.
	Op string `json:"op"`

	// Seq is the sequence of the record.
	Seq uint64 `json:"seq"`

	// Action says what the lane does with the step.
	Action RecoveryAction `json:"action"`

	// Prerequisites are the operations of the steps that settle first.
	Prerequisites []string `json:"prerequisites,omitempty"`

	// Decision is the decision the step needs, nil unless Action is
	// RecoveryDecide.
	Decision *RecoveryDecision `json:"decision,omitempty"`

	// Reports name what is outstanding, in the order the lane found it.
	Reports []string `json:"reports,omitempty"`

	// Paths are the paths the reports are about.
	Paths []string `json:"paths,omitempty"`

	// Reason is the bounded reason the holder recorded.
	Reason string `json:"reason,omitempty"`
}

// RecoveryReport is what one recovery call found and did.
type RecoveryReport struct {
	// Steps are the steps that remain, in prerequisite order.
	Steps []RecoveryStep `json:"steps"`

	// Advanced names the operations the call settled, in the order they
	// settled.
	Advanced []string `json:"advanced"`

	// Decisions are the decisions the remaining steps need.
	Decisions []RecoveryDecision `json:"decisions"`

	// Blocking reports whether ordinary work may start: it may not while
	// a step is outstanding on the copy or on the thread of the session.
	Blocking bool `json:"blocking"`
}

// RecoveryOptions configures one recovery call.
type RecoveryOptions struct {
	// Seat is the seat the lane writes under. The lane acquires one for
	// the copy of each step that writes when none is given.
	Seat *Seat

	// Thread is the thread the session serves; the redirect steps of
	// another thread are reported and never touched.
	Thread ThreadRef

	// Limits are the bounds of the writes of a direction.
	Limits CaptureLimits

	// Rules and Never are the scope the preparations of the project were
	// planned under: the commit of a direction recomputes the scope digest
	// from them and refuses a plan whose scope is not the recorded one.
	Rules Scope
	Never []string

	// Stage resolves the staging area of a slot; the takeover import needs
	// it to read the sealed result of a staged operation.
	Stage func(slot string) (StageRunner, bool)
}

// ErrRetainedRequired is returned by a release of a hold that unresolved
// work still needs.
var ErrRetainedRequired = errors.New("fileversion: the hold is still required")

// ErrDirectionUnknown is returned when a direction names no preparation or
// a preparation that already settled.
var ErrDirectionUnknown = errors.New("fileversion: the direction names no pending preparation")

// ErrSiteMixed is returned when the site holds a third state the direction
// does not cover.
var ErrSiteMixed = errors.New("fileversion: the site holds a third state")

// ErrDirectionSpent is returned when a direction already met an
// obstruction: a fresh direction is required after the user removed it.
var ErrDirectionSpent = errors.New("fileversion: the direction is spent: a fresh direction is required")

// ErrDirectionStale is returned when a direction is recorded against a
// site other than the one its decision named.
var ErrDirectionStale = errors.New("fileversion: the direction names another site than the current one")

// decisionID derives the immutable identifier of a decision.
func decisionID(kind, op, expected string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + op + "\x00" + expected))
	return "rv-" + hex.EncodeToString(sum[:12])
}

// expectedState renders the expected state of a decision as canonical
// JSON: the keys of a map come in order, so the same state renders the
// same bytes and the identifier derived from it stays stable.
func expectedState(value any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return fmt.Sprintf("%v", value)
	}
	return strings.TrimRight(buf.String(), "\n")
}

// surveyRecovery classifies the pending work of the folded ledger into
// steps with their prerequisites. The caller holds the project lock.
func (idx *index) surveyRecovery(project string) []RecoveryStep {
	s := &recoverySurvey{idx: idx, project: project, steps: map[string]*RecoveryStep{}}
	s.survey()
	return orderRecoverySteps(s.steps)
}

// recoverySurvey is the working state of one survey.
type recoverySurvey struct {
	idx     *index
	project string
	steps   map[string]*RecoveryStep
}

// put enters one step under its operation and kind; a second record of the
// same operation and kind is the same step.
func (s *recoverySurvey) put(step RecoveryStep) *RecoveryStep {
	key := step.Op + "\x00" + step.Kind
	if prior, ok := s.steps[key]; ok {
		return prior
	}
	copied := step
	s.steps[key] = &copied
	return &copied
}

// pending lists the pending holders that are not terminal and not the
// open duty itself, by operation.
func (s *recoverySurvey) pending() []pendingHolder {
	var holders []pendingHolder
	for _, holder := range s.idx.pendingHolders() {
		if terminalKindIsTerminal(holder.Kind) || holder.Kind == "obligation_open" {
			continue
		}
		holders = append(holders, holder)
	}
	slices.SortFunc(holders, func(a, b pendingHolder) int {
		if order := strings.Compare(a.Op, b.Op); order != 0 {
			return order
		}
		return strings.Compare(a.Kind, b.Kind)
	})
	return holders
}

// holdersOfKind lists the pending holders of one kind.
func (s *recoverySurvey) holdersOfKind(kind string) []pendingHolder {
	var out []pendingHolder
	for _, holder := range s.pending() {
		if holder.Kind == kind {
			out = append(out, holder)
		}
	}
	return out
}

// survey walks the lanes. Every lane enters its steps and names the
// prerequisites its records declare.
func (s *recoverySurvey) survey() {
	holders := s.pending()
	s.surveyRedirects()
	s.surveyOutbox()
	s.surveyCapture(holders)
	s.surveySwitch(holders)
	s.surveyBranch(holders)
	s.surveyRelocate()
	s.surveyProgram()
	s.surveyConflicts()
}

// surveyRedirects classifies the frozen redirects. The stage decides: W
// settles with the original token when the exit record of the duty kept
// one, else the user decides; P retries the exact stored tuple; S finishes
// the files; D is complete and no step. Nothing proceeds past W or P: the
// settlement is the only exit, and it waits for the capture of the duty to
// stop, because a writer that is not known to have stopped keeps the
// redirect frozen. The host walks these steps: it owns the session store
// the kernel settles in.
func (s *recoverySurvey) surveyRedirects() {
	state := s.idx.redirectStateOf()
	for i := len(state.freezes) - 1; i >= 0; i-- {
		freeze := state.freezes[i]
		if !freeze.ask.Frozen || state.settled(freeze.ask.RedirectID) {
			continue
		}
		stage := state.stageOf(freeze.ask.RedirectID)
		if stage == RedirectStageD {
			continue
		}
		step := RecoveryStep{Kind: "redirect_freeze", Op: freeze.ref.Op, Seq: freeze.seq}
		step.Prerequisites = s.owedCaptureOf(freeze.ask.Obligation)
		view, _ := state.view(freeze.ask.RedirectID)
		if stage == RedirectStageS {
			// The settlement and the confirmation are durable; the files are
			// not finished. Which lane finishes a frozen S is an explicit
			// decision: the report states what the ledger holds (a recorded
			// conflict decision, a confirmed handoff) and chooses nothing.
			conflict, handoff := s.recordedFinishOf(freeze.ask.Obligation, freeze.ask.RedirectID)
			expected := expectedState(map[string]any{
				"redirectID": freeze.ask.RedirectID, "obligation": freeze.ask.Obligation, "stage": stage,
				"confirmed": view.Confirmed, "conflictDecision": conflict, "handoff": handoff,
				"found": "settled and confirmed; the files are not finished",
			})
			step.Action = RecoveryDecide
			step.Decision = &RecoveryDecision{
				DecisionID: decisionID(DecisionRedirectFinish, freeze.ref.Op, expected), Kind: DecisionRedirectFinish,
				Expected: expected, Report: ReportNeedsDecision,
			}
			step.Reports = []string{ReportNeedsDecision}
			s.put(step)
			continue
		}
		if stage == RedirectStageW || stage == RedirectStageP {
			if choice := s.recordedChoiceOf(freeze.ask.RedirectID); choice == DecisionQuarantineThread {
				// The latest recorded decision quarantines the old thread:
				// nothing settles or finishes until a new decision.
				step.Action = RecoveryPending
				step.Reports = []string{ReportQuarantineRecorded}
				s.put(step)
				continue
			}
		}
		if stage == RedirectStageW && !s.exitTokenDurable(freeze.ask.Obligation, view) {
			expected := expectedState(map[string]any{
				"redirectID": freeze.ask.RedirectID, "obligation": freeze.ask.Obligation,
				"stage": stage, "freeze": freeze.ref,
			})
			step.Action = RecoveryDecide
			step.Decision = &RecoveryDecision{
				DecisionID: decisionID(DecisionRedirectSettle, freeze.ref.Op, expected), Kind: DecisionRedirectSettle,
				Expected: expected, Report: ReportNeedsDecision,
			}
			step.Reports = []string{ReportNeedsDecision}
		} else {
			step.Action = RecoveryAdvance
			step.Reports = []string{ReportSettlementUnconfirmed}
		}
		s.put(step)
	}
}

// recordedChoiceOf names the choice of the newest redirect_decision of a
// redirect, "" when none is recorded.
func (s *recoverySurvey) recordedChoiceOf(redirectID string) string {
	choice, seq := "", uint64(0)
	for key, info := range s.idx.ext.records {
		if info.Kind != "redirect_decision" {
			continue
		}
		var ask RedirectDecisionAsk
		if s.idx.receiptInto(recordOp(key), "redirect_decision", &ask, nil) != nil || ask.RedirectID != redirectID {
			continue
		}
		if info.Seq > seq {
			choice, seq = ask.Choice, info.Seq
		}
	}
	return choice
}

// recordedFinishOf names the records a finish of a frozen S could follow:
// the newest conflict decision of the duty and the newest confirmed
// handoff of its copy, each an operation name or nil.
func (s *recoverySurvey) recordedFinishOf(obligation ObligationID, redirectID string) (any, any) {
	var conflict, handoff any
	conflictSeq, handoffSeq := uint64(0), uint64(0)
	for key, info := range s.idx.ext.records {
		switch info.Kind {
		case "conflict_decision":
			var ask ConflictDecisionAsk
			if s.idx.receiptInto(recordOp(key), "conflict_decision", &ask, nil) == nil && ask.Obligation == obligation && info.Seq > conflictSeq {
				conflict, conflictSeq = recordOp(key), info.Seq
			}
		case "dir_handoff", "dir_complete":
			if info.Seq > handoffSeq {
				handoff, handoffSeq = recordOp(key), info.Seq
			}
		}
	}
	return conflict, handoff
}

// directionSpent reports that an observation recorded after the direction
// found a third state or an unsupported path.
func (idx *index) directionSpent(preparedOp, direction string) bool {
	directionSeq := uint64(0)
	if info, ok := idx.ext.records[recordKey(direction, "restore_direction")]; ok {
		directionSeq = info.Seq
	}
	for key, info := range idx.ext.records {
		if info.Kind != "restore_observed" || info.Seq <= directionSeq {
			continue
		}
		var ask RestoreObservedAsk
		if idx.receiptInto(recordOp(key), "restore_observed", &ask, nil) != nil || ask.OwnerRef.Op != preparedOp {
			continue
		}
		if ask.Side == ObserveSideThird || ask.Side == ObserveSideUnsupported {
			return true
		}
	}
	return false
}

// owedCaptureOf lists the operations of the captures of one duty whose
// writer is not known to have stopped: a pending preparation or intent
// under the duty without a stop proof.
func (s *recoverySurvey) owedCaptureOf(obligation ObligationID) []string {
	var owed []string
	for _, holder := range s.pending() {
		switch holder.Kind {
		case "prepared", "write_plan", "write_intent", "actual_write":
		default:
			continue
		}

		owner, ok := s.captureOwnerOf(holder)
		if !ok {
			continue
		}
		ask, ok := s.idx.preparedAskOf(OperationID(owner))
		if !ok || ask.Obligation != obligation {
			continue
		}
		if s.idx.stoppedOf(OperationID(owner)) {
			continue
		}
		owed = append(owed, holder.Op)
	}
	slices.Sort(owed)
	return owed
}

// captureOwner names the call a record of the capture lane hangs on from
// the operation it was filed under: the operation itself, or the prefix
// before its stage suffix. Only a record that names no call in its own
// content is read this way: a scan result, a conflict, a decision and a
// finished source carry their duty, and the capture lane files them
// beside the call.
func (s *recoverySurvey) captureOwner(op string) string {
	for _, suffix := range []string{":writeplan", ":intent:", ":receipt:", ":stop", ":node", ":applied", ":pending"} {
		if cut, _, found := strings.Cut(op, suffix); found {
			return cut
		}
	}
	return op
}

// captureOwnerOf names the call a record of the capture lane hangs on,
// read from the record itself. A record that names no call falls back to
// the operation it was filed under.
func (s *recoverySurvey) captureOwnerOf(holder pendingHolder) (string, bool) {
	switch holder.Kind {
	case "prepared":
		return holder.Op, true
	case "write_plan":
		var ask WritePlanAsk
		if s.idx.receiptInto(holder.Op, holder.Kind, &ask, nil) == nil {
			return string(ask.CaptureOp), true
		}
	case "write_intent":
		var ask WriteIntentAsk
		if s.idx.receiptInto(holder.Op, holder.Kind, &ask, nil) == nil {
			return string(ask.OwnerOp), true
		}
	case "actual_write":
		var ask ActualWriteAsk
		if s.idx.receiptInto(holder.Op, holder.Kind, &ask, nil) == nil {
			return string(ask.OwnerOp), true
		}
	case "stopped":
		var ask StoppedAsk
		if s.idx.receiptInto(holder.Op, holder.Kind, &ask, nil) == nil {
			return string(ask.OwnerOp), true
		}
	case "backup_line_pending":
		var ask BackupLinePendingAsk
		if s.idx.receiptInto(holder.Op, holder.Kind, &ask, nil) == nil {
			return string(ask.CaptureOp), true
		}
	case "applied":
		var ask AppliedAsk
		if s.idx.receiptInto(holder.Op, holder.Kind, &ask, nil) == nil {
			return string(ask.CaptureOp), true
		}
	}
	return s.captureOwner(holder.Op), true
}

// exitTokenDurable reports that the exit record of the duty's holder kept
// the original credential the promotion to P settles with.
func (s *recoverySurvey) exitTokenDurable(obligation ObligationID, view RedirectState) bool {
	if view.Token != nil {
		return true
	}
	for _, duty := range s.idx.ext.obligations {
		if duty.Obligation != obligation {
			continue
		}
		op := string(obligation) + ":exit:" + fmt.Sprint(duty.Owner.ClaimEpoch)
		stored, ok := s.idx.receipts[receiptKey{op, "run_exit"}]
		if !ok {
			return false
		}
		var ask RunExitAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			return false
		}
		token, err := DecodeSessionToken(ask.ExitToken)
		return err == nil && token.ThreadID != ""
	}
	return false
}

// surveyOutbox reports the notifications whose delivery is not confirmed.
func (s *recoverySurvey) surveyOutbox() {
	for _, id := range notificationsOf(s.idx) {
		s.put(RecoveryStep{
			Kind: "outbox_pause", Op: "outbox:" + id, Action: RecoveryPending,
			Reports: []string{ReportNotificationUnconfirmed},
		})
	}
}

// surveyCapture classifies the capture lane: a staged call waits for its
// stop proof, a stopped call without its sealed result keeps the candidate
// for the user, and a pending fork of a rollback publishes on its own.
func (s *recoverySurvey) surveyCapture(holders []pendingHolder) {
	for _, holder := range holders {
		switch holder.Kind {
		case "prepared":
			s.surveyStaged(holder)
		case "backup_line_pending":
			s.surveyPendingFork(holder)
		case "write_plan", "write_intent", "actual_write", "stopped", "scan_result", "head_conflict",
			"conflict_decision", "source_finished_directory_pending":
			owner, _ := s.captureOwnerOf(holder)
			s.put(RecoveryStep{
				Kind: holder.Kind, Op: holder.Op, Seq: holder.Seq, Action: RecoveryHold,
				Prerequisites: []string{owner}, Reason: holder.Reason,
			})
		}
	}
}

// surveyStaged classifies one staged call (the takeover of a staged
// operation). The import is automatic only when the stop is proved, the
// clean result of the operation is on disk (its write plan) and the
// importable seal is on disk; missing any one keeps the candidate for the
// user. A synced incomplete file never imports as a success.
func (s *recoverySurvey) surveyStaged(holder pendingHolder) {
	step := RecoveryStep{Kind: holder.Kind, Op: holder.Op, Seq: holder.Seq}
	stopped := s.idx.stoppedOf(OperationID(holder.Op))
	_, planned := s.idx.writePlanOf(holder.Op)
	// The candidate imports on its own only when every fact is durable:
	// the stop proof, the write plan and, at the advance, the sealed clean
	// result. Anything else keeps the candidate for an explicit decision.
	switch {
	case stopped && planned:
		step.Action = RecoveryAdvance
		step.Reports = []string{ReportCandidateKept}
	default:
		expected := expectedState(map[string]any{
			"prepared": holder.Op, "stopped": stopped, "writePlan": planned,
		})
		step.Action = RecoveryDecide
		step.Decision = &RecoveryDecision{
			DecisionID: decisionID(DecisionTakeoverImport, holder.Op, expected), Kind: DecisionTakeoverImport,
			Expected: expected, Report: ReportCandidateKept,
		}
		step.Reports = []string{ReportCandidateKept}
		if !stopped {
			step.Reports = append(step.Reports, ReportStopUnproved)
		}
	}
	s.put(step)
}

// surveyPendingFork classifies a pending fork. A fork a switch preparation
// owns is the loser of a late rollback race: its candidate is installed on
// the reserved line and the boundary scan and the terminal frame publish
// it. A fork a capture owns waits for the capture's own terminal frame.
func (s *recoverySurvey) surveyPendingFork(holder pendingHolder) {
	step := RecoveryStep{Kind: holder.Kind, Op: holder.Op, Seq: holder.Seq}
	pending, ok := s.idx.pendingForkAt(holder.Op)
	if !ok {
		step.Action = RecoveryHold
		step.Reports = []string{holder.Reason}
		s.put(step)
		return
	}
	if _, switchOwned := s.idx.ext.records[recordKey(string(pending.CaptureOp), "restore_prepared")]; !switchOwned {
		step.Action = RecoveryHold
		step.Prerequisites = []string{string(pending.CaptureOp)}
		s.put(step)
		return
	}
	step.Action = RecoveryAdvance
	step.Prerequisites = s.drainedBefore(string(pending.Copy.CopyID), pending.Copy.Generation)
	s.put(step)
}

// drainedBefore lists the operations of the program attempts of a copy
// whose generation a fork leaves: a credential still running under the
// old generation keeps the fork waiting.
func (s *recoverySurvey) drainedBefore(copyID string, generation uint64) []string {
	var waiting []string
	for _, holder := range s.holdersOfKind("program_start") {
		if s.attemptOf(holder.Op, copyID, generation) {
			waiting = append(waiting, holder.Op)
		}
	}
	return waiting
}

// attemptOf reports whether a program start of the operation runs under
// the copy at the generation.
func (s *recoverySurvey) attemptOf(op, copyID string, generation uint64) bool {
	stored, ok := s.idx.receipts[receiptKey{op, "program_start"}]
	if !ok {
		return false
	}
	var ask ProgramStartAsk
	if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
		return false
	}
	return ask.Copy.CopyID == copyID && ask.Copy.Generation == generation
}

// surveySwitch classifies the switch lane: a preparation whose direction
// is recorded continues under it, a preparation without one needs the
// user's direction, an observation of a third state is a detached hold
// once its preparation settled, and the request and the intents wait for
// the preparation.
func (s *recoverySurvey) surveySwitch(holders []pendingHolder) {
	for _, holder := range holders {
		switch holder.Kind {
		case "restore_prepared":
			s.surveyPrepared(holder)
		case "restore_direction":
			step := RecoveryStep{Kind: holder.Kind, Op: holder.Op, Seq: holder.Seq, Action: RecoveryAdvance}
			if prepared, ok := s.idx.directionOwner(holder.Op); ok {
				step.Prerequisites = []string{prepared}
			}
			s.put(step)
		case "restore_observed":
			s.surveyObserved(holder)
		case "switch_request":
			s.put(RecoveryStep{Kind: holder.Kind, Op: holder.Op, Seq: holder.Seq, Action: RecoveryHold,
				Prerequisites: s.childrenOf(holder.Op, "restore_prepared", "dir_intent")})
		case "write_intent", "actual_write", "stopped":
			if owner, ok := s.captureOwnerOf(holder); ok {
				s.put(RecoveryStep{Kind: holder.Kind, Op: holder.Op, Seq: holder.Seq, Action: RecoveryHold,
					Prerequisites: []string{owner}})
			}
		}
	}
}

// childrenOf lists the pending operations of the named kinds that hang on
// a request.
func (s *recoverySurvey) childrenOf(request string, kinds ...string) []string {
	var out []string
	for _, kind := range kinds {
		for _, info := range s.idx.ext.records {
			if info.Kind != kind || !s.idx.holderIsChildOf(info.Op, info.Kind, request) {
				continue
			}
			if _, pending := s.idx.ext.holders[holderKey{Op: info.Op, Kind: info.Kind}]; pending {
				out = append(out, info.Op)
			}
		}
	}
	slices.Sort(out)
	return out
}

// surveyPrepared classifies one restore preparation. A direction on
// record makes it a step the lane continues, unless a resident program
// still has to load; without one the user decides after the site was
// observed.
func (s *recoverySurvey) surveyPrepared(holder pendingHolder) {
	step := RecoveryStep{Kind: holder.Kind, Op: holder.Op, Seq: holder.Seq}
	// A direction that met a third state is spent: the user removes the
	// obstruction and records a fresh one, checked against the site as it
	// stands then.
	if direction := s.idx.directionOf(holder.Op); direction != "" && s.idx.directionSpent(holder.Op, direction) {
		expected := expectedState(map[string]any{"prepared": holder.Op, "direction": direction, "spent": true, "observation": s.idx.observationDigest(holder.Op)})
		paths, reasons := s.thirdStatesOf(holder.Op)
		step.Action = RecoveryDecide
		step.Decision = &RecoveryDecision{
			DecisionID: decisionID(DecisionRestoreDirection, holder.Op, expected), Kind: DecisionRestoreDirection,
			Expected: expected, Report: ReportNeedsDecision, Paths: paths, Reasons: reasons,
		}
		step.Reports = []string{ReportNeedsDecision}
		step.Paths = paths
		s.put(step)
		return
	}
	// A preparation whose fork is pending is settled by the publication of
	// that fork: it waits for it and needs no direction.
	for _, fork := range s.holdersOfKind("backup_line_pending") {
		if pending, ok := s.idx.pendingForkAt(fork.Op); ok && string(pending.CaptureOp) == holder.Op {
			step.Action = RecoveryHold
			step.Prerequisites = []string{fork.Op}
			s.put(step)
			return
		}
	}
	if s.idx.directionOf(holder.Op) != "" {
		step.Action = RecoveryAdvance
		if stored, ok := s.idx.receipts[receiptKey{holder.Op, "restore_prepared"}]; ok {
			var ask RestorePreparedAsk
			if decodeCanonicalShape(stored.ask, &ask) == nil && ask.ProgramRequirement != nil {
				step.Action = RecoveryPending
				step.Reports = []string{ReportProgramLoadPending}
			}
		}
		s.put(step)
		return
	}
	expected := expectedState(map[string]any{
		"prepared": holder.Op, "direction": nil, "observation": s.idx.observationDigest(holder.Op),
	})
	paths, reasons := s.thirdStatesOf(holder.Op)
	step.Action = RecoveryDecide
	step.Decision = &RecoveryDecision{
		DecisionID: decisionID(DecisionRestoreDirection, holder.Op, expected), Kind: DecisionRestoreDirection,
		Expected: expected, Report: ReportNeedsDecision, Paths: paths, Reasons: reasons,
	}
	step.Reports = []string{ReportNeedsDecision}
	step.Paths = paths
	s.put(step)
}

// directionOf names the newest direction record under a preparation, or
// "" while none is recorded.
func (idx *index) directionOf(prepared string) string {
	newest, seq := "", uint64(0)
	for key, info := range idx.ext.records {
		if info.Kind != "restore_direction" {
			continue
		}
		op := recordOp(key)
		if owner, ok := idx.directionOwner(op); !ok || owner != prepared {
			continue
		}
		if info.Seq > seq {
			newest, seq = op, info.Seq
		}
	}
	return newest
}

// surveyObserved classifies one observation holder. The hold of a third
// state is needed while its preparation is pending; once the preparation
// settled the user releases it explicitly.
func (s *recoverySurvey) surveyObserved(holder pendingHolder) {
	step := RecoveryStep{Kind: holder.Kind, Op: holder.Op, Seq: holder.Seq}
	stored, ok := s.idx.receipts[receiptKey{holder.Op, "restore_observed"}]
	if !ok {
		step.Action = RecoveryHold
		s.put(step)
		return
	}
	var ask RestoreObservedAsk
	if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
		step.Action = RecoveryHold
		s.put(step)
		return
	}
	if ask.Side != ObserveSideThird && ask.Side != ObserveSideUnsupported {
		// An ordinary observation holds nothing the user releases: it is
		// evidence of a row on its way, kept until its preparation settles.
		step.Action = RecoveryHold
		step.Prerequisites = []string{ask.OwnerRef.Op}
		step.Reason = holder.Reason
		s.put(step)
		return
	}
	path := s.rowPath(ask.OwnerRef.Op, ask.Row)
	expected := expectedState(map[string]any{"hold": holder.Op, "owner": ask.OwnerRef.Op, "side": ask.Side, "row": ask.Row})
	if _, pending := s.idx.ext.holders[holderKey{Op: ask.OwnerRef.Op, Kind: "restore_prepared"}]; pending {
		step.Action = RecoveryHold
		step.Prerequisites = []string{ask.OwnerRef.Op}
		step.Reports = []string{ReportThirdState}
		step.Paths = []string{path}
		s.put(step)
		return
	}
	step.Action = RecoveryDecide
	step.Decision = &RecoveryDecision{
		DecisionID: decisionID(DecisionRetainedRelease, holder.Op, expected), Kind: DecisionRetainedRelease,
		Expected: expected, Report: ReportNeedsDecision, Paths: []string{path},
	}
	step.Reports = []string{ReportThirdState}
	step.Paths = []string{path}
	s.put(step)
}

// rowPath resolves the path of a row of the sealed plan of a preparation.
func (s *recoverySurvey) rowPath(prepared string, row uint64) string {
	stored, ok := s.idx.receipts[receiptKey{prepared, "restore_prepared"}]
	if !ok {
		return ""
	}
	var ask RestorePreparedAsk
	if decodeCanonicalShape(stored.ask, &ask) != nil {
		return ""
	}
	request, ok := s.idx.preparedOwner(prepared)
	if !ok || row == 0 {
		return ""
	}
	_, part, ok := s.idx.planPartOf(request, string(switchPlanOp(OperationID(request))))
	if !ok {
		return ""
	}
	var rows PlanPartAsk
	if decodeCanonicalShape(part.ask, &rows) != nil || int(row) > len(rows.Rows) {
		return ""
	}
	return rows.Rows[row-1].Path
}

// thirdStatesOf lists the paths and reasons of the third states observed
// under a preparation, by row.
func (s *recoverySurvey) thirdStatesOf(prepared string) ([]string, []string) {
	type found struct {
		seq          uint64
		path, reason string
	}
	latest := map[uint64]found{}
	for key, info := range s.idx.ext.records {
		if info.Kind != "restore_observed" {
			continue
		}
		op := recordOp(key)
		stored, ok := s.idx.receipts[receiptKey{op, "restore_observed"}]
		if !ok {
			continue
		}
		var ask RestoreObservedAsk
		if decodeCanonicalShape(stored.ask, &ask) != nil || ask.OwnerRef.Op != prepared {
			continue
		}
		if ask.Side != ObserveSideThird && ask.Side != ObserveSideUnsupported {
			delete(latest, ask.Row)
			continue
		}
		if prior, seen := latest[ask.Row]; seen && prior.seq > info.Seq {
			continue
		}
		reason := ReportThirdState
		if ask.Error != nil {
			reason = ask.Error.Code
		}
		latest[ask.Row] = found{info.Seq, s.rowPath(prepared, ask.Row), reason}
	}
	rows := slices.Sorted(maps.Keys(latest))
	paths, reasons := make([]string, 0, len(rows)), make([]string, 0, len(rows))
	for _, row := range rows {
		paths = append(paths, latest[row].path)
		reasons = append(reasons, latest[row].reason)
	}
	return paths, reasons
}

// surveyBranch classifies the directory branch: an intent before the
// handoff waits for the exit of the source, everything after it resumes
// the materialization of the recorded intent.
func (s *recoverySurvey) surveyBranch(holders []pendingHolder) {
	for _, holder := range holders {
		switch holder.Kind {
		case "dir_intent", "dir_prepare", "dir_identity", "dir_handoff":
		default:
			continue
		}
		step := RecoveryStep{Kind: holder.Kind, Op: holder.Op, Seq: holder.Seq, Action: RecoveryPending,
			Reports: []string{ReportBranchPending}, Reason: holder.Reason}
		state := s.dirStageOf(holder)
		if holder.Kind == "dir_intent" && (state == nil || state.Stage == "intent") {
			step.Action = RecoveryHold
			step.Prerequisites = s.childrenOf(holder.Op, "dir_handoff")
		}
		s.put(step)
	}
}

// dirStageOf returns the stage of the directory lane a record of the
// lane belongs to.
func (s *recoverySurvey) dirStageOf(holder pendingHolder) *stageState {
	op, ok := s.dirIntentOf(holder)
	if !ok {
		return nil
	}
	return s.idx.ext.dirs[op]
}

// dirIntentOf names the intent record a record of a directory lane
// belongs to, read through the references of the record.
func (s *recoverySurvey) dirIntentOf(holder pendingHolder) (string, bool) {
	ref := RecordRef{Op: holder.Op, Step: holder.Kind}
	switch holder.Kind {
	case "dir_intent":
		return holder.Op, true
	case "dir_handoff":
		var ask DirHandoffAsk
		if s.idx.receiptInto(holder.Op, holder.Kind, &ask, nil) != nil {
			return "", false
		}
		ref = ask.IntentRef
	case "dir_prepare":
		var ask DirPrepareAsk
		if s.idx.receiptInto(holder.Op, holder.Kind, &ask, nil) != nil {
			return "", false
		}
		ref = ask.IntentRef
	case "dir_identity":
		var ask DirIdentityAsk
		if s.idx.receiptInto(holder.Op, holder.Kind, &ask, nil) != nil {
			return "", false
		}
		prepare, err := s.idx.resolveRef(ask.PrepareRef)
		if err != nil || prepare.Kind != "dir_prepare" {
			return "", false
		}
		var prepared DirPrepareAsk
		if s.idx.receiptInto(prepare.Op, prepare.Step, &prepared, nil) != nil {
			return "", false
		}
		ref = prepared.IntentRef
	default:
		return "", false
	}
	intent, err := s.idx.resolveRef(ref)
	if err != nil || intent.Kind != "dir_intent" {
		return "", false
	}
	return intent.Op, true
}

// surveyRelocate reports a pending relocation: the recorded request
// resumes it under the relocation lane.
func (s *recoverySurvey) surveyRelocate() {
	for _, holder := range s.holdersOfKind("rehome_prepared") {
		s.put(RecoveryStep{Kind: holder.Kind, Op: holder.Op, Seq: holder.Seq, Action: RecoveryPending,
			Reports: []string{ReportRelocatePending}, Reason: holder.Reason})
	}
}

// surveyProgram classifies the program lane: a load intent is pending
// until its switch settles, a started attempt waits for its retirement or
// its loss, and a program whose instance is gone shows its versions as
// lost until the user records the loss.
func (s *recoverySurvey) surveyProgram() {
	for _, holder := range s.pending() {
		switch holder.Kind {
		case "load_intent":
			step := RecoveryStep{Kind: holder.Kind, Op: holder.Op, Seq: holder.Seq, Action: RecoveryPending,
				Reports: []string{ReportProgramLoadPending}}
			if stored, ok := s.idx.receipts[receiptKey{holder.Op, "load_intent"}]; ok {
				var ask LoadIntentAsk
				if decodeCanonicalShape(stored.ask, &ask) == nil {
					step.Prerequisites = []string{string(ask.ParentSwitchOp)}
				}
			}
			s.put(step)
		case "program_start":
			s.put(RecoveryStep{Kind: holder.Kind, Op: holder.Op, Seq: holder.Seq, Action: RecoveryHold,
				Prerequisites: s.childrenOf(holder.Op, "program_retire", "program_loss")})
		case "program_retire", "program_loss", "save_verified", "save_prepared", "dirty_bump", "program_attach", "boundary_open":
			s.put(RecoveryStep{Kind: holder.Kind, Op: holder.Op, Seq: holder.Seq, Action: RecoveryHold,
				Reason: holder.Reason})
		}
	}
	for id, program := range s.idx.ext.programs {
		if program.ResidentLoaded || len(program.Outstanding) == 0 {
			continue
		}
		expected := expectedState(map[string]any{
			"program": id, "copy": program.Copy, "outstanding": slices.Sorted(maps.Keys(program.Outstanding)),
		})
		s.put(RecoveryStep{Kind: "program_loss", Op: "program:" + id, Action: RecoveryDecide,
			Reports: []string{ReportVersionLost},
			Decision: &RecoveryDecision{
				DecisionID: decisionID(DecisionProgramLoss, id, expected), Kind: DecisionProgramLoss,
				Expected: expected, Report: ReportVersionLost,
			}})
	}
}

// surveyConflicts reports the open start conflicts without a decision.
func (s *recoverySurvey) surveyConflicts() {
	for id, conflict := range s.idx.ext.conflicts {
		if conflict.Decision != "" {
			continue
		}
		expected := expectedState(map[string]any{
			"conflict": id, "obligation": conflict.Obligation, "copy": conflict.Copy,
			"originalV": conflict.Original, "observedHead": conflict.Observed,
		})
		s.put(RecoveryStep{Kind: "head_conflict", Op: "conflict:" + id, Action: RecoveryDecide,
			Reports: []string{ReportNeedsDecision},
			Decision: &RecoveryDecision{
				DecisionID: decisionID(DecisionStartConflict, id, expected), Kind: DecisionStartConflict,
				Expected: expected, Report: ReportNeedsDecision,
			}})
	}
}

// recordOp extracts the operation of a key of the folded records: the key
// joins the operation and the step with a NUL byte.
func recordOp(key string) string {
	op, _, _ := strings.Cut(key, "\x00")
	return op
}

// directionOwner resolves the preparation a direction record names.
func (idx *index) directionOwner(op string) (string, bool) {
	stored, ok := idx.receipts[receiptKey{op, "restore_direction"}]
	if !ok {
		return "", false
	}
	var ask RestoreDirectionAsk
	if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
		return "", false
	}
	return ask.PreparedRef.Op, true
}

// stoppedOf reports that the log holds a stop proof of the operation.
func (idx *index) stoppedOf(op OperationID) bool {
	for key, stored := range idx.receipts {
		if key.step != "stopped" {
			continue
		}
		var ask StoppedAsk
		if decodeCanonicalShape(stored.ask, &ask) == nil && ask.OwnerOp == op {
			return true
		}
	}
	return false
}

// orderRecoverySteps orders the steps by their prerequisites. A step
// comes after every step it names; the steps nothing waits for come first,
// in a stable order of operation and kind. A prerequisite that names no
// step is satisfied by the ledger. A cycle among holds is a lane that
// waits for itself; the stable order breaks it so the report still lists
// every step.
func orderRecoverySteps(steps map[string]*RecoveryStep) []RecoveryStep {
	keys := make([]string, 0, len(steps))
	for key := range steps {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	index := make(map[string]int, len(keys))
	for i, key := range keys {
		if _, seen := index[steps[key].Op]; !seen {
			index[steps[key].Op] = i
		}
	}
	dependents := make([][]int, len(keys))
	indegree := make([]int, len(keys))
	for i, key := range keys {
		for _, prerequisite := range steps[key].Prerequisites {
			j, ok := index[prerequisite]
			if !ok || j == i {
				continue
			}
			dependents[j] = append(dependents[j], i)
			indegree[i]++
		}
	}
	ordered := make([]RecoveryStep, 0, len(keys))
	visited := make([]bool, len(keys))
	for len(ordered) < len(keys) {
		next := -1
		for i, degree := range indegree {
			if degree == 0 && !visited[i] {
				next = i
				break
			}
		}
		if next < 0 {
			for i, seen := range visited {
				if !seen {
					next = i
					break
				}
			}
		}
		visited[next] = true
		ordered = append(ordered, *steps[keys[next]])
		for _, dependent := range dependents[next] {
			indegree[dependent]--
		}
	}
	return ordered
}

// SessionExpectationOf returns the latest session expectation of a duty
// with the role together with the reference of its record, found false
// when the log holds none.
func (w *Workspace) SessionExpectationOf(ctx context.Context, obligation ObligationID, role string) (RecordRef, *SessionExpectAsk, bool, error) {
	var ref RecordRef
	var ask *SessionExpectAsk
	found := false
	err := w.withProject(ctx, func(idx *index) error {
		if expect, ok := idx.redirectStateOf().expectationOf(obligation, role, ""); ok {
			ref, ask, found = expect.ref, &expect.ask, true
		}
		return nil
	})
	return ref, ask, found, err
}

// SurveyRecovery reports the pending work of the project and the
// decisions it needs, in prerequisite order. It writes nothing and reads
// the folded ledger alone: the site is not read here, so a caller never
// triggers a recovery to inspect one.
func (w *Workspace) SurveyRecovery(ctx context.Context) ([]RecoveryStep, error) {
	var steps []RecoveryStep
	err := w.withProject(ctx, func(idx *index) error {
		steps = idx.surveyRecovery(w.project)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return steps, nil
}

// Recover runs the ordered startup and advances the recoverable work.
//
// The startup takes the locks every entry shares and verifies and occupies
// the root; the survey runs under the project lock and the locks are
// released before any step advances, because each lane takes its own
// locks. The advance runs the steps the file side settles itself, in
// prerequisite order, and the survey runs again: the report lists what
// remains with the decisions it needs. The redirect steps are reported
// for the host to walk; the thread of another session is never touched.
func (w *Workspace) Recover(ctx context.Context, opts RecoveryOptions) (RecoveryReport, error) {

	var report RecoveryReport
	advanced := map[string]bool{}
	for range 8 {
		steps, err := w.surveyAfterStartup(ctx)
		if err != nil {
			return report, err
		}
		report.Steps = steps
		// Every pending preparation is observed first: the classification
		// of its rows is what a direction decides on, and the observation
		// writes the site not at all.
		observed, err := w.observePreparations(ctx, steps, opts)
		if err != nil {
			return report, err
		}
		if observed {
			// The observations are on record: the survey reads them so the
			// decisions name the third states.
			if steps, err = w.SurveyRecovery(ctx); err != nil {
				return report, err
			}
			report.Steps = steps
		}
		moved, err := w.advanceRecovery(ctx, steps, opts, &report, advanced)
		if err != nil {
			return report, err
		}
		if moved == 0 {
			break
		}
	}
	// A staged call whose advance settled nothing keeps its candidate for
	// the user: the step is reported as the decision it is.
	for i := range report.Steps {
		step := &report.Steps[i]
		if step.Kind != "prepared" || step.Action != RecoveryAdvance {
			continue
		}
		expected := expectedState(map[string]any{"prepared": step.Op, "stopped": true, "writePlan": true, "imported": false})
		step.Action = RecoveryDecide
		step.Decision = &RecoveryDecision{
			DecisionID: decisionID(DecisionTakeoverImport, step.Op, expected), Kind: DecisionTakeoverImport,
			Expected: expected, Report: ReportCandidateKept,
		}
		if len(step.Reports) == 0 {
			step.Reports = []string{ReportCandidateKept}
		}
	}
	report.Decisions = nil
	for _, step := range report.Steps {
		if step.Decision != nil {
			report.Decisions = append(report.Decisions, *step.Decision)
		}
	}
	report.Blocking = len(report.Steps) > 0
	return report, nil
}

// surveyAfterStartup takes the ordered startup and runs the first survey
// under the same project hold: the registered root is verified and
// occupied, the storage core has taken over, and the ledger is folded
// and surveyed before the locks go.
func (w *Workspace) surveyAfterStartup(ctx context.Context) ([]RecoveryStep, error) {
	_, _ = w.LookupRoot(w.path)
	if w.holdsInnerLock() {
		return w.SurveyRecovery(ctx)
	}
	release, err := w.startupLocks(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	releaseProject, err := w.acquireProject(ctx)
	if err != nil {
		return nil, err
	}
	defer releaseProject()
	if err := w.occupyRoot(ctx); err != nil {
		return nil, err
	}
	var steps []RecoveryStep
	if err := w.store.refresh(); err != nil {
		return nil, err
	}
	steps = w.store.idx.surveyRecovery(w.project)
	return steps, nil
}

// observePreparations records the observations of every pending restore
// preparation, so the decisions the report carries name the third states
// on the site. A preparation whose observation cannot run is left as it
// is and reported by its step.
func (w *Workspace) observePreparations(ctx context.Context, steps []RecoveryStep, opts RecoveryOptions) (bool, error) {
	observed := false
	for _, step := range steps {
		if step.Kind != "restore_prepared" || step.Action != RecoveryDecide {
			continue
		}
		site, err := w.readRestoreSite(ctx, RecordRef{Op: step.Op, Step: "restore_prepared"})
		if err != nil {
			return observed, err
		}
		seat, acquired, err := w.recoverySeat(ctx, opts, site.prepared.SourceC.CopyID)
		if err != nil {
			return observed, err
		}
		if acquired {
			defer func() { _ = seat.Release(context.WithoutCancel(ctx)) }()
		}
		if _, err := w.ObserveRestore(ctx, ObserveRestoreRequest{
			PreparedRef: site.preparedRef, Seat: seat, Limits: opts.Limits,
		}); err != nil {
			return observed, err
		}
		observed = true
	}
	return observed, nil
}

// advanceRecovery runs the steps the lane settles itself and returns how
// many it settled. A step whose prerequisite is still a step of the
// survey waits; a step that fails is reported and never retried in the
// same call.
func (w *Workspace) advanceRecovery(ctx context.Context, steps []RecoveryStep, opts RecoveryOptions,
	report *RecoveryReport, done map[string]bool) (int, error) {
	advanced := 0
	for _, step := range steps {
		if step.Action != RecoveryAdvance || step.Kind == "redirect_freeze" || done[step.Op+"\x00"+step.Kind] {
			continue
		}
		if w.prerequisitePending(step, steps) {
			continue
		}
		settled, err := w.advanceStep(ctx, step, opts)
		if err != nil {
			if errors.Is(err, ErrRecoveryDecisionRequired) {
				// The candidate stays for the user: the step is reported.
				done[step.Op+"\x00"+step.Kind] = true
				continue
			}
			return advanced, fmt.Errorf("fileversion: recover %s %q: %w", step.Kind, step.Op, err)
		}
		if settled {
			report.Advanced = append(report.Advanced, step.Op)
			advanced++
		}
		done[step.Op+"\x00"+step.Kind] = true
	}
	return advanced, nil
}

// prerequisitePending reports that a prerequisite of the step is still a
// step the lane does not settle by itself.
func (w *Workspace) prerequisitePending(step RecoveryStep, steps []RecoveryStep) bool {
	for _, prerequisite := range step.Prerequisites {
		for _, other := range steps {
			if other.Op == prerequisite && other.Action != RecoveryAdvance {
				return true
			}
		}
	}
	return false
}

// advanceStep settles one step through the lane that owns it.
func (w *Workspace) advanceStep(ctx context.Context, step RecoveryStep, opts RecoveryOptions) (bool, error) {
	switch step.Kind {
	case "backup_line_pending":
		return w.recoverPendingFork(ctx, step, opts)
	case "restore_prepared", "restore_direction":
		return w.recoverUnderDirection(ctx, step, opts)
	case "prepared":
		return w.recoverStagedImport(ctx, step, opts)
	}
	return false, nil
}

// recoverySeat returns the seat the lane writes under: the one the
// options name when it holds the copy, else a seat acquired for the copy.
func (w *Workspace) recoverySeat(ctx context.Context, opts RecoveryOptions, copyID string) (*Seat, bool, error) {
	if opts.Seat != nil && opts.Seat.CopyID() == copyID {
		return opts.Seat, false, nil
	}
	seat, err := w.Acquire(ctx, AdmissionRequest{CopyID: copyID, Thread: opts.Thread, Mode: "write"})
	if err != nil {
		return nil, false, err
	}
	return seat, true, nil
}

// recoverPendingFork publishes a pending fork a switch preparation owns:
// the candidate is on the reserved line already, and the boundary scan and
// the terminal frame run exactly as the rollback lane runs them. The
// candidate is never rebuilt from the site.
func (w *Workspace) recoverPendingFork(ctx context.Context, step RecoveryStep, opts RecoveryOptions) (bool, error) {
	var pending pendingFork
	var prepared RestorePreparedAsk
	err := w.withProject(ctx, func(idx *index) error {
		found, ok := idx.pendingForkAt(step.Op)
		if ok {
			pending = found
		}
		if pending.CaptureOp == "" {
			return fmt.Errorf("the pending branch of %q is not in the ledger: %w", step.Op, ErrNotFound)
		}
		info, ok := idx.ext.records[recordKey(string(pending.CaptureOp), "restore_prepared")]
		if !ok {
			return fmt.Errorf("the fork of %q has no switch preparation: %w", step.Op, ErrNotFound)
		}
		return idx.receiptInto(info.Op, info.Step, &prepared, nil)
	})
	if err != nil {
		return false, err
	}
	scope, err := NewScanScope(w.path, prepared.SourceScope, w.neverPaths(nil))
	if err != nil {
		return false, err
	}
	seat, acquired, err := w.recoverySeat(ctx, opts, pending.Copy.CopyID)
	if err != nil {
		return false, err
	}
	if acquired {
		defer func() { _ = seat.Release(context.WithoutCancel(ctx)) }()
	}
	// The notice a UI switch that lost its line queues is rendered here,
	// once, exactly as the rollback lane renders it, and the terminal frame
	// binds it with the fork.
	site, err := w.readRestoreSite(ctx, RecordRef{Op: string(pending.CaptureOp), Step: "restore_prepared"})
	if err != nil {
		return false, err
	}
	writes, err := w.provedRestoreWrites(ctx, site)
	if err != nil {
		return false, err
	}
	notice, err := w.rollbackForkNotice(ctx, site.plan, SwitchApplyRequest{Consent: site.prepared.Consent},
		SwitchApplyOutcome{Writes: writes}, pending.SpareLine)
	if err != nil {
		return false, err
	}
	if _, err := w.ForkLateConflict(ctx, LateForkRequest{
		Seat: seat, CaptureOp: pending.CaptureOp, Copy: pending.Copy, Scope: scope, Outcome: "completed", Notice: notice,
	}); err != nil {
		return false, err
	}
	return true, nil
}

// recoverStagedImport imports a sealed staged result on takeover. The
// three facts the survey checked are checked again under the lock: the
// stop proof, the write plan and the seal it names; a stage the options
// cannot resolve keeps the candidate for the user.
func (w *Workspace) recoverStagedImport(ctx context.Context, step RecoveryStep, opts RecoveryOptions) (bool, error) {
	var handle CaptureHandle
	var prepared PreparedAsk
	var plan WritePlanAsk
	var proof StopProof
	err := w.withProject(ctx, func(idx *index) error {
		stored, ok := idx.preparedAskOf(OperationID(step.Op))
		if !ok {
			return ErrNotFound
		}
		prepared = *stored
		info, ok := idx.writePlanOf(step.Op)
		if !ok {
			return ErrNotFound
		}
		if err := decodeCanonicalShape(idx.receipts[receiptKey{info.Op, info.Step}].ask, &plan); err != nil {
			return err
		}
		var found bool
		proof, found = idx.stopProofOf(OperationID(step.Op))
		if !found {
			return ErrStopUnconfirmed
		}
		handle = CaptureHandle{Operation: OperationID(step.Op), Copy: prepared.Copy}
		return nil
	})
	if err != nil {
		return false, err
	}
	// The three durable facts of an automatic import: the stop is proven,
	// the operation-bound clean result is recorded and the importable seal
	// is recorded. The seal is read back from the slot the write plan named,
	// so a seal of another identity or a non-clean result keeps the
	// candidate for the user.
	stopProven := proof.Disposition == DispositionJoined
	importable, cleanResult := false, false
	var sealed ProducerSeal
	var extracted *Plan
	if opts.Stage != nil {
		if stage, ok := opts.Stage(plan.StageSealID); ok {
			if proved, err := stage.ProveStopped(ctx); err == nil {
				sealID := proved.SealID()
				importable = sealID == plan.StageSealID && proved.Validate(StageScope{Operation: handle.Operation, Copy: handle.Copy, Root: w.registration.CanonicalPath}) == nil
				cleanResult = proved.Result() == ProducerResultClean
				if importable && cleanResult {
					if plan2, err := stage.ExtractPlan(ctx, proved); err == nil && plan2 != nil && capturePlanSeal(*plan2) == plan.NetPlanSeal {
						sealed, extracted = proved, plan2
					}
				}
			}
		}
	}
	if allowed, why := AutoImportAllowed(Evidence{StopProven: stopProven, CleanResult: cleanResult, ImportableSeal: importable}); !allowed {
		return false, fmt.Errorf("fileversion: the staged result of %q is kept for an explicit decision: %s: %w", step.Op, why, ErrRecoveryDecisionRequired)
	}
	seat, acquired, err := w.recoverySeat(ctx, opts, handle.Copy.CopyID)
	if err != nil {
		return false, err
	}
	if acquired {
		defer func() { _ = seat.Release(context.WithoutCancel(ctx)) }()
	}
	// The three facts may hold while the staged plan itself cannot be read
	// back: the extraction failed or its seal differs from the sealed plan
	// of the stage. Nothing is imported then; the candidate stays for an
	// explicit decision.
	if extracted == nil {
		return false, fmt.Errorf("fileversion: the staged plan of %q could not be read back from the stage: %w", step.Op, ErrRecoveryDecisionRequired)
	}
	// Only the rows the import may check against the live tree and the
	// scope are written: the validation of the owning service names the
	// accepted subset, exactly as the original import did, and a row it
	// blocks stays in the plan.
	rows, _, err := w.validateStagedPlan(handle, *extracted, plan.Grant, prepared.Limits)
	if err != nil {
		return false, err
	}
	if len(rows) == 0 {
		return false, nil
	}
	scope := StageScope{Operation: handle.Operation, Copy: handle.Copy, Root: w.registration.CanonicalPath}
	if _, err := w.importStagePlan(ctx, scope, StageImportRequest{
		Seat: seat, Plan: extracted, Rows: rows, Seal: sealed, Grant: plan.Grant, Limits: prepared.Limits, CandidateTree: plan.CandidateTree,
	}); err != nil {
		return false, err
	}
	return true, nil
}

// stopProofOf reads the stop proof of an operation.
func (idx *index) stopProofOf(op OperationID) (StopProof, bool) {
	for key, stored := range idx.receipts {
		if key.step != "stopped" {
			continue
		}
		var ask StoppedAsk
		if decodeCanonicalShape(stored.ask, &ask) == nil && ask.OwnerOp == op {
			return ask.Proof, true
		}
	}
	return StopProof{}, false
}

// RestoreDirectionRequest records one explicit direction of the user for a
// mixed in-place tree of a preparation.
type RestoreDirectionRequest struct {
	// PreparedRef names the restore_prepared record.
	PreparedRef RecordRef

	// Owner is the current holder of the seat of the copy.
	Owner Owner

	// DecisionID is the immutable identifier of the user's decision.
	DecisionID string

	// Direction is forward or reverse.
	Direction string

	// ExpectedObservation is the digest of the observations the decision
	// was made on, as the report named it. The site is compared with it
	// under the lock: a decision against another site records nothing.
	ExpectedObservation string
}

// RecordRestoreDirection persists the direction before any write of the
// recovery runs.
//
// The preparation must still be pending. The record names the previous
// direction of the same preparation when one exists, the endpoint check
// of the preparation (the seal, the scope, the observations and the
// receipts on record) and a consent of the recovery principal that
// restates the source, the target and the plan. It authorizes only the
// rows that still equal the opposite side; it replaces no plan and
// refreshes no tool grant. A retry of the same decision returns the
// recorded reference and writes nothing.
func (w *Workspace) RecordRestoreDirection(ctx context.Context, req RestoreDirectionRequest) (RecordRef, error) {
	if req.DecisionID == "" {
		return RecordRef{}, fmt.Errorf("fileversion: the direction names no decision: %w", ErrInvalid)
	}
	if req.Direction != RestoreDirectionForward && req.Direction != RestoreDirectionReverse {
		return RecordRef{}, fmt.Errorf("fileversion: the direction %q is neither forward nor reverse: %w", req.Direction, ErrInvalid)
	}
	site, err := w.readRestoreSite(ctx, req.PreparedRef)
	if err != nil {
		return RecordRef{}, err
	}
	if err := w.checkSeatRoot(nil); err != nil {
		return RecordRef{}, err
	}
	op := OperationID(site.preparedOp + ":direction:" + req.DecisionID)
	task := &RestoreDirectionAsk{
		Project: w.project, PreparedRef: site.preparedRef, Owner: req.Owner,
		DecisionID: req.DecisionID, Direction: req.Direction,
		SiteCheck: site.endCheck(req.Direction), Consent: site.recoveryConsent(req.DecisionID),
	}
	var ref RecordRef
	err = w.withProject(ctx, func(idx *index) error {
		// The retry of a recorded decision answers with its reference
		// before anything else is compared, but only for the same
		// direction of the same preparation: an identifier reused for
		// another direction names a decision that was never made.
		if stored, ok := idx.receipts[receiptKey{string(op), "restore_direction"}]; ok {
			var prior RestoreDirectionAsk
			if err := decodeCanonicalShape(stored.ask, &prior); err != nil {
				return fmt.Errorf("fileversion: decode the recorded direction %q: %w", req.DecisionID, err)
			}
			if prior.Direction != req.Direction || prior.PreparedRef != site.preparedRef {
				return fmt.Errorf("fileversion: the decision %q was recorded for the %s of %v, not the %s: %w",
					req.DecisionID, prior.Direction, prior.PreparedRef, req.Direction, ErrDirectionStale)
			}
			ref = RecordRef{Seq: stored.seq, Op: string(op), Step: "restore_direction"}
			return nil
		}
		if info, ok := idx.ext.records[recordKey(string(op), "restore_direction")]; ok {
			ref = RecordRef{Seq: info.Seq, Op: string(op), Step: "restore_direction"}
			return nil
		}
		if _, pending := idx.ext.holders[holderKey{Op: site.preparedOp, Kind: "restore_prepared"}]; !pending {
			return fmt.Errorf("fileversion: the preparation %q is not pending: %w", site.preparedOp, ErrDirectionUnknown)
		}
		// The site is the one the decision named: the digest of the
		// observations on record is compared under the lock when the
		// decision carries it.
		if current := idx.observationDigest(site.preparedOp); req.ExpectedObservation != "" && current != req.ExpectedObservation {
			return fmt.Errorf("fileversion: the site of %q digests %q, the decision was made on %q: %w",
				site.preparedOp, current, req.ExpectedObservation, ErrDirectionStale)
		}
		if prior := idx.directionOf(site.preparedOp); prior != "" {
			previous := RecordRef{Op: prior, Step: "restore_direction"}
			if info, ok := idx.ext.records[recordKey(prior, "restore_direction")]; ok {
				previous.Seq = info.Seq
			}
			task.PreviousDirectionRef = &previous
		}
		if _, err := w.appendSwitchRecord(op, task, &RestoreDirectionOut{AtUTCns: timeNow().UnixNano()}, nil); err != nil {
			return err
		}
		info, ok := idx.ext.records[recordKey(string(op), "restore_direction")]
		if !ok {
			return fmt.Errorf("fileversion: the direction %q is not in the log: %w", op, ErrNotFound)
		}
		ref = RecordRef{Seq: info.Seq, Op: string(op), Step: "restore_direction"}
		return nil
	})
	if err != nil {
		return RecordRef{}, err
	}
	return ref, nil
}

// ObserveRestoreRequest asks for the observation of the site of a
// preparation.
type ObserveRestoreRequest struct {
	// PreparedRef names the restore_prepared record.
	PreparedRef RecordRef

	// Seat is the seat of the copy.
	Seat *Seat

	// Limits bound the bytes a salvage publishes; a third state over the
	// bound stays where it is and is reported as unsupported.
	Limits CaptureLimits
}

// RestoreObservation is what one row of the site was observed as.
type RestoreObservation struct {
	// Row is the row of the sealed plan, one-based.
	Row uint64

	// Path is the path of the row.
	Path string

	// Side is old, new, both, third or unsupported.
	Side string

	// Identity is the physical identity of the entry, empty when absent.
	Identity string

	// Reason names why a third or unsupported row is what it is.
	Reason string

	// Salvaged names the object the readable third bytes were published
	// under, empty when nothing was published.
	Salvaged string
}

// ObserveRestore classifies every row of the sealed plan of a preparation
// against the live site and records one restore_observed per row.
//
// The observation establishes the current state of a path and never its
// author. A third state that is readable and within the limits is
// published under the operation's name before its reference is recorded;
// an unsupported type, an unreadable path or a third state over the
// limit is reported with its reason and left exactly as it is. The site
// is not written: recording a salvage authorizes no overwrite.
func (w *Workspace) ObserveRestore(ctx context.Context, req ObserveRestoreRequest) ([]RestoreObservation, error) {
	site, err := w.readRestoreSite(ctx, req.PreparedRef)
	if err != nil {
		return nil, err
	}
	if req.Seat == nil || req.Seat.CopyID() != site.prepared.SourceC.CopyID {
		return nil, fmt.Errorf("fileversion: the observation has no seat on the copy %q: %w", site.prepared.SourceC.CopyID, ErrInvalid)
	}
	if err := w.checkSeatRoot(req.Seat); err != nil {
		return nil, err
	}
	staged := map[Hash]stagedObject{}
	defer w.store.discardStaged(staged)
	observations := make([]RestoreObservation, 0, len(site.records.rows))
	for i, row := range site.records.rows {
		observations = append(observations, w.observeRestoreRow(ctx, site, uint64(i+1), row, req.Limits, staged))
	}
	err = w.recordRestoreObservations(ctx, site, observations, staged)
	if err != nil {
		return nil, err
	}
	return observations, nil
}

// observeRestoreRow reads one row of the site and classifies it. A
// readable third state within the limits is staged for publication.
func (w *Workspace) observeRestoreRow(ctx context.Context, site *restoreSite, row uint64, plan PlanRow,
	limits CaptureLimits, staged map[Hash]stagedObject) RestoreObservation {
	observation := RestoreObservation{Row: row, Path: plan.Path}
	if plan.DesiredF == nil {
		observation.Side, observation.Reason = ObserveSideUnsupported, ErrUnsupportedPathType.Error()
		return observation
	}
	state, data, identity, err := w.siteState(ctx, plan.Path)
	if err != nil {
		observation.Side, observation.Reason = ObserveSideUnsupported, err.Error()
		return observation
	}
	observation.Identity = identity
	old, new := sameFileState(state, plan.ExpectedF), sameFileState(state, *plan.DesiredF)
	switch {
	case old && new:
		observation.Side = ObserveSideBoth
	case old:
		observation.Side = ObserveSideOld
	case new:
		observation.Side = ObserveSideNew
	case state.Type != fileTypeRegular && state.Type != fileTypeAbsent:
		observation.Side, observation.Reason = ObserveSideUnsupported, ErrUnsupportedPathType.Error()
	default:
		observation.Side = ObserveSideThird
		if limits.MaxFileBytes > 0 && int64(state.Size) > limits.MaxFileBytes {
			observation.Reason = ErrOutputLimit.Error()
			break
		}
		hash, err := w.stageProgramObject(staged, blobKind, data)
		if err != nil {
			observation.Reason = err.Error()
			break
		}
		observation.Salvaged = hash.String()
	}
	return observation
}

// siteState reads the live state of one path of the site: the type, the
// content hash of its bytes, the size, the mode, the physical identity and
// the bytes themselves. A link, a special file and a directory are
// reported with their type and no bytes; an unreadable path is an error.
func (w *Workspace) siteState(ctx context.Context, path string) (FileState, []byte, string, error) {
	root, err := openWriteDir(w.path)
	if err != nil {
		return FileState{}, nil, "", err
	}
	defer root.Close()
	info, err := root.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return FileState{Type: fileTypeAbsent}, nil, "", nil
	case err != nil:
		return FileState{}, nil, "", fmt.Errorf("fileversion: the path %q may not be stat'ed: %w", path, err)
	}
	identity, _ := identityOf(info)
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		return FileState{Type: "symlink", Mode: uint32(info.Mode().Perm())}, nil, identity, nil
	case info.IsDir():
		return FileState{Type: fileTypeDirectory, Mode: uint32(info.Mode().Perm())}, nil, identity, nil
	case !info.Mode().IsRegular():
		return FileState{Type: "special", Mode: uint32(info.Mode().Perm())}, nil, identity, nil
	}
	data, err := readWholeFile(root, path)
	if err != nil {
		return FileState{}, nil, identity, fmt.Errorf("fileversion: the path %q may not be read: %w", path, err)
	}
	blob := contentIDOf(data)
	return FileState{Type: fileTypeRegular, Blob: &blob, Size: uint64(len(data)), Mode: uint32(info.Mode().Perm())}, data, identity, nil
}

// recordRestoreObservations writes one restore_observed per row under a
// new attempt of the preparation, publishing the salvaged bytes with the
// records that name them.
func (w *Workspace) recordRestoreObservations(ctx context.Context, site *restoreSite, observations []RestoreObservation,
	staged map[Hash]stagedObject) error {
	attempt := uint64(1)
	err := w.withProject(ctx, func(idx *index) error {
		for key, info := range idx.ext.records {
			if info.Kind != "restore_observed" {
				continue
			}
			op := recordOp(key)
			var ask RestoreObservedAsk
			if idx.receiptInto(op, "restore_observed", &ask, nil) == nil && ask.OwnerRef.Op == site.preparedOp && ask.Attempt >= attempt {
				attempt = ask.Attempt + 1
			}
		}
		// The salvaged bytes are published with the first record of the
		// attempt and rooted by the record that names each of them.
		first := true
		for _, observation := range observations {
			var published map[Hash]stagedObject
			if first {
				published = staged
			}
			first = false
			ask := &RestoreObservedAsk{
				Project: w.project, OwnerRef: site.preparedRef, Attempt: attempt, Row: observation.Row,
				Registration: w.registration, Copy: site.prepared.SourceC, Identity: observation.Identity,
				Side: observation.Side, Error: restoreErrorOf(observation.Reason),
			}
			if state := site.records.rows[observation.Row-1]; state.DesiredF != nil {
				if observed := w.observedStateOf(ctx, site, observation); observed != nil {
					ask.ObservedF = observed
				}
				if receipt := idx.latestReceiptOf(site.preparedOp, state.Path); receipt != nil {
					ordinal := receipt.Ordinal
					ask.Ordinal = &ordinal
				}
			}
			op := OperationID(fmt.Sprintf("%s:observe:%d:%d", site.preparedOp, attempt, observation.Row))
			if _, err := w.appendSwitchRecord(op, ask, &RestoreObservedOut{AtUTCns: timeNow().UnixNano()}, published); err != nil {
				return err
			}
		}
		return w.closeStaleIntents(idx, site, observations)
	})
	if err != nil {
		w.store.discardStaged(staged)
		return err
	}
	return nil
}

// closeStaleIntents closes the writes of the preparation that have an
// intent and no receipt: an outstanding unproved write is closed by the
// observation. A site that still holds the state the intent expected
// proves the write never installed, so the receipt is notWritten; a site
// that holds the candidate, or a third state, proves nothing about the
// write, so the receipt is indeterminate and the install is never turned
// into a verified one by an observation.
func (w *Workspace) closeStaleIntents(idx *index, site *restoreSite, observations []RestoreObservation) error {
	sides := make(map[string]string, len(observations))
	for _, observation := range observations {
		sides[observation.Path] = observation.Side
	}
	for _, stored := range idx.receipts {
		if stored.kind != writePurposeIntent {
			continue
		}
		var intent WriteIntentAsk
		if decodeCanonicalShape(stored.ask, &intent) != nil || string(intent.OwnerOp) != site.preparedOp {
			continue
		}
		if receipt, _ := receiptOf(idx, OperationID(site.preparedOp), intent.Ordinal); receipt != nil {
			continue
		}
		status := writeStatusIndeterminate
		var installed *FileState
		if sides[intent.Path] == ObserveSideOld && sameFileState(intent.ExpectedOld, site.records.rows[rowOf(site, intent.Path)].ExpectedF) ||
			sides[intent.Path] == ObserveSideNew && sameFileState(intent.ExpectedOld, *site.records.rows[rowOf(site, intent.Path)].DesiredF) {
			status = writeStatusNotWritten
		}
		if status == writeStatusIndeterminate {
			if state, _, _, err := w.siteState(context.Background(), intent.Path); err == nil {
				installed = &state
			}
		}
		ask := &ActualWriteAsk{
			Project: w.project, OwnerOp: intent.OwnerOp, Copy: intent.Copy, Ordinal: intent.Ordinal,
			Path: intent.Path, Action: intent.Action, OldF: intent.ExpectedOld, NewF: installed,
			CheckOld: writeCheckUnknown, MutationResult: writeMutationRefused,
			ReadbackResult: writeReadbackSkipped, DirSyncResult: writeDirSyncSkipped, Status: status,
			Error: restoreErrorOf("closed by the observation of the recovery"),
		}
		if err := w.appendWriteRecord(writePurposeReceipt, intent.OwnerOp, intent.Ordinal, ask,
			&ActualWriteOut{AtUTCns: timeNow().UnixNano()}, stagedCandidate{}); err != nil {
			return err
		}
	}
	return nil
}

// rowOf returns the index of the row of a path in the sealed plan.
func rowOf(site *restoreSite, path string) int {
	for i, row := range site.records.rows {
		if row.Path == path {
			return i
		}
	}
	return 0
}

// observedStateOf renders the observed state of a row for its record.
func (w *Workspace) observedStateOf(ctx context.Context, site *restoreSite, observation RestoreObservation) *FileState {
	state, _, _, err := w.siteState(ctx, observation.Path)
	if err != nil {
		return nil
	}
	switch {
	case observation.Salvaged != "":
		// The salvage publishes the bytes with this record: the digest is a
		// published object once the record lands.
		blob := observation.Salvaged
		state.Blob = &blob
	case state.Blob != nil:
		// A state the site holds without a salvage names its object only
		// when the object is published: an unpublished digest is never a
		// root, or the sweep and the reopen would chase a missing object.
		if _, published := w.publishedBlob(ctx, mustBlobBytes(ctx, w, *state.Blob)); !published {
			state.Blob = nil
		}
	}
	return &state
}

// mustBlobBytes returns the bytes of a published content object, or nil
// when the object is not published.
func mustBlobBytes(ctx context.Context, w *Workspace, name string) []byte {
	if hash, err := parseHash(name); err == nil {
		if data, err := w.captureBlob(hash.String()); err == nil {
			return data
		}
	}
	return nil
}

// restoreErrorOf renders a reason as the error detail of a record.
func restoreErrorOf(reason string) *ErrDetail {
	if reason == "" {
		return nil
	}
	return &ErrDetail{Code: reason}
}

// latestReceiptOf returns the newest write receipt of a path under an
// operation, nil when none is recorded.
func (idx *index) latestReceiptOf(op, path string) *ActualWriteAsk {
	var newest *ActualWriteAsk
	for _, stored := range idx.receipts {
		if stored.kind != writePurposeReceipt {
			continue
		}
		var ask ActualWriteAsk
		if decodeCanonicalShape(stored.ask, &ask) != nil || string(ask.OwnerOp) != op || ask.Path != path {
			continue
		}
		if newest == nil || ask.Ordinal > newest.Ordinal {
			clone := ask
			newest = &clone
		}
	}
	return newest
}

// RetainedReleaseRequest releases one hold the user decided about.
type RetainedReleaseRequest struct {
	// Operation is the host-issued operation ID of the release.
	Operation OperationID

	// HoldRef names the record whose hold is released.
	HoldRef RecordRef

	// UserDecisionID is the immutable identifier of the user's decision.
	UserDecisionID string
}

// ReleaseRetained releases the hold of a detached source save or of a
// salvaged third state.
//
// The release is refused while the hold is still required: the
// preparation the hold observes must have settled, and no other live
// holder may share the references the hold declares. Only the named hold
// is removed; every other root stays what it is, and the ordinary
// deletion and the sweep keep checking them. The record is durable
// recovery evidence, never a reader lease. A retry of the same decision
// returns the recorded reference.
func (w *Workspace) ReleaseRetained(ctx context.Context, req RetainedReleaseRequest) (RecordRef, error) {
	if !req.Operation.Valid() {
		return RecordRef{}, fmt.Errorf("fileversion: the release names no operation: %w", ErrInvalid)
	}
	if req.UserDecisionID == "" {
		return RecordRef{}, fmt.Errorf("fileversion: the release names no decision: %w", ErrInvalid)
	}
	ask := &RetainedReleaseAsk{Project: w.project, HoldRef: req.HoldRef, UserDecisionID: req.UserDecisionID}
	askBytes, err := encodeCanonical(ask)
	if err != nil {
		return RecordRef{}, err
	}
	var ref RecordRef
	err = w.withProject(ctx, func(idx *index) error {
		// The retry of a recorded decision answers with its reference.
		if prior, err := idx.lookupReceipt(string(req.Operation), "retained_release", "retained_release", askBytes); err != nil {
			return err
		} else if prior.seq != 0 {
			ref = RecordRef{Seq: prior.seq, Op: string(req.Operation), Step: "retained_release"}
			return nil
		}
		info, err := idx.resolveRef(req.HoldRef)
		if err != nil {
			return err
		}
		holder, ok := idx.ext.holders[holderKey{Op: info.Op, Kind: info.Kind}]
		if !ok {
			return fmt.Errorf("fileversion: the hold %q holds nothing to release: %w", info.Op, ErrNotFound)
		}
		if err := idx.checkHoldDetached(holder); err != nil {
			return err
		}
		if _, err := w.appendSwitchRecord(req.Operation, ask, &RetainedReleaseOut{AtUTCns: timeNow().UnixNano()}, nil); err != nil {
			return err
		}
		release := foldedRef(idx, string(req.Operation), "retained_release")
		ref = release
		return nil
	})
	if err != nil {
		return RecordRef{}, err
	}
	return ref, nil
}

// checkHoldDetached refuses the release of a hold its own lane still
// needs: a third state observed under a preparation that is still
// pending, or a hold whose references another unresolved holder shares.
// A terminal holder (a commit, a cancellation, a frame) keeps the
// references of a finished operation and protects them on its own: it
// never keeps a hold required.
func (idx *index) checkHoldDetached(holder *pendingHolder) error {
	if stored, ok := idx.receipts[receiptKey{holder.Op, "restore_observed"}]; ok {
		var ask RestoreObservedAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err == nil {
			if _, pending := idx.ext.holders[holderKey{Op: ask.OwnerRef.Op, Kind: "restore_prepared"}]; pending {
				return fmt.Errorf("fileversion: the hold %q is required by the pending preparation %q: %w",
					holder.Op, ask.OwnerRef.Op, ErrRetainedRequired)
			}
		}
	}
	self := holderKey{Op: holder.Op, Kind: holder.Kind}
	unresolved := func(key holderKey) bool {
		other, live := idx.ext.holders[key]
		// A hold of an observation is retained state like this one: it
		// waits for its own release and keeps nobody required.
		return live && !terminalKindIsTerminal(other.Kind) && other.Kind != "restore_observed"
	}
	for node, pins := range idx.ext.pins {
		if !pins[self] {
			continue
		}
		for other := range pins {
			if other != self && unresolved(other) {
				return fmt.Errorf("fileversion: the hold %q shares node %v with the unresolved holder %q: %w",
					holder.Op, node, other.Op, ErrRetainedRequired)
			}
		}
	}
	for hash, roots := range idx.ext.roots {
		if !roots[self] {
			continue
		}
		for other := range roots {
			if other != self && unresolved(other) {
				return fmt.Errorf("fileversion: the hold %q shares object %s with the unresolved holder %q: %w",
					holder.Op, hash, other.Op, ErrRetainedRequired)
			}
		}
	}
	return nil
}

// restoreSite is the preparation of a restore with the records its
// recovery reads.
type restoreSite struct {
	preparedRef RecordRef
	preparedOp  string
	prepared    RestorePreparedAsk
	reserved    RestorePreparedOut
	records     *switchCommitRecords
	saved       BoundarySavedOut
	plan        SwitchPlan
	observation string
}

// readRestoreSite reads the records of a preparation under the project
// lock: the preparation, the saved source, the request and the sealed
// rows, and the plan the recovery rebuilds from them.
func (w *Workspace) readRestoreSite(ctx context.Context, preparedRef RecordRef) (*restoreSite, error) {
	site := &restoreSite{}
	err := w.withProject(ctx, func(idx *index) error {
		records, err := idx.readSwitchCommitRecords(preparedRef)
		if err != nil {
			return err
		}
		site.records = records
		site.prepared, site.reserved = records.prepared, records.reserved
		site.preparedOp = records.preparedOp
		info, err := idx.resolveRef(preparedRef)
		if err != nil {
			return err
		}
		site.preparedRef = RecordRef{Seq: info.Seq, Op: info.Op, Step: info.Step}
		savedInfo, err := idx.resolveRef(records.prepared.SourceRef)
		if err != nil {
			return err
		}
		var savedAsk BoundarySavedAsk
		if err := idx.receiptInto(savedInfo.Op, savedInfo.Step, &savedAsk, &site.saved); err != nil {
			return err
		}
		requestInfo := idx.ext.records[recordKey(records.requestOp, "switch_request")]
		site.observation = idx.observationDigest(records.preparedOp)
		seal, err := SealPlanRows(string(switchPlanOp(OperationID(records.requestOp))), records.rows)
		if err != nil {
			return err
		}
		edits := make([]string, 0, len(records.rows))
		for _, row := range records.rows {
			edits = append(edits, row.Path)
		}
		slices.Sort(edits)
		site.plan = SwitchPlan{
			Operation: OperationID(records.requestOp), RequestID: records.requestOp,
			RequestRef: RecordRef{Seq: requestInfo.Seq, Op: records.requestOp, Step: "switch_request"},
			Copy:       records.request.Base.Copy, Thread: records.request.Base.Thread, Owner: records.request.Base.Owner,
			Obligation: records.saved.Obligation, Source: site.saved.Node, SourceTree: records.saved.Image.Tree,
			SourceV: VersionRef{LineID: site.saved.Line, NodeID: site.saved.Node}, Head: records.saved.ExpectedHead,
			Route: records.saved.Route, Reused: site.saved.Node == records.saved.ExpectedHead,
			Window: records.saved.Window, Attempts: records.saved.ScanWindows, Target: records.request.Selection.TargetV,
			Selection: records.request.Selection, ScopeHash: records.request.Base.ScopeHash,
			Generation: records.request.Base.Copy.Generation, SaveOp: records.saved.SaveOp,
			Rows: records.rows, Seal: seal, HandEdits: edits,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return site, nil
}

// endCheck renders the endpoint check of the preparation for a direction.
func (site *restoreSite) endCheck(direction string) EndCheck {
	return EndCheck{
		Direction: direction, ScopeHash: site.plan.ScopeHash, Seal: site.plan.Seal,
		ObservationTree: site.observation, ControlSetDigest: planPartDigest(site.records.rows),
		Window: site.plan.Window, RootRegistrationID: site.prepared.SourceC.RegistrationID,
	}
}

// observationDigest digests the latest observation on record under the
// preparation per row: the row, the side and the identity.
func (idx *index) observationDigest(preparedOp string) string {
	type seen struct {
		seq uint64
		ask RestoreObservedAsk
	}
	latest := map[uint64]seen{}
	for key, info := range idx.ext.records {
		if info.Kind != "restore_observed" {
			continue
		}
		op := recordOp(key)
		var ask RestoreObservedAsk
		if idx.receiptInto(op, "restore_observed", &ask, nil) != nil || ask.OwnerRef.Op != preparedOp {
			continue
		}
		if prior, ok := latest[ask.Row]; !ok || info.Seq >= prior.seq {
			latest[ask.Row] = seen{info.Seq, ask}
		}
	}
	digest := sha256.New()
	for _, row := range slices.Sorted(maps.Keys(latest)) {
		fmt.Fprintf(digest, "%d\x00%s\x00%s\x00", row, latest[row].ask.Side, latest[row].ask.Identity)
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// recoveryConsent is the consent of the recovery principal that restates
// the source, the target and the plan of the preparation.
func (site *restoreSite) recoveryConsent(decisionID string) Consent {
	digest, _ := switchSelectionDigest(site.plan.Selection)
	return Consent{
		Principal: switchPrincipalRecovery, DecisionID: decisionID, ActorT: site.plan.Thread,
		SourceR: Registration{RegistrationID: site.prepared.SourceC.RegistrationID},
		SourceC: site.prepared.SourceC, SourceV: site.plan.SourceV, SourceTree: site.plan.SourceTree,
		TargetV: site.plan.Target, SelectionDigest: digest, ScopeHash: site.plan.ScopeHash, SealDigest: site.plan.Seal.Digest,
	}
}

// RestoreRecoveryRequest asks the lane to continue a preparation under its
// recorded direction.
type RestoreRecoveryRequest struct {
	// PreparedRef names the restore_prepared record.
	PreparedRef RecordRef

	// Seat is the seat of the copy the rows are written under.
	Seat *Seat

	// Limits bound the writes.
	Limits CaptureLimits

	// Rules and Never are the scope the preparation was planned under; a
	// commit under the direction recomputes the digest of the scope from
	// them and refuses a scope that is not the recorded one.
	Rules Scope
	Never []string
}

// RestoreRecoveryResult is what one continuation under a direction did.
type RestoreRecoveryResult struct {
	// Observations are the rows as the lane saw them before it wrote.
	Observations []RestoreObservation

	// Writes are the receipts of the rows the direction authorized, in
	// row order.
	Writes []WriteReceipt

	// Site is new, old or mixed after the writes.
	Site string

	// Terminal names what ended the preparation: committed when every row
	// is new and the switch committed, cancelled when every row is old
	// and the switch was cancelled, empty while the preparation stays.
	Terminal string

	// Commit is the result of the commit, nil unless Terminal is
	// committed.
	Commit *SwitchCommitResult
}

// RecoverRestore continues a preparation under its recorded direction.
//
// The site is observed first: every row is classified against the sealed
// plan and recorded. Forward writes only the rows that still equal the
// old state; reverse writes only the rows that still equal the new state,
// expecting the new bytes the earlier write synced as the pre-image and
// installing the old bytes of the plan. A row that already holds its
// destination side receives its observation and no receipt. Every write
// takes an ordinal after the last one the preparation used, so a reversal
// never reuses the ordinal of the write it undoes. When every row holds
// the new state the switch commits through its preparation; when every
// row holds the old state the switch is cancelled under the direction's
// decision. A third state stops the writes before it.
func (w *Workspace) RecoverRestore(ctx context.Context, req RestoreRecoveryRequest) (RestoreRecoveryResult, error) {
	var result RestoreRecoveryResult
	site, err := w.readRestoreSite(ctx, req.PreparedRef)
	if err != nil {
		return result, err
	}
	if req.Seat == nil || req.Seat.CopyID() != site.prepared.SourceC.CopyID {
		return result, fmt.Errorf("fileversion: the recovery has no seat on the copy %q: %w", site.prepared.SourceC.CopyID, ErrInvalid)
	}
	if err := w.checkSeatRoot(req.Seat); err != nil {
		return result, err
	}
	scope, err := NewScanScope(w.path, req.Rules, w.neverPaths(req.Never))
	if err != nil {
		return result, err
	}
	site.plan.Scope = scope
	direction, err := w.directionOf(ctx, site.preparedOp)
	if err != nil {
		return result, err
	}
	if direction == "" {
		return result, fmt.Errorf("fileversion: the preparation %q has no recorded direction: %w", site.preparedOp, ErrRecoveryDecisionRequired)
	}
	if spent, err := w.directionSpentNow(ctx, site.preparedOp, direction); err != nil {
		return result, err
	} else if spent {
		return result, fmt.Errorf("fileversion: the direction %s of %q met an obstruction: %w", direction, site.preparedOp, ErrDirectionSpent)
	}
	observations, err := w.ObserveRestore(ctx, ObserveRestoreRequest{PreparedRef: req.PreparedRef, Seat: req.Seat, Limits: req.Limits})
	if err != nil {
		return result, err
	}
	result.Observations = observations
	for _, observation := range observations {
		if observation.Side == ObserveSideThird || observation.Side == ObserveSideUnsupported {
			result.Site = ObserveSideThird
			return result, fmt.Errorf("fileversion: the path %q of %q holds a third state: %w", observation.Path, site.preparedOp, ErrSiteMixed)
		}
	}
	writes, err := w.writeUnderDirection(ctx, site, direction, observations, req)
	if err != nil {
		return result, err
	}
	result.Writes = writes
	observations, err = w.ObserveRestore(ctx, ObserveRestoreRequest{PreparedRef: req.PreparedRef, Seat: req.Seat, Limits: req.Limits})
	if err != nil {
		return result, err
	}
	result.Site = siteSide(observations)
	switch {
	case result.Site == ObserveSideNew:
		// The commit proves every changing row from the log: the receipts
		// of the earlier materialization and the ones the direction wrote.
		proved, err := w.provedRestoreWrites(ctx, site)
		if err != nil {
			return result, err
		}
		committed, err := req.Seat.CommitSwitch(ctx, site.commitRequest(req.Seat, proved))
		if err != nil {
			return result, err
		}
		result.Terminal, result.Commit = "committed", &committed
	case result.Site == ObserveSideOld && directionRecord(ctx, w, direction).Direction == RestoreDirectionReverse:
		if err := w.cancelUnderDirection(ctx, site, direction); err != nil {
			return result, err
		}
		result.Terminal = "cancelled"
	default:
		result.Site = "mixed"
	}
	return result, nil
}

// directionSpentNow reports that an observation recorded after the
// direction found a third state or an unsupported path under it.
func (w *Workspace) directionSpentNow(ctx context.Context, preparedOp, direction string) (bool, error) {
	var spent bool
	err := w.withProject(ctx, func(idx *index) error {
		spent = idx.directionSpent(preparedOp, direction)
		return nil
	})
	return spent, err
}

// checkSeatRoot verifies that the root the seat was taken on is the root
// on the path now and the registered one: a replaced root is refused
// before anything reads or writes the site. A nil seat verifies the
// registered root alone.
func (w *Workspace) checkSeatRoot(seat *Seat) error {
	root, err := openWriteDir(w.path)
	if err != nil {
		return fmt.Errorf("fileversion: the workspace root %q is not open: %w", w.path, ErrRootChanged)
	}
	defer root.Close()
	info, err := root.Stat()
	if err != nil {
		return fmt.Errorf("fileversion: the workspace root %q is not readable: %w", w.path, ErrRootChanged)
	}
	id, ok := devInoOf(info)
	if !ok {
		return fmt.Errorf("fileversion: the workspace root %q has no identity: %w", w.path, ErrRootChanged)
	}
	live := RootIdentity{Dev: id.Dev, Ino: id.Ino}
	if seat != nil && seat.Identity() != (RootIdentity{}) && seat.Identity() != live {
		return fmt.Errorf("fileversion: the seat was taken on the root %v, the path holds %v: %w",
			seat.Identity().handle(), live.handle(), ErrRootChanged)
	}
	return nil
}

// directionOf names the newest direction record of a preparation.
func (w *Workspace) directionOf(ctx context.Context, preparedOp string) (string, error) {
	var direction string
	err := w.withProject(ctx, func(idx *index) error {
		direction = idx.directionOf(preparedOp)
		return nil
	})
	return direction, err
}

// directionRecord reads a direction record.
func directionRecord(ctx context.Context, w *Workspace, op string) RestoreDirectionAsk {
	var ask RestoreDirectionAsk
	_ = w.withProject(ctx, func(idx *index) error {
		return idx.receiptInto(op, "restore_direction", &ask, nil)
	})
	return ask
}

// siteSide classifies the site after the writes.
func siteSide(observations []RestoreObservation) string {
	old, new := 0, 0
	for _, observation := range observations {
		switch observation.Side {
		case ObserveSideOld:
			old++
		case ObserveSideNew:
			new++
		case ObserveSideBoth:
		case ObserveSideThird, ObserveSideUnsupported:
			return ObserveSideThird
		}
	}
	switch {
	case old == 0:
		return ObserveSideNew
	case new == 0:
		return ObserveSideOld
	}
	return "mixed"
}

// writeUnderDirection writes the rows the direction authorizes. Forward
// takes the rows still old with the plan's own row; reverse takes the rows
// still new with the row swapped: the synced new bytes are the expected
// pre-image and the old bytes of the plan are installed.
func (w *Workspace) writeUnderDirection(ctx context.Context, site *restoreSite, direction string,
	observations []RestoreObservation, req RestoreRecoveryRequest) ([]WriteReceipt, error) {
	ask := directionRecord(ctx, w, direction)
	var writes []WriteReceipt
	next := uint64(1)
	err := w.withProject(ctx, func(idx *index) error {
		for _, stored := range idx.receipts {
			var intent WriteIntentAsk
			if stored.kind == writePurposeIntent && decodeCanonicalShape(stored.ask, &intent) == nil &&
				string(intent.OwnerOp) == site.preparedOp && intent.Ordinal >= next {
				next = intent.Ordinal + 1
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	grant := Grant{
		GrantID: "direction:" + ask.DecisionID, RegistrationID: site.prepared.SourceC.RegistrationID,
		SourceC: site.prepared.SourceC, SourceV: site.plan.SourceV, PlanOrScopeDigest: site.plan.Seal.Digest,
	}
	for i, observation := range observations {
		row := site.records.rows[i]
		wanted := ObserveSideOld
		if ask.Direction == RestoreDirectionReverse {
			wanted = ObserveSideNew
		}
		if observation.Side != wanted {
			continue
		}
		writeRow, err := w.directionRow(site, row, ask.Direction)
		if err != nil {
			return writes, err
		}
		read, err := w.switchRead(ctx, SwitchApplyRequest{Seat: req.Seat, Plan: site.plan, Grant: grant}, writeRow)
		if err != nil {
			return writes, err
		}
		request := WriteRequest{
			Operation: site.prepareOp(), Ordinal: next, Row: writeRow.row, Read: read,
			Grant: grant, Limits: req.Limits, Data: writeRow.data, Mode: writeRow.mode,
		}
		var receipt WriteReceipt
		switch writeRow.action {
		case writeActionCreate:
			receipt, err = w.Create(ctx, req.Seat, request)
		case writeActionReplace:
			receipt, err = w.Replace(ctx, req.Seat, request)
		case writeActionDelete:
			receipt, err = w.Delete(ctx, req.Seat, request)
		default:
			err = fmt.Errorf("fileversion: the row %q takes no reversible action %q: %w", row.Path, writeRow.action, ErrInvalid)
		}
		if receipt.Operation != "" {
			writes = append(writes, receipt)
		}
		if err != nil {
			return writes, err
		}
		next++
	}
	return writes, nil
}

// prepareOp is the operation the write intents of the preparation run
// under.
func (site *restoreSite) prepareOp() OperationID { return OperationID(site.preparedOp) }

// directionRow builds the row a direction writes. Forward is the plan's
// own row. Reverse swaps the states: the new state the plan installed is
// what the write expects on the site, the old state is what it installs,
// the action is the inverse, and the bytes are the old bytes of the plan.
func (w *Workspace) directionRow(site *restoreSite, plan PlanRow, direction string) (switchRow, error) {
	if direction != RestoreDirectionReverse {
		row := switchRow{path: plan.Path, action: plan.AllowedActions[0], row: plan, mode: plan.DesiredF.Mode}
		if plan.DesiredF != nil && plan.DesiredF.Blob != nil {
			data, err := w.captureBlob(*plan.DesiredF.Blob)
			if err != nil {
				return switchRow{}, err
			}
			row.data = data
		}
		return row, nil
	}
	if plan.DesiredF == nil || plan.ExpectedF.Blob == nil && plan.ExpectedF.Type != fileTypeAbsent {
		return switchRow{}, fmt.Errorf("fileversion: the row %q has no old bytes to restore: %w", plan.Path, ErrInvalid)
	}
	action := inverseAction(plan.AllowedActions[0])
	if action == "" {
		return switchRow{}, fmt.Errorf("fileversion: the row %q takes no inverse of %q: %w", plan.Path, plan.AllowedActions[0], ErrInvalid)
	}
	inverse := PlanRow{
		Path: plan.Path, AllowedActions: []string{action}, ExpectedF: *plan.DesiredF, DesiredF: &plan.ExpectedF,
		MaxNewBytes: int64(plan.ExpectedF.Size), AllowedNewParents: plan.AllowedNewParents,
	}
	row := switchRow{path: plan.Path, action: action, row: inverse, mode: plan.ExpectedF.Mode}
	if plan.ExpectedF.Blob != nil {
		data, err := w.captureBlob(*plan.ExpectedF.Blob)
		if err != nil {
			return switchRow{}, err
		}
		row.data = data
	}
	return row, nil
}

// inverseAction names the action that undoes one.
func inverseAction(action string) string {
	switch action {
	case writeActionCreate:
		return writeActionDelete
	case writeActionDelete:
		return writeActionCreate
	case writeActionReplace:
		return writeActionReplace
	}
	return ""
}

// commitRequest is the commit of a switch whose rows all hold the new
// state: the plan and the consent of its preparation, and the receipts
// the log proves.
func (site *restoreSite) commitRequest(seat *Seat, writes []WriteReceipt) SwitchCommitRequest {
	return SwitchCommitRequest{
		Seat: seat,
		Plan: site.plan,
		Apply: SwitchApplyOutcome{
			Prepared: true, PreparedRef: site.preparedRef, Rows: site.plan.Rows, Writes: writes, Generation: site.plan.Generation,
		},
		Consent: site.prepared.Consent, Writes: writes,
	}
}

// provedRestoreWrites returns the receipts the log holds for the changing
// rows of the preparation: the newest verified write of every row.
func (w *Workspace) provedRestoreWrites(ctx context.Context, site *restoreSite) ([]WriteReceipt, error) {
	var proved []WriteReceipt
	err := w.withProject(ctx, func(idx *index) error {
		var err error
		proved, err = idx.provedSwitchWrites(site.records)
		return err
	})
	if err != nil {
		return nil, err
	}
	return proved, nil
}

// cancelUnderDirection cancels a switch whose rows all hold the old state
// under the decision of its direction.
func (w *Workspace) cancelUnderDirection(ctx context.Context, site *restoreSite, direction string) error {
	ask := directionRecord(ctx, w, direction)
	cancelOp := OperationID(site.plan.Operation + ":cancel")
	return w.withProject(ctx, func(idx *index) error {
		if _, done := idx.ext.records[recordKey(string(cancelOp), "operation_cancel")]; done {
			return nil
		}
		requestInfo := idx.ext.records[recordKey(string(site.plan.Operation), "switch_request")]
		stage := ""
		if state := idx.ext.switches[string(site.plan.Operation)]; state != nil {
			stage = state.Stage
		}
		reason := "the direction " + ask.DecisionID + " restored the old state"
		_, err := w.appendSwitchRecord(cancelOp, &OperationCancelAsk{
			Project: w.project, OwnerRef: RecordRef{Seq: requestInfo.Seq, Op: string(site.plan.Operation), Step: "switch_request"},
			DecisionID: ask.DecisionID, Owner: site.plan.Owner, ExpectedStage: stage, Reason: reason,
			DispositionRef: site.directionRef(direction),
		}, &OperationCancelOut{AtUTCns: timeNow().UnixNano()}, nil)
		return err
	})
}

// directionRef names the direction record of a preparation.
func (site *restoreSite) directionRef(op string) *RecordRef {
	return &RecordRef{Op: op, Step: "restore_direction"}
}

// recoverUnderDirection continues a preparation that has a direction on
// record: the rows still on the source side are written, the switch
// commits when every row is new and cancels when every row is old.
func (w *Workspace) recoverUnderDirection(ctx context.Context, step RecoveryStep, opts RecoveryOptions) (bool, error) {
	preparedOp := step.Op
	if step.Kind == "restore_direction" {
		owner, ok := func() (string, bool) {
			var owner string
			var found bool
			_ = w.withProject(ctx, func(idx *index) error {
				owner, found = idx.directionOwner(step.Op)
				return nil
			})
			return owner, found
		}()
		if !ok {
			return false, nil
		}
		preparedOp = owner
	}
	site, err := w.readRestoreSite(ctx, RecordRef{Op: preparedOp, Step: "restore_prepared"})
	if err != nil {
		return false, err
	}
	if site.prepared.ProgramRequirement != nil {
		return false, nil
	}
	seat, acquired, err := w.recoverySeat(ctx, opts, site.prepared.SourceC.CopyID)
	if err != nil {
		return false, err
	}
	if acquired {
		defer func() { _ = seat.Release(context.WithoutCancel(ctx)) }()
	}
	result, err := w.RecoverRestore(ctx, RestoreRecoveryRequest{
		PreparedRef: site.preparedRef, Seat: seat, Limits: opts.Limits, Rules: opts.Rules, Never: opts.Never,
	})
	if err != nil {
		return false, err
	}
	return result.Terminal != "", nil
}

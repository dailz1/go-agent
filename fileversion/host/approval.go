package host

// The approval layer of a managed run.
//
// The kernel's approval callback carries only information and arguments:
// no call number and no context. The layer turns that pair into a one-use
// grant that the serial Pre of the very next call consumes.
//
// The states of one run's approval are Empty, Pending and Consumed.
//
//	Empty -> Pending: the callback copies the raw arguments at once, finds
//	the frozen registration of the tool, waits for the published
//	round-start result, builds the preview from the captured edit list
//	and the current source and target checks, and records the grant.
//	Pending -> Consumed: only the serial Pre that follows may consume the
//	grant. The copied arguments are compared byte for byte, then the
//	request attempt, the registration, the source root and generation,
//	the target, the expiry and the recomputed plan. The call number and
//	the ordinal are attached then.
//
// Every mismatch, a cancellation, a new request, an abort or a change of
// the generation destroys the unused grant. There is no credential cached
// by name, no wildcard credential and no second consumer.
//
// The truth value of an approval is never a write authorization: the write
// service refuses a write that carries no grant of its own, so an approval
// that says true changes no file. A reply that switched lines gets no
// preview, no prompt and no grant: the switched reply no longer describes
// the workspace the call would read or write.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/tool"
)

// defaultApprovalTTL is the life of a grant when the owner names none.
const defaultApprovalTTL = 5 * time.Minute

// timeNow is the clock of the approval layer. A test replaces it to move
// the expiry of a grant.
var timeNow = time.Now

// awaitOpening is the wait for the published round-start result. A test
// replaces it to observe that the approval waits for the publication.
var awaitOpening = func(ctx context.Context, barrier *startBarrier) (StartResult, error) {
	return barrier.wait(ctx)
}

// Preview is what the owner sees before it confirms one call.
//
// The preview is built from the immutable edit list the round-start scan
// published and from the current source and target checks of the call.
// Every path it carries is escaped: the paths come from the workspace and
// are untrusted text.
type Preview struct {
	// Tool is the name of the tool the call runs.
	Tool string

	// Registration is the frozen registration the call runs under. It is
	// empty when the call names a tool the frozen set does not know.
	Registration string

	// Args is the copied raw arguments of the call, escaped.
	Args string

	// ArgBytes is the byte length of the copied arguments.
	ArgBytes int

	// Targets are the approved relative paths of the call, escaped.
	Targets []string

	// Manual are the paths the round-start scan found changed outside the
	// agent, escaped. They are shown before the confirmation.
	Manual []string

	// Unknown are the paths the scan could not attribute to the agent,
	// escaped.
	Unknown []string

	// Copy is the physical copy the call acts on.
	Copy string

	// Generation is the generation the call was approved against.
	Generation uint64

	// Source is the committed version the call was approved against.
	Source fileversion.VersionRef

	// Target is the version a switch, a rollback or a branch shows
	// afterwards. It is zero for an ordinary call.
	Target fileversion.VersionRef

	// Plan is the digest of the approved plan or of the frozen scope.
	Plan string

	// Expires is the time the grant of the call expires at.
	Expires time.Time
}

// String renders the preview. Every path it carries is escaped.
func (p Preview) String() string {
	var out strings.Builder
	out.WriteString("tool: " + p.Tool + "\n")
	out.WriteString("registration: " + p.Registration + "\n")
	out.WriteString("copy: " + EscapePath(p.Copy) + " generation: " + strconv.FormatUint(p.Generation, 10) + "\n")
	out.WriteString("source: line " + strconv.FormatUint(uint64(p.Source.LineID), 10) +
		" node " + strconv.FormatUint(uint64(p.Source.NodeID), 10) + "\n")
	if p.Target != (fileversion.VersionRef{}) {
		out.WriteString("target: line " + strconv.FormatUint(uint64(p.Target.LineID), 10) +
			" node " + strconv.FormatUint(uint64(p.Target.NodeID), 10) + "\n")
	}
	out.WriteString("plan: " + p.Plan + "\n")
	out.WriteString("expires: " + p.Expires.UTC().Format(time.RFC3339Nano) + "\n")
	out.WriteString("arguments (" + strconv.Itoa(p.ArgBytes) + " bytes): " + p.Args + "\n")
	out.WriteString("approved paths:\n")
	for _, path := range p.Targets {
		out.WriteString("  " + path + "\n")
	}
	out.WriteString("captured manual edits:\n")
	for _, path := range p.Manual {
		out.WriteString("  " + path + "\n")
	}
	out.WriteString("unattributed paths:\n")
	for _, path := range p.Unknown {
		out.WriteString("  " + path + "\n")
	}
	return out.String()
}

// WritebackPlan is the concrete net write-back plan of one unknown write
// set.
//
// The plan names every path the staged run changed. It is the second
// approval object of an unknown write set: the first one is the permission
// to execute inside the bounded stage.
type WritebackPlan struct {
	// Paths are the relative paths the plan writes, sorted.
	Paths []string

	// Digest is the canonical digest of the plan.
	Digest string

	// Copy is the physical copy the plan acts on.
	Copy string

	// Generation is the generation the plan was computed at.
	Generation uint64

	// Scope is the frozen scope the staged execution ran under. The
	// write-back may never reach beyond it.
	Scope string
}

// String renders the plan. Every path it carries is escaped.
func (p WritebackPlan) String() string {
	var out strings.Builder
	out.WriteString("write-back plan: " + p.Digest + "\n")
	out.WriteString("copy: " + EscapePath(p.Copy) + " generation: " + strconv.FormatUint(p.Generation, 10) + "\n")
	out.WriteString("scope: " + p.Scope + "\n")
	out.WriteString("paths:\n")
	for _, path := range p.Paths {
		out.WriteString("  " + EscapePath(path) + "\n")
	}
	return out.String()
}

// ScopeGrant is the permission to execute inside the bounded stage.
//
// It is the first approval object of an unknown write set. It authorizes
// the execution inside the stage and nothing else: the live write-back
// needs a grant of its own.
type ScopeGrant struct {
	// GrantID names the grant.
	GrantID string

	// Scope is the frozen scope the stage execution runs under.
	Scope string

	// Copy is the physical copy the stage serves.
	Copy string

	// Generation is the generation the scope was frozen at.
	Generation uint64

	// Expires is the time the grant expires at.
	Expires time.Time
}

// WritebackGrant is the host's credential for one exact net write-back
// plan.
//
// The credential is the host's own: the kernel's approval callback is not
// asked a second time. It covers the paths of the plan one by one, so a
// script-wide approval never stands in for the per-path cover.
type WritebackGrant struct {
	// GrantID names the credential.
	GrantID string

	// Plan is the digest of the approved plan.
	Plan string

	// Paths are the paths the approval covers, sorted.
	Paths []string

	// Copy is the physical copy the write-back acts on.
	Copy string

	// Generation is the generation the plan was computed at.
	Generation uint64

	// Expires is the time the credential expires at.
	Expires time.Time
}

// approvalState is the state of the approval machine of one run.
type approvalState uint8

const (
	// approvalEmpty is the state of a run that holds no approval.
	approvalEmpty approvalState = iota

	// approvalPending is the state of a run that holds an approval that
	// waits for its Pre.
	approvalPending

	// approvalConsumed is the state of a run whose approval was consumed.
	approvalConsumed
)

// pendingApproval is the approval that waits for its Pre.
type pendingApproval struct {
	// grant is the one-use authorization of the call.
	grant fileversion.Grant

	// args is the copy of the raw arguments the approval was taken for.
	args json.RawMessage

	// targets are the approved relative paths of the call, sorted.
	targets []string

	// rows are the approved rows of a known-target call.
	rows []fileversion.PlanRow

	// reads are the read credentials the rows were built from.
	reads []fileversion.ReadCredential

	// scope is the frozen scope of an unknown write set.
	scope string

	// preview is the preview the owner saw.
	preview Preview

	// permit is the switch the approval approved: the plan, the consent
	// and the grant of a switch, a rollback or a branch intent. It is nil
	// for the approval of an ordinary call.
	permit *switchPermit
}

// approvalMachine is the approval state machine of one managed run.
//
// The machine holds one approval at a time. A new request destroys the
// unused grant of the earlier one, and only the serial Pre that follows
// the request may consume the grant.
type approvalMachine struct {
	// run is the run the machine belongs to.
	run *Run

	// mu guards the fields below.
	mu sync.Mutex

	// state is the state of the machine.
	state approvalState

	// pending is the approval that waits for its Pre.
	pending *pendingApproval

	// consumed is the grant that was consumed, with the call it was bound
	// to.
	consumed *fileversion.Grant

	// reads are the read credentials the machine issued, by path. A new
	// read of a path replaces the credential of that path: the earlier one
	// stands for bytes that are no longer there.
	reads map[string]fileversion.ReadCredential

	// scope is the frozen scope of the operation.
	scope fileversion.ScanScope

	// armed reports that the run holds the tool hook and the sticky
	// same-round guard the approval needs.
	armed bool

	// closed reports that the run is over. Every credential of the run
	// died with it.
	closed bool

	// ordinal counts the tool calls of the run.
	ordinal uint64

	// grants counts the grants the run issued.
	grants uint64

	// switchSerial counts the switch requests of the run: every request
	// plans under its own operation, refused or approved.
	switchSerial uint64

	// stage is the permission to execute inside the bounded stage of an
	// unknown write set.
	stage *ScopeGrant

	// writeback is the host's credential for one net write-back plan.
	writeback *WritebackGrant
}

// newApprovalMachine builds the approval machine of one run.
func newApprovalMachine(run *Run) *approvalMachine {
	return &approvalMachine{run: run, reads: make(map[string]fileversion.ReadCredential)}
}

// arm records that the run holds the hook and the guard the approval
// needs.
func (m *approvalMachine) arm() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.armed = true
}

// armedNow reports that the machine may answer an approval.
func (m *approvalMachine) armedNow() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.armed
}

// destroy forgets the approval of the run.
//
// A cancelled request, a new request, an abort or a change of the
// generation leaves no usable credential behind.
func (m *approvalMachine) destroy() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pending = nil
	m.state = approvalEmpty
}

// lapse forgets everything the run issued.
//
// The end of the run is the end of its credentials: the pending grant and
// every read credential of the run die with it. A credential of a run
// that is over stands for bytes nobody may act on any more.
func (m *approvalMachine) lapse() {
	m.destroy()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads = make(map[string]fileversion.ReadCredential)
	m.closed = true
}

// switchedNow reports that the reply in flight switched lines.
//
// The flag lives in the request machine of the round: the machine knows
// whether the reply in flight switched lines, and the approval layer
// reads it.
func (m *approvalMachine) switchedNow() bool {
	return m.run.rounds.switchedNow()
}

// markSwitched records that the reply in flight switched lines.
//
// The flag is sticky for the logical round: the switched reply no longer
// describes the workspace the call would read or write. The request
// machine of the round owns the flag, and the approval layer drops the
// credentials the earlier attempt issued.
func (m *approvalMachine) markSwitched(round int) {
	m.run.rounds.markSwitched(round)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pending = nil
	m.state = approvalEmpty
	m.reads = make(map[string]fileversion.ReadCredential)
	m.stage = nil
	m.writeback = nil
}

// noteRequest forgets the credentials the earlier attempt issued.
//
// A direct retry and a direct fallback ask for the context again, and
// the attempt they carry replaces the attempt the earlier request bound.
// The grant of the earlier attempt does not survive it: it stands for a
// decision nobody made about this request.
func (m *approvalMachine) noteRequest() {
	m.destroy()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads = make(map[string]fileversion.ReadCredential)
	m.stage = nil
	m.writeback = nil
}

// attempt returns the request attempt the machine is bound to.
//
// The binding is the one the last direct request published: the grant of
// an approval is granted against it, and a direct retry or a fallback
// replaces it before the reply.
func (m *approvalMachine) attempt() fileversion.RequestAttempt {
	return m.binding()
}

// binding returns the request attempt of the round.
//
// The binding is the one the last direct request published, and the
// serial dispatcher uses it: the Pre of a call checks the grant of the
// call against it.
func (m *approvalMachine) binding() fileversion.RequestAttempt {
	return fileversion.RequestAttempt{
		HostRunNo: m.run.hostRunNo(),
		Thread:    m.run.session.threadRef(),
		Round:     uint64(m.run.rounds.roundNow()),
		Attempt:   uint64(m.run.rounds.attemptNow()),
	}
}

// nextOrdinal returns the ordinal of the next tool call of the run.
func (m *approvalMachine) nextOrdinal() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ordinal++
	return m.ordinal
}

// nextSwitchSerial numbers the next switch request of the run.
//
// The number names the operation of the request. It grows with every
// request, so a retry after a refusal plans under a fresh operation: the
// refused request was withdrawn under its own identifier, and a retry
// that reused it would meet the cancelled request and never reach the
// owner again.
func (m *approvalMachine) nextSwitchSerial() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.switchSerial++
	return m.switchSerial
}

// nextGrantID names the next grant of the run.
func (m *approvalMachine) nextGrantID() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.grants++
	return "grant-" + m.run.session.holderID + "-" + strconv.FormatUint(m.grants, 10)
}

// observeScope records the frozen scope of the operation.
//
// The scope is the one the round-start scan ran under. An unknown write
// set is approved against it, and its write-back may never reach beyond
// it.
func (m *approvalMachine) observeScope(scope fileversion.ScanScope) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.scope = scope
}

// scopeHash returns the hash of the frozen scope of the operation.
func (m *approvalMachine) scopeHash() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.scope.Hash
}

// frozenScope returns the frozen scope of the operation.
func (m *approvalMachine) frozenScope() fileversion.ScanScope {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.scope
}

// issueRead records the credential of one trusted read.
//
// The credential stands for the bytes or the witnessed absence of the
// path at the current generation. A new read of the path replaces it: the
// earlier credential stands for bytes that are no longer there.
func (m *approvalMachine) issueRead(credential fileversion.ReadCredential) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads[credential.Path] = credential
}

// checkRead validates a read credential against the live state.
//
// A credential of another path, of another copy or of another generation,
// and a credential that a newer read replaced, is stale. A switched reply
// and the end of the run stale every credential as well.
func (m *approvalMachine) checkRead(credential fileversion.ReadCredential, generation uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return fmt.Errorf("fileversion/host: the run is over: %w", ErrStaleRead)
	}
	if m.run.rounds.switchedNow() {
		return fmt.Errorf("fileversion/host: the reply switched lines: %w", ErrReplan)
	}
	current, ok := m.reads[credential.Path]
	if !ok || current.ReadID != credential.ReadID {
		return fmt.Errorf("fileversion/host: the read of %q was superseded: %w", credential.Path, ErrStaleRead)
	}
	if credential.Copy.Generation != generation {
		return fmt.Errorf("fileversion/host: the read of %q is at generation %d, the copy is at %d: %w",
			credential.Path, credential.Copy.Generation, generation, ErrStaleRead)
	}
	return nil
}

// approval is the approval closure of the run.
//
// The kernel callback carries only information and arguments. The closure
// copies the arguments at once, finds the frozen registration, waits for
// the published round-start result, builds the preview from the captured
// edit list and the current source and target checks, records the grant
// and asks the owner.
//
// The truth value it returns is the decision of the owner and nothing
// more: a write still needs a grant of its own, and the write service
// refuses a write that carries none.
func (r *Run) approval(info tool.ToolInfo, args json.RawMessage) bool {
	if info.Name == SwitchToolName {
		// The switch tool plans the operation and mints its own grant:
		// its closure lives in tools_switch.go.
		return r.approvalSwitch(info, args)
	}
	copied := bytes.Clone(args)
	if r.approvals.switchedNow() {
		r.approvals.destroy()
		return false
	}
	result, err := awaitOpening(context.Background(), r.barrier)
	if err != nil {
		return false
	}
	if err := r.checkStartContext(context.Background(), result); err != nil {
		return false
	}
	preview, err := r.approvals.prepare(info, copied, result)
	if err != nil {
		return false
	}
	if sink := r.session.preview; sink != nil {
		sink(preview)
	}
	if r.session.approval == nil {
		r.approvals.destroy()
		return false
	}
	if !r.session.approval(info, copied) {
		r.approvals.destroy()
		return false
	}
	return true
}

// prepare builds the preview and the grant of one approval request.
//
// The grant replaces the approval of the earlier request: a new request
// destroys the unused grant of the earlier one.
func (m *approvalMachine) prepare(info tool.ToolInfo, args json.RawMessage, result StartResult) (Preview, error) {
	m.destroy()
	if !m.armedNow() {
		return Preview{}, fmt.Errorf("fileversion/host: the run holds no approval guard: %w", ErrNotWired)
	}
	run := m.run
	registration, known := run.session.registrationOf(info.Name)
	if known {
		if err := CheckApprovalDeclaration(registration); err != nil {
			return Preview{}, err
		}
	}
	ctx := context.Background()
	state, err := run.session.copyState(ctx)
	if err != nil {
		return Preview{}, err
	}
	// The source version is the one the round-start scan published: the
	// committed head the call acts on.
	source := fileversion.VersionRef{LineID: result.Line, NodeID: result.Node}
	targets, err := run.approvedTargets(registration, known, args)
	if err != nil {
		return Preview{}, err
	}
	rows, reads, plan, err := run.approvedPlan(registration, known, targets)
	if err != nil {
		return Preview{}, err
	}
	preview := Preview{
		Tool:       info.Name,
		Args:       escapeArgs(args),
		ArgBytes:   len(args),
		Targets:    escapePaths(targets),
		Manual:     escapePaths(result.Manual),
		Unknown:    escapePaths(result.Unknown),
		Copy:       state.CopyID,
		Generation: state.Generation,
		Source:     source,
		Plan:       plan,
		Expires:    timeNow().Add(run.approvalTTL()),
	}
	grant := fileversion.Grant{
		GrantID:           m.nextGrantID(),
		Request:           m.attempt(),
		ArgsByteLength:    uint64(len(args)),
		ArgsSHA256:        digestOf(args),
		SourceC:           state,
		SourceV:           source,
		TargetNode:        &source.NodeID,
		PlanOrScopeDigest: plan,
		ExpiryUTCns:       preview.Expires.UnixNano(),
	}
	if known {
		grant.RegistrationID = registration.ID
		preview.Registration = registration.ID
	}
	pending := &pendingApproval{
		grant:   grant,
		args:    bytes.Clone(args),
		targets: targets,
		rows:    rows,
		reads:   reads,
		scope:   m.scopeHash(),
		preview: preview,
	}
	if known && registration.Policy.Access == UnknownWrites {
		m.setStage(&ScopeGrant{
			GrantID:    grant.GrantID,
			Scope:      plan,
			Copy:       state.CopyID,
			Generation: state.Generation,
			Expires:    preview.Expires,
		})
	}
	m.install(pending)
	return preview, nil
}

// approves reports whether the approval was taken for the registration.
//
// An ordinary grant names the tool registration in its own right. The
// grant of a switch names the root registration of the copy, because the
// application of the switch compares it with the plan, so the tool the
// switch call runs under is the one its permit froze.
func (p *pendingApproval) approves(registration string) bool {
	if p.permit != nil {
		return p.permit.toolRegistration == registration
	}
	return p.grant.RegistrationID == registration
}

// install records the approval that waits for its Pre.
func (m *approvalMachine) install(pending *pendingApproval) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pending = pending
	m.state = approvalPending
}

// setStage records the permission to execute inside the bounded stage.
func (m *approvalMachine) setStage(grant *ScopeGrant) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stage = grant
}

// stageGrant returns the permission to execute inside the bounded stage.
func (m *approvalMachine) stageGrant() *ScopeGrant {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stage
}

// pendingApproval returns the approval that waits for its Pre.
func (m *approvalMachine) pendingApproval() (*pendingApproval, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state != approvalPending || m.pending == nil {
		return nil, false
	}
	return m.pending, true
}

// consume records that the grant was consumed by one call.
func (m *approvalMachine) consume(grant fileversion.Grant) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pending = nil
	m.consumed = &grant
	m.state = approvalConsumed
}

// approvedTargets returns the approved relative paths of one call.
//
// The paths come from the extractor of the frozen policy. A call of
// another access level approves no path.
func (r *Run) approvedTargets(registration Registration, known bool, args json.RawMessage) ([]string, error) {
	if !known || registration.Policy.Access != KnownTargets {
		return nil, nil
	}
	targets, err := registration.Policy.Targets(args)
	if err != nil {
		return nil, fmt.Errorf("fileversion/host: the registration %q names no usable target: %w", registration.ID, err)
	}
	slices.Sort(targets)
	return targets, nil
}

// approvedPlan builds the approved rows of one call and the digest that
// seals them.
//
// A known-target call approves the rows of its paths: the state it
// expects to find there and the actions that state admits. An unknown
// write set approves the frozen scope of the operation instead.
func (r *Run) approvedPlan(registration Registration, known bool, targets []string) ([]fileversion.PlanRow, []fileversion.ReadCredential, string, error) {
	if !known {
		return nil, nil, "", nil
	}
	switch registration.Policy.Access {
	case KnownTargets:
		if len(targets) == 0 {
			return nil, nil, "", fmt.Errorf("fileversion/host: the registration %q approves no path: %w",
				registration.ID, ErrInvalidPolicy)
		}
		rows, reads, err := r.planRows(registration, targets)
		if err != nil {
			return nil, nil, "", err
		}
		seal, err := fileversion.SealPlanRows("plan-"+registration.ID, rows)
		if err != nil {
			return nil, nil, "", err
		}
		return rows, reads, seal.Digest, nil
	case UnknownWrites:
		scope := r.approvals.scopeHash()
		if scope == "" {
			return nil, nil, "", fmt.Errorf("fileversion/host: the registration %q has no frozen scope: %w",
				registration.ID, ErrNotWired)
		}
		return nil, nil, scope, nil
	default:
		return nil, nil, "", nil
	}
}

// planRows builds the approved rows of the paths of a known-target call.
//
// Every row is built from a trusted read of its path: the state the
// approval expects to find there is the state the read witnessed.
func (r *Run) planRows(registration Registration, targets []string) ([]fileversion.PlanRow, []fileversion.ReadCredential, error) {
	rows := make([]fileversion.PlanRow, 0, len(targets))
	reads := make([]fileversion.ReadCredential, 0, len(targets))
	for _, path := range targets {
		read, err := r.ReadPath(context.Background(), path)
		if err != nil {
			return nil, nil, err
		}
		reads = append(reads, read.Credential)
		rows = append(rows, fileversion.PlanRow{
			Path:           path,
			AllowedActions: allowedActions(read.Credential.State),
			ExpectedF:      read.Credential.State,
			MaxNewBytes:    registration.Policy.MaxOutputBytes,
			ReadID:         read.Credential.ReadID,
		})
	}
	return rows, reads, nil
}

// allowedActions returns the write actions the witnessed state admits.
//
// A path that is there may be replaced and removed; a path that is not
// there may be created, and its missing ancestors may be created with it.
func allowedActions(state fileversion.FileState) []string {
	if state.Type == "absent" {
		return []string{"create", "ensureParent"}
	}
	return []string{"replace", "delete"}
}

// ConsumedGrant is the grant of one call with the call it is bound to.
//
// The call number and the ordinal are attached when the grant is
// consumed: the approval knew neither of them.
type ConsumedGrant struct {
	// Grant is the one-use authorization of the call.
	Grant fileversion.Grant

	// Call is the tool call the grant is bound to.
	Call fileversion.ToolCall

	// Rows are the approved rows of a known-target call: the paths the
	// call may touch and the state it expects to find there.
	Rows []fileversion.PlanRow

	// Reads are the read credentials the rows were built from.
	Reads []fileversion.ReadCredential

	// Targets are the approved relative paths of the call.
	Targets []string

	// Scope is the frozen scope of the operation.
	Scope fileversion.ScanScope

	// Switch is the permit of a switch call: the plan the owner approved
	// with the grant and the consent bound to this call. It is nil for
	// every other call.
	Switch *switchPermit
}

// ConsumeGrant consumes the pending grant of the run for one Pre.
//
// Only the serial Pre that follows the approval may consume the grant.
// The copied arguments are compared byte for byte, then the request
// attempt, the registration, the source root and generation, the target,
// the expiry and the recomputed plan. The call number and the ordinal are
// attached then. Every mismatch destroys the unused grant.
func (r *Run) ConsumeGrant(ctx context.Context, call agent.ToolHookCall, op *Operation) (ConsumedGrant, error) {
	if r.approvals.switchedNow() {
		r.approvals.destroy()
		return ConsumedGrant{}, fmt.Errorf("fileversion/host: the reply switched lines: %w", ErrReplan)
	}
	pending, ok := r.approvals.pendingApproval()
	if !ok {
		return ConsumedGrant{}, fmt.Errorf("fileversion/host: the call %q holds no grant: %w", call.CallID, ErrGrantMissing)
	}
	if !bytes.Equal(call.Args, pending.args) {
		r.approvals.destroy()
		return ConsumedGrant{}, fmt.Errorf("fileversion/host: the call %q holds other arguments than the approval: %w",
			call.CallID, ErrGrantMismatch)
	}
	if op == nil || !pending.approves(op.Registration.ID) {
		r.approvals.destroy()
		return ConsumedGrant{}, fmt.Errorf("fileversion/host: the call %q runs under another registration: %w",
			call.CallID, ErrGrantMismatch)
	}
	if r.approvals.binding() != pending.grant.Request {
		r.approvals.destroy()
		return ConsumedGrant{}, fmt.Errorf("fileversion/host: the call %q belongs to another attempt: %w",
			call.CallID, ErrGrantMismatch)
	}
	state, err := r.session.copyState(ctx)
	if err != nil {
		r.approvals.destroy()
		return ConsumedGrant{}, err
	}
	if state != pending.grant.SourceC {
		r.approvals.destroy()
		return ConsumedGrant{}, fmt.Errorf("fileversion/host: the copy %q is at generation %d, the grant names %d: %w",
			state.CopyID, state.Generation, pending.grant.SourceC.Generation, fileversion.ErrGenerationChanged)
	}
	targets, err := r.approvedTargets(op.Registration, true, call.Args)
	if err != nil {
		r.approvals.destroy()
		return ConsumedGrant{}, err
	}
	if !slices.Equal(targets, pending.targets) {
		r.approvals.destroy()
		return ConsumedGrant{}, fmt.Errorf("fileversion/host: the call %q names other paths than the approval: %w",
			call.CallID, ErrGrantMismatch)
	}
	if timeNow().UnixNano() > pending.grant.ExpiryUTCns {
		r.approvals.destroy()
		return ConsumedGrant{}, fmt.Errorf("fileversion/host: the grant of the call %q expired: %w",
			call.CallID, ErrGrantExpired)
	}
	plan, err := r.recomputedPlan(op.Registration, pending)
	if err != nil {
		r.approvals.destroy()
		return ConsumedGrant{}, err
	}
	if plan != pending.grant.PlanOrScopeDigest {
		r.approvals.destroy()
		return ConsumedGrant{}, fmt.Errorf("fileversion/host: the call %q holds another plan than the approval: %w",
			call.CallID, ErrGrantMismatch)
	}
	grant := pending.grant
	consumed := ConsumedGrant{
		Grant:   grant,
		Rows:    slices.Clone(pending.rows),
		Reads:   slices.Clone(pending.reads),
		Targets: slices.Clone(pending.targets),
		Scope:   r.approvals.frozenScope(),
		Call: fileversion.ToolCall{
			Request:         grant.Request,
			DispatchOrdinal: r.approvals.nextOrdinal(),
			CallID:          call.CallID,
			RegistrationID:  grant.RegistrationID,
			ToolName:        call.Name,
			ArgsByteLength:  grant.ArgsByteLength,
			ArgsSHA256:      grant.ArgsSHA256,
		},
	}
	if pending.permit != nil {
		// The Pre binds the permit to the real call: the consent's call
		// and model grant name the request of the dispatch, and the tool
		// reads the permit from the operation it runs under.
		pending.permit.bind(consumed, int(call.Round))
		consumed.Switch = pending.permit
		if op != nil {
			op.Switch = pending.permit
		}
	}
	r.approvals.consume(grant)
	return consumed, nil
}

// recomputedPlan recomputes the plan of the pending approval.
//
// The rows are built again from fresh trusted reads. A path that changed
// since the approval yields another digest, and the grant of the approval
// no longer matches the call.
func (r *Run) recomputedPlan(registration Registration, pending *pendingApproval) (string, error) {
	switch registration.Policy.Access {
	case KnownTargets:
		rows, _, err := r.planRows(registration, pending.targets)
		if err != nil {
			return "", err
		}
		seal, err := fileversion.SealPlanRows("plan-"+registration.ID, rows)
		if err != nil {
			return "", err
		}
		return seal.Digest, nil
	case UnknownWrites:
		return r.approvals.scopeHash(), nil
	default:
		return pending.grant.PlanOrScopeDigest, nil
	}
}

// ReadPath performs the trusted read of one path.
//
// The read is the only source of a read credential: it stands for the
// bytes or the witnessed absence of the path at the current generation. A
// switched reply reads nothing.
func (r *Run) ReadPath(ctx context.Context, path string) (fileversion.UpdateRead, error) {
	if r.approvals.switchedNow() {
		return fileversion.UpdateRead{}, fmt.Errorf("fileversion/host: the reply switched lines: %w", ErrReplan)
	}
	state, err := r.session.copyState(ctx)
	if err != nil {
		return fileversion.UpdateRead{}, err
	}
	seat := r.seatOf()
	if seat == nil {
		return fileversion.UpdateRead{}, fmt.Errorf("fileversion/host: the run holds no seat: %w", ErrNotWired)
	}
	var read fileversion.UpdateRead
	err = r.session.withProject(func() error {
		var err error
		read, err = r.session.workspace.ReadForUpdate(ctx, seat, fileversion.UpdateRequest{
			Path: path,
			Copy: state,
		})
		return err
	})
	if err != nil {
		return fileversion.UpdateRead{}, err
	}
	r.approvals.issueRead(read.Credential)
	return read, nil
}

// CheckRead validates a read credential against the live state.
//
// A credential that a newer read replaced, one of another generation and
// one of a switched reply are stale. A new approval never refreshes an
// obsolete read: it performs its own read and holds its own credential.
func (r *Run) CheckRead(ctx context.Context, credential fileversion.ReadCredential) error {
	state, err := r.session.copyState(ctx)
	if err != nil {
		return err
	}
	return r.approvals.checkRead(credential, state.Generation)
}

// ApproveWriteback obtains the host's credential for one exact net
// write-back plan.
//
// The credential is the host's own: the kernel's approval callback is not
// asked a second time. The approval covers the paths of the plan one by
// one, and the plan may never reach beyond the scope the staged execution
// ran under.
func (r *Run) ApproveWriteback(ctx context.Context, plan WritebackPlan) (*WritebackGrant, error) {
	stage := r.approvals.stageGrant()
	if stage == nil {
		return nil, fmt.Errorf("fileversion/host: no staged execution holds a scope: %w", ErrWritebackRefused)
	}
	if plan.Scope != stage.Scope {
		return nil, fmt.Errorf("fileversion/host: the write-back names the scope %q, the stage holds %q: %w",
			plan.Scope, stage.Scope, ErrWritebackRefused)
	}
	state, err := r.session.copyState(ctx)
	if err != nil {
		return nil, err
	}
	if state.Generation != stage.Generation {
		return nil, fmt.Errorf("fileversion/host: the copy is at generation %d, the stage ran at %d: %w",
			state.Generation, stage.Generation, fileversion.ErrGenerationChanged)
	}
	digest := digestOfPaths(plan.Paths)
	if digest != plan.Digest {
		return nil, fmt.Errorf("fileversion/host: the write-back plan does not name its own paths: %w", ErrWritebackRefused)
	}
	if len(plan.Paths) == 0 {
		return nil, fmt.Errorf("fileversion/host: the write-back plan names no path: %w", ErrWritebackRefused)
	}
	if r.session.writeback == nil {
		return nil, fmt.Errorf("fileversion/host: the session holds no write-back channel: %w", ErrWritebackRefused)
	}
	if !r.session.writeback(plan) {
		return nil, fmt.Errorf("fileversion/host: the write-back of %d paths was refused: %w",
			len(plan.Paths), ErrWritebackRefused)
	}
	grant := &WritebackGrant{
		GrantID:    r.approvals.nextGrantID(),
		Plan:       plan.Digest,
		Paths:      slices.Clone(plan.Paths),
		Copy:       state.CopyID,
		Generation: state.Generation,
		Expires:    timeNow().Add(r.approvalTTL()),
	}
	r.approvals.setWriteback(grant)
	return grant, nil
}

// CheckWriteback validates one path against the write-back credential.
//
// A path the approval does not cover is refused: a script-wide approval
// never stands in for the per-path cover.
func (r *Run) CheckWriteback(path string) error {
	grant := r.approvals.writebackGrant()
	if grant == nil {
		return fmt.Errorf("fileversion/host: the write-back holds no credential: %w", ErrWritebackRefused)
	}
	if timeNow().UnixNano() > grant.Expires.UnixNano() {
		return fmt.Errorf("fileversion/host: the write-back credential expired: %w", ErrGrantExpired)
	}
	if !slices.Contains(grant.Paths, path) {
		return fmt.Errorf("fileversion/host: the write-back does not cover %q: %w", path, ErrWritebackRefused)
	}
	return nil
}

// setWriteback records the credential of one net write-back plan.
func (m *approvalMachine) setWriteback(grant *WritebackGrant) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.writeback = grant
}

// writebackGrant returns the credential of the last approved write-back.
func (m *approvalMachine) writebackGrant() *WritebackGrant {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.writeback
}

// ApproveSwitch asks the owner about one model switch.
//
// A switch is a live writer of its own: it needs an approval like every
// other writer. The preview the owner sees carries the captured edit list
// of the round start.
//
// A reply that already switched lines asks for nothing: the switched
// reply no longer describes the workspace the switch would move.
func (r *Run) ApproveSwitch(reason string) bool {
	if r.approvals.switchedNow() {
		return false
	}
	result, err := awaitOpening(context.Background(), r.barrier)
	if err != nil {
		return false
	}
	preview := Preview{
		Tool:       "switch",
		Args:       EscapePath(reason),
		ArgBytes:   len(reason),
		Manual:     escapePaths(result.Manual),
		Unknown:    escapePaths(result.Unknown),
		Generation: result.Generation,
		Source:     fileversion.VersionRef{LineID: result.Line, NodeID: result.Node},
		Expires:    timeNow().Add(r.approvalTTL()),
	}
	if sink := r.session.preview; sink != nil {
		sink(preview)
	}
	if r.session.approval == nil {
		return false
	}
	return r.session.approval(tool.ToolInfo{Name: "switch", Description: reason}, json.RawMessage(`{}`))
}

// SwitchCommitter performs one model switch and reports the generation
// the committed switch left behind.
//
// The switch itself is a transaction of the switch lane of the version
// layer, and the tool of the model surface supplies the committer. The
// host owns the guard around it.
type SwitchCommitter func(ctx context.Context) (uint64, error)

// SwitchLine asks the owner about the switch of the reply in flight and
// arms the guard of the round.
//
// The model asks for a switch through the switch tool of the model
// surface. The tool asks the owner here, performs the switch through the
// version layer with the committer and reports the committed switch.
//
// The two facts stay apart: the owner's consent is asked first and it
// never arms the guard, and the guard is armed by the committed switch
// alone. A switch the owner refused never reaches the version layer, and
// a switch the version layer refused never arms the guard.
//
// A reply that already switched lines is refused: the switched reply no
// longer describes the workspace the switch would move.
func (r *Run) SwitchLine(ctx context.Context, round int, reason string, commit SwitchCommitter) (uint64, error) {
	if r.approvals.switchedNow() {
		return 0, fmt.Errorf("fileversion/host: the reply switched lines: %w", ErrReplan)
	}
	if !r.ApproveSwitch(reason) {
		return 0, fmt.Errorf("fileversion/host: the owner refused the switch: %w", ErrGrantMissing)
	}
	generation, err := commit(ctx)
	if err != nil {
		return 0, err
	}
	r.MarkSwitched(round)
	return generation, nil
}

// Switched reports that the reply in flight switched lines.
//
// The flag is sticky for the logical round, and the tools that touch the
// workspace are refused once it is set.
func (r *Run) Switched() bool {
	return r.approvals.switchedNow()
}

// MarkSwitched records that the reply in flight switched lines.
//
// The switch of the reply is a fact of the version layer: the switch
// committed, and the round may not touch the workspace any more. The
// flag is visible to the next callback before it can dispatch, and the
// comparison against the committed generation enforces the guard even
// when the local bookkeeping failed.
func (r *Run) MarkSwitched(round int) {
	r.approvals.markSwitched(round)
}

// noteRound records the direct request of the kernel.
//
// The request replaces the attempt binding of the round, and the
// credentials the earlier attempt issued do not survive it.
func (r *Run) noteRound(request agent.RoundContextRequest) {
	r.rounds.noteRequest(request.Round, request.Attempt)
	r.approvals.noteRequest()
}

// hostRunNo returns the host run number of the duty the run serves.
func (r *Run) hostRunNo() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.obligation.HostRunNo
}

// seatOf returns the seat the run holds.
func (r *Run) seatOf() *fileversion.Seat {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.seat
}

// approvalTTL returns the life of one grant.
func (r *Run) approvalTTL() time.Duration {
	ttl := r.session.approvalTTL
	if ttl <= 0 {
		return defaultApprovalTTL
	}
	return ttl
}

// registrationOf returns the frozen registration of a tool name.
func (s *Session) registrationOf(name string) (Registration, bool) {
	for _, registration := range s.registrations {
		if registration.Tool != nil && registration.Tool.Info().Name == name {
			return registration, true
		}
	}
	return Registration{}, false
}

// CheckApprovalDeclaration checks the declaration of a frozen
// registration against its frozen policy.
//
// Every live writer needs an approval: a registration whose policy grants
// a write must announce that it needs one, or the kernel never asks and
// the write runs unapproved. A registration that announces read-only and
// carries a write gate is refused as well: the authority it holds is not
// the one its category names.
//
// The check runs in the Pre of the managed run and in the preview of
// the approval: a registration that writes and does not announce that it
// needs one is refused before the call runs.
func CheckApprovalDeclaration(registration Registration) error {
	if registration.Tool == nil {
		return fmt.Errorf("fileversion/host: the registration %q has no tool: %w", registration.ID, ErrInvalidConfig)
	}
	info := registration.Tool.Info()
	switch registration.Policy.Access {
	case KnownTargets, UnknownWrites:
		if !info.RequiresApproval {
			return fmt.Errorf("fileversion/host: the registration %q writes and does not ask for an approval: %w",
				registration.ID, ErrInvalidPolicy)
		}
	}
	return nil
}

// digestOf returns the digest of the raw arguments of a call.
func digestOf(args []byte) string {
	sum := sha256.Sum256(args)
	return hex.EncodeToString(sum[:])
}

// digestOfPaths returns the digest of the paths of a plan.
func digestOfPaths(paths []string) string {
	sorted := slices.Clone(paths)
	slices.Sort(sorted)
	sum := sha256.New()
	for _, path := range sorted {
		sum.Write([]byte(path))
		sum.Write([]byte{0})
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// escapePaths escapes every path of a list.
func escapePaths(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		out = append(out, EscapePath(path))
	}
	return out
}

// escapeArgs escapes the raw arguments of a call for the preview.
//
// The arguments come from the model and are untrusted text. The preview
// shows a bounded prefix of them.
func escapeArgs(args json.RawMessage) string {
	const limit = 2048
	text := string(args)
	if len(text) > limit {
		text = text[:limit] + "..."
	}
	return EscapePath(text)
}

// EscapePath escapes one untrusted text for a preview.
//
// A newline in the text would break the lines of a preview, and a control
// byte would reach a terminal. The printable text is kept, and every
// other byte or rune is written as an escape.
func EscapePath(text string) string {
	const hexDigits = "0123456789abcdef"
	var out strings.Builder
	for i := 0; i < len(text); {
		c := text[i]
		switch {
		case c == '\\':
			out.WriteString(`\\`)
			i++
		case c == '"':
			out.WriteString(`\"`)
			i++
		case c == '\n':
			out.WriteString(`\n`)
			i++
		case c == '\r':
			out.WriteString(`\r`)
			i++
		case c == '\t':
			out.WriteString(`\t`)
			i++
		case c < 0x20 || c == 0x7f:
			out.WriteString(`\x`)
			out.WriteByte(hexDigits[c>>4])
			out.WriteByte(hexDigits[c&0x0f])
			i++
		case c < utf8.RuneSelf:
			out.WriteByte(c)
			i++
		default:
			r, size := utf8.DecodeRuneInString(text[i:])
			if r == utf8.RuneError && size == 1 {
				out.WriteString(`\x`)
				out.WriteByte(hexDigits[c>>4])
				out.WriteByte(hexDigits[c&0x0f])
				i++
				continue
			}
			// A rune that prints as nothing (a zero-width space, a bidi
			// mark) or as a mark on its neighbour (a combining, an enclosing
			// mark, a variation selector) would name two files with one look.
			if !strconv.IsPrint(r) || unicode.Is(unicode.M, r) {
				if r <= 0xFFFF {
					out.WriteString(fmt.Sprintf(`\u%04x`, r))
				} else {
					out.WriteString(fmt.Sprintf(`\U%08x`, r))
				}
				i += size
				continue
			}
			out.WriteString(text[i : i+size])
			i += size
		}
	}
	return out.String()
}

package host

// The model-facing switch tool.
//
// The switch tool is the second approval front end of the switch lane:
// the model asks for a switch, the owner decides, and the same lanes the
// interface operations run land it. The main agent alone registers it;
// a nested call is refused, because a nested execution inherits the
// operation of its parent and cannot take the seat of the running turn.
//
// The tool offers three modes. The switch mode restores the whole tree,
// one directory or one file at a version through the switch lanes. The
// rollback mode puts one file back from a donor through the rollback
// lane. The branch mode registers the intent of a directory branch and
// answers that it awaits its materialization; the second phase is an
// explicit operation of the owner once the run exited.
//
// The approval of the model runs in the approval closure of the run,
// before the kernel dispatches the call. The closure copies the
// arguments, waits for the round-start result, plans the operation under
// the seat and the duty of the running turn, builds the preview from the
// plan and the hand edits the round-start scan captured, and asks the
// owner. The plan is the exact plan the tool applies: the version layer
// answers the retry of the operation with the plan it committed. The
// grant the closure records waits for its Pre, and the serial Pre that
// follows binds it to the real call identifier and the dispatch ordinal
// before the tool runs. A model switch uses the seat of the running
// turn; the generic hook prepares no second capture and takes no second
// lock for it.
//
// A success of the model carries the fact line the notice of the owner
// carries: the version layer renders the same facts for both. An invalid
// request is a soft result the model reads and corrects; a failure of
// the version layer is a hard error.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/tool"
)

// SwitchToolName is the name of the switch tool.
const SwitchToolName = "switch_version"

// branchAwaiting is the answer of a registered branch intent.
const branchAwaiting = "已登记，等待物化"

// The modes of the switch tool.
const (
	switchModeSwitch   = "switch"
	switchModeRollback = "rollback"
	switchModeBranch   = "branch"
)

// NewSwitchTool returns the model-facing switch tool of a managed run.
//
// The tool needs an approval: the kernel asks the owner before it
// dispatches the call, and the approval closure of the run plans the
// operation and records the grant the Pre of the call consumes. The tool
// reads the consumed permit from the operation the wrapper injects; a
// call that reaches it without one changes nothing.
func NewSwitchTool(s *Session) tool.Tool {
	return &switchTool{session: s}
}

// switchRegistration returns the registration of the switch tool of the
// session, unless the caller froze a tool under its name.
//
// The policy of the switch tool reads as read-only to the generic
// capture lane: the tool changes the tree through the switch lanes of
// the version layer and never through the write gate of a capture, so
// the hook prepares no capture for it and asks no stopper. The policy
// still touches the workspace, so the guard of the round refuses the
// call once the reply switched lines.
func (s *Session) switchRegistration(caller []Registration) []Registration {
	if registrationNamed(caller, SwitchToolName) {
		return nil
	}
	limits := DefaultQueryLimits()
	return []Registration{{
		ID:   nextRegistrationID(),
		Tool: NewSwitchTool(s),
		Policy: Policy{
			Access:         ReadOnly,
			MaxOutputBytes: limits.MaxOutputBytes,
		},
	}}
}

// switchTool is the model-facing switch tool.
type switchTool struct {
	// session is the session the tool switches through.
	session *Session
}

// Info announces the tool.
func (t *switchTool) Info() tool.ToolInfo {
	return tool.ToolInfo{
		Name:             SwitchToolName,
		Description:      "switches the project to a historical version, rolls one file back from a donor version, or registers a directory branch intent; every mode needs the owner's approval of the exact plan",
		Parameters:       switchVersionSchema(),
		RequiresApproval: true,
	}
}

// Execute runs one switch of the model.
//
// The permit the Pre of the call consumed names the plan the owner
// approved and the grant the writes run under. The tool re-plans the
// operation under the same operation identifier, so the version layer
// answers with the committed plan, and refuses to go on when that plan
// is not the one the owner approved. An invalid request and a call
// without a permit are soft results; a failure of the version layer is
// a hard error.
func (t *switchTool) Execute(ctx context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	request, err := parseSwitchArgs(args)
	if err != nil {
		return tool.NewErrorResult("%s", switchRefusalMessage(err)), nil
	}
	op, err := OperationFromContext(ctx)
	if err != nil || op.Switch == nil {
		if run := t.session.currentRun(); run != nil {
			// The closure met a failure of the version layer while it
			// planned this call: the kernel never learns of it through
			// the boolean, so the tool fails hard here.
			if failure := run.takeSwitchFailure(); failure != nil {
				return nil, failure
			}
		}
		return tool.NewErrorResult("the switch_version call carries no approval: the owner refused the plan"), nil
	}
	permit := op.Switch
	result, err := t.run(ctx, permit, request)
	if err != nil {
		if softSwitchRefusal(err) {
			return tool.NewErrorResult("%s", switchRefusalMessage(err)), nil
		}
		return nil, err
	}
	return tool.NewTextResult(result), nil
}

// switchRefusalMessage names the refusal of a switch call. The message
// names the class of the refusal and never the text of the request: the
// text is the model's own, and a line break in it would break the lines
// of the result.
func switchRefusalMessage(err error) string {
	switch {
	case errors.Is(err, ErrGrantMismatch):
		return "the switch_version call does not match the approval: the plan, the arguments or the registration the owner approved changed, or the call carries no permit for them"
	case errors.Is(err, ErrSwitched):
		return "the switch_version call belongs to a reply that switched lines already: 已换线，请重新规划"
	case errors.Is(err, fileversion.ErrApprovalStale), errors.Is(err, fileversion.ErrApprovalRequired):
		return "the switch_version call carries an approval that names another source, target or plan than the one the version layer holds"
	case errors.Is(err, fileversion.ErrLineAdvanced):
		return "the switch_version call names a version the copy cannot reach on its route: the line moved, or the copy is bound to a fixed node and needs a new line"
	case errors.Is(err, fileversion.ErrGenerationChanged):
		return "the switch_version call names a generation the copy left behind"
	default:
		return queryRefusalMessage(SwitchToolName, err)
	}
}

// switchArgs is the parsed request of one switch call.
type switchArgs struct {
	Mode        string
	Node        fileversion.NodeID
	Line        fileversion.LineID
	Action      string
	Path        string
	Route       string
	NewLineName string
	Leaf        string
}

// parseSwitchArgs reads the arguments of one switch call.
func parseSwitchArgs(args json.RawMessage) (switchArgs, error) {
	var raw struct {
		Mode        string `json:"mode"`
		Node        string `json:"node"`
		Line        uint64 `json:"line"`
		Action      string `json:"action"`
		Path        string `json:"path"`
		Route       string `json:"route"`
		NewLineName string `json:"new_line_name"`
		Leaf        string `json:"leaf"`
	}
	if err := json.Unmarshal(args, &raw); err != nil {
		return switchArgs{}, fmt.Errorf("fileversion/host: the arguments of the %s call are no JSON object: %w",
			SwitchToolName, fileversion.ErrInvalid)
	}
	mode := raw.Mode
	if mode == "" {
		mode = switchModeSwitch
	}
	switch mode {
	case switchModeSwitch, switchModeRollback, switchModeBranch:
	default:
		return switchArgs{}, fmt.Errorf("fileversion/host: the %s call names the unknown mode %q: %w", SwitchToolName, mode, fileversion.ErrInvalid)
	}
	node, err := parseQueryNode(raw.Node)
	if err != nil {
		return switchArgs{}, err
	}
	var request switchArgs
	switch mode {
	case switchModeSwitch:
		selection, err := switchSelectionOf(raw.Action, raw.Route, fileversion.VersionRef{LineID: fileversion.LineID(raw.Line), NodeID: node}, raw.Path, raw.NewLineName)
		if err != nil {
			return switchArgs{}, err
		}
		request = switchArgs{Mode: mode, Node: node, Line: fileversion.LineID(raw.Line), Action: selection.Action, Path: selection.Path, Route: selection.Route, NewLineName: selection.NewLineName}
	case switchModeRollback:
		if strings.TrimSpace(raw.Path) == "" {
			return switchArgs{}, fmt.Errorf("fileversion/host: the %s call names no path to roll back: %w", SwitchToolName, fileversion.ErrInvalid)
		}
		request = switchArgs{Mode: mode, Node: node, Line: fileversion.LineID(raw.Line), Path: raw.Path}
	case switchModeBranch:
		request = switchArgs{Mode: mode, Node: node, Line: fileversion.LineID(raw.Line), NewLineName: raw.NewLineName, Leaf: raw.Leaf}
	}
	return request, nil
}

// run performs the switch of the model under the permit of the call.
func (t *switchTool) run(ctx context.Context, permit *switchPermit, request switchArgs) (string, error) {
	target, err := t.resolveTarget(ctx, permit.lane, request)
	if err != nil {
		return "", err
	}
	operation := permit.operation
	confirm := func(plan fileversion.SwitchPlan) (switchApproval, error) {
		if err := permit.matches(plan); err != nil {
			return switchApproval{}, err
		}
		return permit.approval, nil
	}
	switch request.Mode {
	case switchModeSwitch:
		result, err := permit.lane.run(ctx, operation, fileversion.Selection{
			Action:      request.Action,
			TargetV:     target,
			Route:       request.Route,
			Path:        request.Path,
			NewLineName: request.NewLineName,
		}, "model", confirm)
		if err != nil {
			return "", err
		}
		permit.run.MarkSwitched(permit.round)
		return result.Text + "\n" + ErrReplan.Error(), nil
	case switchModeRollback:
		result, err := permit.lane.rollback(ctx, fileversion.RollbackRequest{
			Operation: operation,
			Donor:     target,
			Path:      request.Path,
			FrontEnd:  "model",
		}, confirm)
		if err != nil {
			return "", err
		}
		permit.run.MarkSwitched(permit.round)
		return result.Text + "\n" + ErrReplan.Error(), nil
	case switchModeBranch:
		intent, err := permit.lane.planBranch(ctx, fileversion.BranchRequest{
			Operation:   operation,
			TargetV:     target,
			NewLineName: request.NewLineName,
			Leaf:        request.Leaf,
			NewThread:   t.session.branchThread(operation),
		}, "model", permit.branchConsent)
		if err != nil {
			return "", err
		}
		permit.run.rememberBranchIntent(operation)
		return fmt.Sprintf("%s\nintent %s\ndestination %s\n", branchAwaiting,
			EscapePath(intent.IntentID), EscapePath(intent.Plan.Destination.CanonicalPath)), nil
	}
	return "", fmt.Errorf("fileversion/host: the %s call names the unknown mode %q: %w", SwitchToolName, request.Mode, fileversion.ErrInvalid)
}

// resolveTarget resolves the version the call names into a position on
// a line. A call that names no line means the line the copy shows.
func (t *switchTool) resolveTarget(ctx context.Context, lane *switchLane, request switchArgs) (fileversion.VersionRef, error) {
	line := request.Line
	if line == 0 {
		line = lane.base.LineID
	}
	if request.Node == 0 && request.Mode != switchModeSwitch {
		return fileversion.VersionRef{}, fmt.Errorf("fileversion/host: the %s call names no version: %w", SwitchToolName, fileversion.ErrInvalid)
	}
	return fileversion.VersionRef{LineID: line, NodeID: request.Node}, nil
}

// branchThread names the thread key the host reserves for the new copy of
// a model branch: a fresh thread in the namespace of the session, named
// after the operation.
func (s *Session) branchThread(op fileversion.OperationID) fileversion.ThreadRef {
	return fileversion.ThreadRef{StoreNamespace: s.store.Namespace, ThreadID: "branch-" + string(op)}
}

// switchPermitSeam is the seam between the approval of the owner and the
// installation of the permit: a test observes the permit the closure
// built and may change what it carries before the Pre consumes it.
var switchPermitSeam func(permit *switchPermit)

// approvalSwitch is the run-private approval closure of the switch tool.
//
// The closure copies the arguments, waits for the round-start result and
// plans the operation under the seat and the duty of the running turn.
// The plan is the exact plan the tool applies. The preview carries the
// hand edits the round-start scan captured, the saved source, the
// target, the path and the seal of the rows; the owner decides on that.
// An approved plan records the grant that waits for the Pre of the call
// and the consent that names the plan. An invalid request asks nobody
// and records nothing: the tool reports it as a soft result.
func (r *Run) approvalSwitch(info tool.ToolInfo, args json.RawMessage) bool {
	copied := bytes.Clone(args)
	r.setSwitchFailure(nil)
	if r.approvals.switchedNow() {
		r.approvals.destroy()
		return false
	}
	request, err := parseSwitchArgs(copied)
	if err != nil {
		if !softSwitchRefusal(err) {
			return false
		}
		// The request is invalid: the tool runs without a permit and
		// reports why. The owner is not asked about a plan nobody made.
		r.approvals.destroy()
		return true
	}
	result, err := awaitOpening(context.Background(), r.barrier)
	if err != nil {
		return false
	}
	if err := r.checkStartContext(context.Background(), result); err != nil {
		return false
	}
	lane, err := r.session.runSwitchLane(r)
	if err != nil {
		return r.failSwitch(lane, "", err)
	}
	target := fileversion.VersionRef{LineID: request.Line, NodeID: request.Node}
	if request.Line == 0 {
		target.LineID = lane.base.LineID
	}
	operation := fileversion.OperationID(string(lane.duty.Obligation) + ":" + request.Mode + ":" +
		strconv.FormatUint(r.approvals.nextSwitchSerial(), 10))
	// The plan is made before the owner is asked: the dry run refuses
	// the approval the lane asks for, which leaves the plan committed
	// and nothing applied. The tool re-plans under the same operation
	// and the version layer answers with that plan.
	dry := &dryRun{}
	switch request.Mode {
	case switchModeSwitch:
		selection, err := switchSelectionOf(request.Action, request.Route, target, request.Path, request.NewLineName)
		if err != nil {
			r.approvals.destroy()
			return true
		}
		planned, err := lane.plan(context.Background(), operation, selection, "model")
		if err != nil {
			return r.failSwitch(lane, operation, err)
		}
		dry.plan = &planned
	case switchModeRollback:
		// The dry run calls the lane of the version layer directly: the
		// wrappers withdraw a refused request, and the refusal here is
		// the dry run's own.
		req := lane.fillRollback(fileversion.RollbackRequest{
			Operation: operation, Donor: target, Path: request.Path, FrontEnd: "model",
		}, "model")
		dryCtx := context.Background()
		err = r.session.withProject(func() error {
			_, err := rollbackFile(dryCtx, lane.seat, req, dry.refuseRollback)
			return err
		})
		if err != nil && !errors.Is(err, errDryRun) {
			return r.failSwitch(lane, operation, err)
		}
	case switchModeBranch:
		req := lane.fillBranch(fileversion.BranchRequest{
			Operation: operation, TargetV: target, NewLineName: request.NewLineName, Leaf: request.Leaf,
			NewThread: r.session.branchThread(operation),
		}, "model")
		req.Approve = dry.refuseBranch
		dryCtx := context.Background()
		err = r.session.withProject(func() error {
			_, err := planBranch(dryCtx, lane.seat, req)
			return err
		})
		if err != nil && !errors.Is(err, errDryRun) {
			return r.failSwitch(lane, operation, err)
		}
	}
	preview := dry.preview(result, lane)
	preview.Tool = SwitchToolName
	preview.Args = escapeArgs(copied)
	preview.ArgBytes = len(copied)
	preview.Registration = r.switchRegistrationID()
	preview.Expires = timeNow().Add(r.approvalTTL())
	if sink := r.session.preview; sink != nil {
		sink(preview)
	}
	refuse := func() bool {
		// The owner refused: the plan the dry run committed holds the
		// saved source, and the refusal withdraws its request. A
		// withdrawal the ledger fails is a failure of the run, reported
		// by the tool and never hidden behind the refusal.
		return r.failSwitch(lane, operation, nil)
	}
	if r.session.approval == nil {
		return refuse()
	}
	if !r.session.approval(info, copied) {
		return refuse()
	}
	permit, err := dry.permit(r, lane, operation, copied, request, target)
	if err != nil {
		return r.failSwitch(lane, operation, err)
	}
	if switchPermitSeam != nil {
		switchPermitSeam(permit)
	}
	r.approvals.install(permit.pending(copied))
	return true
}

// failSwitch ends the approval closure of the switch tool with a failure
// of the version layer or with the owner's refusal, and reports what the
// closure returns to the kernel.
//
// A refusal (err nil) withdraws the request the dry run committed and
// answers the kernel with false: the owner declined, and the kernel says
// so. Any other failure, the planning failure or a withdrawal the ledger
// refused, is recorded for the tool and the closure answers true: the
// call runs without a permit, the tool reads the failure and fails hard,
// and the kernel never reports it as a refusal by the user. The request
// is withdrawn when one was planned, so the copy is not held.
func (r *Run) failSwitch(lane *switchLane, operation fileversion.OperationID, err error) bool {
	if lane != nil && operation.Valid() {
		if cancelErr := lane.cancel(context.Background(), operation, "the switch request did not reach an approval"); cancelErr != nil {
			err = errors.Join(err, fmt.Errorf("fileversion/host: the switch request %q could not be withdrawn: %w", operation, cancelErr))
		}
	}
	r.approvals.destroy()
	if err == nil {
		return false
	}
	r.setSwitchFailure(fmt.Errorf("fileversion/host: the switch_version call failed at the version layer: %w", err))
	return true
}

// setSwitchFailure records the failure of the version layer the closure
// of the call in flight met. nil clears it.
func (r *Run) setSwitchFailure(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.switchFailure = err
}

// takeSwitchFailure returns the failure the closure recorded and clears
// it: the call that met it is the one that reports it.
func (r *Run) takeSwitchFailure() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	err := r.switchFailure
	r.switchFailure = nil
	return err
}

// rememberBranchIntent records a branch intent the reply registered, for
// the finishing work to hand over.
func (r *Run) rememberBranchIntent(operation fileversion.OperationID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.branchIntents = append(r.branchIntents, operation)
}

// switchRegistrationID returns the frozen identity of the switch tool.
func (r *Run) switchRegistrationID() string {
	if registration, ok := r.session.registrationOf(SwitchToolName); ok {
		return registration.ID
	}
	return ""
}

// dryRun captures the plan of a switch, a rollback or a branch the dry
// run of the approval closure made, without approving it.
type dryRun struct {
	plan   *fileversion.SwitchPlan
	branch *fileversion.BranchPlan
}

// errDryRun is the refusal the dry run answers the lane with.
var errDryRun = errors.New("fileversion/host: the dry run of the switch approves nothing")

// refuseRollback captures the plan of a rollback and refuses it.
func (d *dryRun) refuseRollback(plan fileversion.SwitchPlan) (fileversion.RollbackApproval, error) {
	copied := plan
	d.plan = &copied
	return fileversion.RollbackApproval{}, errDryRun
}

// refuseBranch captures the plan of a branch and refuses it.
func (d *dryRun) refuseBranch(plan fileversion.BranchPlan) (fileversion.Consent, error) {
	copied := plan
	d.branch = &copied
	return fileversion.Consent{}, errDryRun
}

// preview renders the plan the dry run captured as the owner sees it.
func (d *dryRun) preview(result StartResult, lane *switchLane) Preview {
	preview := Preview{
		Manual:     escapePaths(result.Manual),
		Unknown:    escapePaths(result.Unknown),
		Generation: result.Generation,
		Expires:    timeNow().Add(lane.session.approvalTTLOf()),
	}
	if d.plan != nil {
		preview.Copy = d.plan.Copy.CopyID
		preview.Source = d.plan.SourceV
		preview.Target = d.plan.Target
		preview.Plan = d.plan.Seal.Digest
		preview.Targets = switchPreviewOf(*d.plan).Rows
	} else if d.branch != nil {
		preview.Copy = d.branch.Copy.CopyID
		preview.Source = d.branch.SourceV
		preview.Target = d.branch.TargetV
		preview.Plan = d.branch.Seal.Digest
		preview.Targets = []string{EscapePath(d.branch.Destination.CanonicalPath)}
	}
	return preview
}

// permit builds the pending approval of the call from the captured plan.
//
// The grant is bound to the request attempt the last direct request
// published and expires with the preview. The consent is the model
// consent: it carries the grant and a call whose request is the grant's;
// the Pre of the call fills in the real call identifier and the dispatch
// ordinal. The decision of the owner is the grant itself.
func (d *dryRun) permit(r *Run, lane *switchLane, operation fileversion.OperationID, args json.RawMessage,
	request switchArgs, target fileversion.VersionRef) (*switchPermit, error) {
	registration := r.switchRegistrationID()
	if registration == "" {
		return nil, fmt.Errorf("fileversion/host: the switch tool has no frozen registration: %w", ErrNotWired)
	}
	expires := timeNow().Add(r.approvalTTL())
	permit := &switchPermit{lane: lane, run: r, mode: request.Mode, operation: operation, toolRegistration: registration}
	if d.plan != nil {
		approval, err := lane.facts(*d.plan)
		if err != nil {
			return nil, err
		}
		// The write grant of a switch names the root registration of the
		// copy (the application compares it with the plan); the tool
		// registration the call runs under travels in the call.
		grant := approval.Grant
		grant.GrantID = r.approvals.nextGrantID()
		grant.Request = r.approvals.attempt()
		grant.ArgsByteLength = uint64(len(args))
		grant.ArgsSHA256 = digestOf(args)
		grant.ExpiryUTCns = expires.UnixNano()
		modelGrant := grant
		approval.Consent.Principal = "model"
		approval.Consent.DecisionID = grant.GrantID
		approval.Consent.ModelGrant = &modelGrant
		approval.Consent.Call = &fileversion.ToolCall{
			Request:        grant.Request,
			RegistrationID: registration,
			ToolName:       SwitchToolName,
			ArgsByteLength: grant.ArgsByteLength,
			ArgsSHA256:     grant.ArgsSHA256,
		}
		approval.Grant = grant
		guard := grant.Request
		approval.Guard = &guard
		permit.approval = approval
		copied := *d.plan
		permit.plan = &copied
		return permit, nil
	}
	if d.branch != nil {
		grant := fileversion.Grant{
			GrantID:           r.approvals.nextGrantID(),
			Request:           r.approvals.attempt(),
			RegistrationID:    d.branch.Copy.RegistrationID,
			ArgsByteLength:    uint64(len(args)),
			ArgsSHA256:        digestOf(args),
			SourceC:           d.branch.Copy,
			SourceV:           d.branch.SourceV,
			PlanOrScopeDigest: d.branch.Seal.Digest,
			ExpiryUTCns:       expires.UnixNano(),
		}
		permit.branchGrant = grant
		copied := *d.branch
		permit.branch = &copied
		return permit, nil
	}
	return nil, fmt.Errorf("fileversion/host: the %s call planned nothing: %w", request.Mode, fileversion.ErrInvalid)
}

// switchPermit is what the Pre of a switch call hands the tool: the plan
// the owner approved, the grant and the consent that name it, and the
// lane and the round the tool switches under.
type switchPermit struct {
	// lane is the lane of the running turn the tool switches through.
	lane *switchLane

	// run is the run whose reply asked for the switch.
	run *Run

	// round is the logical round the call belongs to.
	round int

	// mode is the mode of the call.
	mode string

	// operation is the operation the dry run planned under.
	operation fileversion.OperationID

	// toolRegistration is the frozen identity of the switch tool the call
	// runs under.
	toolRegistration string

	// approval is the model approval of a switch or a rollback: the
	// consent, the write grant and the direct request the commit binds.
	approval switchApproval

	// plan is the plan the owner approved, for a switch or a rollback.
	plan *fileversion.SwitchPlan

	// branch is the plan of a branch intent the owner approved.
	branch *fileversion.BranchPlan

	// branchGrant is the model grant a branch consent carries.
	branchGrant fileversion.Grant

	// branchCall is the call the Pre bound, for the branch consent.
	branchCall *fileversion.ToolCall
}

// pending returns the approval the Pre of the call consumes: the grant
// the closure minted, the copied arguments and the permit itself.
func (p *switchPermit) pending(args json.RawMessage) *pendingApproval {
	return &pendingApproval{
		grant:  p.grant(),
		args:   args,
		permit: p,
	}
}

// grant returns the write grant the Pre consumes.
func (p *switchPermit) grant() fileversion.Grant {
	if p.plan != nil {
		return p.approval.Grant
	}
	return p.branchGrant
}

// bind fills the real call identifier, the dispatch ordinal and the round
// into the permit. The request of the consent's grant and of its call
// stays the request of the dispatch: the write grant, the model grant
// and the call of the consent name one direct request, and the commit
// binds the generation to exactly that tuple.
func (p *switchPermit) bind(consumed ConsumedGrant, round int) {
	p.round = round
	guard := consumed.Grant.Request
	if p.plan != nil {
		call := consumed.Call
		call.Request = guard
		p.approval.Grant = consumed.Grant
		p.approval.Guard = &guard
		p.approval.Consent.Call = &call
		if p.approval.Consent.ModelGrant != nil {
			modelGrant := consumed.Grant
			p.approval.Consent.ModelGrant = &modelGrant
		}
		return
	}
	call := consumed.Call
	call.Request = guard
	p.branchCall = &call
	grant := p.branchGrant
	grant.GrantID = consumed.Grant.GrantID
	grant.Request = guard
	p.branchGrant = grant
}

// matches reports whether a plan is the plan the owner approved.
func (p *switchPermit) matches(plan fileversion.SwitchPlan) error {
	if p.plan == nil {
		return fmt.Errorf("fileversion/host: the %s call approved no switch plan: %w", p.mode, ErrGrantMismatch)
	}
	if plan.Seal.Digest != p.plan.Seal.Digest || plan.SourceTree != p.plan.SourceTree ||
		plan.Target != p.plan.Target || plan.Source != p.plan.Source {
		return fmt.Errorf("fileversion/host: the plan of the call is not the plan the owner approved: %w", ErrGrantMismatch)
	}
	return nil
}

// branchConsent is the model consent of a branch plan: the grant and the
// call the Pre bound, naming the plan the owner approved.
func (p *switchPermit) branchConsent(plan fileversion.BranchPlan) (fileversion.Consent, error) {
	if p.branch == nil {
		return fileversion.Consent{}, fmt.Errorf("fileversion/host: the %s call approved no branch plan: %w", p.mode, ErrGrantMismatch)
	}
	if plan.Seal.Digest != p.branch.Seal.Digest || plan.SourceTree != p.branch.SourceTree || plan.TargetV != p.branch.TargetV {
		return fileversion.Consent{}, fmt.Errorf("fileversion/host: the plan of the branch is not the plan the owner approved: %w", ErrGrantMismatch)
	}
	digest, err := fileversion.SelectionDigest(plan.Selection)
	if err != nil {
		return fileversion.Consent{}, err
	}
	grant := p.branchGrant
	call := fileversion.ToolCall{Request: grant.Request, RegistrationID: grant.RegistrationID, ToolName: SwitchToolName,
		ArgsByteLength: grant.ArgsByteLength, ArgsSHA256: grant.ArgsSHA256}
	if p.branchCall != nil {
		call = *p.branchCall
		call.Request = grant.Request
	}
	return fileversion.Consent{
		Principal:       "model",
		DecisionID:      grant.GrantID,
		ActorT:          plan.Thread,
		SourceR:         p.lane.session.registration,
		SourceC:         plan.Copy,
		SourceV:         plan.SourceV,
		SourceTree:      plan.SourceTree,
		TargetV:         plan.TargetV,
		SelectionDigest: digest,
		ScopeHash:       plan.ScopeHash,
		SealDigest:      plan.Seal.Digest,
		ExpiresUTCns:    grant.ExpiryUTCns,
		ModelGrant:      &grant,
		Call:            &call,
	}, nil
}

// softSwitchRefusal reports whether a refusal of a switch is a soft
// result the model may read and correct: an invalid request, a version,
// line or path that does not exist, a selection that does not fit and a
// refusal of the version layer the model can answer with another call. A
// refusal that left work pending is never soft, whatever soft cause it is
// joined with.
func softSwitchRefusal(err error) bool {
	switch {
	case errors.Is(err, fileversion.ErrRecoveryRequired),
		errors.Is(err, fileversion.ErrSavePending),
		errors.Is(err, fileversion.ErrPendingWork),
		errors.Is(err, fileversion.ErrBranchCancelled),
		errors.Is(err, fileversion.ErrStopPending):
		return false
	case errors.Is(err, fileversion.ErrInvalid),
		errors.Is(err, fileversion.ErrNotFound),
		errors.Is(err, fileversion.ErrQueryLimit),
		errors.Is(err, fileversion.ErrInvalidCursor),
		errors.Is(err, fileversion.ErrShortIDExhausted),
		errors.Is(err, fileversion.ErrOutputLimit),
		errors.Is(err, fileversion.ErrLineAdvanced),
		errors.Is(err, fileversion.ErrLineNameTaken),
		errors.Is(err, fileversion.ErrUnsupportedPathType),
		errors.Is(err, fileversion.ErrWriteConflict),
		errors.Is(err, fileversion.ErrOutsideScope),
		errors.Is(err, fileversion.ErrExcludedPath),
		errors.Is(err, fileversion.ErrOperationMismatch),
		errors.Is(err, fileversion.ErrApprovalRequired),
		errors.Is(err, fileversion.ErrApprovalStale),
		errors.Is(err, fileversion.ErrGenerationChanged),
		errors.Is(err, ErrSwitched),
		errors.Is(err, ErrGrantMismatch):
		return true
	default:
		return false
	}
}

// switchVersionSchema describes the parameters of the switch tool.
func switchVersionSchema() tool.ParameterSchema {
	schema := tool.NewParameterSchema()
	schema.Properties["mode"] = tool.Property{
		Type:        "string",
		Description: "switch, rollback or branch: switch the tree to a version, roll one file back from a donor version, or register a directory branch intent",
	}
	schema.Properties["node"] = tool.Property{
		Type:        "string",
		Description: "the version to switch to, to roll back from or to branch at, as v12 or 12",
	}
	schema.Properties["line"] = tool.Property{
		Type:        "integer",
		Description: "the line the version is on; zero is the line the copy shows",
	}
	schema.Properties["action"] = tool.Property{
		Type:        "string",
		Description: "switch mode: whole (the default), singleFile or directory",
	}
	schema.Properties["path"] = tool.Property{
		Type:        "string",
		Description: "the one path a singleFile or directory switch or a rollback acts on",
	}
	schema.Properties["route"] = tool.Property{
		Type:        "string",
		Description: "switch mode: history (the default: the copy binds the fixed node and moves no line), lineHead or newLine",
	}
	schema.Properties["new_line_name"] = tool.Property{
		Type:        "string",
		Description: "the name of the new line a newLine route or a branch installs; empty picks the default",
	}
	schema.Properties["leaf"] = tool.Property{
		Type:        "string",
		Description: "branch mode: the leaf name of the destination directory under .branches/; empty picks the default",
	}
	return schema
}

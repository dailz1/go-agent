package host

// The request machine of the managed run.
//
// The machine holds the state of the round and the environment the round
// works on. The environment is the committed fact the model plans
// against: the copy, the generation, the line and the node, as four
// short codes. It is built once per logical round and it is transient:
// it never enters the history of the thread.
//
// The state moves from NoRequest to Current when the first environment of
// a round is built, and from Current to Switched when the reply in flight
// switched lines. The switched state is sticky for the logical round:
// only a new logical round with a successfully built environment reopens
// it.
//
// The binding of the round is replaced by every direct request. A retry
// and a fallback of the kernel ask for the context again, and the attempt
// they carry replaces the attempt the earlier request bound. The
// credentials the earlier attempt issued do not survive the replacement.

import (
	"context"
	"fmt"
	"sync"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
)

// RoundState is the state of the request machine of one run.
type RoundState uint8

const (
	// RoundNoRequest is the state before the first direct request of the
	// run. A call of such a round is refused: the round has no
	// environment yet.
	RoundNoRequest RoundState = iota

	// RoundCurrent is the state of a round whose environment was built
	// from the committed copy. The calls of the round may reach the
	// workspace.
	RoundCurrent

	// RoundSwitched is the state of a round whose reply switched lines.
	// The workspace is closed to the round: the reply no longer
	// describes it.
	RoundSwitched
)

// String names the state.
func (s RoundState) String() string {
	switch s {
	case RoundCurrent:
		return "current"
	case RoundSwitched:
		return "switched"
	default:
		return "noRequest"
	}
}

// roundMachine is the request machine of one run.
//
// The machine holds the state of the round, the binding of the last
// direct request and the environment the round works on.
type roundMachine struct {
	mu sync.Mutex

	// state is the state of the round.
	state RoundState

	// round is the logical round the machine is in.
	round int

	// attempt is the attempt of the last direct request.
	attempt int

	// environment is the committed fact of the round.
	environment fileversion.ShortIdentity

	// line is the environment line of the round.
	line string

	// builtRound is the round the environment was built for. It is the
	// round the line belongs to, and a request of another round builds
	// its own.
	builtRound int
}

// stateNow returns the state of the machine.
func (m *roundMachine) stateNow() RoundState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state
}

// switchedNow reports that the reply in flight switched lines.
func (m *roundMachine) switchedNow() bool {
	return m.stateNow() == RoundSwitched
}

// roundNow returns the logical round the machine is in.
func (m *roundMachine) roundNow() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.round
}

// attemptNow returns the attempt of the last direct request.
func (m *roundMachine) attemptNow() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.attempt
}

// noteRequest records the direct request of the round.
//
// The request replaces the attempt binding of the round: a retry and a
// fallback of the kernel are new attempts, and the binding the earlier
// request published does not survive them.
func (m *roundMachine) noteRequest(round, attempt int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if round > m.round {
		m.round = round
	}
	m.attempt = attempt
}

// markSwitched records that the reply in flight switched lines.
//
// The flag is sticky for the logical round: the switched reply no longer
// describes the workspace the call would read or write. The comparison
// against the committed generation enforces the guard on its own, so a
// switch the local bookkeeping missed is still refused.
func (m *roundMachine) markSwitched(round int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if round > m.round {
		m.round = round
	}
	m.state = RoundSwitched
}

// build installs the environment of a round.
//
// The environment is built once per logical round: the fact the model
// plans against does not move under a retry. A new logical round builds
// a new environment, and the round reopens to the workspace only when
// that environment was built.
func (m *roundMachine) build(round int, id fileversion.ShortIdentity, line string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.builtRound == round && m.line != "" {
		return
	}
	m.builtRound = round
	m.environment = id
	m.line = line
	m.state = RoundCurrent
}

// lineFor returns the environment line of the round, if it was built.
func (m *roundMachine) lineFor(round int) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.line == "" || m.builtRound != round {
		return "", false
	}
	return m.line, true
}

// environmentNow returns the committed fact of the round.
func (m *roundMachine) environmentNow() (fileversion.ShortIdentity, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.line == "" {
		return fileversion.ShortIdentity{}, false
	}
	return m.environment, true
}

// RoundContext returns the environment line of the round.
//
// The line is the committed fact the model reads: the copy, the
// generation, the line and the node, as four short codes of six
// characters. It carries no name, no path and no notice text, and it is
// transient: it never enters the history of the thread.
//
// The environment is built once per logical round. A retry and a
// fallback of the kernel ask for the context again, and they get the
// environment of their round: the fact the model plans against does not
// move under them.
//
// A short code that does not fit fails the request: the line is never
// wrapped and it is never truncated.
//
// The host measures no budget: the provider signature carries no window,
// so the host cannot know how much room the kernel has. The kernel
// refuses the request when the overlay does not fit and truncates an
// overlay that is too long. The line is 27 characters and the smallest
// overlay the kernel can build out of a truncated one holds the
// truncation marker alone (34 characters), so the line is never cut into
// a partial fact: a budget that cannot hold the whole line cannot hold
// any truncated form of it either, and the request fails
// (agent/round_context.go:131-176).
func (r *Run) RoundContext(ctx context.Context, req agent.RoundContextRequest) (string, error) {
	if line, ok := r.rounds.lineFor(req.Round); ok {
		return line, nil
	}
	identity, err := r.environmentIdentity(ctx)
	if err != nil {
		return "", err
	}
	line, err := fileversion.EncodeShortEnvironment(identity)
	if err != nil {
		return "", fmt.Errorf("fileversion/host: the environment of the round %d does not fit a short code: %w",
			req.Round, err)
	}
	r.rounds.build(req.Round, identity, line)
	return line, nil
}

// environmentIdentity reads the committed fact of the round.
//
// The identity names the copy, the generation the copy is at and the
// version the copy shows. It is read from the ledger of the project, so
// it is a committed fact and not a guess.
func (r *Run) environmentIdentity(ctx context.Context) (fileversion.ShortIdentity, error) {
	summary, err := r.session.copySummary(ctx)
	if err != nil {
		return fileversion.ShortIdentity{}, err
	}
	return fileversion.ShortIdentity{
		Copy:       summary.Code,
		Generation: summary.Generation,
		Line:       summary.Line,
		Node:       summary.Node,
	}, nil
}

// guardRound checks the guard of the round for one call.
//
// The guard has three parts. The run holds a request and the call
// belongs to its logical round: a call of a round without a request and
// a call of another round are refused. And the call belongs to a
// registration of the frozen set.
//
// The switch of the reply is enforced where the policy of the call is
// known: a call that touches the workspace is refused once the reply
// switched lines, and a call that touches no path of it is pure
// conversation and continues after the round-start gate. The comparison
// against the committed generation enforces the switch on its own, so a
// switch the local bookkeeping missed is still refused.
//
// The attempt is not checked here. The grant of the call carries it, and
// the grant is checked against the binding the last direct request
// published: the serial dispatcher uses that last binding.
func (r *Run) guardRound(ctx context.Context, call agent.ToolHookCall) error {
	state := r.rounds.stateNow()
	if state == RoundNoRequest {
		return fmt.Errorf("fileversion/host: the call %q belongs to a round without a request: %w",
			call.CallID, ErrRoundMismatch)
	}
	if call.Round != r.rounds.roundNow() {
		return fmt.Errorf("fileversion/host: the call %q belongs to the round %d, the run is in the round %d: %w",
			call.CallID, call.Round, r.rounds.roundNow(), ErrRoundMismatch)
	}
	registration, known := r.gate.registry.Lookup(call.Name)
	if !known {
		// The gate refuses a call of a tool the frozen set does not
		// know, and it does it with the reason of the frozen set.
		return nil
	}
	if registration.Policy.AllowsAfterSwitch() {
		// The call touches no path of the workspace: it is pure
		// conversation and it continues after the round-start gate.
		return nil
	}
	if state == RoundSwitched {
		return fmt.Errorf("fileversion/host: the call %q belongs to a reply that switched lines: %w",
			call.CallID, ErrReplan)
	}
	environment, ok := r.rounds.environmentNow()
	if !ok {
		return fmt.Errorf("fileversion/host: the round %d holds no environment: %w", call.Round, ErrRoundMismatch)
	}
	committed, err := r.session.copyState(ctx)
	if err != nil {
		return err
	}
	if committed.Generation != environment.Generation {
		return fmt.Errorf("fileversion/host: the copy is at the generation %d, the round works on the generation %d: %w",
			committed.Generation, environment.Generation, ErrReplan)
	}
	return nil
}

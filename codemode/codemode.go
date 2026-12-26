package codemode

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/dailz1/go-agent/internal/bm25"
	"github.com/dailz1/go-agent/tool"
)

// ApprovalFunc matches agent.ApprovalFunc so one policy function can be
// passed to both agent.WithApprovalFn and codemode.WithApproval.
type ApprovalFunc func(tool.ToolInfo, json.RawMessage) bool

// CallObserver receives metadata-only lifecycle events. Events
// never carry code, arguments, Data, Content or image payloads. Delivery is
// best-effort: the queue is bounded and overflow is counted, never blocking
// execution paths. It is a UI signal, not a reliable audit log.
type CallObserver func(CallEvent)

// CallState enumerates the observable lifecycle states.
type CallState string

const (
	CallQueued               CallState = "queued"
	CallApproving            CallState = "approving"
	CallStarted              CallState = "started"
	CallFinished             CallState = "finished"
	CallDenied               CallState = "denied"
	CallNotFound             CallState = "not_found"
	CallCatalogStale         CallState = "catalog_stale"
	CallRefreshFailed        CallState = "refresh_failed"
	CallCancelledBeforeStart CallState = "cancelled_before_start"
	CallStopping             CallState = "stopping"
	CallResponseReturned     CallState = "response_returned"
	CallCleanupComplete      CallState = "cleanup_complete"
	CallLateFinished         CallState = "late_finished"
	CallLateDeliveryFinished CallState = "late_delivery_finished"
	CallBackgroundStarted    CallState = "background_started"
	CallObservationReturned  CallState = "observation_returned"
	CallTerminalRecorded     CallState = "terminal_recorded"
	CallResultExpired        CallState = "result_expired"
)

// CallEvent is one observer notification. CallID is 0 for execution-level
// events (stopping, response_returned, cleanup_complete). Duration is set
// only on late events; Note carries bounded diagnostic text.
// Instance-level events (refresh_failed) have empty ExecID and Generation,
// CallID 0, and Tool set to the configured run_code name. Hosts must not
// correlate these events with a triggering execution.
type CallEvent struct {
	Seq        uint64
	ExecID     string
	Generation string
	CallID     uint64
	Tool       string
	State      CallState
	Duration   time.Duration
	Note       string
}

// Defaults are conservative initial values, not measured performance
// conclusions.
const (
	DefaultWallClock             = 60 * time.Second
	DefaultApprovalWaitTimeout   = 2 * time.Minute
	DefaultVMExitTimeout         = 1 * time.Second
	DefaultHostDrainTimeout      = 5 * time.Second
	DefaultMaxLiveRuns           = 2
	DefaultMaxCalls              = 64
	DefaultMaxHostConcurrency    = 4
	DefaultSourceBytes           = 64 << 10
	DefaultArgsBytes             = 64 << 10
	DefaultHostResultBytes       = 1 << 20
	DefaultHostDataBytes         = 8 << 20
	DefaultMaxImages             = 8
	DefaultStdoutBytes           = 64 << 10
	DefaultOutputBytes           = 1 << 20
	DefaultProjectionDepth       = 32
	DefaultProjectionElements    = 100000
	DefaultDescriptionBudget     = 8192 // runes
	DefaultYieldAfter            = 10 * time.Second
	DefaultResultRetention       = 10 * time.Minute
	DefaultMaxRunRecords         = 32
	DefaultBackgroundMaxLiveRuns = 4
)

// DefaultToolName is the outer tool name unless WithToolName overrides it.
const DefaultToolName = "run_code"

const DefaultWaitToolName = "wait_code"

var toolNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Config carries every budget and bound. Zero means default; negative
// values are rejected by Connect. GuestSteps/GuestMemoryBytes are capability
// gates: setting them on a backend whose Profile does not declare the
// corresponding domain is a hard error, never a silent no-op.
//
// YieldAfter, ResultRetention and MaxRunRecords exist only with
// WithBackground; setting any of them without it is rejected by Connect.
type Config struct {
	// WallClock bounds one execution from admission to stop; each nested
	// approval phase extends it by its own duration. Default 60s.
	WallClock time.Duration
	// ApprovalWaitTimeout bounds each nested approval, including slot queueing;
	// expiry settles the call as denied. Default 2m.
	ApprovalWaitTimeout time.Duration
	// YieldAfter is how long a background run may hold its first response
	// before continuing unobserved, and the ceiling and default of wait_ms.
	// Whole milliseconds only. Default 10s.
	YieldAfter time.Duration
	// ResultRetention is how long an unread terminal result of a background
	// run stays retrievable through wait_code. Default 10m.
	ResultRetention time.Duration
	// MaxRunRecords caps the run records a background instance retains; it
	// must be at least MaxLiveRuns. Default 32.
	MaxRunRecords int
	// VMExitTimeout is how long a stop waits for the VM to exit. Default 1s.
	VMExitTimeout time.Duration
	// HostDrainTimeout is how long a stop waits for host workers; the
	// response waits at most the larger of it and VMExitTimeout. Default 5s.
	HostDrainTimeout time.Duration
	// MaxLiveRuns caps the executions admitted at once per instance; with
	// WithBackground zero means DefaultBackgroundMaxLiveRuns. Default 2.
	MaxLiveRuns int
	// MaxCalls caps the nested tool calls one execution may make. Default 64.
	MaxCalls int
	// MaxHostConcurrency is the per-execution host worker pool size. Default 4.
	MaxHostConcurrency int
	// SourceBytes caps the script source. Default 64 KiB.
	SourceBytes int
	// ArgsBytes caps the encoded arguments of one nested call. Default 64 KiB.
	ArgsBytes int
	// HostResultBytes caps one tool result bridged into the script. Default 1 MiB.
	HostResultBytes int
	// HostDataBytes caps the cumulative payload bridged into one execution.
	// Default 8 MiB.
	HostDataBytes int
	// MaxImages caps the images one execution may select. Default 8.
	MaxImages int
	// StdoutBytes caps captured console output per execution. Default 64 KiB.
	StdoutBytes int
	// OutputBytes caps the final output; WithBackground requires at least
	// 4 KiB. Default 1 MiB.
	OutputBytes int
	// ProjectionDepth caps the nesting depth of a script value projected to
	// JSON. Default 32.
	ProjectionDepth int
	// ProjectionElements caps the number of elements of a script value
	// projected to JSON. Default 100000.
	ProjectionElements int
	// DescriptionBudget caps the run_code (and wait_code) description, in
	// runes. Default 8192.
	DescriptionBudget int
	// GuestSteps is the interpreter step limit per execution, accepted only
	// by an executor whose Profile declares GuestStepLimit; no built-in does.
	GuestSteps uint64
	// GuestMemoryBytes is the guest memory limit per execution, accepted only
	// by an executor whose Profile declares GuestMemoryBytes (the subprocess
	// backend, whose own default is DefaultGuestMemory).
	GuestMemoryBytes uint64
}

// resolvedConfig is a validated Config with defaults applied.
type resolvedConfig struct {
	wallClock           time.Duration
	approvalWaitTimeout time.Duration
	vmExitTimeout       time.Duration
	hostDrainTimeout    time.Duration
	maxLiveRuns         int
	maxCalls            int
	maxHostConcurrency  int
	sourceBytes         int
	argsBytes           int
	hostResultBytes     int
	hostDataBytes       int
	maxImages           int
	stdoutBytes         int
	outputBytes         int
	projectionDepth     int
	projectionElements  int
	descriptionBudget   int
	guestSteps          uint64
	guestMemoryBytes    uint64
}

type option struct {
	approval          ApprovalFunc
	approvalReq       bool
	filter            map[string]bool
	resident          []string
	name              string
	observer          CallObserver
	executor          Executor
	background        bool
	lifetime          context.Context
	waitName          string
	waitNamed         bool
	autoRefresh       bool
	executorDiscovery bool
}

// Option configures Connect. Options are validated where noted; failures
// surface as Connect errors before anything is registered.
type Option func(*option)

// WithExecutorDiscovery opts a third-party DiscoveryExecutor into discovery.
// Built-in executor types enable it automatically.
func WithExecutorDiscovery() Option {
	return func(o *option) { o.executorDiscovery = true }
}

// WithApproval installs the nested-call approval policy. The same function
// shape is accepted by agent.WithApprovalFn; hosts sharing one terminal or
// UI must serialize policy invocations themselves.
func WithApproval(fn ApprovalFunc) Option {
	return func(o *option) { o.approval = fn }
}

// WithApprovalRequired controls only the outer run_code approval (blob
// approval of the whole code). It defaults to true; nested tool
// approvals always apply regardless of this option.
func WithApprovalRequired(required bool) Option {
	return func(o *option) { o.approvalReq = required }
}

// WithToolFilter restricts the exposed source-tool subset. Names outside the
// source registry are ignored; calling it with no names exposes source.List()
// in full (an empty filter must not silently hide every tool).
func WithToolFilter(names ...string) Option {
	return func(o *option) {
		if len(names) == 0 {
			o.filter = nil
			return
		}
		o.filter = make(map[string]bool, len(names))
		for _, n := range names {
			o.filter[n] = true
		}
	}
}

// WithResidentTools lists the source tools whose declarations must stay
// resident in the run_code description, in the given order, ahead of every
// other tool. All of them must fit DescriptionBudget; otherwise Connect and
// Refresh fail with the budget error instead of publishing a catalog that
// dropped one. A name the source registry does not hold, a name WithToolFilter
// removed and a name the wrapper guards exclude are reported by
// ResidentMisses rather than failing Connect. Calling it with no names clears
// the resident list, and the names are copied when the option is created, so a
// caller that reuses or edits its slice afterwards cannot change what must fit.
// Discovery executors only; a legacy executor keeps the full catalog.
func WithResidentTools(names ...string) Option {
	saved := slices.Clone(names)
	return func(o *option) {
		if len(saved) == 0 {
			o.resident = nil
			return
		}
		o.resident = saved
	}
}

// WithToolName renames the outer tool. Must match ^[A-Za-z0-9_-]{1,64}$.
func WithToolName(name string) Option {
	return func(o *option) { o.name = name }
}

// WithBackground enables cross-round execution, governed by lifetime after
// the first yield. The host must continue servicing nested approvals.
func WithBackground(lifetime context.Context) Option {
	return func(o *option) { o.background, o.lifetime = true, lifetime }
}

// WithWaitToolName names the observation and termination tool independently.
func WithWaitToolName(name string) Option {
	return func(o *option) { o.waitName, o.waitNamed = name, true }
}

// WithCallObserver installs the metadata observer (see CallObserver).
func WithCallObserver(fn CallObserver) Option {
	return func(o *option) { o.observer = fn }
}

// WithAutoRefresh enables best-effort catalog refresh after catalog_stale.
// It does not retry or rebind the execution that observed the drift.
func WithAutoRefresh() Option {
	return func(o *option) { o.autoRefresh = true }
}

// WithExecutor replaces the default goja backend. The executor must honor
// the Executor contract; the satellite maintains only the default
// implementation.
func WithExecutor(exec Executor) Option {
	return func(o *option) { o.executor = exec }
}

func resolveOptions(opts []Option) (option, error) {
	o := option{approvalReq: true, name: DefaultToolName, waitName: DefaultWaitToolName}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if !toolNamePattern.MatchString(o.name) {
		return option{}, fmt.Errorf("codemode tool name %q must match ^[A-Za-z0-9_-]{1,64}$", o.name)
	}
	if o.background {
		if o.lifetime == nil || o.lifetime.Err() != nil {
			return option{}, fmt.Errorf("codemode background requires a live lifetime context")
		}
		if !toolNamePattern.MatchString(o.waitName) || o.waitName == o.name {
			return option{}, fmt.Errorf("codemode wait tool name %q must be valid and distinct from %q", o.waitName, o.name)
		}
	} else if o.waitNamed {
		return option{}, fmt.Errorf("codemode wait tool name requires WithBackground")
	}
	return o, nil
}

func resolveConfig(cfg Config) (resolvedConfig, error) {
	pos := func(v, def int, name string) (int, error) {
		if v < 0 {
			return 0, fmt.Errorf("codemode %s must not be negative", name)
		}
		if v == 0 {
			return def, nil
		}
		return v, nil
	}
	dur := func(v, def time.Duration, name string) (time.Duration, error) {
		if v < 0 {
			return 0, fmt.Errorf("codemode %s must not be negative", name)
		}
		if v == 0 {
			return def, nil
		}
		return v, nil
	}
	var r resolvedConfig
	var err error
	if r.wallClock, err = dur(cfg.WallClock, DefaultWallClock, "wall clock"); err != nil {
		return r, err
	}
	if r.approvalWaitTimeout, err = dur(cfg.ApprovalWaitTimeout, DefaultApprovalWaitTimeout, "approval wait timeout"); err != nil {
		return r, err
	}
	if r.vmExitTimeout, err = dur(cfg.VMExitTimeout, DefaultVMExitTimeout, "vm exit timeout"); err != nil {
		return r, err
	}
	if r.hostDrainTimeout, err = dur(cfg.HostDrainTimeout, DefaultHostDrainTimeout, "host drain timeout"); err != nil {
		return r, err
	}
	if r.maxLiveRuns, err = pos(cfg.MaxLiveRuns, DefaultMaxLiveRuns, "max live runs"); err != nil {
		return r, err
	}
	if r.maxCalls, err = pos(cfg.MaxCalls, DefaultMaxCalls, "max calls"); err != nil {
		return r, err
	}
	if r.maxHostConcurrency, err = pos(cfg.MaxHostConcurrency, DefaultMaxHostConcurrency, "max host concurrency"); err != nil {
		return r, err
	}
	if r.sourceBytes, err = pos(cfg.SourceBytes, DefaultSourceBytes, "source bytes"); err != nil {
		return r, err
	}
	if r.argsBytes, err = pos(cfg.ArgsBytes, DefaultArgsBytes, "args bytes"); err != nil {
		return r, err
	}
	if r.hostResultBytes, err = pos(cfg.HostResultBytes, DefaultHostResultBytes, "host result bytes"); err != nil {
		return r, err
	}
	if r.hostDataBytes, err = pos(cfg.HostDataBytes, DefaultHostDataBytes, "host data bytes"); err != nil {
		return r, err
	}
	if r.maxImages, err = pos(cfg.MaxImages, DefaultMaxImages, "max images"); err != nil {
		return r, err
	}
	if r.stdoutBytes, err = pos(cfg.StdoutBytes, DefaultStdoutBytes, "stdout bytes"); err != nil {
		return r, err
	}
	if r.outputBytes, err = pos(cfg.OutputBytes, DefaultOutputBytes, "output bytes"); err != nil {
		return r, err
	}
	if r.outputBytes <= outputMarkerReserve {
		return r, fmt.Errorf("codemode output bytes must exceed the %d-byte marker reserve", outputMarkerReserve)
	}
	if r.projectionDepth, err = pos(cfg.ProjectionDepth, DefaultProjectionDepth, "projection depth"); err != nil {
		return r, err
	}
	if r.projectionElements, err = pos(cfg.ProjectionElements, DefaultProjectionElements, "projection elements"); err != nil {
		return r, err
	}
	if r.descriptionBudget, err = pos(cfg.DescriptionBudget, DefaultDescriptionBudget, "description budget"); err != nil {
		return r, err
	}
	r.guestSteps = cfg.GuestSteps
	r.guestMemoryBytes = cfg.GuestMemoryBytes
	return r, nil
}

// generation is one immutable tool catalog version. A wrapper is bound
// to exactly one generation for its whole life; execution reads only the
// generation it was started with, never the CodeMode's current pointer.
type generation struct {
	version        string
	tools          []ToolDescriptor
	allowSet       map[string]bool
	paramsFP       map[string]string // name → marshaled Parameters (fingerprint bytes)
	docs           APIDocument
	description    string
	profile        ExecutorProfile
	discovery      []DiscoveryTool
	searchIndex    *bm25.Index
	searchCorpus   []string
	residentMisses []ResidentMiss
}

const autoRefreshWindow = 500 * time.Millisecond

type autoRefreshState struct {
	request chan struct{}
	stop    chan struct{}
	done    chan struct{}
}

func newAutoRefreshState() *autoRefreshState {
	return &autoRefreshState{
		request: make(chan struct{}, 1),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
	}
}

// CodeMode owns the run_code lifecycle over one pair of registries.
type CodeMode struct {
	source   *tool.Registry
	exposed  *tool.Registry
	executor Executor
	cfg      resolvedConfig
	name     string
	runtime  hostRuntime
	bg       *backgroundState

	autoRefresh *autoRefreshState

	approval              ApprovalFunc
	outerApprovalRequired bool
	filter                map[string]bool
	residentRank          map[string]int

	lifecycleMu sync.Mutex
	owned       *runCodeTool
	// Admission shares a short gate with Close, independently of catalog
	// rendering under lifecycleMu. When both are needed, lifecycleMu is first.
	admissionMu sync.Mutex
	closed      atomic.Bool

	observer CallObserver

	// live executions ledger: admitted runs count against MaxLiveRuns and
	// keep their slots until real exit, including after the response
	// returned.
	liveMu sync.Mutex
	live   map[*execution]struct{}
	lifeWG joinGroup

	// approvalSlot serializes nested approvals for this CodeMode.
	approvalSlot chan struct{}

	// obsMu guards obsQueue sends against the close in Close: emit and the
	// close are mutually excluded, so no send can hit a closed channel.
	obsMu    sync.Mutex
	obsClose bool
	obsQueue chan CallEvent
	obsWG    sync.WaitGroup
	seq      atomic.Uint64
	dropped  atomic.Uint64
	genSeq   atomic.Uint64

	closeOnce sync.Once
}

// Connect builds the first generation from source, registers run_code into
// exposed, and returns the lifecycle owner. source==exposed is rejected:
// the tool-face reduction only exists when the model registry is separate.
// Nothing is registered on failure.
func Connect(ctx context.Context, source, exposed *tool.Registry, cfg Config, opts ...Option) (*CodeMode, error) {
	return connectWithRuntime(ctx, source, exposed, cfg, hostRuntime{}, opts...)
}

func connectWithRuntime(_ context.Context, source, exposed *tool.Registry, cfg Config, runtime hostRuntime, opts ...Option) (*CodeMode, error) {
	if source == nil || exposed == nil {
		return nil, fmt.Errorf("codemode source and exposed registries must not be nil")
	}
	if source == exposed {
		return nil, fmt.Errorf("codemode source and exposed must be different registries (D0)")
	}
	opt, err := resolveOptions(opts)
	if err != nil {
		return nil, err
	}
	if opt.background && cfg.MaxLiveRuns == 0 {
		cfg.MaxLiveRuns = DefaultBackgroundMaxLiveRuns
	}
	rc, err := resolveConfig(cfg)
	if err != nil {
		return nil, err
	}
	bg, err := newBackgroundState(opt, cfg, rc)
	if err != nil {
		return nil, err
	}
	if runtime.Clock == nil {
		runtime.Clock = systemClock{}
	}
	exec := opt.executor
	if exec == nil {
		exec = NewGojaExecutor()
	}
	if opt.executorDiscovery {
		switch exec.(type) {
		case *GojaExecutor, *SubprocessExecutor:
		default:
			discovery, ok := exec.(DiscoveryExecutor)
			if !ok {
				return nil, fmt.Errorf("codemode executor does not implement DiscoveryExecutor")
			}
			exec = optedDiscoveryExecutor{discovery}
		}
	}
	m := &CodeMode{
		source:                source,
		exposed:               exposed,
		executor:              exec,
		cfg:                   rc,
		runtime:               runtime,
		bg:                    bg,
		name:                  opt.name,
		approval:              opt.approval,
		outerApprovalRequired: opt.approvalReq,
		filter:                opt.filter,
		residentRank:          newResidentRank(opt.resident),
		observer:              opt.observer,
		live:                  make(map[*execution]struct{}),
		approvalSlot:          make(chan struct{}, 1),
		obsQueue:              make(chan CallEvent, 1024),
	}
	if runtime.Events != nil {
		m.lifeWG.stats = &joinStats{}
		if bg != nil {
			bg.operations.stats = &joinStats{}
			bg.supervisors.stats = &joinStats{}
		}
	}
	// capability gates: requested guest limits on a backend that does
	// not declare the domain fail construction.
	profile := exec.Profile()
	if rc.guestSteps > 0 && !profile.GuestStepLimit {
		return nil, fmt.Errorf("codemode guest steps configured but backend %q does not declare GuestStepLimit", profile.Backend)
	}
	if rc.guestMemoryBytes > 0 && !profile.GuestMemoryBytes {
		return nil, fmt.Errorf("codemode guest memory configured but backend %q does not declare GuestMemoryBytes", profile.Backend)
	}
	gen, err := m.buildGeneration()
	if err != nil {
		return nil, err
	}
	wrapper := &runCodeTool{mode: m, gen: gen}
	if _, exists := exposed.Get(m.name); exists {
		return nil, fmt.Errorf("codemode tool %q already registered", m.name)
	}
	if bg != nil {
		bg.wait.mode = m
		if _, exists := exposed.Get(bg.wait.name); exists {
			return nil, fmt.Errorf("codemode tool %q already registered", bg.wait.name)
		}
	}
	if opt.autoRefresh {
		m.autoRefresh = newAutoRefreshState()
	}
	if err := exposed.Register(wrapper); err != nil {
		return nil, fmt.Errorf("register %s: %w", m.name, err)
	}
	if bg != nil {
		m.reach("before_wait_register", "")
		if err := exposed.Register(bg.wait); err != nil {
			m.unregisterOwned(m.name, wrapper)
			return nil, fmt.Errorf("register %s: %w", bg.wait.name, err)
		}
		bg.expiryWG.Go(m.expiryLoop)
	}
	m.owned = wrapper
	m.obsWG.Add(1)
	go m.observeLoop()
	if a := m.autoRefresh; a != nil {
		m.reach("before_auto_refresh_start", "")
		go m.autoRefreshLoop(a)
	}
	return m, nil
}

// newResidentRank maps every WithResidentTools name to its position; the first
// occurrence wins. Names absent from the source are kept, so a tool registered
// later still takes its resident position on the next Refresh.
func newResidentRank(names []string) map[string]int {
	if len(names) == 0 {
		return nil
	}
	rank := make(map[string]int, len(names))
	for i, name := range names {
		if _, dup := rank[name]; !dup {
			rank[name] = i
		}
	}
	return rank
}

// buildGeneration lists source, applies the filter, marshals each schema via
// the public codec, renders the API document and assembles the bounded
// description. It runs under lifecycleMu (Connect or Refresh).
func (m *CodeMode) buildGeneration() (*generation, error) {
	infos := m.source.List()
	instructions, discover := discoveryInstructions(m.executor)
	var candidates []tool.ToolInfo
	var descs []ToolDescriptor
	allow := make(map[string]bool, len(infos))
	fp := make(map[string]string, len(infos))
	for _, info := range infos {
		if m.filter != nil && !m.filter[info.Name] {
			continue
		}
		if info.Name == m.name || (m.bg != nil && info.Name == m.bg.wait.name) {
			continue // never expose a same-named source tool over the wrapper
		}
		if handle, ok := m.source.Get(info.Name); ok {
			if isCodeModeWrapper(handle) {
				continue // never expose any codemode wrapper to scripts
			}
		}
		schemaBytes, err := json.Marshal(info.Parameters)
		if err != nil {
			return nil, fmt.Errorf("marshal parameters of tool %q: %w", info.Name, err)
		}
		descs = append(descs, ToolDescriptor{
			Name:        info.Name,
			Description: info.Description,
			InputSchema: schemaBytes,
		})
		allow[info.Name] = true
		fp[info.Name] = string(schemaBytes)
		if discover {
			candidates = append(candidates, info)
		}
	}
	misses := m.residentMisses(infos, allow)
	if discover {
		gen, err := m.buildDiscoveryGeneration(descs, candidates, allow, fp, instructions)
		if err != nil {
			return nil, err
		}
		gen.residentMisses = misses
		return gen, nil
	}
	docs, err := m.executor.RenderAPI(descs)
	if err != nil {
		return nil, fmt.Errorf("render API: %w", err)
	}
	profile := m.executor.Profile()
	version := fmt.Sprintf("gen-%d", m.genSeq.Add(1))
	description, err := m.assembleDescription(version, profile, docs, descs)
	if err != nil {
		return nil, err
	}
	sort.Slice(descs, func(i, j int) bool { return descs[i].Name < descs[j].Name })
	return &generation{
		version:        version,
		tools:          descs,
		allowSet:       allow,
		paramsFP:       fp,
		docs:           docs,
		description:    description,
		profile:        profile,
		residentMisses: misses,
	}, nil
}

// ResidentMissReason explains why a WithResidentTools name did not become
// resident in a published generation.
type ResidentMissReason string

const (
	// ResidentNotInSource marks a name the source registry does not hold.
	ResidentNotInSource ResidentMissReason = "not_in_source"
	// ResidentFiltered marks a name WithToolFilter removed.
	ResidentFiltered ResidentMissReason = "filtered"
	// ResidentWrapper marks a name the wrapper guards excluded: the outer
	// tool's own name, the wait tool's name, or another codemode wrapper.
	ResidentWrapper ResidentMissReason = "wrapper"
)

// ResidentMiss is one WithResidentTools name that is not resident, with the
// reason it was left out.
type ResidentMiss struct {
	Name   string
	Reason ResidentMissReason
}

// residentMisses lists the resident names that never reached the catalog,
// sorted by name and deduplicated. It reads the infos snapshot and the allow
// set the loop just built, never a second source.List(): a tool removed
// between two reads would otherwise be reported as missing while inlined.
func (m *CodeMode) residentMisses(infos []tool.ToolInfo, allow map[string]bool) []ResidentMiss {
	if len(m.residentRank) == 0 {
		return nil
	}
	inSource := make(map[string]bool, len(infos))
	for _, info := range infos {
		inSource[info.Name] = true
	}
	names := make([]string, 0, len(m.residentRank))
	for name := range m.residentRank {
		names = append(names, name)
	}
	sort.Strings(names)
	var out []ResidentMiss
	for _, name := range names {
		switch {
		case !inSource[name]:
			out = append(out, ResidentMiss{Name: name, Reason: ResidentNotInSource})
		case allow[name]:
			// In the catalog: either inlined, or the resident budget check
			// refused the generation.
		case m.filter != nil && !m.filter[name]:
			out = append(out, ResidentMiss{Name: name, Reason: ResidentFiltered})
		default:
			out = append(out, ResidentMiss{Name: name, Reason: ResidentWrapper})
		}
	}
	return out
}

// ResidentMisses returns the WithResidentTools names that did not become
// resident in the published generation, with their reasons, sorted by name.
// It is empty when the option is unset. Refresh recomputes it.
func (m *CodeMode) ResidentMisses() []ResidentMiss {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	return slices.Clone(m.owned.gen.residentMisses)
}

// assembleDescription builds the run_code Description within
// DescriptionBudget (runes). Overflow is a hard error, never a silent
// truncation that would hide declarations from the model.
func (m *CodeMode) assembleDescription(version string, p ExecutorProfile, docs APIDocument, descs []ToolDescriptor) (string, error) {
	var b strings.Builder
	m.writeDescriptionPreamble(&b, p)
	fmt.Fprintf(&b, "Catalog %s. Tools exposed: %d. Declarations follow.\n", version, len(descs))
	if len(docs.Diagnostics) > 0 {
		fmt.Fprintf(&b, "Declaration notes: %d schema constructs are degraded (kept conservative, originals preserved).\n", len(docs.Diagnostics))
	}
	b.WriteString(docs.Instructions)
	b.WriteString("\n")
	b.WriteString(docs.Declarations)
	out := b.String()
	total := utf8.RuneCountInString(out) + m.waitDescriptionRunes()
	if total > m.cfg.descriptionBudget {
		return "", &descriptionBudgetError{needed: int64(total), limit: int64(m.cfg.descriptionBudget)}
	}
	return out, nil
}

func (m *CodeMode) writeDescriptionPreamble(b *strings.Builder, p ExecutorProfile) {
	fmt.Fprintf(b, "Executes a %s script against the business tools. %s\n", p.Language, p.EntrySyntax)
	b.WriteString("Call business tools inside the script via tools[\"name\"]({json object args}); each call returns a Promise of {value, content, data?, images?, status?}. Intermediate results stay in the script; only the script's return value (plus images you explicitly pass to output(value, images)) is shown to the conversation. Prefer output(value, imageRefs) for images; console.log accepts strings only.\n")
	b.WriteString("Recoverable call failures reject the promise with {kind, message, result?}; catch them to branch. Tool names map exactly: tools[\"exact-registered-name\"].\n")
	if m.bg != nil {
		fmt.Fprintf(b, "After %s of observation the same script can continue in the background. Use %s with its run_id; the %s total execution deadline never renews. Replies include only new console output and the terminal value/images when available.\n", m.bg.yield, m.bg.wait.name, m.cfg.wallClock)
	}
}

func (m *CodeMode) waitDescriptionRunes() int {
	if m.bg != nil {
		return utf8.RuneCountInString(m.bg.wait.description)
	}
	return 0
}

type descriptionBudgetError struct {
	needed   int64
	limit    int64
	headOnly bool
	resident bool
}

func (e *descriptionBudgetError) Error() string {
	switch {
	case e.resident:
		return fmt.Sprintf(
			"codemode resident tools need %d runes, over the %d-rune budget (shrink WithResidentTools or raise DescriptionBudget)",
			e.needed, e.limit,
		)
	case e.headOnly:
		return fmt.Sprintf("codemode description head needs %d runes, over the %d-rune budget (increase DescriptionBudget)", e.needed, e.limit)
	default:
		return fmt.Sprintf(
			"codemode description needs %d runes, over the %d-rune budget (WithToolFilter or a larger DescriptionBudget required)",
			e.needed, e.limit,
		)
	}
}

// Name returns the outer tool name this instance owns.
func (m *CodeMode) Name() string { return m.name }

// ToolInfo returns the model-facing Info of the currently published wrapper.
func (m *CodeMode) ToolInfo() tool.ToolInfo {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	return m.owned.Info()
}

// CatalogVersion returns the current generation version: the exact string a
// run_code call must carry in catalog_version.
func (m *CodeMode) CatalogVersion() string {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	return m.owned.gen.version
}

// Refresh publishes a new generation atomically: build g2 fully, verify we
// still own the wrapper name, then Replace — the single publication point.
// Executions started on g1 keep g1's allow-set and declarations.
func (m *CodeMode) Refresh() error {
	_, err := m.refresh()
	return err
}

func (m *CodeMode) refresh() (string, error) {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	if m.closed.Load() {
		return "codemode is closed", fmt.Errorf("codemode is closed")
	}
	old := m.owned
	gen, err := m.buildGeneration()
	if err != nil {
		if _, ok := err.(*descriptionBudgetError); ok {
			return "catalog exceeds DescriptionBudget", err
		}
		return "catalog build failed", err
	}
	wrapper := &runCodeTool{mode: m, gen: gen}
	current, ok := m.exposed.Get(m.name)
	if !ok || current != tool.Tool(old) {
		return "wrapper ownership lost before Replace",
			fmt.Errorf("codemode ownership lost for %q (replaced or removed externally)", m.name)
	}
	m.reach("before_refresh_replace", "")
	if err := m.exposed.Replace(wrapper); err != nil {
		return "wrapper Replace failed", fmt.Errorf("replace %s: %w", m.name, err)
	}
	m.reach("after_refresh_replace_before_get", "")
	// Post-publication verification: the registry has no CAS, so a concurrent
	// external Replace after ours is possible; hosts must serialize Refresh
	// with external mutations (documented contract). The re-check shrinks the
	// detection window to immediately after publication.
	if current, ok := m.exposed.Get(m.name); !ok || current != tool.Tool(wrapper) {
		return "wrapper ownership lost after Replace",
			fmt.Errorf("codemode ownership lost for %q immediately after Replace (replaced or removed externally)", m.name)
	}
	m.owned = wrapper
	return "", nil
}

func (m *CodeMode) notifyAutoRefresh() {
	a := m.autoRefresh
	if a == nil || m.closed.Load() {
		return
	}
	m.reach("before_auto_refresh_notify_send", "")
	select {
	case a.request <- struct{}{}:
	default:
	}
}

func (m *CodeMode) autoRefreshLoop(a *autoRefreshState) {
	defer close(a.done)
	for {
		select {
		case <-a.stop:
			return
		case <-a.request:
		}
		if m.closed.Load() {
			return
		}

		timer := m.timer(autoRefreshWindow, "auto_refresh_timer_created", "")
		select {
		case <-a.stop:
			timer.Stop()
			return
		case <-timer.C():
		}
		if m.closed.Load() {
			return
		}

		// Merge at most one token pending when expiry is handled.
		select {
		case <-a.request:
		default:
		}
		m.reach("before_auto_refresh", "")
		m.runAutoRefresh()
		m.reach("after_auto_refresh_attempt", "")
	}
}

func (m *CodeMode) runAutoRefresh() {
	defer func() {
		if recover() != nil {
			m.emitRefreshFailed("catalog refresh panicked")
		}
	}()
	note, err := m.refresh()
	if err != nil {
		m.emitRefreshFailed(note)
	}
}

func (m *CodeMode) emitRefreshFailed(note string) {
	m.emit(CallEvent{Tool: m.name, State: CallRefreshFailed, Note: note})
}

// Snapshot reports executions still under supervision and observer drops.
type Snapshot struct {
	LiveRuns           int
	HostOutstanding    int
	DeliveriesInFlight int
	VMsNotExited       int
	DroppedEvents      uint64
	BackgroundRuns     int
	RetainedResults    int
}

// Snapshot summarizes supervised state; it is a UI signal, not an audit log.
func (m *CodeMode) Snapshot() Snapshot {
	m.liveMu.Lock()
	live := len(m.live)
	var host, deliveries, vmNotExited int
	var background, retained int
	for e := range m.live {
		host, deliveries, vmNotExited = host+e.hostOutstandingSnapshot(), deliveries+e.deliveriesSnapshot(), vmNotExited+e.vmNotExitedSnapshot()
		if e.record != nil {
			e.mu.Lock()
			if e.record.transferred {
				background++
			}
			e.mu.Unlock()
		}
	}
	if m.bg != nil {
		m.expireLocked(m.runtime.Clock.Now())
		for _, r := range m.bg.records {
			r.mu.Lock()
			if r.terminal != nil {
				retained++
			}
			r.mu.Unlock()
		}
	}
	m.liveMu.Unlock()
	return Snapshot{
		LiveRuns:           live,
		HostOutstanding:    host,
		DeliveriesInFlight: deliveries,
		VMsNotExited:       vmNotExited,
		DroppedEvents:      m.dropped.Load(),
		BackgroundRuns:     background,
		RetainedResults:    retained,
	}
}

// Close is a graceful drain: close the global admission gate, request
// every supervised execution to stop, wait for all VMs, host workers and the
// observer to exit for real, then unregister the wrapper after an identity
// check. Close has no timeout guarantee and never reports success with work
// outstanding; a blocked host tool or approval callback delays it.
func (m *CodeMode) Close() {
	m.closeOnce.Do(func() {
		m.lifecycleMu.Lock()
		m.admissionMu.Lock()
		m.closed.Store(true)
		m.admissionMu.Unlock()
		wrapper := m.owned
		a := m.autoRefresh
		if a != nil {
			close(a.stop)
		}
		m.lifecycleMu.Unlock()
		m.reach("close_gate_closed", "")

		m.liveMu.Lock()
		live := make([]*execution, 0, len(m.live))
		for e := range m.live {
			live = append(live, e)
		}
		m.liveMu.Unlock()
		for _, e := range live {
			e.requestStop(FailureCancelled, "codemode closed")
		}
		m.reach("before_live_join", "")
		m.lifeWG.Wait()
		m.reach("after_live_join", "")
		if m.bg != nil {
			m.reach("before_supervisors_join", "")
			m.bg.supervisors.Wait()
			m.reach("before_operations_join", "")
			m.bg.operations.Wait()
			close(m.bg.expiryStop)
			m.bg.expiryWG.Wait()
			m.liveMu.Lock()
			clear(m.bg.records)
			m.liveMu.Unlock()
			m.unregisterOwned(m.bg.wait.name, m.bg.wait)
		}

		if a != nil {
			<-a.done
			m.reach("auto_refresh_joined", "")
		}
		m.unregisterOwned(m.name, wrapper)
		// After lifeWG the supervision paths are done emitting; exclude any
		// straggler send before closing so no emit can hit a closed channel.
		m.reach("before_observer_close", "")
		m.obsMu.Lock()
		m.obsClose = true
		close(m.obsQueue)
		m.obsMu.Unlock()
		m.obsWG.Wait()
	})
}

func (m *CodeMode) unregisterOwned(name string, wrapper tool.Tool) {
	if current, ok := m.exposed.Get(name); ok && current == wrapper {
		m.exposed.Unregister(name)
	}
}

func isCodeModeWrapper(t tool.Tool) bool {
	switch t.(type) {
	case *runCodeTool, *waitCodeTool:
		return true
	default:
		return false
	}
}

// observeLoop drains the bounded observer queue on one worker; overflow is
// counted, callbacks never block execution paths, a panicking callback is
// recorded and stops this observer.
func (m *CodeMode) observeLoop() {
	defer m.obsWG.Done()
	if m.observer == nil {
		// even with no observer, drain the queue so emit never blocks and drops
		// stay counted: a nil observer must not turn every event into a panic.
		for range m.obsQueue {
			m.dropped.Add(1)
		}
		return
	}
	dead := false
	for ev := range m.obsQueue {
		if dead {
			// The callback panicked once and stopped consuming: keep draining
			// and counting so emit never blocks and drops stay accurate.
			m.dropped.Add(1)
			continue
		}
		if m.deliverEvent(ev) {
			dead = true
			m.dropped.Add(1)
		}
	}
}

// deliverEvent invokes the observer once; a panicking callback stops this
// observer permanently and is counted as a drop, so it can never take down
// execution or supervision paths.
func (m *CodeMode) deliverEvent(ev CallEvent) (panicked bool) {
	defer func() {
		if recover() != nil {
			m.dropped.Add(1)
			panicked = true
		}
	}()
	m.observer(ev)
	return false
}

// emit queues one metadata event with a monotonic sequence number. The
// obsMu section excludes the Close-time close of the queue; queue-full
// drops are counted, never blocking.
func (m *CodeMode) emit(ev CallEvent) {
	m.obsMu.Lock()
	if m.obsClose {
		m.obsMu.Unlock()
		m.dropped.Add(1)
		return
	}
	ev.Seq = m.seq.Add(1)
	select {
	case m.obsQueue <- ev:
		m.obsMu.Unlock()
	default:
		m.obsMu.Unlock()
		m.dropped.Add(1)
	}
}

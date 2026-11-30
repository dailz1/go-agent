package codemode

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/dailz1/go-agent/tool"
)

type backgroundState struct {
	lifetime   context.Context
	yield      time.Duration
	retention  time.Duration
	maxRecords int
	nonce      string
	wait       *waitCodeTool

	records     map[string]*runRecord // guarded by liveMu, before runRecord.mu
	operations  joinGroup
	supervisors joinGroup
	expiryWG    sync.WaitGroup
	expiryStop  chan struct{}
	expiryWake  chan struct{}
}

func newBackgroundState(opt option, cfg Config, rc resolvedConfig) (*backgroundState, error) {
	if !opt.background {
		if cfg.YieldAfter != 0 || cfg.ResultRetention != 0 || cfg.MaxRunRecords != 0 {
			return nil, fmt.Errorf("codemode background budgets require WithBackground")
		}
		return nil, nil
	}
	if cfg.YieldAfter == 0 {
		cfg.YieldAfter = DefaultYieldAfter
	}
	if cfg.YieldAfter < time.Millisecond || cfg.YieldAfter%time.Millisecond != 0 {
		return nil, fmt.Errorf("codemode YieldAfter must be a positive whole number of milliseconds")
	}
	if cfg.ResultRetention == 0 {
		cfg.ResultRetention = DefaultResultRetention
	}
	if cfg.ResultRetention < 0 {
		return nil, fmt.Errorf("codemode ResultRetention must not be negative")
	}
	if cfg.MaxRunRecords == 0 {
		cfg.MaxRunRecords = DefaultMaxRunRecords
	}
	if cfg.MaxRunRecords < rc.maxLiveRuns {
		return nil, fmt.Errorf("codemode MaxRunRecords must be at least MaxLiveRuns")
	}
	if rc.outputBytes < 4<<10 {
		return nil, fmt.Errorf("codemode background OutputBytes must be at least 4096")
	}
	w := &waitCodeTool{
		name: opt.waitName, maxWait: cfg.YieldAfter,
		description: fmt.Sprintf("Observe the same background script started by %s. Only one ordinary wait per run (wait_ms: 0 to %d, default %d). terminate=true bypasses that slot and requests a stop immediately without delivering output. The %s total wall clock never renews. Unread terminal results expire after %s; after delivery and real exit they may disappear immediately. Handles cannot survive instance restart; do not automatically resubmit. The first hard fault interrupts this Agent run; a later wait may report the retained failure.", opt.name, cfg.YieldAfter.Milliseconds(), cfg.YieldAfter.Milliseconds(), rc.wallClock, cfg.ResultRetention),
	}
	schema, err := json.Marshal(w.Info().Parameters)
	if err != nil || len(schema) > 2<<10 {
		return nil, fmt.Errorf("codemode wait schema exceeds its 2048-byte budget: %v", err)
	}
	return &backgroundState{
		lifetime: opt.lifetime, yield: cfg.YieldAfter, retention: cfg.ResultRetention,
		maxRecords: cfg.MaxRunRecords, nonce: newNonce(), wait: w,
		records: make(map[string]*runRecord), expiryStop: make(chan struct{}), expiryWake: make(chan struct{}, 1),
	}, nil
}

func newNonce() string {
	var nonce [16]byte
	// crypto/rand.Read fills the buffer or fails irrecoverably.
	_, _ = rand.Read(nonce[:])
	return hex.EncodeToString(nonce[:])
}

// Live executions share this mutex with their record so stop, publication,
// and observation commits agree. After publication and real exit the
// record detaches from the execution and retains only bounded payload.
type runRecord struct {
	id, generation string
	started        time.Time
	mu             sync.Mutex
	execution      *execution
	change         chan struct{}
	version        uint64
	observing      bool
	transferred    bool
	cursor         int
	realExit       bool
	published      bool
	delivered      bool
	expires        time.Time
	terminal       *terminalPayload
	cause          *runFailure
	hard           error
	hardDelivered  bool
}

func (r *runRecord) changedLocked() {
	r.version++
	close(r.change)
	r.change = make(chan struct{})
}

// admitBackground atomically reserves both slots and registers all work
// that may outlive admission, before allowing Close to begin joining.
func (t *runCodeTool) admitBackground(ctx context.Context, code string) (*tool.ToolResult, error) {
	m, bg := t.mode, t.mode.bg
	r := &runRecord{
		id: "cm-" + bg.nonce + "-" + newNonce(), generation: t.gen.version,
		change: make(chan struct{}), observing: true,
	}
	m.admissionMu.Lock()
	if m.closed.Load() {
		m.admissionMu.Unlock()
		return waitError("codemode_closed", "CodeMode is closed.", ""), nil
	}
	if ctx.Err() != nil || bg.lifetime.Err() != nil {
		m.admissionMu.Unlock()
		return waitError("cancelled", "The caller or background lifetime is cancelled.", ""), nil
	}
	m.liveMu.Lock()
	now := m.runtime.Clock.Now()
	next := m.expireLocked(now)
	if len(m.live) >= m.cfg.maxLiveRuns {
		m.liveMu.Unlock()
		m.admissionMu.Unlock()
		return waitError("busy", "All live execution slots are occupied; wait for or stop an existing run.", ""), nil
	}
	if len(bg.records) >= bg.maxRecords {
		m.liveMu.Unlock()
		m.admissionMu.Unlock()
		var retry *int64
		if !next.IsZero() {
			ms := next.Sub(now).Milliseconds()
			retry = &ms
		}
		return jsonReply(struct {
			Status string     `json:"status"`
			Error  runFailure `json:"error"`
			Retry  *int64     `json:"retry_after_ms"`
		}{"unavailable", runFailure{"result_capacity", "All result record slots are occupied."}, retry}, nil, true), nil
	}
	r.started = now
	e := m.newExecution(t, ctx, m.runtime.Clock.NewTimer(m.cfg.wallClock), r)
	m.live[e] = struct{}{}
	bg.records[r.id] = r
	m.lifeWG.Add(1)
	bg.operations.Add(1)
	bg.supervisors.Add(1)
	m.liveMu.Unlock()
	m.admissionMu.Unlock()
	defer m.operationDone(r.id)
	m.reach("operation_registered", r.id)
	m.reach("wall_timer_created", r.id)
	e.start(t, code)
	go e.superviseBackground()
	return m.observe(ctx, r, pinnedResult{}, r.started.Add(bg.yield), true)
}

func (m *CodeMode) operationDone(id string) {
	m.reach("operation_done", id)
	m.bg.operations.Done()
}

func (m *CodeMode) expiryChanged() {
	select {
	case m.bg.expiryWake <- struct{}{}:
	default:
	}
}

// expireLocked expires payloads and returns the earliest timed release of
// a record slot (only real-exited records can release by time alone).
func (m *CodeMode) expireLocked(now time.Time) (nextRelease time.Time) {
	for id, r := range m.bg.records {
		r.mu.Lock()
		if r.terminal != nil && !now.Before(r.expires) {
			r.terminal, r.hard = nil, nil
			m.emit(CallEvent{ExecID: id, Generation: r.generation, State: CallResultExpired})
		}
		if m.reclaimLocked(r) {
			r.mu.Unlock()
			continue
		}
		if r.realExit && r.terminal != nil && (nextRelease.IsZero() || r.expires.Before(nextRelease)) {
			nextRelease = r.expires
		}
		r.mu.Unlock()
	}
	return nextRelease
}

// reclaimLocked requires both ledger and record locks. A pointer already
// pinned by an operation remains valid even after removal from the map.
func (m *CodeMode) reclaimLocked(r *runRecord) bool {
	if r.realExit && r.published && (r.delivered || r.terminal == nil) && m.bg.records[r.id] == r {
		delete(m.bg.records, r.id)
		r.terminal, r.hard = nil, nil
		return true
	}
	return false
}

func (m *CodeMode) expiryLoop() {
	for {
		m.liveMu.Lock()
		m.expireLocked(m.runtime.Clock.Now())
		var next time.Time
		for _, r := range m.bg.records {
			r.mu.Lock()
			if r.terminal != nil && (next.IsZero() || r.expires.Before(next)) {
				next = r.expires
			}
			r.mu.Unlock()
		}
		m.liveMu.Unlock()
		select {
		case <-m.bg.expiryStop:
			return
		default:
		}
		var timer hostTimer
		var tick <-chan time.Time
		if !next.IsZero() {
			timer = m.timer(next.Sub(m.runtime.Clock.Now()), "expiry_timer_created", "")
			tick = timer.C()
			if !m.runtime.Clock.Now().Before(next) {
				timer.Stop()
				continue
			}
		}
		select {
		case <-m.bg.expiryStop:
			if timer != nil {
				timer.Stop()
			}
			return
		case <-m.bg.expiryWake:
		case <-tick:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

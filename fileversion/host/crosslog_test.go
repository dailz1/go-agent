package host

// The cross-log assertions of the redirect contract (section 4 and the
// crash matrix rows 4, 5 and 8 of section 5) over a modeled DurableStore.
//
// The model sits behind the existing DurableStore interface in front of the
// real JSONL backend, which lives in a directory the test controls. The
// model decides the durability verdict of a SyncThreadRecord in three
// separately injectable steps, in the order a filesystem reaches the disk:
// the session file, its immediate directory, and every ancestor directory up
// to the root. A failing step answers before the real sync runs, so the
// record stays unconfirmed. A step that passes lets the real backend sync;
// the model then remembers the file length every confirmed record reached.
// crash(lost) cuts every thread file back to that length, which is what a
// power loss does to a complete but unsynced row; crash(false) keeps it.
//
// Every case is paired with the real backend by construction: the records
// the model confirms are the records the JSONL store synced in its
// directory, and the reopen after a crash reads the same files back.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/store"
	"github.com/dailz1/go-agent/tool"
)

// syncFault names the step whose failure a case injects.
type syncFault string

const (
	faultNone     syncFault = ""
	faultFile     syncFault = "file"
	faultDir      syncFault = "dir"
	faultAncestor syncFault = "ancestor"
)

// modeledStore is the DurableStore with the three durability steps.
type modeledStore struct {
	DurableStore
	dir       string
	fault     syncFault
	durable   map[string]int64
	synced    []store.Record
	trace     *trace
	ancestors []string
}

var errSyncFault = errors.New("crosslog: injected sync failure")

// beforeSync, when set, runs before the modeled steps of one record and may
// cut the caller: the record is complete in the log and nothing synced it.
var beforeSync func(rec store.Record) error

func threadFile(dir, thread string) string { return filepath.Join(dir, thread+".jsonl") }

// SyncThreadRecord runs the modeled steps first and the real sync last.
func (m *modeledStore) SyncThreadRecord(ctx context.Context, thread string, rec store.Record) error {
	if beforeSync != nil {
		if err := beforeSync(rec); err != nil {
			return err
		}
	}
	path := threadFile(m.dir, thread)
	steps := []struct {
		name syncFault
		fn   func() error
	}{
		{faultFile, func() error {
			if _, err := os.Stat(path); err != nil {
				return err
			}
			return nil
		}},
		{faultDir, func() error { return os.MkdirAll(filepath.Dir(path), 0o700) }},
		{faultAncestor, func() error {
			for d := filepath.Dir(path); ; d = filepath.Dir(d) {
				m.ancestors = append(m.ancestors, d)
				if filepath.Dir(d) == d {
					break
				}
			}
			return nil
		}},
	}
	for _, step := range steps {
		if step.name == m.fault {
			m.trace.add("fault:" + string(step.name))
			return errSyncFault
		}
		if err := step.fn(); err != nil {
			return err
		}
	}
	if err := m.DurableStore.SyncThreadRecord(ctx, thread, rec); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	m.durable[thread] = info.Size()
	m.synced = append(m.synced, rec)
	m.trace.add("sync:" + rec.ID)
	return nil
}

// crash ends the incarnation: with lost, every thread file is cut back to
// the length its last confirmed record reached; without it, the files keep
// their complete but unsynced rows.
func (m *modeledStore) crash(lost bool) error {
	if !lost {
		return nil
	}
	entries, err := os.ReadDir(m.dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		thread := strings.TrimSuffix(e.Name(), ".jsonl")
		if err := os.Truncate(filepath.Join(m.dir, e.Name()), m.durable[thread]); err != nil {
			return err
		}
	}
	return nil
}

// newModeled wraps a raw store with the model of one fault.
func newModeled(raw DurableStore, fault syncFault) *modeledStore {
	return &modeledStore{DurableStore: raw, fault: fault, durable: map[string]int64{}, trace: &trace{}}
}

func (m *modeledStore) setDir(dir string) { m.dir = filepath.Join(dir, "threads") }

// Close closes the real backend underneath, as the death of the process
// closes it.
func (m *modeledStore) Close() error {
	if c, ok := m.DurableStore.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

func countKindOfRecords(entries []fileversion.RecordEntry, kind string) int {
	n := 0
	for _, e := range entries {
		if e.Kind == kind {
			n++
		}
	}
	return n
}

func hasDecision(report RecoveryReport, kind string) bool {
	for _, d := range report.Decisions {
		if d.Kind == kind {
			return true
		}
	}
	return false
}

func confirmedKind(records []store.Record, kind string) bool {
	for _, rec := range records {
		if rec.Kind == kind {
			return true
		}
	}
	return false
}

func runCancelledRows(t *testing.T, f *redirectFixture) int {
	t.Helper()
	n := 0
	for _, record := range f.history(t) {
		if record.Kind == store.KindRunCancelled {
			n++
		}
	}
	return n
}

// TestCrossLogOrderingMatrix is the cross-log matrix: for the settlement
// (cancel) and the delivery (notice), every sync step fails once, and the
// two unsynced-row cases run with the row lost and with it surviving.
func TestCrossLogOrderingMatrix(t *testing.T) {
	faults := []syncFault{faultNone, faultFile, faultDir, faultAncestor}
	for _, fault := range faults {
		t.Run("cancel/"+stringOr(fault, "ok"), func(t *testing.T) {
			var modeled *modeledStore
			f := newRedirectFixture(t, func(raw DurableStore) DurableStore {
				modeled = newModeled(raw, fault)
				return modeled
			})
			modeled.setDir(f.store)
			_, _ = f.start(t, "crosslog-cancel")
			status, err := f.redirectIn(t.Context(), t)
			confirmed := countKind(f.records(t), "redirect_confirmed")
			switch fault {
			case faultNone:
				requireDone(t, status, err)
				assertProjectAckAfterSessionSync(t, f.trace.list(), "seam:S", confirmed, 1)
				if len(modeled.synced) == 0 || modeled.durable["th-1"] == 0 {
					t.Fatalf("the model confirmed nothing: %v %v", modeled.synced, modeled.durable)
				}
			default:
				requireReport(t, status, err, ReportSettlementUnconfirmed, fileversion.ErrRedirectSettlementUnconfirmed)
				if confirmed != 0 || f.state(t).Stage != fileversion.RedirectStageP {
					t.Fatalf("the project advanced past an unconfirmed %s sync: confirmed=%d stage=%s", fault, confirmed, f.state(t).Stage)
				}
				if modeled.trace.count("fault:") != 1 || f.trace.count("seam:S") != 0 {
					t.Fatalf("the lane reached S or skipped the injected step: model %v lane %v", modeled.trace.list(), f.trace.list())
				}
				if !slicesContainsKind(kinds(f.history(t)), store.KindRunCancelled) {
					t.Fatal("the run_cancelled row is not complete in the session log")
				}
			}
		})
		t.Run("notice/"+stringOr(fault, "ok"), func(t *testing.T) {
			previous := wrapDurableStore
			var modeled *modeledStore
			wrapDurableStore = func(raw DurableStore) DurableStore {
				modeled = &modeledStore{DurableStore: raw, fault: fault, durable: map[string]int64{}, trace: &trace{}}
				return modeled
			}
			n := newNoticeFixture(t)
			wrapDurableStore = previous
			modeled.setDir(n.store)
			report, err := n.session.DeliverPending(t.Context())
			if err != nil {
				t.Fatalf("DeliverPending: %v", err)
			}
			acks := countKind(noticeRecords(t, n), "outbox_ack")
			switch fault {
			case faultNone:
				if len(report.Delivered) != 2 || report.Blocked != nil || acks != 2 {
					t.Fatalf("the delivery reported %+v with %d acknowledgements, want two notices and two acks", report, acks)
				}
				if len(modeled.synced) != 2 {
					t.Fatalf("the model confirmed %d rows, want one input_queued per notice", len(modeled.synced))
				}
				for _, rec := range modeled.synced {
					if rec.Kind != store.KindInputQueued {
						t.Fatalf("the confirmed row is a %s, want input_queued", rec.Kind)
					}
				}
			default:
				if report.Blocked == nil || report.Blocked.Reason != fileversion.PauseConfirmationFailed || acks != 0 {
					t.Fatalf("the delivery reported %+v with %d acks after a failed %s sync, want a pause and none", report, acks, fault)
				}
				if modeled.trace.count("fault:") != 1 {
					t.Fatalf("the injected step did not fire exactly once: %v", modeled.trace.list())
				}
			}
		})
	}
	for _, lost := range []bool{false, true} {
		t.Run("cancel/unsynced-row-"+map[bool]string{false: "survives", true: "lost"}[lost], func(t *testing.T) {
			var modeled *modeledStore
			f := newRedirectFixture(t, func(raw DurableStore) DurableStore {
				modeled = newModeled(raw, faultNone)
				return modeled
			})
			modeled.setDir(f.store)
			_, _ = f.start(t, "crosslog-row")
			ctx, cancel := context.WithCancel(context.Background())
			previous := beforeSync
			beforeSync = func(rec store.Record) error {
				if rec.Kind != store.KindRunCancelled {
					return nil
				}
				cancel()
				return context.Canceled
			}
			t.Cleanup(func() { beforeSync = previous })
			_, err := f.redirectIn(ctx, t)
			beforeSync = previous
			if err != nil {
				t.Fatalf("the cut before the row sync returned %v", err)
			}
			path := threadFile(filepath.Join(f.store, "threads"), "th-1")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read the thread file: %v", err)
			}
			if rows := strings.Count(string(data), store.KindRunCancelled); rows != 1 || confirmedKind(modeled.synced, store.KindRunCancelled) {
				t.Fatalf("the settlement left %d complete run_cancelled rows; confirmed=%v: the row is complete and nothing confirmed it", rows, modeled.synced)
			}
			if countKind(f.records(t), "redirect_confirmed") != 0 || f.state(t).Stage != fileversion.RedirectStageP {
				t.Fatalf("the project acknowledged a row no sync confirmed: confirmed=%d stage=%s", countKind(f.records(t), "redirect_confirmed"), f.state(t).Stage)
			}
			// The process dies: its lease, locks and descriptors go with it.
			if err := f.owned.Release(); err != nil {
				t.Fatalf("release the lease of the dead session: %v", err)
			}
			closeDead(t, f.session)
			if err := modeled.crash(lost); err != nil {
				t.Fatalf("crash: %v", err)
			}
			data, err = os.ReadFile(path)
			if err != nil {
				t.Fatalf("read the thread file after the crash: %v", err)
			}
			if rows := strings.Count(string(data), store.KindRunCancelled); (rows == 1) != !lost {
				t.Fatalf("run_cancelled rows after the crash = %d with lost=%t: the unsynced row is lost, the surviving one is found", rows, lost)
			}
			again := reopenRedirectFixture(t, f.sessionFixture)
			report, err := again.session.Recover(t.Context())
			if err != nil {
				t.Fatalf("Recover after the crash: %v", err)
			}

			// What the reopen can do is bounded by the two rows: the
			// surviving row is verified by the original token and the
			// redirect reaches S, where the file save waits for its
			// explicit finish decision; the lost row meets a head that
			// already moved and stays P under a settle decision. Neither
			// case appends a second row or acknowledges the project
			// twice; the finding about the moved head goes to the lane.
			if lost {
				if again.state(t).Stage != fileversion.RedirectStageP || !hasDecision(report, "redirect.settle") || countKind(again.records(t), "redirect_confirmed") != 0 {
					t.Fatalf("lost=true: stage=%s decisions=%v confirmed=%d, want P under a settle decision with no acknowledgement", again.state(t).Stage, report.Decisions, countKind(again.records(t), "redirect_confirmed"))
				}
				if rows := runCancelledRows(t, again); rows != 0 {
					t.Fatalf("lost=true: the refused retry appended %d run_cancelled rows", rows)
				}
				return
			}
			if again.trace.count("settle:") != 1 || again.trace.count("sync:") != 1 {
				t.Fatalf("lost=false: the recovery settled %d times and confirmed %d, want one settle of the original token and one confirmation: %v", again.trace.count("settle:"), again.trace.count("sync:"), again.trace.list())
			}
			if rows := runCancelledRows(t, again); rows != 1 {
				t.Fatalf("lost=false: the thread holds %d run_cancelled rows after the recovery, want exactly the surviving one", rows)
			}
			if confirmed := countKind(again.records(t), "redirect_confirmed"); confirmed != 1 {
				t.Fatalf("lost=false: the recovery confirmed %d times, want once", confirmed)
			}
			if again.state(t).Stage != fileversion.RedirectStageS || !hasDecision(report, "redirect.finish") {
				t.Fatalf("lost=false: the recovery left the redirect at %s with decisions %v, want S under a finish decision", again.state(t).Stage, report.Decisions)
			}
			assertProjectAckAfterSessionSync(t, again.trace.list(), "seam:S", 1, 1)
		})
	}
	t.Run("real-jsonl/records-durable-across-reopen", func(t *testing.T) {
		f := newRedirectFixture(t, nil)
		_, _ = f.start(t, "crosslog-real")
		requireDone(t, f.redirect(t), nil)
		dir := filepath.Join(f.store, "threads")
		before, err := os.ReadFile(threadFile(dir, "th-1"))
		if err != nil {
			t.Fatalf("read the thread file: %v", err)
		}
		if err := f.owned.Release(); err != nil {
			t.Fatalf("release the lease of the dead session: %v", err)
		}
		closeDead(t, f.session)
		again := reopenRedirectFixture(t, f.sessionFixture)
		after, err := os.ReadFile(threadFile(dir, "th-1"))
		if err != nil {
			t.Fatalf("read the thread file after the reopen: %v", err)
		}
		if string(before) != string(after) {
			t.Fatalf("the real backend changed the thread file across the reopen: %d bytes before, %d after", len(before), len(after))
		}
		if countKind(again.records(t), "redirect_confirmed") != 1 {
			t.Fatal("the project acknowledgement did not survive the reopen")
		}
	})
}

// closeDead releases what the death of the process releases: the
// workspace's locks, the project ledger handle and the session store. The
// real backend refuses a second open of the same directory while the first
// store is open, and the copy lock is held as long as the workspace is.
func closeDead(t *testing.T, s *Session) {
	t.Helper()
	if run := s.currentRun(); run != nil {
		run.releaseSeat(t.Context())
	}
	if err := s.workspace.Close(); err != nil {
		t.Fatalf("close the dead workspace: %v", err)
	}
	if c, ok := s.ledger.(io.Closer); ok {
		if err := c.Close(); err != nil {
			t.Fatalf("close the dead ledger handle: %v", err)
		}
	}
	if c, ok := s.store.Store.(io.Closer); ok {
		if err := c.Close(); err != nil {
			t.Fatalf("close the dead backend: %v", err)
		}
	}
	reapUnder(t, filepath.Dir(s.registration.CanonicalPath))
}

// reapUnder closes every descriptor this process still holds below one
// directory, which is what the death of a process does to the locks and
// holder files of its workspace; the kernel releases them with the process.
func reapUnder(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("descriptor accounting unavailable: %v", err)
	}
	root = filepath.Clean(root)
	closed := 0
	for _, e := range entries {
		fd, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		target, err := os.Readlink("/proc/self/fd/" + e.Name())
		if err != nil {
			continue
		}
		target = strings.TrimSuffix(target, " (deleted)")
		if target != root && !strings.HasPrefix(target, root+string(filepath.Separator)) {
			continue
		}
		if err := syscall.Close(fd); err == nil {
			closed++
		}
	}
	if closed == 0 {
		t.Fatalf("the dead session held no descriptor under %s", root)
	}
}

func stringOr(v syncFault, or string) string {
	if v == "" {
		return or
	}
	return string(v)
}

func slicesContainsKind(list []string, kind string) bool {
	for _, k := range list {
		if k == kind {
			return true
		}
	}
	return false
}

// assertProjectAckAfterSessionSync checks the cross-log order: the trace
// shows the session confirmation strictly before the lane reached the
// stage that follows the project acknowledgement, and the project holds
// exactly want acknowledgements.
func assertProjectAckAfterSessionSync(t *testing.T, events []string, stage string, confirmed, want int) {
	t.Helper()
	if confirmed != want {
		t.Fatalf("the project holds %d acknowledgements, want %d", confirmed, want)
	}
	firstSync := -1
	for i, e := range events {
		if strings.HasPrefix(e, "sync:") {
			firstSync = i
			break
		}
	}
	at := -1
	for i, e := range events {
		if e == stage {
			at = i
			break
		}
	}
	if firstSync < 0 || at < 0 || firstSync > at {
		t.Fatalf("the session confirmation does not precede %s: sync at %d, stage at %d, events %v", stage, firstSync, at, events)
	}
}

// reopenRedirectFixture opens a new session over the directories of the
// dead one: the same repository, registry, workspace and session store.
func reopenRedirectFixture(t *testing.T, dead *sessionFixture) *redirectFixture {
	t.Helper()
	f := &redirectFixture{trace: &trace{}, hold: make(chan struct{}), t: t}
	previous := wrapDurableStore
	wrapDurableStore = func(raw DurableStore) DurableStore {
		f.proofs = &cancelStore{redirectProofStore: &redirectProofStore{DurableStore: raw, trace: f.trace}}
		return f.proofs
	}
	owned := dead.ownStore(t, dead.store)
	owned.Store = wrapDurableStore(owned.Store)
	wrapDurableStore = previous
	provider := newRunProvider()
	config := dead.config(owned)
	config.Provider = provider
	config.Approval = func(tool.ToolInfo, json.RawMessage) bool { return true }
	session, err := Open(t.Context(), config)
	if err != nil {
		t.Fatalf("Open after the crash: %v", err)
	}
	t.Cleanup(func() { _ = session.Close(t.Context()) })
	f.runFixture = &runFixture{sessionFixture: dead, session: session, provider: provider, owned: owned}
	f.provider.gate = make(chan struct{})
	previousSettle, previousSeam := settleThread, redirectSeam
	settleThread = func(ctx context.Context, a *agent.Agent, token agent.SettlementToken) error {
		f.trace.add("settle:" + token.RunID)
		f.tokens = append(f.tokens, token)
		return previousSettle(ctx, a, token)
	}
	redirectSeam = func(stage string) { f.trace.add("seam:" + stage) }
	t.Cleanup(func() { settleThread, redirectSeam = previousSettle, previousSeam })
	return f
}

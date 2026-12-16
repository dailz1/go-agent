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

// syncFault names the step whose failure a case injects: the session
// file, its immediate directory, or one ancestor directory by index
// (ancestor 0 is the immediate directory's parent).
type syncFault struct {
	step     string
	ancestor int
}

var (
	faultNone = syncFault{}
	faultFile = syncFault{step: "file"}
	faultDir  = syncFault{step: "dir"}
)

func faultAncestorAt(i int) syncFault { return syncFault{step: "ancestor", ancestor: i} }

func (f syncFault) String() string {
	switch f.step {
	case "":
		return "ok"
	case "ancestor":
		return "ancestor-" + strconv.Itoa(f.ancestor)
	}
	return f.step
}

// modeledStore is the DurableStore with the durability steps and the
// power-loss image of the session domain. The model mirrors what the real
// backend does at each point and decides one thing itself: a thread file's
// bytes are volatile until a SyncThreadRecord confirms them. The names
// follow the kernel's own syncs, which the model performs itself in the
// same order: the file's name is promoted when the file is created (the
// backend syncs its directory at creation), and each ancestor directory's
// name is promoted by the chain SyncThreadRecord walks. A crash undoes
// whatever no sync promoted: bytes are cut back to the confirmed length, a
// file whose name was not promoted is removed, and a directory whose name
// was not promoted is removed with everything below it.
type modeledStore struct {
	DurableStore
	dir       string
	fault     syncFault
	durable   map[string]int64
	entries   map[string]map[string]bool
	synced    []store.Record
	trace     *trace
	ancestors []string

	// skipAncestor is the harness mutation that omits every ancestor
	// directory's sync; it exists so a test can prove the survive cases
	// depend on the chain.
	skipAncestor bool
}

var errSyncFault = errors.New("crosslog: injected sync failure")

// beforeSync, when set, runs before the modeled steps of one record and may
// cut the caller: the record is complete in the log and nothing confirmed it.
var beforeSync func(rec store.Record) error

func threadFile(dir, thread string) string { return filepath.Join(dir, thread+".jsonl") }

// ancestorChain lists the directories from the thread file's directory up
// to the root.
func ancestorChain(path string) []string {
	var chain []string
	for d := filepath.Dir(path); ; d = filepath.Dir(d) {
		chain = append(chain, d)
		if filepath.Dir(d) == d {
			break
		}
	}
	return chain
}

func (m *modeledStore) promoteName(dir, name string) {
	if m.entries[dir] == nil {
		m.entries[dir] = map[string]bool{}
	}
	m.entries[dir][name] = true
}

func syncDirectory(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		_ = d.Close()
		return err
	}
	return d.Close()
}

func syncFileStep(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// Append forwards the append and promotes the file's name the way the
// backend's creation path syncs the file's directory.
func (m *modeledStore) Append(ctx context.Context, thread string, expected int64, records ...store.Record) (int64, error) {
	head, err := m.DurableStore.Append(ctx, thread, expected, records...)
	if err != nil || m.dir == "" {
		return head, err
	}
	m.promoteName(m.dir, thread+".jsonl")
	return head, nil
}

// SyncThreadRecord runs the modeled steps first and the real sync last:
// the bytes, the file's name, then every ancestor from the file's
// directory upward, each one injectable.
func (m *modeledStore) SyncThreadRecord(ctx context.Context, thread string, rec store.Record) error {
	if beforeSync != nil {
		if err := beforeSync(rec); err != nil {
			return err
		}
	}
	path := threadFile(m.dir, thread)
	chain := ancestorChain(path)
	if m.fault.step == "file" {
		m.trace.add("fault:file")
		return errSyncFault
	}
	if err := syncFileStep(path); err != nil {
		return err
	}
	if m.fault.step == "dir" {
		m.trace.add("fault:dir")
		return errSyncFault
	}
	if err := syncDirectory(chain[0]); err != nil {
		return err
	}
	m.promoteName(chain[0], filepath.Base(path))
	for i := 1; i < len(chain); i++ {
		m.ancestors = append(m.ancestors, chain[i])
		if m.fault.step == "ancestor" && m.fault.ancestor == i-1 {
			m.trace.add("fault:" + m.fault.String())
			return errSyncFault
		}
		if !m.skipAncestor {
			if err := syncDirectory(chain[i-1]); err != nil {
				return err
			}
			m.promoteName(chain[i], filepath.Base(chain[i-1]))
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

// promoteChain does what a completed SyncThreadRecord does for the store
// directory: it syncs and promotes every ancestor of the thread files.
func (m *modeledStore) promoteChain() {
	chain := ancestorChain(threadFile(m.dir, "th-1"))
	for i := 1; i < len(chain); i++ {
		if err := syncDirectory(chain[i-1]); err != nil {
			continue
		}
		m.promoteName(chain[i], filepath.Base(chain[i-1]))
	}
}

// chainPromotedAbove reports whether any ancestor directory above the
// faulted step had its name promoted, which a fault that fires before its
// sync must leave false.
func (m *modeledStore) chainPromotedAbove(fault syncFault) bool {
	if fault.step == "" {
		return false
	}
	chain := ancestorChain(threadFile(m.dir, "th-1"))
	from := 1
	switch fault.step {
	case "ancestor":
		from = fault.ancestor + 1
	case "dir":
		from = 1
	case "file":
		from = 1
	}
	for i := from; i < len(chain); i++ {
		if m.entries[chain[i]][filepath.Base(chain[i-1])] {
			return true
		}
	}
	return false
}

// crash ends the incarnation. With lost, every thread file is cut back to
// the length its last confirmed record reached, a file whose name no
// directory sync promoted is removed, and the first directory whose name no
// ancestor sync promoted is removed with everything below it; without it,
// the complete but unconfirmed state stays.
func (m *modeledStore) crash(lost bool) error {
	if !lost {
		return nil
	}
	chain := ancestorChain(threadFile(m.dir, "th-1"))
	for i := 1; i < len(chain); i++ {
		if !m.entries[chain[i]][filepath.Base(chain[i-1])] {
			return os.RemoveAll(chain[i-1])
		}
	}
	entries, err := os.ReadDir(m.dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		path := filepath.Join(m.dir, e.Name())
		if !m.entries[m.dir][e.Name()] {
			if err := os.Remove(path); err != nil {
				return err
			}
			continue
		}
		thread := strings.TrimSuffix(e.Name(), ".jsonl")
		if err := os.Truncate(path, m.durable[thread]); err != nil {
			return err
		}
	}
	return nil
}

func newModeled(raw DurableStore, fault syncFault) *modeledStore {
	return &modeledStore{DurableStore: raw, fault: fault, durable: map[string]int64{}, entries: map[string]map[string]bool{}, trace: &trace{}}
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
// (cancel) and the delivery (notice), every sync step fails once — the
// session file, its immediate directory and each ancestor directory by
// index — and the two unsynced-row cases, run_cancelled and input_queued,
// run with the row lost and with it surviving, each through a fresh
// session over the same files.
func TestCrossLogOrderingMatrix(t *testing.T) {
	faults := []syncFault{faultNone, faultFile, faultDir}
	faults = append(faults, ancestorFaults(t)...)
	for _, fault := range faults {
		t.Run("cancel/"+fault.String(), func(t *testing.T) {
			var modeled *modeledStore
			f := newRedirectFixture(t, func(raw DurableStore) DurableStore {
				modeled = newModeled(raw, fault)
				return modeled
			})
			modeled.setDir(f.store)
			_, _ = f.start(t, "crosslog-cancel")
			status, err := f.redirectIn(t.Context(), t)
			confirmed := countKind(f.records(t), "redirect_confirmed")
			switch fault.step {
			case "":
				requireDone(t, status, err)
				assertProjectAckAfterSessionSync(t, f.trace.list(), "seam:S", confirmed, 1)
				assertFirstProjectByteAfterExactSync(t, f, modeled)
				if len(modeled.synced) == 0 || modeled.durable["th-1"] == 0 || len(modeled.ancestors) == 0 {
					t.Fatalf("the model confirmed nothing or synced no ancestor: %v %v %v", modeled.synced, modeled.durable, modeled.ancestors)
				}
			default:
				requireReport(t, status, err, ReportSettlementUnconfirmed, fileversion.ErrRedirectSettlementUnconfirmed)
				if confirmed != 0 || f.state(t).Stage != fileversion.RedirectStageP {
					t.Fatalf("the project advanced past an unconfirmed %s sync: confirmed=%d stage=%s", fault, confirmed, f.state(t).Stage)
				}
				if modeled.trace.count("fault:") != 1 || f.trace.count("seam:S") != 0 {
					t.Fatalf("the lane reached S or skipped the injected step: model %v lane %v", modeled.trace.list(), f.trace.list())
				}
				if modeled.chainPromotedAbove(fault) {
					t.Fatalf("the chain above the faulted step %s was promoted: %v", fault, modeled.entries)
				}
				if !slicesContainsKind(kinds(f.history(t)), store.KindRunCancelled) {
					t.Fatal("the run_cancelled row is not complete in the session log")
				}
			}
		})
		t.Run("notice/"+fault.String(), func(t *testing.T) {
			var modeled *modeledStore
			n := newNoticeFixtureWith(t, func(raw DurableStore) DurableStore {
				modeled = newModeled(raw, fault)
				return modeled
			})
			modeled.setDir(n.store)
			report, err := n.session.DeliverPending(t.Context())
			if err != nil {
				t.Fatalf("DeliverPending: %v", err)
			}
			acks := countKind(noticeRecords(t, n), "outbox_ack")
			switch fault.step {
			case "":
				if len(report.Delivered) != 2 || report.Blocked != nil || acks != 2 {
					t.Fatalf("the delivery reported %+v with %d acknowledgements, want two notices and two acks", report, acks)
				}
				if len(modeled.synced) != 2 || confirmedKindOtherThan(modeled.synced, store.KindInputQueued) {
					t.Fatalf("the model confirmed %v, want one input_queued per notice", modeled.synced)
				}
				if acks != len(modeled.synced) {
					t.Fatalf("the project holds %d acknowledgements for %d confirmed rows: the first dependent byte counts the syncs", acks, len(modeled.synced))
				}
			default:
				if report.Blocked == nil || report.Blocked.Reason != fileversion.PauseConfirmationFailed || acks != 0 {
					t.Fatalf("the delivery reported %+v with %d acks after a failed %s sync, want a pause and none", report, acks, fault)
				}
				if modeled.trace.count("fault:") != 1 {
					t.Fatalf("the injected step did not fire exactly once: %v", modeled.trace.list())
				}
				if modeled.chainPromotedAbove(fault) {
					t.Fatalf("the chain above the faulted step %s was promoted: %v", fault, modeled.entries)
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
			// The start row is confirmed before the settlement, so the lost
			// case loses the run_cancelled row alone and keeps the file.
			confirmStart(t, f, modeled)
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
			// The original-token retry runs once in both cases: it verifies
			// the surviving row or recreates the lost one, never appends a
			// second, confirms the project once and reaches S, where the
			// file save of a cold session waits for its explicit finish
			// decision.
			report, err := again.session.Recover(t.Context())
			if err != nil {
				t.Fatalf("Recover after the crash: %v", err)
			}
			if again.trace.count("settle:") != 1 || again.trace.count("sync:") != 1 {
				t.Fatalf("lost=%t: the recovery settled %d times and confirmed %d, want one settle of the original token and one confirmation: %v", lost, again.trace.count("settle:"), again.trace.count("sync:"), again.trace.list())
			}
			if rows := runCancelledRows(t, again); rows != 1 {
				t.Fatalf("lost=%t: the thread holds %d run_cancelled rows after the recovery, want exactly one (found or recreated once)", lost, rows)
			}
			if confirmed := countKind(again.records(t), "redirect_confirmed"); confirmed != 1 {
				t.Fatalf("lost=%t: the recovery confirmed %d times, want once", lost, confirmed)
			}
			if again.state(t).Stage != fileversion.RedirectStageS || !hasDecision(report, "redirect.finish") {
				t.Fatalf("lost=%t: the recovery left the redirect at %s with decisions %v, want S under a finish decision", lost, again.state(t).Stage, report.Decisions)
			}
			assertProjectAckAfterSessionSync(t, again.trace.list(), "seam:S", 1, 1)
		})
		t.Run("notice/unsynced-row-"+map[bool]string{false: "survives", true: "lost"}[lost], func(t *testing.T) {
			deliveryCut = make(chan struct{})
			var modeled *modeledStore
			n := newNoticeFixtureWith(t, func(raw DurableStore) DurableStore {
				modeled = newModeled(raw, faultNone)
				return modeled
			})
			modeled.setDir(n.store)
			// An earlier confirmation of this store directory made its
			// chain durable; only the row's bytes are at stake here.
			modeled.promoteChain()
			first, _ := threadRows(t, n, "th-1", store.KindInputQueued)
			if first != 0 {
				t.Fatalf("th-1 holds %d input_queued rows before the delivery", first)
			}
			previous := beforeSync
			beforeSync = func(rec store.Record) error {
				if rec.Kind != store.KindInputQueued {
					return nil
				}
				cancelOnce(deliveryCut)
				return context.Canceled
			}
			t.Cleanup(func() { beforeSync = previous })
			report, err := n.session.DeliverPending(t.Context())
			beforeSync = previous
			if err != nil {
				t.Fatalf("DeliverPending: %v", err)
			}
			rows, data := threadRows(t, n, "th-1", store.KindInputQueued)
			if rows != 1 || report.Blocked == nil || countKind(noticeRecords(t, n), "outbox_ack") != 0 {
				t.Fatalf("the cut left %d complete input_queued rows on th-1 (%q), blocked=%v acks=%d: want one complete row, a pause and no acknowledgement", rows, data, report.Blocked, countKind(noticeRecords(t, n), "outbox_ack"))
			}
			// The process dies: its lease, locks and descriptors go with it.
			if err := n.owned.Release(); err != nil {
				t.Fatalf("release the lease of the dead session: %v", err)
			}
			closeDead(t, n.session)
			if err := modeled.crash(lost); err != nil {
				t.Fatalf("crash: %v", err)
			}
			path := threadFile(filepath.Join(n.store, "threads"), "th-1")
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read the thread file after the crash: %v", err)
			}
			if rows := strings.Count(string(after), store.KindInputQueued); (rows == 1) != !lost {
				t.Fatalf("input_queued rows after the crash = %d with lost=%t: the unsynced row is lost, the surviving one is found", rows, lost)
			}
			again := reopenNoticeFixture(t, n.sessionFixture)
			report, err = again.session.RetryNotifications(t.Context())
			if err != nil {
				t.Fatalf("RetryNotifications after the crash: %v", err)
			}
			if len(report.Delivered) != 2 || report.Blocked != nil {
				t.Fatalf("the retry delivered %+v with block %+v, want both notices", report.Delivered, report.Blocked)
			}
			rows, _ = threadRows(t, again, "th-1", store.KindInputQueued)
			if rows != 1 {
				t.Fatalf("the retry left %d input_queued rows on th-1, want exactly one (found or recreated once)", rows)
			}
			// The lane calls the kernel once for the notice in both cases;
			// the kernel's idempotency key turns the surviving row into a
			// hit and the lost row into the one recreation.
			if enqueued := again.callsForKey(n.g.IdempotencyKey); enqueued != 1 {
				t.Fatalf("the retry called the kernel %d times for the notice, want once", enqueued)
			}
			if acks := countKind(noticeRecords(t, again), "outbox_ack"); acks != 2 {
				t.Fatalf("the retry left %d acknowledgements, want two", acks)
			}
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

// TestCrossLogModelDependsOnAncestorSync proves the survive case depends
// on the ancestor chain: a confirmed sync promotes the store directory's
// name, so the crash keeps the thread files; with the harness mutation that
// omits every ancestor sync, the same crash removes the store directory
// and the files with it.
func TestCrossLogModelDependsOnAncestorSync(t *testing.T) {
	for _, skip := range []bool{false, true} {
		t.Run(map[bool]string{false: "chain-synced", true: "chain-omitted"}[skip], func(t *testing.T) {
			var modeled *modeledStore
			n := newNoticeFixtureWith(t, func(raw DurableStore) DurableStore {
				modeled = newModeled(raw, faultNone)
				modeled.skipAncestor = skip
				return modeled
			})
			modeled.setDir(n.store)
			if _, err := n.session.DeliverPending(t.Context()); err != nil {
				t.Fatalf("DeliverPending: %v", err)
			}
			if len(modeled.synced) != 2 {
				t.Fatalf("the model confirmed %d rows, want two", len(modeled.synced))
			}
			if err := n.owned.Release(); err != nil {
				t.Fatalf("release the lease: %v", err)
			}
			closeDead(t, n.session)
			if err := modeled.crash(true); err != nil {
				t.Fatalf("crash: %v", err)
			}
			_, err := os.Stat(filepath.Join(n.store, "threads", "th-2.jsonl"))
			if skip && !os.IsNotExist(err) {
				t.Fatalf("without the ancestor chain the store directory survived the crash: %v", err)
			}
			if !skip && err != nil {
				t.Fatalf("the confirmed chain did not keep the thread file: %v", err)
			}
		})
	}
}

// ancestorFaults lists one fault per ancestor directory above a store
// directory of the fixture, from the nearest to the root. The fixture's
// store lives at <TempDir>/store/threads, so a probe path of the same
// shape has the same ancestors.
func ancestorFaults(t *testing.T) []syncFault {
	t.Helper()
	chain := ancestorChain(threadFile(filepath.Join(t.TempDir(), "store", "threads"), "th-1"))
	var faults []syncFault
	for i := 1; i < len(chain); i++ {
		faults = append(faults, faultAncestorAt(i-1))
	}
	return faults
}

func confirmedKindOtherThan(records []store.Record, kind string) bool {
	for _, rec := range records {
		if rec.Kind != kind {
			return true
		}
	}
	return false
}

func threadRows(t *testing.T, n *noticeFixture, thread, kind string) (int, string) {
	t.Helper()
	data, err := os.ReadFile(threadFile(filepath.Join(n.store, "threads"), thread))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, ""
		}
		t.Fatalf("read the thread file of %s: %v", thread, err)
	}
	return strings.Count(string(data), kind), string(data)
}

// assertFirstProjectByteAfterExactSync resolves the first redirect_confirmed
// record of the project and the terminal session record it relies on, and
// requires that exact record to be among the rows whose modeled sync
// succeeded.
func assertFirstProjectByteAfterExactSync(t *testing.T, f *redirectFixture, modeled *modeledStore) {
	t.Helper()
	states, err := f.session.workspace.RedirectsOfThread(t.Context(), fileversion.ThreadRef{StoreNamespace: f.owned.Namespace, ThreadID: "th-1"})
	if err != nil {
		t.Fatalf("RedirectsOfThread: %v", err)
	}
	var confirmed *fileversion.RedirectState
	for i := range states {
		if states[i].Confirmed != nil && (confirmed == nil || states[i].ConfirmedRef.Seq < confirmed.ConfirmedRef.Seq) {
			confirmed = &states[i]
		}
	}
	if confirmed == nil {
		t.Fatal("the thread holds no confirmed redirect")
	}
	_, start, found, err := f.session.workspace.SessionExpectationOf(t.Context(), confirmed.Obligation, fileversion.SessionRoleStart)
	if err != nil || !found {
		t.Fatalf("the start session expectation of %s is not recorded: found=%v err=%v", confirmed.RedirectID, found, err)
	}
	// The kernel names the cancellation row of a run after the run; the
	// start record names the run.
	run := start.RecordID
	if i := strings.LastIndex(run, "-"); i > 0 {
		run = run[:i]
	}
	var synced bool
	for _, rec := range modeled.synced {
		if rec.Kind == store.KindRunCancelled && strings.HasPrefix(rec.ID, run) {
			synced = true
		}
	}
	if !synced {
		t.Fatalf("the first project byte (seq %d) relies on the cancellation of run %q, which no modeled sync confirmed (confirmed %v)", confirmed.ConfirmedRef.Seq, run, modeled.synced)
	}
}

// confirmStart confirms the run_started row of the thread through the
// model, as a host does for the start expectation.
func confirmStart(t *testing.T, f *redirectFixture, modeled *modeledStore) {
	t.Helper()
	history := f.history(t)
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Kind == store.KindRunStarted {
			if err := modeled.SyncThreadRecord(t.Context(), "th-1", history[i]); err != nil {
				t.Fatalf("confirm the start row: %v", err)
			}
			return
		}
	}
	t.Fatal("the thread holds no run_started row to confirm")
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

func slicesContainsKind(list []string, kind string) bool {
	for _, k := range list {
		if k == kind {
			return true
		}
	}
	return false
}

// newNoticeFixtureWith builds the notice fixture with the store wrapped
// by wrap, which is how a case installs the model in front of the backend.
func newNoticeFixtureWith(t *testing.T, wrap func(DurableStore) DurableStore) *noticeFixture {
	t.Helper()
	previous := wrapDurableStore
	wrapDurableStore = wrap
	n := newNoticeFixture(t)
	wrapDurableStore = previous
	return n
}

// reopenNoticeFixture opens a new session over the directories of the
// dead notice fixture and records the enqueue calls of the retry.
func reopenNoticeFixture(t *testing.T, dead *sessionFixture) *noticeFixture {
	t.Helper()
	f := &noticeFixture{}
	owned := dead.ownStore(t, dead.store)
	config := dead.config(owned)
	provider := newRunProvider()
	config.Provider = provider
	config.Approval = func(tool.ToolInfo, json.RawMessage) bool { return true }
	session, err := Open(t.Context(), config)
	if err != nil {
		t.Fatalf("Open after the crash: %v", err)
	}
	t.Cleanup(func() { _ = session.Close(t.Context()) })
	f.runFixture = &runFixture{sessionFixture: dead, session: session, provider: provider, owned: owned}
	previous := enqueueInput
	enqueueInput = func(ctx context.Context, a *agent.Agent, thread, key, text string) (agent.QueuedInputID, error) {
		f.calls = append(f.calls, enqueueCall{thread: thread, key: key, text: text})
		return previous(ctx, a, thread, key, text)
	}
	t.Cleanup(func() { enqueueInput = previous })
	handle, err := fileversion.Open(t.Context(), dead.repo)
	if err != nil {
		t.Fatalf("fileversion.Open: %v", err)
	}
	t.Cleanup(func() { _ = handle.Close() })
	f.handle = handle
	return f
}

// callsForKey counts the enqueue calls of one idempotency key.
func (n *noticeFixture) callsForKey(key string) int {
	calls := 0
	for _, c := range n.calls {
		if c.key == key {
			calls++
		}
	}
	return calls
}

// deliveryCut is closed by the beforeSync hook of the notice cases; each
// case resets it.
var deliveryCut = make(chan struct{})

func cancelOnce(ch chan struct{}) {
	select {
	case <-ch:
	default:
		close(ch)
	}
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

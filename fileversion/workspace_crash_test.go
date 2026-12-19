package fileversion

// The crash matrices of the three contracts and of the stage, each row of
// each contract one case that cuts at a named seam and asserts what the
// reopen can see and do.
//
// A cut is one of three things. afterDurable cuts right after the first
// durable action a predicate names, beforeDurable right before it, and
// both use the mechanism of row 14: the k-th durable action of the model
// freezes every modeled filesystem and unwinds the operation. atSeam cuts
// at a function-field seam of a lane (captureHook, rollbackBeforeCommit,
// branchCut, relocateFault) and kill parks the operation at a seam so no
// deferred cleanup runs, as a killed process runs none.
//
// Every row runs in both cut modes: survive=false loses every unpromoted
// byte, survive=true keeps them (a power loss whose page cache had reached
// the disk). A row passes only when the cut fired and the operation never
// answered; the acknowledged case is the exactness test of its own.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type cutSpec struct {
	kind   string // "after", "before", "seam", "kill"
	pred   func(kind, path string) bool
	seam   func(hook func())
	follow func(trace []string, i int) bool
	nth    int

	// step, which and delta name a record of the control run: the cut lands
	// at the sync of the first or the last record with the step, moved by
	// delta syncs (-1: right before it).
	step  string
	which string
	delta int
}

func afterDurable(pred func(kind, path string) bool) cutSpec {
	return cutSpec{kind: "after", pred: pred}
}

func beforeDurable(pred func(kind, path string) bool) cutSpec {
	return cutSpec{kind: "before", pred: pred}
}

// afterWrite cuts right after a write the predicate names reached the page
// cache and before anything synced it: with survive=false the bytes are
// lost, with survive=true they are a complete frame another holder left.
func afterWrite(pred func(kind, path string) bool) cutSpec {
	return cutSpec{kind: "write", pred: pred}
}

// lastLogSync cuts right after the last sync of the repository log of the
// control trace: everything the operation appended is durable.
func lastLogSync() cutSpec { return cutSpec{kind: "lastlog"} }

// beforeLastIdentitySync cuts right before the last sync of the repository
// log of the control trace: the last record the operation appended (the
// root's dir_identity of a branch's second phase) is not durable yet and
// everything before it is.
func beforeLastIdentitySync() cutSpec { return cutSpec{kind: "beforelast"} }

// firstWriteToLog cuts right after the first write to the repository log
// of the control trace reached the page cache and before its sync.
func firstWriteToLog() cutSpec {
	return cutSpec{kind: "firstwrite", pred: func(kind, path string) bool { return strings.HasSuffix(path, "/log") }}
}

// lastWriteToLog cuts right after the last write to the repository log of
// the control trace reached the page cache and before its sync: the frame
// is torn or absent with survive=false and complete with survive=true.
func lastWriteToLog() cutSpec {
	return cutSpec{kind: "lastwrite", pred: func(kind, path string) bool { return strings.HasSuffix(path, "/log") }}
}

// logSyncBeforeWS cuts right after the log sync the model follows with a
// promotion of the workspace entries: the intent of a write is durable and
// its installation is not.
func logSyncBeforeWS() cutSpec {
	return cutSpec{kind: "after", follow: func(trace []string, i int) bool {
		if i+1 >= len(trace) {
			return false
		}
		k2, p2 := splitEntry(trace[i+1])
		return k2 == "dir" && !strings.Contains(p2, "/repofs/")
	}}
}

// atSeam cuts at a function-field seam: install receives the hook that
// freezes the model and unwinds the operation.
func atSeam(install func(hook func())) cutSpec { return cutSpec{kind: "seam", seam: install} }

// kill parks the operation at the seam install names.
func kill(install func(hook func())) cutSpec { return cutSpec{kind: "kill", seam: install} }

type matrixRow struct {
	name     string
	contract string
	noDuty   bool
	noSeat   bool
	build    func(t *testing.T, w *crashWorld)
	run      func(t *testing.T, w *crashWorld) any
	cut      cutSpec
	verdict  func(t *testing.T, w *crashWorld, next *incarnation, control any, survive bool)
}

func logSync(kind, path string) bool { return kind == "file" && strings.HasSuffix(path, "/log") }

func (w *crashWorld) isWS(name string) func(kind, path string) bool {
	return func(kind, path string) bool { return path == filepath.Join(w.dirs[domainWS], name) }
}

func (w *crashWorld) isRepoPath(name string) func(kind, path string) bool {
	return func(kind, path string) bool { return path == filepath.Join(w.dirs[domainRepo], name) }
}

// runMatrixRow runs one row: a control run without the cut, then one cut
// run per mode.
func runMatrixRow(t *testing.T, row matrixRow) {
	t.Helper()
	world := func(t *testing.T) *crashWorld { return newCrashWorldOpts(t, !row.noDuty, !row.noSeat) }
	ctrl := world(t)
	if row.build != nil {
		row.build(t, ctrl)
	}
	ctrl.set.events.reset()
	ctrl.mark = lastSeqOf(t, ctrl.nodes.store)
	want := row.run(t, ctrl)
	trace := ctrl.set.events.trace
	recordN := 0
	if row.cut.kind == "record" {
		recordN = recordOrdinal(t, ctrl.nodes.store, ctrl.mark, row.cut.step, row.cut.which)
	}
	if os.Getenv("FV_MATRIX_TRACE") != "" {
		var steps []string
		requireOK(t, ctrl.nodes.store.withReadIndex(t.Context(), func(idx *index) error {
			type kv struct {
				seq  uint64
				name string
			}
			var list []kv
			for key, r := range idx.receipts {
				if r.seq > uint64(ctrl.mark) {
					list = append(list, kv{r.seq, fmt.Sprintf("%d:%s|%s", r.seq, key.op, key.step)})
				}
			}
			slices.SortFunc(list, func(a, b kv) int { return int(a.seq) - int(b.seq) })
			for _, e := range list {
				steps = append(steps, e.name)
			}
			return nil
		}))
		t.Logf("ctrl records: %v", steps)
	}
	_ = ctrl.inc.workspace.Close()

	if os.Getenv("FV_MATRIX_TRACE") != "" {
		for i, e := range trace {
			t.Logf("ctrl %d %s", i+1, e)
		}
	}
	for _, survive := range []bool{false, true} {
		t.Run(fmt.Sprintf("survive=%t", survive), func(t *testing.T) {
			w := world(t)
			for _, m := range w.set.models {
				m.survive = survive
			}
			if row.build != nil {
				row.build(t, w)
			}
			w.set.events.reset()
			answered := false
			op := func() {
				row.run(t, w)
				answered = true
			}
			switch row.cut.kind {
			case "write", "lastwrite", "firstwrite":
				nth := 0
				if row.cut.kind == "firstwrite" {
					nth = 1
				}
				if row.cut.kind == "lastwrite" {
					for _, path := range ctrl.set.events.writes {
						if row.cut.pred("write", path) {
							nth++
						}
					}
					if nth == 0 {
						t.Fatalf("%s: the control run wrote nothing the cut names", row.name)
					}
				}
				seen := 0
				for _, m := range w.set.models {
					m.afterWrite = func(path string) {
						if !row.cut.pred("write", path) {
							return
						}
						seen++
						if nth == 0 || seen == nth {
							w.set.freeze()
							panic(modelCut{0})
						}
					}
				}
				if !runSeamCut(t, w.set, func(hook func()) {}, op) {
					t.Fatalf("%s: the write seam never fired", row.name)
				}
				for _, m := range w.set.models {
					m.afterWrite = nil
				}
			case "after", "before", "lastlog", "beforelast", "nthlog", "record":
				k := ordinalIn(trace, row.cut.pred)
				if row.cut.kind == "record" {
					if recordN == 0 {
						t.Fatalf("%s: the control run appended no %s record", row.name, row.cut.step)
					}
					row.cut.nth = recordN + row.cut.delta
					if row.cut.nth < 1 {
						t.Fatalf("%s: the %s record is the first durable action", row.name, row.cut.step)
					}
				}
				if row.cut.kind == "nthlog" || row.cut.kind == "record" {
					k = 0
					for i, e := range trace {
						kind, path := splitEntry(e)
						if logSync(kind, path) {
							k++
							if k == row.cut.nth {
								k = i + 1
								break
							}
						}
					}
				}
				if row.cut.kind == "beforelast" {
					for i, e := range trace {
						kind, path := splitEntry(e)
						if logSync(kind, path) {
							k = i + 1
						}
					}
					k--
				}
				if row.cut.kind == "lastlog" {
					for i, e := range trace {
						kind, path := splitEntry(e)
						if logSync(kind, path) {
							k = i + 1
						}
					}
				}
				if row.cut.follow != nil {
					k = 0
					for i, e := range trace {
						kind, path := splitEntry(e)
						if logSync(kind, path) && row.cut.follow(trace, i) {
							k = i + 1
							break
						}
					}
				}
				if k == 0 {
					t.Fatalf("%s: the reference run recorded no durable action the cut names", row.name)
				}
				if row.cut.kind == "before" {
					if k == 1 {
						t.Fatalf("%s: the cut before the first durable action needs a seam", row.name)
					}
					k--
				}
				w.set.events.reset()
				t.Logf("cut %s at durable action k=%d (survive=%t)", row.cut.kind, k, survive)
				if !runModelCut(t, w.set, w.inc.before, k, op) {
					t.Fatalf("%s: the cut at k=%d never fired", row.name, k)
				}
			case "seam":
				w.set.events.reset()
				if !runSeamCut(t, w.set, row.cut.seam, op) {
					t.Fatalf("%s: the seam never fired", row.name)
				}
			case "kill":
				w.set.events.reset()
				k := newKillSeam()
				row.cut.seam(k.arm())
				done := make(chan struct{})
				go func() {
					defer close(done)
					row.run(t, w)
					answered = true
				}()
				<-k.entered
				w.inc.end(t)
				t.Cleanup(k.finish)
			}
			if answered {
				t.Fatalf("%s: the operation answered although the cut fired", row.name)
			}
			if row.cut.kind != "kill" {
				w.inc.end(t)
			}
			if os.Getenv("FV_MATRIX_TRACE") != "" {
				if _, err := os.Stat(w.destination()); err != nil {
					t.Logf("after the cut, before the reopen: destination absent (%v)", err)
				} else {
					entries, _ := os.ReadDir(w.destination())
					t.Logf("after the cut, before the reopen: destination present with %d entries", len(entries))
				}
			}
			next := w.inc.reopen(t, w)
			if next.workspace == nil {
				t.Fatalf("%s: the workspace did not reopen", row.name)
			}
			row.verdict(t, w, next, want, survive)
		})
	}
}

// ordinalIn returns the one-based ordinal of the first trace entry the
// predicate accepts.
func ordinalIn(trace []string, pred func(kind, path string) bool) int {
	if pred == nil {
		return 0
	}
	for i, entry := range trace {
		kind, path, _ := strings.Cut(entry, ":")
		if pred(kind, path) {
			return i + 1
		}
	}
	return 0
}

// runSeamCut installs the hook at a seam and runs the operation; the hook
// freezes the model and unwinds the operation with the cut panic.
func runSeamCut(t *testing.T, set *modelFSSet, install func(hook func()), op func()) bool {
	t.Helper()
	cut := false
	hook := func() {
		set.freeze()
		panic(modelCut{0})
	}
	install(hook)
	defer func() { install(nil) }()
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(modelCut); !ok {
					panic(r)
				}
				cut = true
			}
		}()
		op()
	}()
	return cut
}

// recordsOf returns the ledger keys of a reopened workspace.
func recordsOf(t *testing.T, next *incarnation) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	requireOK(t, next.workspace.store.withReadIndex(t.Context(), func(idx *index) error {
		for key := range idx.receipts {
			out[key.op+"|"+key.step] = true
		}
		return nil
	}))
	return out
}

// hasStep reports whether the ledger holds a record with the step, under
// any operation: the second phase records its steps under derived
// operations.
func hasStep(t *testing.T, next *incarnation, step string) bool {
	t.Helper()
	for key := range recordsOf(t, next) {
		if strings.HasSuffix(key, "|"+step) {
			return true
		}
	}
	t.Logf("no record with step %q; the ledger holds %v", step, recordsOf(t, next))
	return false
}

func hasRecord(t *testing.T, next *incarnation, key string) bool {
	t.Helper()
	keys := recordsOf(t, next)
	if !keys[key] {
		t.Logf("record %q is absent; the ledger holds %v", key, keys)
	}
	return keys[key]
}

func surveyReports(t *testing.T, next *incarnation) []string {
	t.Helper()
	steps, err := next.workspace.SurveyRecovery(t.Context())
	requireOK(t, err)
	var out []string
	for _, s := range steps {
		out = append(out, s.Kind+"|"+s.Op+"|"+string(s.Action)+"|"+strings.Join(s.Reports, ","))
	}
	return out
}

func surveyHasOp(t *testing.T, next *incarnation, op string) bool {
	t.Helper()
	steps, err := next.workspace.SurveyRecovery(t.Context())
	requireOK(t, err)
	for _, s := range steps {
		if s.Op == op {
			return true
		}
	}
	return false
}

func surveyHas(t *testing.T, next *incarnation, op string, action RecoveryAction) bool {
	t.Helper()
	steps, err := next.workspace.SurveyRecovery(t.Context())
	requireOK(t, err)
	for _, s := range steps {
		if s.Op == op && s.Action == action {
			return true
		}
	}
	return false
}

// requireNoNewRun checks that the reopen admits no new run while the duty
// of the cut operation is open: a successor may take the seat the dead
// process released, but the run admission refuses until recovery settles
// the pending work.
func requireNoNewRun(t *testing.T, w *crashWorld, next *incarnation) {
	t.Helper()
	if next.seat == nil {
		return
	}
	_, err := next.workspace.BeginRun(tContext(t), RunObligationRequest{
		Operation: "op:successor", Seat: next.seat, Obligation: "ob-successor", Thread: w.thread(),
		Copy: w.copyState(), Version: w.version(), Owner: Owner{HolderID: "holder-9", ClaimEpoch: 1},
		Mode: "managed", ThreadHead: w.version(), PrepareOp: OpeningOperation("ob-successor"), SaveOp: SaveOperation("ob-successor"),
	})
	if err == nil {
		t.Fatal("a new run was admitted over the open duty of the cut operation")
	}
}

func TestWorkspaceCrashMatrix(t *testing.T) {
	rows := captureRows()
	rows = append(rows, switchRows()...)
	rows = append(rows, redirectRows()...)
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) { runMatrixRow(t, row) })
	}
}

func captureRows() []matrixRow {
	const cap = "op:capture"
	return []matrixRow{
		{
			name: "capture/1a before prepared sync: staged blob", contract: "capture 182-195 row 1",
			build: func(t *testing.T, w *crashWorld) { w.prepare(t, "op:prepare") },
			run: func(t *testing.T, w *crashWorld) any {
				_, err := w.inc.workspace.Prepare(t.Context(), w.captureRequest())
				requireOK(t, err)
				return nil
			},
			cut: afterDurable(func(kind, path string) bool {
				return kind == "file" && strings.Contains(path, objectsName+"/tmp/")
			}),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				if hasRecord(t, next, cap+"|prepared") {
					t.Fatal("a preparation was confirmed by an unconfirmed staging")
				}
				if c := copyStateOf(t, next); c.Node != w.node || c.Generation != 1 {
					t.Fatalf("the copy moved to %+v without a confirmed preparation", c)
				}
				requireNoNewRun(t, w, next)
			},
		},
		{
			name: "capture/1b before prepared sync: partially published name", contract: "capture 182-195 row 1",
			build: func(t *testing.T, w *crashWorld) { w.prepare(t, "op:prepare") },
			run: func(t *testing.T, w *crashWorld) any {
				_, err := w.inc.workspace.Prepare(t.Context(), w.captureRequest())
				requireOK(t, err)
				return nil
			},
			cut: afterDurable(func(kind, path string) bool {
				return kind == "file" && strings.Contains(path, objectsName+"/") && !strings.Contains(path, objectsName+"/tmp/")
			}),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				if hasRecord(t, next, cap+"|prepared") {
					t.Fatal("a preparation was confirmed by an unsynced shard directory")
				}
				requireNoNewRun(t, w, next)
				if survive {
					return
				}
				if freshObjectBytes(t, w.dirs[domainRepo]) != w.setupObjects {
					t.Fatalf("an unsynced object name survived the cut: %d bytes, want %d", freshObjectBytes(t, w.dirs[domainRepo]), w.setupObjects)
				}
			},
		},
		{
			name: "capture/2 after prepared before execute", contract: "capture 182-195 row 2",
			build: func(t *testing.T, w *crashWorld) { w.prepare(t, "op:prepare") },
			run: func(t *testing.T, w *crashWorld) any {
				_, err := w.inc.workspace.Prepare(t.Context(), w.captureRequest())
				requireOK(t, err)
				return nil
			},
			cut: lastLogSync(),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				if !hasRecord(t, next, cap+"|prepared") {
					t.Fatal("the synced preparation was lost")
				}
				if hasRecord(t, next, "op:prepare|write_intent") || hasRecord(t, next, "op:prepare|actual_write") {
					t.Fatal("an unconfirmed preparation authorized a write")
				}
				requireNoNewRun(t, w, next)
				if !surveyHasOp(t, next, cap) {
					t.Fatalf("the preparation is not a step of the survey: %v", surveyReports(t, next))
				}
			},
		},
		{
			name: "capture/3 during writing: intent durable, install unpromoted", contract: "capture 182-195 row 3",
			build: func(t *testing.T, w *crashWorld) {
				grant := w.prepare(t, "op:prepare")
				_, err := w.inc.workspace.Prepare(t.Context(), w.captureRequest())
				requireOK(t, err)
				w.set.events.reset()
				w.write(t, grant, 1, "K1")
				w.set.events.reset()
			},
			run: func(t *testing.T, w *crashWorld) any {
				w.write(t, w.grantOf("op:prepare"), 2, "K2")
				return nil
			},
			cut: logSyncBeforeWS(),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				if receipt, found, err := next.workspace.WriteReceiptAt(t.Context(), "op:prepare", 2); err != nil || found && receipt.Verified() {
					t.Fatalf("a write whose installation was not promoted claims success: found=%v receipt=%+v err=%v", found, receipt, err)
				}
				requireNoNewRun(t, w, next)
				site := w.site("a.txt")
				if site != "K1" && site != "K2" {
					t.Fatalf("the site holds %q, want the old or the new bytes", site)
				}
				if !survive && site != "K1" {
					t.Fatalf("an unpromoted installation survived a cut that loses every unpromoted byte: %q", site)
				}
			},
		},
		{
			name: "capture/4 after writes before post", contract: "capture 182-195 row 4",
			build: func(t *testing.T, w *crashWorld) {
				grant := w.prepare(t, "op:prepare")
				_, err := w.inc.workspace.Prepare(t.Context(), w.captureRequest())
				requireOK(t, err)
				w.set.events.reset()
				w.write(t, grant, 1, "K1")
				w.set.events.reset()
			},
			run: func(t *testing.T, w *crashWorld) any {
				w.write(t, w.grantOf("op:prepare"), 2, "K2")
				return nil
			},
			cut: lastLogSync(),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				receipt, found, err := next.workspace.WriteReceiptAt(t.Context(), "op:prepare", 2)
				requireOK(t, err)
				if !found || !receipt.Verified() {
					t.Fatalf("the confirmed receipt of write 2 was lost: found=%v receipt=%+v", found, receipt)
				}
				if hasRecord(t, next, captureNodeOp(cap, "applied").String()+"|applied") {
					t.Fatal("an after-image was published without a Post")
				}
				requireNoNewRun(t, w, next)
			},
		},
		{
			name: "capture/5 after backup_line_pending before boundary success", contract: "capture 182-195 row 5",
			build: func(t *testing.T, w *crashWorld) { w.prepare(t, "op:prepare") },
			run: func(t *testing.T, w *crashWorld) any {
				w.nodes.backupPending(t, "op:backup", w.node)
				return nil
			},
			cut: afterDurable(logSync),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				var backup *BackupLinePendingAsk
				requireOK(t, next.workspace.store.withReadIndex(t.Context(), func(idx *index) error {
					r, ok := idx.receipts[receiptKey{"op:backup", "backup_line_pending"}]
					if !ok {
						return errors.New("the backup record is missing")
					}
					backup = &BackupLinePendingAsk{}
					return decodeCanonicalShape(r.ask, backup)
				}))
				if backup.K != w.node {
					t.Fatalf("the pinned K %v is not recoverable by operation ID, want %v", backup.K, w.node)
				}
				if c := copyStateOf(t, next); c.Node != w.node {
					t.Fatalf("the old binding no longer owns the copy: %+v", c)
				}
				if !surveyHas(t, next, "op:backup", RecoveryHold) {
					t.Fatalf("the pending branch does not wait for its stop proof: %v", surveyReports(t, next))
				}
			},
		},
		{
			name: "capture/6 during applied append before its sync", contract: "capture 182-195 row 6",
			build: func(t *testing.T, w *crashWorld) { w.readyToPost(t) },
			run:   func(t *testing.T, w *crashWorld) any { w.post(t); return nil },
			cut:   lastWriteToLog(),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				applied := hasRecord(t, next, captureNodeOp(cap, "applied").String()+"|applied")
				if applied != survive {
					t.Fatalf("applied record present=%v with survive=%t: a complete frame survives only when the page cache reached the disk, a torn one never", applied, survive)
				}
				c := copyStateOf(t, next)
				if applied {
					if c.Node == w.node || c.Generation != 1 {
						t.Fatalf("the confirmed applied frame did not carry all effects together: %+v", c)
					}
					var ask *AppliedAsk
					requireOK(t, next.workspace.store.withReadIndex(t.Context(), func(idx *index) error {
						r := idx.receipts[receiptKey{string(captureNodeOp(cap, "applied")), "applied"}]
						ask = &AppliedAsk{}
						return decodeCanonicalShape(r.ask, ask)
					}))
					if ask.K == 0 {
						t.Fatal("the adopted applied frame names no K")
					}
					return
				}
				if c.Node != w.node {
					t.Fatalf("an absent frame changed the copy: %+v", c)
				}
				if !surveyHasOp(t, next, cap) {
					t.Fatalf("the pending fork is not a step of the survey: %v", surveyReports(t, next))
				}
			},
		},
		{
			name: "capture/7 after applied before result", contract: "capture 182-195 row 7",
			build: func(t *testing.T, w *crashWorld) { w.readyToPost(t) },
			run:   func(t *testing.T, w *crashWorld) any { w.post(t); return nil },
			cut:   lastLogSync(),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				if !hasRecord(t, next, captureNodeOp(cap, "applied").String()+"|applied") {
					t.Fatal("the synced applied record was lost")
				}
				if c := copyStateOf(t, next); c.Node == w.node {
					t.Fatalf("the committed file result did not move the copy: %+v", c)
				}
				if b, ok := threadBindingOf(t, next, w.thread()); !ok || b.AnchorNode != w.node {
					t.Fatalf("the binding moved before its commit: %+v", b)
				}
			},
		},
		{
			name: "capture/8 opening scan interrupted before its commit", contract: "capture 182-195 row 8",
			noDuty: true,
			build:  func(t *testing.T, w *crashWorld) { w.beginSaveDuty(t) },
			run:    func(t *testing.T, w *crashWorld) any { w.commitOpening(t, "op:open:1"); return nil },
			cut:    lastWriteToLog(),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				_, found, _ := next.workspace.CommittedOpening(t.Context(), "ob-save")
				if found != survive {
					t.Fatalf("committed opening found=%v with survive=%t: the complete frame is reused, the lost one is rescanned", found, survive)
				}
				ob := ObligationID("ob-save")
				_ = ob
			},
		},
		{
			name: "capture/8b opening committed, end save lost", contract: "capture 182-195 row 8",
			noDuty: true,
			build: func(t *testing.T, w *crashWorld) {
				w.beginSaveDuty(t)
				w.commitOpening(t, "op:open:1")
				w.set.events.reset()
			},
			run: func(t *testing.T, w *crashWorld) any { w.savepoint(t); return nil },
			cut: lastWriteToLog(),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				if _, found, _ := next.workspace.CommittedOpening(t.Context(), "ob-save"); !found {
					t.Fatal("the committed opening was not reused after the cut")
				}
				if c := copyStateOf(t, next); c.Generation != 1 {
					t.Fatalf("the end save changed the generation: %+v", c)
				}
				if hasStep(t, next, "obligation_finish") != survive {
					t.Fatalf("finish recorded=%v with survive=%t: the lost finish is pending, the complete one is done", hasStep(t, next, "obligation_finish"), survive)
				}
			},
		},
	}
}

const sw = "op:switch"

func switchRows() []matrixRow {
	return []matrixRow{
		{
			name: "switch/1 source save pending before its record", contract: "switch 151-172 row 1",
			build: nil,
			run: func(t *testing.T, w *crashWorld) any {
				_, err := w.inc.seat.PlanSwitch(t.Context(), w.switchRequest(sw))
				requireOK(t, err)
				return nil
			},
			cut: firstWriteToLog(),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				if hasRecord(t, next, sw+"|switch_request") != survive {
					t.Fatalf("switch_request present with survive=%t: an unsynced source save is lost, a complete frame is reusable", survive)
				}
				if c := copyStateOf(t, next); c.Node != w.node {
					t.Fatalf("the last confirmed source is not kept: %+v", c)
				}
				if w.site("a.txt") != "two" {
					t.Fatalf("a pending source save mutated the site: %q", w.site("a.txt"))
				}
			},
		},
		{
			name: "switch/2 source P saved, plan parts carry no authority", contract: "switch 151-172 row 2",
			build: func(t *testing.T, w *crashWorld) { w.set.events.reset() },
			run: func(t *testing.T, w *crashWorld) any {
				plan, err := w.inc.seat.PlanSwitch(t.Context(), w.switchRequest(sw))
				requireOK(t, err)
				w.plan = plan
				return plan
			},
			cut: lastLogSync(),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, control any, survive bool) {
				if !hasRecord(t, next, sw+"|switch_request") {
					t.Fatal("the synced source save was lost")
				}
				if hasStep(t, next, "restore_prepared") {
					t.Fatal("plan parts established a preparation")
				}
				if c := copyStateOf(t, next); c.Node != w.node {
					t.Fatalf("P is not preserved: %+v", c)
				}
				requireNoNewRun(t, w, next)
			},
		},
		matrixRow{
			name: "switch/3 prepared synced, no row started", contract: "switch 151-172 row 3",
			build: func(t *testing.T, w *crashWorld) { w.set.events.reset() },
			run: func(t *testing.T, w *crashWorld) any {
				_, outcome, apply := w.appliedSwitch(t, sw)
				w.outcome, w.apply = outcome, apply
				return nil
			},
			cut: afterRecordSync("restore_prepared", "first"),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				// The named state: the preparation is durable and no row
				// started. A cut anywhere else fails here.
				if !hasStep(t, next, "restore_prepared") {
					t.Fatal("the cut did not land after the restore_prepared sync")
				}
				if hasStep(t, next, "write_intent") || hasStep(t, next, "actual_write") {
					t.Fatal("a row started before the cut")
				}
				if c := copyStateOf(t, next); c.Node != w.node || c.Generation != 1 {
					t.Fatalf("a prepared switch changed the copy: %+v", c)
				}
				if w.site("a.txt") != "two" {
					t.Fatalf("a prepared switch with no row wrote the site: %q", w.site("a.txt"))
				}
				requireNoNewRun(t, w, next)
			},
		},
		matrixRow{
			name: "switch/4 row intent durable, install interrupted", contract: "switch 151-172 row 4",
			build: func(t *testing.T, w *crashWorld) {
				plan, err := w.inc.seat.PlanSwitch(t.Context(), w.switchRequest(sw))
				requireOK(t, err)
				w.plan = plan
				w.set.events.reset()
			},
			run: func(t *testing.T, w *crashWorld) any {
				_, err := w.inc.seat.ApplySwitch(t.Context(), w.switchApply(w.plan))
				requireOK(t, err)
				return nil
			},
			cut: logSyncBeforeWS(),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				site := w.site("a.txt")
				if site != "two" && site != "one" {
					t.Fatalf("the site holds a third state %q after an interrupted row", site)
				}
				if !survive && site != "two" {
					t.Fatalf("an unpromoted installation survived: %q", site)
				}
				if c := copyStateOf(t, next); c.Node != w.node {
					t.Fatalf("a receipt-less row moved the copy: %+v", c)
				}
				requireNoNewRun(t, w, next)
			},
		},
		matrixRow{
			name: "switch/5 rollback wrote a, result not committed", contract: "switch 151-172 row 5",
			build: func(t *testing.T, w *crashWorld) {
				d := commitNode(t, w.nodes.store, "op:donor", NodeRequest{NewLine: "donor", Parent: w.node, Changes: []Change{blobChange("a.txt", "donor-a", 0o644)}})
				w.donor = VersionRef{LineID: d.Line, NodeID: d.ID}
				w.nodes.store.syncAll(t)
				w.set.events.reset()
			},
			run: func(t *testing.T, w *crashWorld) any {
				err := w.rollback(t, sw)
				requireOK(t, err)
				return nil
			},
			cut: atSeam(func(hook func()) { rollbackBeforeCommit = hook }),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				if site := w.site("a.txt"); site != "donor-a" {
					t.Fatalf("the verified write of the rollback is not what the reopen sees: %q", site)
				}
				if hasRecord(t, next, sw+"|applied") {
					t.Fatal("an uncommitted rollback left an applied record")
				}
				if c := copyStateOf(t, next); c.Node != w.node {
					t.Fatalf("the uncommitted rollback moved the copy: %+v", c)
				}
				var k NodeID
				requireOK(t, next.workspace.store.withReadIndex(t.Context(), func(idx *index) error {
					r, ok := idx.receipts[receiptKey{sw, "switch_request"}]
					if !ok {
						return errors.New("the rollback's source save is missing")
					}
					ask := &SwitchRequestAsk{}
					if err := decodeCanonicalShape(r.ask, ask); err != nil {
						return err
					}
					k = ask.Base.Version.NodeID
					return nil
				}))
				if k != w.node {
					t.Fatalf("the candidate is not parented at P=%v: %v", w.node, k)
				}
			},
		},
		matrixRow{
			name: "switch/6 files new, load unconfirmed", contract: "switch 151-172 row 6",
			build: func(t *testing.T, w *crashWorld) { w.filesNewWithRestore(t, sw) },
			run: func(t *testing.T, w *crashWorld) any {
				w.loadIntent(t, sw+":load", w.parent)
				return nil
			},
			cut: lastWriteToLog(),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				if hasRecord(t, next, sw+":load|load_intent") != survive {
					t.Fatalf("load_intent present with survive=%t: an unsynced frame is lost, a complete one survives and is adopted", survive)
				}
				b, _ := threadBindingOf(t, next, w.thread())
				if b.AnchorNode != w.node || b.ExpectedGeneration != 1 {
					t.Fatalf("the binding left the source before a confirmed load: %+v", b)
				}
			},
		},
		matrixRow{
			name: "switch/6b files new, load intent synced, binding unconfirmed", contract: "switch 151-172 row 6",
			build: func(t *testing.T, w *crashWorld) { w.filesNewWithRestore(t, sw) },
			run: func(t *testing.T, w *crashWorld) any {
				w.loadIntent(t, sw+":load", w.parent)
				return nil
			},
			cut: afterDurable(logSync),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				if !hasRecord(t, next, sw+":load|load_intent") {
					t.Fatal("the synced load intent was lost")
				}
				b, _ := threadBindingOf(t, next, w.thread())
				if b.AnchorNode != w.node || b.ExpectedGeneration != 1 {
					t.Fatalf("the binding moved before a confirmed load: %+v", b)
				}
				if !surveyHasOp(t, next, sw+":load") {
					t.Fatalf("the load is not resumed by its original identity: %v", surveyReports(t, next))
				}
			},
		},
		matrixRow{
			name: "switch/7 terminal frame torn vs complete", contract: "switch 151-172 row 7",
			build: func(t *testing.T, w *crashWorld) {
				plan, outcome, apply := w.appliedSwitch(t, sw)
				w.plan, w.outcome, w.apply = plan, outcome, apply
				w.set.events.reset()
			},
			run: func(t *testing.T, w *crashWorld) any {
				_, err := w.inc.seat.CommitSwitch(t.Context(), w.commitRequest(w.plan, w.apply))
				requireOK(t, err)
				return nil
			},
			cut: lastWriteToLog(),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				c := copyStateOf(t, next)
				b, _ := threadBindingOf(t, next, w.thread())
				if survive {
					if c.Generation != 2 || c.Node != w.parent || b.ExpectedGeneration != 2 {
						t.Fatalf("the confirmed terminal frame did not carry binding, generation and result together: copy=%+v binding=%+v", c, b)
					}
					return
				}
				if c.Generation != 1 || c.Node != w.node || b.AnchorNode != w.node {
					t.Fatalf("a torn terminal frame changed the official state: copy=%+v binding=%+v", c, b)
				}
				requireNoNewRun(t, w, next)
			},
		},
		matrixRow{
			name: "switch/8 branch phase one before the intent", contract: "switch 151-172 row 8",
			build: nil,
			run: func(t *testing.T, w *crashWorld) any {
				w.planBranch(t)
				return nil
			},
			cut: firstWriteToLog(),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				if hasRecord(t, next, "op:branch|dir_intent") {
					t.Fatal("an intent landed before its frame was written")
				}
				if hasRecord(t, next, "op:branch|switch_request") != survive {
					t.Fatalf("switch_request present with survive=%t", survive)
				}
				if _, err := os.Stat(w.destination()); err == nil {
					t.Fatal("a destination exists by an operation whose intent never landed")
				}
			},
		},
		matrixRow{
			name: "switch/8b branch phase one after the intent", contract: "switch 151-172 row 8",
			build: nil,
			run: func(t *testing.T, w *crashWorld) any {
				w.planBranch(t)
				return nil
			},
			cut: lastLogSync(),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				if !hasRecord(t, next, "op:branch|dir_intent") {
					t.Fatal("the synced intent was lost")
				}
				if _, err := os.Stat(w.destination()); err == nil {
					t.Fatal("the destination was created before the second phase")
				}
				if !surveyHasOp(t, next, "op:branch") {
					t.Fatalf("the recorded intent does not resume the materialization: %v", surveyReports(t, next))
				}
			},
		},
		matrixRow{
			name: "switch/9 phase two after mkdir before confirmed identity", contract: "switch 151-172 row 9",
			build: func(t *testing.T, w *crashWorld) {
				intent := w.planBranch(t)
				_, err := w.inc.workspace.HandoffBranch(t.Context(), BranchHandoff{Intent: intent.Plan.Operation, Seat: w.inc.seat, Owner: w.switchOwner()})
				requireOK(t, err)
				w.intent = intent
				w.set.events.reset()
			},
			run: func(t *testing.T, w *crashWorld) any {
				_, err := w.inc.workspace.MaterializeBranch(t.Context(), w.materialize())
				requireOK(t, err)
				return nil
			},
			// The second phase records the reservation, the preparation, the
			// component identities, then creates the root and records the
			// copy registration that confirms it. The cut lands right
			// before that registration: the name exists, empty, and nothing
			// confirms its identity.
			cut: beforeRecordSync("copy_register", "first"),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				info, err := os.Stat(w.destination())
				if err != nil {
					t.Fatalf("the cut did not land after the mkdir of the destination: %v", err)
				}
				if !info.IsDir() {
					t.Fatalf("the destination is not a directory: %+v", info)
				}
				entries, err := os.ReadDir(w.destination())
				requireOK(t, err)
				if len(entries) != 0 {
					t.Fatalf("the cut did not land before the first file of the destination: the root holds %d entries, want the empty name the mkdir left", len(entries))
				}
				if hasRecord(t, next, "op:branch:copy|copy_register") {
					t.Fatal("the copy registration that confirms the root's identity landed before the cut")
				}
				if !surveyHasOp(t, next, "op:branch") {
					t.Fatalf("the unconfirmed root is not left for the second phase to resume: %v", surveyReports(t, next))
				}
			},
		},
		{
			name: "switch/10 confirmed identity, rows written, completion lost", contract: "switch 151-172 row 10",
			build: func(t *testing.T, w *crashWorld) {
				req := w.branchRequest("op:branch")
				req.Approve = w.approveBranch
				intent, err := w.inc.seat.PlanBranch(t.Context(), req)
				requireOK(t, err)
				_, err = w.inc.workspace.HandoffBranch(t.Context(), BranchHandoff{Intent: intent.Plan.Operation, Seat: w.inc.seat, Owner: w.switchOwner()})
				requireOK(t, err)
				w.intent = intent
				w.set.events.reset()
			},
			run: func(t *testing.T, w *crashWorld) any {
				_, err := w.inc.workspace.MaterializeBranch(t.Context(), w.materialize())
				requireOK(t, err)
				return nil
			},
			cut: atSeam(armBranchCutHook(branchCutBeforeComplete)),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				if !hasStep(t, next, "dir_identity") {
					t.Fatal("the confirmed identity was lost")
				}
				if hasStep(t, next, "dir_complete") {
					t.Fatal("a completion was recorded before its frame")
				}
				if _, bound := threadBindingOf(t, next, ThreadRef{StoreNamespace: "ns", ThreadID: "th-branch"}); bound {
					t.Fatal("the new thread was published before the completion")
				}
				if !surveyHasOp(t, next, "op:branch") {
					t.Fatalf("the accounted contents are not resumed: %v", surveyReports(t, next))
				}
			},
		},
		matrixRow{
			name: "switch/11 completion frame torn vs complete", contract: "switch 151-172 row 11",
			build: func(t *testing.T, w *crashWorld) {
				req := w.branchRequest("op:branch")
				req.Approve = w.approveBranch
				intent, err := w.inc.seat.PlanBranch(t.Context(), req)
				requireOK(t, err)
				_, err = w.inc.workspace.HandoffBranch(t.Context(), BranchHandoff{Intent: intent.Plan.Operation, Seat: w.inc.seat, Owner: w.switchOwner()})
				requireOK(t, err)
				w.intent = intent
				w.set.events.reset()
			},
			run: func(t *testing.T, w *crashWorld) any {
				_, err := w.inc.workspace.MaterializeBranch(t.Context(), w.materialize())
				requireOK(t, err)
				return nil
			},
			cut: lastWriteToLog(),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				_, bound := threadBindingOf(t, next, ThreadRef{StoreNamespace: "ns", ThreadID: "th-branch"})
				if bound != survive {
					t.Fatalf("new thread published=%v with survive=%t", bound, survive)
				}
				if survive {
					return
				}
				if hasStep(t, next, "dir_complete") {
					t.Fatal("a torn completion is a completion")
				}
			},
		},
		matrixRow{
			name: "switch/12 relocation marker interrupted", noDuty: true, noSeat: true, contract: "switch 151-172 row 12",
			build: func(t *testing.T, w *crashWorld) { w.prepareRelocation(t); w.set.events.reset() },
			run: func(t *testing.T, w *crashWorld) any {
				_, err := w.inc.workspace.Relocate(t.Context(), w.relocateRequest())
				requireOK(t, err)
				return nil
			},
			cut: atSeam(armRelocateFaultHook(relocateStageMarker)),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				if hasStep(t, next, "rehome_commit") {
					t.Fatal("a marker alone moved the registration")
				}
				reg, ok := next.workspace.LookupRoot(w.dirs[domainWS])
				if !ok || reg.RegistrationID != w.registID {
					t.Fatalf("the old official registration is not current: %+v %v", reg, ok)
				}
			},
		},
		matrixRow{
			name: "switch/12b relocation terminal frame torn vs complete", noDuty: true, noSeat: true, contract: "switch 151-172 row 12",
			build: func(t *testing.T, w *crashWorld) { w.prepareRelocation(t); w.set.events.reset() },
			run: func(t *testing.T, w *crashWorld) any {
				_, err := w.inc.workspace.Relocate(t.Context(), w.relocateRequest())
				requireOK(t, err)
				return nil
			},
			cut: lastWriteToLog(),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				committed := hasStep(t, next, "rehome_commit")
				if committed != survive {
					t.Fatalf("rehome_commit present=%v with survive=%t", committed, survive)
				}
				if survive {
					// The complete frame is adopted. The publication of the new
					// registration is the stage after the commit frame and is
					// not in the ledger: the reopen keeps the old official
					// registration current (never both lost), and whether the
					// committed relocation is republished is a finding for the
					// relocation lane, recorded in the evidence log.
					if reg, ok := next.workspace.LookupRoot(w.moved()); ok && reg.RegistrationID == w.registID {
						t.Fatalf("the relocation registered the source identity: %+v", reg)
					}
					if reg, ok := next.workspace.LookupRoot(w.dirs[domainWS]); !ok || reg.RegistrationID != w.registID {
						t.Fatalf("neither registration is current after the cut: %+v %v", reg, ok)
					}
					return
				}
				if reg, ok := next.workspace.LookupRoot(w.dirs[domainWS]); !ok || reg.RegistrationID != w.registID {
					t.Fatalf("a torn terminal frame left neither whole registration: %+v %v", reg, ok)
				}
			},
		}}
}

func (w *crashWorld) switchOwner() Owner { return Owner{HolderID: "holder-1", ClaimEpoch: 1} }

func (w *crashWorld) destination() string {
	return filepath.Join(w.base, "wsfs", branchesDirName, defaultLeaf("op:branch"))
}

// planBranch plans a branch to the parent node with the exact approval.
func (w *crashWorld) planBranch(t *testing.T) BranchIntent {
	t.Helper()
	req := w.branchRequest("op:branch")
	req.Approve = w.approveBranch
	intent, err := w.inc.seat.PlanBranch(t.Context(), req)
	requireOK(t, err)
	return intent
}

func (w *crashWorld) branchRequest(op OperationID) BranchRequest {
	return BranchRequest{
		Operation: op, Seat: w.inc.seat, Obligation: "ob-1", Owner: w.switchOwner(), Copy: w.copyState(),
		Thread: w.thread(), Base: w.version(), TargetV: VersionRef{LineID: w.line, NodeID: w.parent},
		NewThread: ThreadRef{StoreNamespace: "ns", ThreadID: "th-branch"}, FrontEnd: "ui",
		Rules: Scope{MaxFileBytes: 1 << 20, MaxFiles: 256, MaxDepth: 8, MaxTotalBytes: 1 << 24}, SaveOp: "op:save",
	}
}

// approveBranch builds the consent that approves a branch plan exactly.
func (w *crashWorld) approveBranch(plan BranchPlan) (Consent, error) {
	digest, err := switchSelectionDigest(plan.Selection)
	if err != nil {
		return Consent{}, err
	}
	return Consent{
		Principal: "ui", DecisionID: "decision-branch", ActorT: w.thread(),
		SourceR: w.inc.workspace.Registration(), SourceC: w.copyState(), SourceV: plan.SourceV,
		SourceTree: plan.SourceTree, TargetV: plan.TargetV, SelectionDigest: digest,
		ScopeHash: plan.ScopeHash, SealDigest: plan.Seal.Digest,
	}, nil
}

// loadIntent appends the load intent of the switch against the real
// registration of the copy.
func (w *crashWorld) loadIntent(t *testing.T, op string, node NodeID) {
	t.Helper()
	restore := holderRef(t, w.nodes.store, "op:restore", "restore_prepared")
	credential := ProgramCredential{
		CredentialID: "cred-2", Project: operationProject, Copy: w.copyState(), HostRunNo: 1,
		OperationID: "op:attempt", Program: Program{InstanceID: "prog-2", EngineeringProjectID: "eng-2"},
		DirtyVersion: 1, TargetNode: &node, ExpectedHash: w.tree,
	}
	appendRecord(t, w.nodes.store, op, &LoadIntentAsk{
		Project: operationProject, Obligation: "ob-1", ParentSwitchOp: "op:switch",
		AttemptOp: "op:attempt", Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1}, Copy: w.copyState(),
		SourceV:            VersionRef{LineID: w.line, NodeID: w.node},
		SourceProgram:      &Program{InstanceID: "prog-1", EngineeringProjectID: "eng-1"},
		SourceHigh:         2,
		SourceSavedThrough: 1,
		TargetC:            w.copyState(),
		TargetV:            VersionRef{LineID: w.line, NodeID: node},
		TargetProgram:      Program{InstanceID: "prog-2", EngineeringProjectID: "eng-2"},
		ExpectedTree:       w.tree,
		Credential:         credential,
		RestoreRef:         restore,
	}, &LoadIntentOut{AtUTCns: 40})
}

// filesNewWithRestore applies the switch and records a restore preparation
// of its own, the shape the load intent of the rows checks.
func (w *crashWorld) filesNewWithRestore(t *testing.T, sw OperationID) {
	t.Helper()
	_, _, _ = w.appliedSwitch(t, sw)
	w.nodes.restorePrepared(t, "op:restore", w.parent)
	w.nodes.store.syncAll(t)
	w.set.events.reset()
}

func (w *crashWorld) materialize() BranchMaterialize {
	return BranchMaterialize{Intent: "op:branch", Capacity: w.capacity(), Limits: w.limits()}
}

// armBranchCutHook makes the installer of the branch seam at one stage;
// the hook runs once and a nil hook removes the seam.
func armBranchCutHook(stage string) func(func()) {
	return func(h func()) {
		if h == nil {
			branchCut = nil
			return
		}
		var once sync.Once
		branchCut = func(s string) error {
			if s == stage {
				once.Do(h)
			}
			return nil
		}
	}
}

// armRelocateFaultHook makes the installer of the relocation seam at one
// stage.
func armRelocateFaultHook(stage string) func(func()) {
	return func(h func()) {
		if h == nil {
			relocateFault = nil
			return
		}
		var once sync.Once
		relocateFault = func(s string) error {
			if s == stage {
				once.Do(h)
			}
			return nil
		}
	}
}

func (w *crashWorld) moved() string { return filepath.Join(w.dirs[domainSlot], "moved") }

func (w *crashWorld) prepareRelocation(t *testing.T) {
	t.Helper()
	dst := w.moved()
	requireOK(t, os.Mkdir(dst, 0o755))
	requireOK(t, filepath.WalkDir(w.dirs[domainWS], func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(w.dirs[domainWS], path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	}))
	w.syncDir(domainSlot, w.dirs[domainSlot])
}

func (w *crashWorld) relocateRequest() RelocateRequest {
	return RelocateRequest{
		Operation: "op:relocate", Kind: RelocateCopy, Copy: w.copyState(), Thread: w.thread(),
		Destination: w.moved(), ConfirmationID: "decision-relocate",
		SourceV: VersionRef{LineID: w.line, NodeID: w.node}, NewT: &ThreadRef{StoreNamespace: "ns", ThreadID: "th-copy"},
		Rules: Scope{MaxFileBytes: 1 << 20, MaxFiles: 256, MaxDepth: 8, MaxTotalBytes: 1 << 24},
	}
}

// ---- redirect contract 144-162, project side ----

func redirectRows() []matrixRow {
	return []matrixRow{
		{
			name: "redirect/1 before the freeze is confirmed", noDuty: true, contract: "redirect 144-162 row 1",
			build: func(t *testing.T, w *crashWorld) { w.beginRedirectChain(t) },
			run:   func(t *testing.T, w *crashWorld) any { w.freeze(t); return nil },
			cut:   lastWriteToLog(),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				stage, found := redirectStageOf(t, w, next, "rd-1")
				if found != survive {
					t.Fatalf("freeze record present=%v with survive=%t", found, survive)
				}
				if found && stage != RedirectStageW {
					t.Fatalf("a surviving complete freeze is not honored as W: %q", stage)
				}
			},
		},
		{
			name: "redirect/2 after freeze, before original token persistence", noDuty: true, contract: "redirect 144-162 row 2",
			build: func(t *testing.T, w *crashWorld) { w.beginRedirectChain(t) },
			run:   func(t *testing.T, w *crashWorld) any { w.freeze(t); return nil },
			cut:   lastLogSync(),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				if stage, _ := redirectStageOf(t, w, next, "rd-1"); stage != RedirectStageW {
					t.Fatalf("the stage is %q, want W with no token", stage)
				}
				requireNoNewRun(t, w, next)
			},
		},
		{
			name: "redirect/3 after original token persistence, before settlement", noDuty: true, contract: "redirect 144-162 row 3",
			build: func(t *testing.T, w *crashWorld) { w.beginRedirectChain(t); w.freeze(t); w.set.events.reset() },
			run:   func(t *testing.T, w *crashWorld) any { w.recordToken(t); return nil },
			cut:   lastLogSync(),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				if stage, _ := redirectStageOf(t, w, next, "rd-1"); stage != RedirectStageP {
					t.Fatalf("the stage is %q, want P", stage)
				}
				state, _ := w.redirectOf(next, "rd-1")
				if state.Token == nil || state.Token.StartRef != w.start || state.HostRunNo != w.duty.HostRunNo || state.Thread != w.thread() {
					t.Fatalf("P does not keep the same start, namespace and run: %+v", state)
				}
				requireNoNewRun(t, w, next)
			},
		},
		{
			name: "redirect/6 session synced, project acknowledgement absent vs complete", noDuty: true, contract: "redirect 144-162 row 6",
			build: func(t *testing.T, w *crashWorld) {
				w.beginRedirectChain(t)
				w.freeze(t)
				w.recordToken(t)
				w.set.events.reset()
			},
			run: func(t *testing.T, w *crashWorld) any { w.confirm(t); return nil },
			cut: lastWriteToLog(),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				stage, _ := redirectStageOf(t, w, next, "rd-1")
				want := RedirectStageP
				if survive {
					want = RedirectStageS
				}
				if stage != want {
					t.Fatalf("the stage is %q, want %s: an absent or torn acknowledgement leaves P, a complete one is adopted as S", stage, want)
				}
				if !survive {
					if _, err := next.workspace.ConfirmRedirect(tContext(t), w.confirmRequest()); err != nil {
						t.Fatalf("the original token cannot be confirmed again after the reopen: %v", err)
					}
				}
			},
		},
		{
			name: "redirect/9 S durable, finish lost", noDuty: true, contract: "redirect 144-162 row 9",
			build: func(t *testing.T, w *crashWorld) {
				w.beginRedirectChain(t)
				w.freeze(t)
				w.recordToken(t)
				w.set.events.reset()
			},
			run: func(t *testing.T, w *crashWorld) any { w.confirm(t); return nil },
			cut: lastLogSync(),
			verdict: func(t *testing.T, w *crashWorld, next *incarnation, _ any, survive bool) {
				if stage, _ := redirectStageOf(t, w, next, "rd-1"); stage != RedirectStageS {
					t.Fatalf("the stage is %q, want S", stage)
				}
				again, err := next.workspace.ConfirmRedirect(tContext(t), w.confirmRequest())
				requireOK(t, err)
				if again.Stage != RedirectStageS || again.ConfirmedRef == (RecordRef{}) {
					t.Fatalf("the retry of the original confirmation did not return the recorded S: %+v", again)
				}
				other := w.confirmRequest()
				other.Operation = "rd-1:confirmed:again"
				if _, err := next.workspace.ConfirmRedirect(tContext(t), other); err == nil {
					t.Fatal("a second settlement of the settled redirect was accepted")
				}
			},
		},
	}
}

func tContext(t *testing.T) context.Context { return t.Context() }

func (w *crashWorld) freezeRequest() RedirectFreezeRequest {
	return RedirectFreezeRequest{
		Operation: "rd-1:freeze", RedirectID: "rd-1", Seat: w.inc.seat, Obligation: w.duty.Obligation,
		HostRunNo: w.duty.HostRunNo, Thread: w.thread(), Owner: w.duty.Owner,
		SourceC: w.copyState(), SourceV: w.version(), OpeningOp: OpeningOperation(w.duty.Obligation),
		SaveOp: SaveOperation(w.duty.Obligation), KernelRunID: "run-1",
	}
}

func (w *crashWorld) freeze(t *testing.T) {
	t.Helper()
	_, err := w.inc.workspace.FreezeRedirect(t.Context(), w.freezeRequest())
	requireOK(t, err)
}

func (w *crashWorld) tokenRequest() RedirectTokenRequest {
	return RedirectTokenRequest{
		Operation: "rd-1:token", RedirectID: "rd-1", Obligation: w.duty.Obligation, Thread: w.thread(),
		HostRunNo: w.duty.HostRunNo, StartRef: w.start, LastC: w.copyState(), Owner: w.duty.Owner,
		Token: w.token, ExitRef: w.exit,
	}
}

func (w *crashWorld) recordToken(t *testing.T) {
	t.Helper()
	_, err := w.inc.workspace.RecordRedirectToken(t.Context(), w.tokenRequest())
	requireOK(t, err)
}

func (w *crashWorld) confirmRequest() RedirectConfirmRequest {
	return RedirectConfirmRequest{
		Operation: "rd-1:confirmed", RedirectID: "rd-1", Obligation: w.duty.Obligation, Thread: w.thread(),
		HostRunNo: w.duty.HostRunNo, Owner: w.duty.Owner, LastC: w.copyState(), Origin: RedirectOriginalCancel,
		StartRef: &w.start, TerminalRef: &w.exit, ExitRef: &w.exit,
	}
}

func (w *crashWorld) confirm(t *testing.T) {
	t.Helper()
	_, err := w.inc.workspace.ConfirmRedirect(t.Context(), w.confirmRequest())
	requireOK(t, err)
}

// beginRedirectChain opens a run duty with its start expectation, its
// establishment and its cancelled exit, the shape the freeze, the token
// and the confirmation check.
func (w *crashWorld) beginRedirectChain(t *testing.T) {
	t.Helper()
	duty, err := w.inc.workspace.BeginRun(t.Context(), RunObligationRequest{
		Operation: "ob:run", Seat: w.inc.seat, Obligation: "ob-run", Thread: w.thread(), Copy: w.copyState(),
		Version: w.version(), Owner: Owner{HolderID: "holder-3", ClaimEpoch: 1}, Mode: "managed", ThreadHead: w.version(),
		PrepareOp: OpeningOperation("ob-run"), SaveOp: SaveOperation("ob-run"), InputPrefix: "hello",
	})
	requireOK(t, err)
	w.duty = duty
	w.token = SessionToken{ThreadID: "th-1", RunID: "run-1", ExpectedHead: 7}
	w.start, err = w.inc.workspace.RecordSessionExpect(t.Context(), SessionExpectRequest{
		Obligation: duty.Obligation, HostRunNo: duty.HostRunNo, Thread: w.thread(), Role: SessionRoleStart,
		KernelRunID: "run-1", RecordID: "run-1-start", Kind: "run_started", Schema: 2, PayloadSHA256: "start-digest",
	})
	requireOK(t, err)
	for _, e := range []ExecutionRecord{
		{Operation: "ob-run:established", Obligation: duty.Obligation, Kind: "established", Owner: duty.Owner, Start: duty.Start, Witness: "directRequest", KernelRunID: "run-1-start"},
		{Operation: "ob-run:exit:1", Obligation: duty.Obligation, Kind: "exit", Owner: duty.Owner, ExitClass: "cancelled", ExitToken: w.token.Encode(), LastC: w.copyState()},
	} {
		_, err := w.inc.workspace.RecordExecution(t.Context(), e)
		requireOK(t, err)
	}
	w.exit, err = w.inc.workspace.ExitOf(t.Context(), duty.Obligation, duty.Owner)
	requireOK(t, err)
	w.set.events.reset()
}

func (w *crashWorld) rollback(t *testing.T, op OperationID) error {
	t.Helper()
	_, err := w.inc.seat.RollbackFile(t.Context(), RollbackRequest{
		Operation: op, Seat: w.inc.seat, Obligation: "ob-1", Owner: w.switchOwner(), Copy: w.copyState(),
		Thread: w.thread(), Base: w.version(), Donor: w.donor, Path: "a.txt", FrontEnd: "ui",
		Rules: Scope{MaxFileBytes: 1 << 20, MaxFiles: 256, MaxDepth: 8, MaxTotalBytes: 1 << 24}, SaveOp: "op:save",
	}, func(plan SwitchPlan) (RollbackApproval, error) {
		apply := w.switchApply(plan)
		return RollbackApproval{Consent: apply.Consent, Grant: apply.Grant, Capacity: apply.Capacity, Limits: apply.Limits}, nil
	})
	return err
}

func (w *crashWorld) redirectOf(next *incarnation, id string) (RedirectState, bool) {
	states, err := next.workspace.RedirectsOfThread(tContext(w.t), w.thread())
	requireOK(w.t, err)
	for _, s := range states {
		if s.RedirectID == id {
			return s, true
		}
	}
	return RedirectState{}, false
}

// splitEntry splits one trace entry into its kind and its path.
func splitEntry(entry string) (string, string) {
	for i := 0; i < len(entry); i++ {
		if entry[i] == ':' {
			return entry[:i], entry[i+1:]
		}
	}
	return entry, ""
}

func (w *crashWorld) prepare(t *testing.T, op string) Grant {
	t.Helper()
	ask := w.nodes.preparedAskWith(w.parent, w.nodes.treeFirst)
	ask.Copy, ask.Grant.SourceC = w.copyState(), w.copyState()
	ask.Grant.ExpiryUTCns = time.Now().Add(time.Hour).UnixNano()
	appendRecord(t, w.nodes.store, op, ask, &PreparedOut{AtUTCns: 4, SpareLine: 900, Node: w.parent})
	w.nodes.store.syncAll(t)
	return ask.Grant
}

func (w *crashWorld) grant() Grant {
	return Grant{
		GrantID: "grant-1", Request: RequestAttempt{HostRunNo: 1, Thread: w.thread(), Round: 1, Attempt: 1},
		RegistrationID: "reg-1", ArgsByteLength: 3, ArgsSHA256: "args-1",
		SourceC: w.copyState(), SourceV: w.version(),
		PlanOrScopeDigest: planPartDigest(capturePlanRows()), ExpiryUTCns: time.Now().Add(time.Hour).UnixNano(),
	}
}

func capturePlanRows() []PlanRow {
	return []PlanRow{{
		Path: "a.txt", AllowedActions: []string{"replace"},
		ExpectedF:   FileState{Type: fileTypeRegular, Blob: blobPtr(contentHash([]byte("two")).String()), Size: 3, Mode: 0o644},
		MaxNewBytes: 1 << 20,
	}}
}

func (w *crashWorld) captureRequest() CaptureRequest {
	rows := capturePlanRows()
	return CaptureRequest{
		Seat: w.inc.seat, Operation: "op:capture", Obligation: "ob-1", Copy: w.copyState(),
		Call: ToolCall{
			Request:         RequestAttempt{HostRunNo: 1, Thread: w.thread(), Round: 1, Attempt: 1},
			DispatchOrdinal: 1, CallID: "call-1", RegistrationID: "reg-1",
			ToolName: "edit", ArgsByteLength: 3, ArgsSHA256: "args-1",
		},
		Grant:   w.grant(),
		Base:    w.version(),
		Targets: []string{"a.txt"},
		Rows:    rows,
		Plan: PlanSeal{
			PlanID: "plan-1", PartCount: 1, RowCount: uint64(len(rows)),
			Digest: planPartDigest(rows),
		},
		Limits: CaptureLimits{MaxPaths: 8, MaxWrites: 8, MaxFileBytes: 1 << 20},
		Stop: StopEvidence{
			Method: "cgroup", IssuerID: "host", InstanceID: "inst-1",
			ExecutionDomain: "domain-1", ArmID: "arm-1",
			OperationID: "op:capture", Copy: w.copyState(),
		},
		Window:        ScanWindow{Attempt: 1, StartUTCns: 10, EndUTCns: 11, ElapsedNS: 1},
		HostRunNo:     1,
		Description:   "the edit",
		DescriptionBy: "model",
	}
}

func (w *crashWorld) write(t *testing.T, grant Grant, ordinal uint64, content string) WriteReceipt {
	t.Helper()
	read, err := w.inc.workspace.ReadForUpdate(t.Context(), w.inc.seat, UpdateRequest{Path: "a.txt", Copy: w.copyState()})
	requireOK(t, err)
	row := PlanRow{Path: "a.txt", AllowedActions: []string{"replace"}, ExpectedF: read.Credential.State, MaxNewBytes: 1 << 20, ReadID: read.Credential.ReadID}
	receipt, err := w.inc.workspace.Replace(t.Context(), w.inc.seat, WriteRequest{
		Operation: "op:prepare", Ordinal: ordinal, Row: row, Read: read.Credential,
		Grant: grant, Limits: CaptureLimits{MaxPaths: 8, MaxWrites: 8, MaxFileBytes: 1 << 20},
		Data: []byte(content), Mode: 0o644,
	})
	if err != nil {
		live, readErr := os.ReadFile(filepath.Join(w.dirs[domainWS], "a.txt"))
		t.Logf("the replace of %q (ordinal %d) failed: %v; the live file holds %q (%v)", content, ordinal, err, live, readErr)
	}
	requireOK(t, err)
	return receipt
}

func (w *crashWorld) proofFor(op OperationID, ordinal uint64, receipt WriteReceipt) StopProof {
	p := w.proof(ordinal, receipt)
	p.Stop.OperationID = op
	return p
}

func (w *crashWorld) proof(ordinal uint64, receipt WriteReceipt) StopProof {
	blob := ""
	if receipt.New != nil && receipt.New.Blob != nil {
		blob = *receipt.New.Blob
	}
	return StopProof{
		Stop: StopEvidence{
			Method: "cgroup", IssuerID: "host", InstanceID: "inst-1",
			ExecutionDomain: "domain-1", ArmID: "arm-1",
			OperationID: "op:capture", Copy: w.copyState(),
		},
		Disposition: DispositionJoined, SealID: "seal-1", LastWriteOrdinal: ordinal, ReceiptBlob: blob,
	}
}

func (w *crashWorld) switchRequest(op OperationID) SwitchRequest {
	return SwitchRequest{
		Operation: op, Seat: w.inc.seat, Obligation: "ob-1", Owner: Owner{HolderID: "holder-1", ClaimEpoch: 1},
		Copy: w.copyState(), Thread: w.thread(), Base: w.version(),
		Selection: Selection{Action: switchActionWhole, Route: switchRouteHistory, TargetV: VersionRef{LineID: w.line, NodeID: w.parent}},
		FrontEnd:  "ui",
		Rules:     Scope{MaxFileBytes: 1 << 20, MaxFiles: 256, MaxDepth: 8, MaxTotalBytes: 1 << 24},
		SaveOp:    "op:save",
	}
}

func (w *crashWorld) switchApply(plan SwitchPlan) SwitchApplyRequest {
	digest, err := switchSelectionDigest(plan.Selection)
	requireOK(w.t, err)
	consent := Consent{
		Principal: "ui", DecisionID: "decision-1", ActorT: w.thread(),
		SourceR: w.inc.workspace.Registration(), SourceC: w.copyState(), SourceV: plan.SourceV,
		SourceTree: plan.SourceTree, TargetV: plan.Target, SelectionDigest: digest,
		ScopeHash: plan.ScopeHash, SealDigest: plan.Seal.Digest,
	}
	grant := Grant{
		GrantID: "grant-1", RegistrationID: w.registID,
		SourceC: w.copyState(), SourceV: plan.SourceV, PlanOrScopeDigest: plan.Seal.Digest,
	}
	return SwitchApplyRequest{Seat: w.inc.seat, Plan: plan, Grant: grant, Consent: consent, Capacity: w.capacity(), Limits: w.limits()}
}

func (w *crashWorld) capacity() *CapacityManager {
	workspace := filepath.Join(w.dirs[domainSlot], "arena-workspace")
	recovery := filepath.Join(w.dirs[domainSlot], "arena-recovery")
	requireOK(w.t, os.MkdirAll(workspace, 0o755))
	requireOK(w.t, os.MkdirAll(recovery, 0o755))
	w.syncDir(domainSlot, w.dirs[domainSlot])
	return NewCapacityManager(CapacityPlan{
		Workspace: CapacityArena{
			FsID: "fs-workspace", Root: workspace, ArenaID: "workspace",
			Enforce: true, Capacity: 1 << 20, MaxInodes: 256,
		},
		Recovery: CapacityArena{
			FsID: "fs-recovery", Root: recovery, ArenaID: "recovery",
			Enforce: true, Protect: true, Capacity: 1 << 20, MaxInodes: 256,
		},
	})
}

func (w *crashWorld) limits() CaptureLimits {
	return CaptureLimits{
		MaxPaths: 64, MaxWrites: 64, MaxFileBytes: 1 << 20,
		MaxStageBytes: 1 << 20, MaxPublishedBytes: 1 << 20, MaxRecoveryBytes: 1 << 20,
	}
}

// nthLogSync cuts right after the n-th sync of the repository log of the
// control trace.
func nthLogSync(n int) cutSpec { return cutSpec{kind: "nthlog", nth: n} }

// afterRecordSync cuts right after the sync of the record with the step
// that the control run appended (the first or the last one with it).
func afterRecordSync(step, which string) cutSpec {
	return cutSpec{kind: "record", step: step, which: which, delta: 0}
}

// beforeRecordSync cuts right before the sync of that record.
func beforeRecordSync(step, which string) cutSpec {
	return cutSpec{kind: "record", step: step, which: which, delta: -1}
}

// recordOrdinal returns the one-based position of the record among the
// records the control run appended, by sequence.
func recordOrdinal(t *testing.T, store *Store, after SeqMarker, step, which string) int {
	t.Helper()
	var seqs []uint64
	requireOK(t, store.withReadIndex(t.Context(), func(idx *index) error {
		for key, r := range idx.receipts {
			if key.step == step && r.seq > uint64(after) {
				seqs = append(seqs, r.seq)
			}
		}
		return nil
	}))
	slices.Sort(seqs)
	if len(seqs) == 0 {
		return 0
	}
	if which == "last" {
		seqs = seqs[len(seqs)-1:]
	}
	want := seqs[0]
	n := 0
	requireOK(t, store.withReadIndex(t.Context(), func(idx *index) error {
		for _, r := range idx.receipts {
			if r.seq > uint64(after) && r.seq <= want {
				n++
			}
		}
		return nil
	}))
	return n
}

// SeqMarker is the sequence of the last record before an operation.
type SeqMarker uint64

func lastSeqOf(t *testing.T, store *Store) SeqMarker {
	t.Helper()
	var seq uint64
	requireOK(t, store.withReadIndex(t.Context(), func(idx *index) error {
		for _, r := range idx.receipts {
			if r.seq > seq {
				seq = r.seq
			}
		}
		return nil
	}))
	return SeqMarker(seq)
}

func copyStateOf(t *testing.T, next *incarnation) copyState {
	t.Helper()
	var c copyState
	requireOK(t, next.workspace.store.withReadIndex(t.Context(), func(idx *index) error {
		c = *idx.ext.copies["copy-1"]
		return nil
	}))
	return c
}

func threadBindingOf(t *testing.T, next *incarnation, thread ThreadRef) (Expectation, bool) {
	t.Helper()
	var e Expectation
	var ok bool
	requireOK(t, next.workspace.store.withReadIndex(t.Context(), func(idx *index) error {
		e, ok = idx.ext.threads[threadKey(thread)]
		return nil
	}))
	return e, ok
}

func redirectStageOf(t *testing.T, w *crashWorld, next *incarnation, id string) (string, bool) {
	t.Helper()
	state, ok := w.redirectOf(next, id)
	return state.Stage, ok
}

// grantOf reads the grant of the preparation of the write operation.
func (w *crashWorld) grantOf(op string) Grant {
	var grant Grant
	requireOK(w.t, w.nodes.store.withReadIndex(w.t.Context(), func(idx *index) error {
		r := idx.receipts[receiptKey{op, "prepared"}]
		ask := &PreparedAsk{}
		if err := decodeCanonicalShape(r.ask, ask); err != nil {
			return err
		}
		grant = ask.Grant
		return nil
	}))
	return grant
}

// readyToPost prepares the capture and performs its first write, so the
// row under test starts at the Post.
func (w *crashWorld) readyToPost(t *testing.T) {
	t.Helper()
	grant := w.prepare(t, "op:prepare")
	handle, err := w.inc.workspace.Prepare(t.Context(), w.captureRequest())
	requireOK(t, err)
	receipt := w.write(t, grant, 1, "K1")
	w.handle, w.lastReceipt = handle, receipt
	w.set.events.reset()
}

func (w *crashWorld) post(t *testing.T) {
	t.Helper()
	_, err := w.inc.workspace.Post(t.Context(), CapturePostRequest{
		Seat: w.inc.seat, Handle: w.handle, Proof: w.proof(1, w.lastReceipt), Outcome: "completed",
	})
	requireOK(t, err)
}

// beginSaveDuty opens a managed run with its start and exit recorded, the
// shape the opening scan and the end save need, and runs the opening scan
// without committing it.
func (w *crashWorld) beginSaveDuty(t *testing.T) {
	t.Helper()
	owner := Owner{HolderID: "holder-2", ClaimEpoch: 1}
	duty, err := w.inc.workspace.BeginRun(t.Context(), RunObligationRequest{
		Operation: "op:ob-save", Seat: w.inc.seat, Obligation: "ob-save",
		Thread: w.thread(), Copy: w.copyState(), Version: w.version(), Owner: owner, Mode: "managed",
		ThreadHead: w.version(), PrepareOp: OpeningOperation("ob-save"), SaveOp: SaveOperation("ob-save"),
	})
	requireOK(t, err)
	for _, e := range []ExecutionRecord{
		{Operation: "op:ob-save:established", Obligation: duty.Obligation, Kind: "established", Owner: owner, Start: duty.Start, Witness: "directRequest", KernelRunID: "run-1"},
		{Operation: "op:ob-save:exit", Obligation: duty.Obligation, Kind: "exit", Owner: owner, ExitClass: "completed", LastC: w.copyState()},
	} {
		_, err := w.inc.workspace.RecordExecution(t.Context(), e)
		requireOK(t, err)
	}
	w.saveOwner = owner
	scan, err := w.inc.workspace.FullScan(t.Context(), w.inc.seat, ScanRequest{Occasion: ScanOpening, Base: w.version()})
	requireOK(t, err)
	w.openingScan = scan
	w.set.events.reset()
}

func (w *crashWorld) commitOpening(t *testing.T, op OperationID) {
	t.Helper()
	ob := ObligationID("ob-save")
	_, err := w.inc.workspace.CommitScan(t.Context(), ScanCommitRequest{
		Seat: w.inc.seat, Occasion: ScanOpening, ScanOp: OpeningOperation(ob), NodeOp: op, Obligation: &ob,
		Phase: "opening", Copy: w.copyState(), Base: w.version(), ExpectedHead: w.node,
		Generation: 1, Scope: w.openingScan.Scope, Result: w.openingScan,
	})
	requireOK(t, err)
}

func (w *crashWorld) savepoint(t *testing.T) {
	t.Helper()
	binding := BindEffect{
		Reason: "savepoint", CopyID: "copy-1", NewR: w.inc.workspace.Registration(),
		NewGeneration: 1, NewV: w.version(), Thread: w.thread(),
		ExpectedAfter: Expectation{CopyID: "copy-1", ExpectedLine: w.line, ExpectedGeneration: 1, AnchorNode: w.node},
	}
	_, err := w.inc.workspace.Savepoint(t.Context(), Savepoint{
		Operation: "op:ob-save:finish", Obligation: "ob-save", Owner: w.saveOwner, LastC: w.copyState(),
		SaveOp: SaveOperation("ob-save"), OpeningNode: w.node, BaseNode: w.node, Node: w.node, Line: w.line,
		Window: ScanWindow{Attempt: 2, StartUTCns: 20, EndUTCns: 21, ElapsedNS: 1}, Binding: &binding, Generation: 1,
	})
	requireOK(t, err)
}

// appliedSwitch plans and applies a switch to the parent node and returns
// the three values the commit needs.
func (w *crashWorld) appliedSwitch(t *testing.T, op OperationID) (SwitchPlan, SwitchApplyOutcome, SwitchApplyRequest) {
	t.Helper()
	plan, err := w.inc.seat.PlanSwitch(t.Context(), w.switchRequest(op))
	requireOK(t, err)
	apply := w.switchApply(plan)
	outcome, err := w.inc.seat.ApplySwitch(t.Context(), apply)
	requireOK(t, err)
	return plan, outcome, apply
}

func (w *crashWorld) commitRequest(plan SwitchPlan, apply SwitchApplyRequest) SwitchCommitRequest {
	return SwitchCommitRequest{Seat: w.inc.seat, Plan: plan, Apply: w.outcome, Consent: apply.Consent, Writes: w.outcome.Writes}
}

// ---- the stage contract 105-115: the durable boundaries of a confined operation ----

// leafOf makes a directory that reads as an empty exclusive cgroup leaf.
func leafOf(t *testing.T) string {
	t.Helper()
	leaf := filepath.Join(t.TempDir(), "leaf")
	requireOK(t, os.MkdirAll(leaf, 0o700))
	requireOK(t, os.WriteFile(filepath.Join(leaf, "cgroup.events"), []byte("populated 0\nfrozen 0\n"), 0o600))
	return leaf
}

// TestWorkspaceCrashMatrixStageBoundaries cuts a confined operation at each
// of its seven durable boundaries. The records the survey reads (prepared,
// stopped, write_plan) are appended through the model, and the boundary's
// own record lands under the cut — in the page cache, not synced — so it is
// lost with survive=false and kept with survive=true; the stage ledger of
// the slot domain holds the files up to the boundary throughout. A case
// passes only when the cut fired and the successor's survey names the
// boundary's verdict with the record kept and the previous verdict with it
// lost; the ledger-level takeover facts of each boundary are checked beside.
func TestWorkspaceCrashMatrixStageBoundaries(t *testing.T) {
	const op = "op:stage"
	scope := StageScope{
		Operation: OperationID(op),
		Copy:      CopyState{CopyID: "copy-1", RegistrationID: "reg-1", Generation: 1},
		Root:      "/tmp/stage-slot",
	}
	arm := ArmRecord{
		LaunchID: "launch-1", Operation: scope.Operation, Seat: "seat-1", Generation: 1,
		Nonce: "nonce-1", HostTGID: os.Getpid(), InitPID: os.Getpid(), LaunchTick: 42,
		BootID: "boot-1", NamespaceID: 7, SlotPath: scope.Root, SlotDevice: 1, SlotInode: 1,
		CgroupPath: leafOf(t), WrittenUnix: time.Now().UnixNano(),
	}
	receipt := WaitReceipt{LaunchID: arm.LaunchID, Operation: scope.Operation, Nonce: arm.Nonce, InitPID: arm.InitPID, LaunchTick: uint64(arm.LaunchTick), ExitCode: 0, Result: ProducerResultClean, WrittenUnix: arm.WrittenUnix}
	seal := SealRecord{LaunchID: arm.LaunchID, Operation: scope.Operation, SealID: "seal-1", Result: ProducerResultClean, WrittenUnix: arm.WrittenUnix}
	importable := ImportableSeal{Operation: scope.Operation, SealID: "seal-1", SlotPath: scope.Root, SlotDevice: 1, SlotInode: 1, Digest: "digest-1", Entries: 1, Synced: true, WrittenUnix: arm.WrittenUnix}
	decision := TakeoverDecision{DecisionID: "decision-1", ExpectedState: StateImportableSeal, Action: "cleanup", Operation: scope.Operation, WrittenUnix: arm.WrittenUnix}
	type ledgerStep struct {
		name    string
		write   func(t *testing.T, l *StageLedger)
		facts   TakeoverFacts
		want    string
		salvage bool
	}
	ledger := []ledgerStep{
		{"1 prepared and slot allocation intent, no armed record", func(t *testing.T, l *StageLedger) {}, TakeoverFacts{BootID: "boot-1"}, StateNotStarted, false},
		{"2 armed before or after GO", func(t *testing.T, l *StageLedger) { requireOK(t, l.WriteArm(arm)) }, TakeoverFacts{BootID: "boot-1", LauncherAlive: true}, StateArmed, false},
		{"3 same boot, no receipt yet, exclusive leaf empty", func(t *testing.T, l *StageLedger) {
			requireOK(t, l.WriteArm(arm))
			if _, found, err := l.ReadReceipt(arm.LaunchID); err != nil || found {
				t.Fatalf("a receipt exists before the launcher synced one: found=%v err=%v", found, err)
			}
		}, TakeoverFacts{BootID: "boot-1", CgroupEmpty: true}, StateStopObserved, true},
		{"4 launcher lost, no cgroup, same boot", func(t *testing.T, l *StageLedger) { requireOK(t, l.WriteArm(arm)) }, TakeoverFacts{BootID: "boot-1"}, StateArmed, false},
		{"4b launcher lost, another boot", func(t *testing.T, l *StageLedger) { requireOK(t, l.WriteArm(arm)) }, TakeoverFacts{BootID: "boot-2"}, StateStopObserved, true},
		{"5 stopped, no durable plan", func(t *testing.T, l *StageLedger) {
			requireOK(t, l.WriteArm(arm))
			requireOK(t, l.WriteReceipt(receipt))
			requireOK(t, l.WriteSeal(seal))
			if _, found, err := l.ReadImportableSeal("seal-1"); err != nil || found {
				t.Fatalf("an import is sealed without a plan: found=%v err=%v", found, err)
			}
		}, TakeoverFacts{BootID: "boot-1", ReceiptSynced: true}, StateProducerSealed, false},
		{"6 plan pinned, slot sealed for import", func(t *testing.T, l *StageLedger) {
			requireOK(t, l.WriteArm(arm))
			requireOK(t, l.WriteReceipt(receipt))
			requireOK(t, l.WriteSeal(seal))
			requireOK(t, l.WriteImportableSeal(importable))
			got, found, err := l.ReadImportableSeal("seal-1")
			if err != nil || !found || !got.Synced || got.Digest != "digest-1" {
				t.Fatalf("the sealed slot is not recoverable: found=%v err=%v seal=%+v", found, err, got)
			}
		}, TakeoverFacts{BootID: "boot-1", ReceiptSynced: true}, StateProducerSealed, false},
		{"7 terminal disposition synced", func(t *testing.T, l *StageLedger) {
			requireOK(t, l.WriteArm(arm))
			requireOK(t, l.WriteReceipt(receipt))
			requireOK(t, l.WriteSeal(seal))
			requireOK(t, l.WriteImportableSeal(importable))
			requireOK(t, l.WriteDecision(decision))
			got, found, err := l.ReadDecision("decision-1")
			if err != nil || !found || got.Action != "cleanup" || got.ExpectedState != StateImportableSeal {
				t.Fatalf("the terminal disposition is not recoverable: found=%v err=%v decision=%+v", found, err, got)
			}
		}, TakeoverFacts{BootID: "boot-1", ReceiptSynced: true}, StateProducerSealed, false},
	}
	// The project side of each boundary: the records before the boundary are
	// durable, the boundary's own record is appended under the cut, and the
	// survey of the successor names the verdict the contract gives the kept
	// record, or the verdict of the previous boundary when it is lost.
	project := []struct {
		name, contract string
		before         func(t *testing.T, w *crashWorld)
		under          func(t *testing.T, w *crashWorld)
		lost, kept     RecoveryAction
		lostMust       string
		lostMustNot    string
		keptMust       string
	}{
		{"1 prepared and slot allocation intent", "stage 105-115 row 1",
			func(t *testing.T, w *crashWorld) { w.nodes.reserveStage(t, "res-1"); w.nodes.store.syncAll(t) },
			func(t *testing.T, w *crashWorld) { w.nodes.prepare(t, op) },
			"", RecoveryDecide, "", "", ReportCandidateKept},
		{"5 stopped, no durable plan", "stage 105-115 row 5",
			func(t *testing.T, w *crashWorld) {
				w.nodes.reserveStage(t, "res-1")
				w.nodes.prepare(t, op)
				w.nodes.store.syncAll(t)
			},
			func(t *testing.T, w *crashWorld) {
				appendRecord(t, w.nodes.store, op+":stopped", &StoppedAsk{Project: operationProject, OwnerOp: op, Copy: w.nodes.copyState(), Proof: StopProof{Stop: StopEvidence{Method: "cgroup", IssuerID: "host", InstanceID: "inst-1", ExecutionDomain: "domain-1", ArmID: "arm-1", OperationID: op, Copy: w.nodes.copyState()}, Disposition: DispositionJoined, SealID: "seal-1"}}, &StoppedOut{AtUTCns: 50})
			},
			RecoveryDecide, RecoveryDecide, ReportStopUnproved, "", ""},
		{"6 plan pinned, live writes possible", "stage 105-115 row 6",
			func(t *testing.T, w *crashWorld) {
				w.nodes.reserveStage(t, "res-1")
				w.nodes.prepare(t, op)
				appendRecord(t, w.nodes.store, op+":stopped", &StoppedAsk{Project: operationProject, OwnerOp: op, Copy: w.nodes.copyState(), Proof: StopProof{Stop: StopEvidence{Method: "cgroup", IssuerID: "host", InstanceID: "inst-1", ExecutionDomain: "domain-1", ArmID: "arm-1", OperationID: op, Copy: w.nodes.copyState()}, Disposition: DispositionJoined, SealID: "seal-1"}}, &StoppedOut{AtUTCns: 50})
				w.nodes.store.syncAll(t)
			},
			func(t *testing.T, w *crashWorld) {
				appendRecord(t, w.nodes.store, string(captureNodeOp(op, "writeplan")), &WritePlanAsk{Project: operationProject, CaptureOp: op, Copy: w.nodes.copyState(), StageSealID: "seal-1", NetPlanSeal: PlanSeal{PlanID: "plan-1", PartCount: 1, RowCount: 1, Digest: "digest-1"}, CandidateTree: w.tree, BlockerTree: w.tree}, &WritePlanOut{AtUTCns: 60})
			},
			RecoveryDecide, RecoveryAdvance, ReportCandidateKept, "", ""},
	}
	for _, step := range ledger {
		t.Run("ledger/"+step.name, func(t *testing.T) {
			w := newCrashWorldOpts(t, false, false)
			dir := filepath.Join(w.dirs[domainSlot], "ledger")
			live, err := NewStageLedger(dir, scope)
			requireOK(t, err)
			step.write(t, live)
			w.inc.end(t)
			successor, err := NewStageLedger(dir, scope)
			requireOK(t, err)
			state, err := successor.Takeover(arm.LaunchID, step.facts)
			requireOK(t, err)
			if state.State != step.want || state.SalvageOnly != step.salvage || state.AutoImport {
				t.Fatalf("%s: the successor reports %+v, want %s salvage=%v and never an automatic import", step.name, state, step.want, step.salvage)
			}
		})
	}
	for _, p := range project {
		for _, survive := range []bool{false, true} {
			t.Run(p.name+"/"+map[bool]string{false: "lost", true: "kept"}[survive], func(t *testing.T) {
				w := newCrashWorldOpts(t, true, false)
				for _, m := range w.set.models {
					m.survive = survive
				}
				p.before(t, w)
				w.set.events.reset()
				if !runSeamCut(t, w.set, func(hook func()) {
					for _, m := range w.set.models {
						m.afterWrite = func(path string) {
							if strings.HasSuffix(path, "/log") {
								hook()
							}
						}
					}
				}, func() { p.under(t, w) }) {
					t.Fatalf("%s: the cut never fired", p.name)
				}
				for _, m := range w.set.models {
					m.afterWrite = nil
				}
				w.inc.end(t)
				next := w.inc.reopen(t, w)
				if next.workspace == nil {
					t.Fatalf("%s: the workspace did not reopen", p.name)
				}
				want := p.lost
				if survive {
					want = p.kept
				}
				got, reports := surveyActionOf(t, next, op)
				if got != want {
					t.Fatalf("%s with survive=%t: the survey names %q (%v), want %q: the boundary's record is %s", p.name, survive, got, reports, want, map[bool]string{false: "lost", true: "kept"}[survive])
				}
				check := p.lostMust
				if survive {
					check = p.keptMust
				}
				if check != "" && !slices.Contains(reports, check) {
					t.Fatalf("%s with survive=%t: the survey reports %v, want %q among them", p.name, survive, reports, check)
				}
				if !survive && p.lostMustNot != "" && slices.Contains(reports, p.lostMustNot) {
					t.Fatalf("%s lost: the survey reports %v, which must not name %q", p.name, reports, p.lostMustNot)
				}
			})
		}
	}
}

// surveyActionOf returns the action the survey gives the holders of one
// operation, or "" when none is listed.
func surveyActionOf(t *testing.T, next *incarnation, op string) (RecoveryAction, []string) {
	t.Helper()
	steps, err := next.workspace.SurveyRecovery(t.Context())
	requireOK(t, err)
	var action RecoveryAction
	var reports []string
	for _, s := range steps {
		if s.Op != op && !strings.HasPrefix(s.Op, op+":") {
			continue
		}
		if action == "" {
			action = s.Action
		}
		reports = append(reports, s.Reports...)
	}
	return action, reports
}

// ---- process-kill seams skip defers ----

// TestCrashSeamsSkipDefers parks the operation at each function-field seam
// a process kill can hit, ends the incarnation while it is parked, and
// checks that the deferred cleanup of the operation did not run: a killed
// process runs none. The reopen after each kill folds a consistent ledger.
func TestCrashSeamsSkipDefers(t *testing.T) {
	type seam struct {
		name    string
		install func(hook func()) (restore func())
		build   func(t *testing.T, w *crashWorld)
		run     func(w *crashWorld) error
	}
	seams := []seam{
		{"captureHook/postRead", func(hook func()) func() {
			previous := captureHook
			captureHook = func(string) { hook() }
			return func() { captureHook = previous }
		}, func(t *testing.T, w *crashWorld) { w.readyToPost(t) },
			func(w *crashWorld) error {
				_, err := w.inc.workspace.Post(tContext(w.t), CapturePostRequest{Seat: w.inc.seat, Handle: w.handle, Proof: w.proof(1, w.lastReceipt), Outcome: "completed"})
				return err
			}},
		{"rollbackBeforeCommit", func(hook func()) func() {
			previous := rollbackBeforeCommit
			rollbackBeforeCommit = hook
			return func() { rollbackBeforeCommit = previous }
		}, func(t *testing.T, w *crashWorld) {
			d := commitNode(t, w.nodes.store, "op:donor", NodeRequest{NewLine: "donor", Parent: w.node, Changes: []Change{blobChange("a.txt", "donor-a", 0o644)}})
			w.donor = VersionRef{LineID: d.Line, NodeID: d.ID}
			w.nodes.store.syncAll(t)
			w.set.events.reset()
		}, func(w *crashWorld) error { return w.rollback(w.t, "op:switch") }},
		{"writeApply", func(hook func()) func() {
			previous := writeApply
			writeApply = func(apply func() error) error { hook(); return apply() }
			return func() { writeApply = previous }
		}, func(t *testing.T, w *crashWorld) { w.prepare(t, "op:prepare") },
			func(w *crashWorld) error {
				grant := w.grantOf("op:prepare")
				read, err := w.inc.workspace.ReadForUpdate(tContext(w.t), w.inc.seat, UpdateRequest{Path: "a.txt", Copy: w.copyState()})
				if err != nil {
					return err
				}
				row := PlanRow{Path: "a.txt", AllowedActions: []string{"replace"}, ExpectedF: read.Credential.State, MaxNewBytes: 1 << 20, ReadID: read.Credential.ReadID}
				_, err = w.inc.workspace.Replace(tContext(w.t), w.inc.seat, WriteRequest{
					Operation: "op:prepare", Ordinal: 1, Row: row, Read: read.Credential, Grant: grant,
					Limits: CaptureLimits{MaxPaths: 8, MaxWrites: 8, MaxFileBytes: 1 << 20}, Data: []byte("K1"), Mode: 0o644,
				})
				return err
			}},
	}
	for _, s := range seams {
		t.Run(s.name, func(t *testing.T) {
			w := newCrashWorld(t)
			s.build(t, w)
			w.set.events.reset()
			k := newKillSeam()
			restore := s.install(k.arm())
			var deferred, answered atomic.Bool
			var runErr error
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer func() { deferred.Store(true) }()
				runErr = s.run(w)
				answered.Store(true)
			}()
			select {
			case <-k.entered:
			case <-time.After(30 * time.Second):
				t.Fatalf("%s: the operation never reached the seam", s.name)
			}
			if deferred.Load() {
				t.Fatalf("%s: the operation's deferred cleanup ran while it was parked at the seam", s.name)
			}
			w.inc.end(t)
			restore()
			k.finish()
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Fatalf("%s: the parked operation never returned after the incarnation ended", s.name)
			}
			if answered.Load() && runErr == nil {
				t.Fatalf("%s: the operation answered against a dead incarnation", s.name)
			}
			next := w.inc.reopen(t, w)
			if next.workspace == nil {
				t.Fatalf("%s: the workspace did not reopen after the kill", s.name)
			}
			assertInvariants(t, next.workspace.store)
			site := w.site("a.txt")
			allowed := map[string][]string{"captureHook/postRead": {"two", "K1"}, "rollbackBeforeCommit": {"two", "donor-a"}, "writeApply": {"two"}}[s.name]
			if !slices.Contains(allowed, site) {
				t.Fatalf("%s: the site holds %q after the kill, want one of %v", s.name, site, allowed)
			}
			if c := copyStateOf(t, next); c.Node != w.node {
				t.Fatalf("%s: the killed operation committed a node: %+v", s.name, c)
			}
		})
	}
}

// ---- the named cases of the revision (R31, R44) ----

// TestWorkspaceCrash_HardLinkAliasEqualLengthOverwrite pins the alias case
// on the workspace domain: a foreign overwrite of the same length through
// one of two names of one inode is undone for both names when it was not
// synced and reaches both when it was, and the write service compares the
// bytes it reads now, never the name or the size.
func TestWorkspaceCrash_HardLinkAliasEqualLengthOverwrite(t *testing.T) {
	for _, synced := range []bool{false, true} {
		t.Run(map[bool]string{false: "unsynced", true: "synced"}[synced], func(t *testing.T) {
			w := newCrashWorld(t)
			ws := w.set.models[1]
			requireOK(t, ws.Link(filepath.Join(w.dirs[domainWS], "a.txt"), filepath.Join(w.dirs[domainWS], "alias.txt")))
			w.syncDir(domainWS, w.dirs[domainWS])
			f, err := ws.OpenFile(filepath.Join(w.dirs[domainWS], "alias.txt"), os.O_WRONLY, 0)
			requireOK(t, err)
			_, err = f.WriteAt([]byte("six"), 0)
			requireOK(t, err)
			if synced {
				requireOK(t, f.Sync())
			}
			requireOK(t, f.Close())
			w.inc.end(t)
			want := "two"
			if synced {
				want = "six"
			}
			for _, name := range []string{"a.txt", "alias.txt"} {
				if got := w.site(name); got != want {
					t.Fatalf("%s after the cut = %q, want %q", name, got, want)
				}
			}
			next := w.inc.reopen(t, w)
			if next.workspace == nil {
				t.Fatal("the workspace did not reopen")
			}
		})
	}
}

// TestWorkspaceCrash_CrossDirectoryRenameNewAncestors pins the rename case
// on the workspace domain through the write service's directory seam: a
// file created under a directory chain that was never synced is gone with
// the chain after the cut, and survives with it once the chain is synced.
func TestWorkspaceCrash_CrossDirectoryRenameNewAncestors(t *testing.T) {
	for _, synced := range []bool{false, true} {
		t.Run(map[bool]string{false: "unsynced", true: "synced"}[synced], func(t *testing.T) {
			w := newCrashWorld(t)
			wsDir, err := openWriteDir(w.dirs[domainWS])
			requireOK(t, err)
			requireOK(t, wsDir.Mkdir("new", 0o755))
			deep, err := openWriteDir(filepath.Join(w.dirs[domainWS], "new"))
			requireOK(t, err)
			requireOK(t, deep.Mkdir("deep", 0o755))
			leaf, err := openWriteDir(filepath.Join(w.dirs[domainWS], "new", "deep"))
			requireOK(t, err)
			f, err := leaf.OpenFile("f.txt", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
			requireOK(t, err)
			_, err = f.Write([]byte("payload"))
			requireOK(t, err)
			requireOK(t, f.Sync())
			requireOK(t, f.Close())
			if synced {
				requireOK(t, leaf.Sync())
				requireOK(t, deep.Sync())
				requireOK(t, wsDir.Sync())
			}
			if got := w.site(filepath.Join("new", "deep", "f.txt")); got != "payload" {
				t.Fatalf("the live tree holds %q", got)
			}
			w.inc.end(t)
			_, statErr := os.Stat(filepath.Join(w.dirs[domainWS], "new"))
			if synced && statErr != nil {
				t.Fatalf("the synced chain was lost: %v", statErr)
			}
			if !synced && statErr == nil {
				t.Fatal("the unsynced chain survived the cut")
			}
			next := w.inc.reopen(t, w)
			if next.workspace == nil {
				t.Fatal("the workspace did not reopen")
			}
		})
	}
}

// TestWorkspaceCrash_ForeignCompleteFrameSurvivesThenSecondCut pins the
// takeover case on the workspace ledger: a complete frame another holder
// wrote without syncing survives one cut, the next open adopts it after
// the supplemental sync, and a second cut that loses every unpromoted byte
// still finds it.
func TestWorkspaceCrash_ForeignCompleteFrameSurvivesThenSecondCut(t *testing.T) {
	w := newCrashWorld(t)
	for _, m := range w.set.models {
		m.survive = true
	}
	ask, err := encodeCanonical(describeAsk{Node: w.node, By: "user", Text: "foreign revision"})
	requireOK(t, err)
	prepared, err := prepareRecord(record{Seq: w.inc.workspace.store.idx.seq + 1, Fmt: logFormat, Op: "op:foreign", Step: stepCommit, Kind: kindDescribe, Ask: ask, Out: json.RawMessage("null")})
	requireOK(t, err)
	requireOK(t, w.inc.workspace.store.withProject(t.Context(), func() error {
		_, err := w.inc.workspace.store.logFile.WriteAt(prepared.frame, w.inc.workspace.store.logEnd)
		return err
	}))
	w.inc.end(t)
	next := w.inc.reopen(t, w)
	if next.workspace == nil || !hasRecord(t, next, "op:foreign|c") {
		t.Fatalf("the surviving foreign frame was not adopted: %v", surveyReports(t, next))
	}
	next.end(t)
	for _, m := range next.set.models {
		m.survive = false
	}
	next.end(t)
	third := next.reopen(t, w)
	if third.workspace == nil || !hasRecord(t, third, "op:foreign|c") {
		t.Fatal("the takeover did not make the foreign frame durable for the second cut")
	}
	assertInvariants(t, third.workspace.store)
}

// TestWorkspaceCrash_CreateAcknowledgedThenCut pins the acknowledged
// creation of the workspace registration (R44 at the workspace level):
// once the first open answered, a cut right after it reopens the same
// registration, copy and binding, exactly.
func TestWorkspaceCrash_CreateAcknowledgedThenCut(t *testing.T) {
	w := newCrashWorldOpts(t, false, true)
	acknowledged := snapshotState(t, w, w.inc.workspace)
	w.inc.end(t)
	next := w.inc.reopen(t, w)
	if next.workspace == nil || next.seat == nil {
		t.Fatal("the acknowledged workspace did not reopen with its seat")
	}
	assertAcknowledgedExact(t, acknowledged, snapshotState(t, w, next.workspace))
}

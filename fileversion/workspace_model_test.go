package fileversion

// The extension of the power-loss model of row 14 over the four
// filesystems of a managed run: the repository, the workspace, the stage
// slot and the session store. The model itself is the one of fsys_model_test.go;
// this file adds the two things the upper layers need to be cut by it.
//
// The first is the write service: it reaches the managed tree through the
// openWriteDir seam and os.Root, so without an adapter its temporary
// files, its syncs and its directory syncs would happen outside the model
// and survive every cut. modelWriteDir routes every one of them into the
// modeled filesystem of the workspace, so a cut can land between the
// candidate's sync, the installation, the directory sync and the receipt.
//
// The second is the four-domain set. The repository, the workspace, the
// stage slot and the session store are four independent filesystems with
// four independent directory-entry images; a sync on one of them promotes
// nothing on the others, and one crash cuts all four at the same durable
// action.
//
// The acknowledged-state rule lives here too: once an operation answered,
// a cut may leave exactly the acknowledged operation and bytes, never
// "the old or the new state". assertAcknowledgedExact takes one snapshot
// and compares with it alone; the pre-answer cuts keep the two-state
// verdict of the crash matrix.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// modelWriteDir is one held directory of the managed tree, backed by the
// model. Every name is resolved inside the directory, as the production
// osWriteDir does.
type modelWriteDir struct {
	m   *modelFS
	dir string
}

// newModelWriteDir opens a directory of a modeled filesystem for the write
// service.
func newModelWriteDir(set *modelFSSet, path string) (writeDir, error) {
	m, p, err := set.route(path)
	if err != nil {
		return nil, fmt.Errorf("fileversion: open the directory %s: %w", path, err)
	}
	return &modelWriteDir{m: m, dir: p}, nil
}

func (d *modelWriteDir) at(name string) string { return filepath.Join(d.dir, name) }

func (d *modelWriteDir) OpenFile(name string, flag int, perm os.FileMode) (writeHandle, error) {
	f, err := d.m.OpenFile(d.at(name), flag, perm)
	if err != nil {
		return nil, err
	}
	return &modelWriteHandle{modelFile: f.(*modelFile)}, nil
}

func (d *modelWriteDir) Open(name string) (writeHandle, error) {
	f, err := d.m.OpenFile(d.at(name), os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	return &modelWriteHandle{modelFile: f.(*modelFile)}, nil
}

func (d *modelWriteDir) Lstat(name string) (os.FileInfo, error) { return d.m.Lstat(d.at(name)) }
func (d *modelWriteDir) Stat() (os.FileInfo, error)             { return d.m.Stat(d.dir) }
func (d *modelWriteDir) Link(oldname, newname string) error {
	return d.m.Link(d.at(oldname), d.at(newname))
}
func (d *modelWriteDir) Rename(oldname, newname string) error {
	return d.m.Rename(d.at(oldname), d.at(newname))
}
func (d *modelWriteDir) Remove(name string) error { return d.m.Remove(d.at(name)) }
func (d *modelWriteDir) Mkdir(name string, perm os.FileMode) error {
	return d.m.Mkdir(d.at(name), perm)
}
func (d *modelWriteDir) Close() error { return nil }

// Sync promotes the entries of the held directory through the model.
func (d *modelWriteDir) Sync() error {
	h, err := d.m.OpenDir(d.dir)
	if err != nil {
		return err
	}
	if err := h.Sync(); err != nil {
		_ = h.Close()
		return err
	}
	return h.Close()
}

// modelWriteHandle is one open file of the managed tree through the model.
// The write service writes the candidate sequentially and sets its mode,
// which the model does not track, so the mode goes to the real file.
type modelWriteHandle struct {
	*modelFile
	off int64
}

func (h *modelWriteHandle) Write(p []byte) (int, error) {
	n, err := h.WriteAt(p, h.off)
	h.off += int64(n)
	return n, err
}

func (h *modelWriteHandle) Chmod(mode os.FileMode) error {
	return os.Chmod(h.path, mode)
}

// installModelWriteDir routes the write service of every workspace into
// the model for the lifetime of the test.
func installModelWriteDir(t *testing.T, set *modelFSSet) {
	t.Helper()
	previous := openWriteDir
	openWriteDir = func(path string) (writeDir, error) {
		m, p, err := set.route(path)
		if err != nil || p != m.root && !strings.HasPrefix(p, m.root+string(filepath.Separator)) {
			// Outside every mount the production seam serves the directory.
			return openOSWriteDir(path)
		}
		return &modelWriteDir{m: m, dir: p}, nil
	}
	t.Cleanup(func() { openWriteDir = previous })
}

// The four filesystems of a managed run, by name.
const (
	domainRepo    = "repo"
	domainWS      = "ws"
	domainSlot    = "slot"
	domainSession = "session"
)

// crashWorld is one managed run built over four modeled filesystems: the
// repository, the workspace, the stage slot and the session store. The
// root registry and the lock files are outside the model; they are opened
// through syscall and carry no durable data of the lanes.
type crashWorld struct {
	t            *testing.T
	base         string
	dirs         map[string]string
	set          *modelFSSet
	before       map[int]string
	registryPath string

	// nodes is the fixture of the ledger the other tests share
	nodes *operationFixture

	// inc is the live incarnation
	inc *incarnation

	registID string
	line     LineID
	node     NodeID
	parent   NodeID
	tree     string

	// setupObjects is the object bytes of the repository after the setup
	setupObjects int64

	// seatless leaves the copy without a seat, for the rows whose lane
	// takes the copy itself
	seatless bool

	// mark is the last record sequence before the operation of a row
	mark SeqMarker

	// the handles the rows carry from their build to their run
	handle      CaptureHandle
	lastReceipt WriteReceipt
	plan        SwitchPlan
	outcome     SwitchApplyOutcome
	apply       SwitchApplyRequest
	donor       VersionRef
	intent      BranchIntent
	saveOwner   Owner
	openingScan ScanResult
	duty        RunObligation
	token       SessionToken
	start       RecordRef
	exit        RecordRef
}

// newCrashWorld builds the world and its first incarnation: a repository
// with a line of two nodes, a registered copy whose site holds the bytes
// of the head, a bound thread, an open duty and a seat.
func newCrashWorld(t *testing.T) *crashWorld {
	t.Helper()
	return newCrashWorldOpts(t, true, true)
}

// newCrashWorldOpts builds the world; withoutDuty leaves the copy without
// an open duty, for the rows that open a run duty of their own.
func newCrashWorldOpts(t *testing.T, withDuty, withSeat bool) *crashWorld {
	t.Helper()
	if !platformSupported() {
		t.Skip("repository locking unavailable")
	}
	base := t.TempDir()
	w := &crashWorld{t: t, base: base, seatless: !withSeat, dirs: map[string]string{
		domainRepo:    filepath.Join(base, "repofs", "repo"),
		domainWS:      filepath.Join(base, "wsfs", "ws"),
		domainSlot:    filepath.Join(base, "slotfs", "slot"),
		domainSession: filepath.Join(base, "sessionfs", "session"),
	}}
	w.set = newModelFSSet(t, w.dirs[domainRepo], w.dirs[domainWS], w.dirs[domainSlot], w.dirs[domainSession])
	installModelWriteDir(t, w.set)
	// The registry lives inside the universe of the session domain, so the
	// death of an incarnation releases its lock with every other descriptor
	// the set owns.
	w.registryPath = filepath.Join(base, "sessionfs", "control", "roots.json")
	requireOK(t, os.MkdirAll(filepath.Dir(w.registryPath), 0o700))

	w.before = snapshotFDs(t, w.set)
	w.nodes = &operationFixture{store: w.createRepo(t), copyID: "copy-1", obligation: "ob-1"}
	w.nodes.root = w.nodes.store.root
	first := commitNode(t, w.nodes.store, "op:node-1", NodeRequest{
		NewLine: "main", Changes: []Change{blobChange("a.txt", "one", 0o644)},
	})
	second := commitNode(t, w.nodes.store, "op:node-2", NodeRequest{
		Line: first.Line, Parent: first.ID, Changes: []Change{blobChange("a.txt", "two", 0o644)},
	})
	w.nodes.first, w.nodes.second = first, second
	w.nodes.treeFirst, w.nodes.treeSecond = nodeTreeHash(t, w.nodes.store, first.ID), nodeTreeHash(t, w.nodes.store, second.ID)
	w.line, w.node, w.parent = second.Line, second.ID, first.ID
	w.tree = w.nodes.treeSecond

	// The workspace: a durable site with the bytes of the head.
	requireOK(t, w.set.Mkdir(w.dirs[domainWS], 0o755))
	w.syncDir(domainWS, filepath.Dir(w.dirs[domainWS]))
	w.syncDir(domainWS, w.dirs[domainWS])
	modelWrite(t, w.set.models[1], filepath.Join(w.dirs[domainWS], "a.txt"), "two", true)
	requireOK(t, os.Chmod(filepath.Join(w.dirs[domainWS], "a.txt"), 0o644))
	w.syncDir(domainWS, w.dirs[domainWS])
	// The stage slot and the session store exist as durable roots.
	for _, m := range w.set.models[2:] {
		requireOK(t, m.Mkdir(m.root, 0o700))
		syncModelDir(t, m, filepath.Dir(m.root))
		syncModelDir(t, m, m.root)
	}

	registry, err := OpenRootRegistry(w.registryPath)
	requireOK(t, err)
	registration, err := registry.RegisterRoot(t.Context(), w.dirs[domainWS])
	requireOK(t, err)
	w.registID = registration.RegistrationID
	appendRecord(t, w.nodes.store, "op:project", &ProjectOpenAsk{
		Project: operationProject, MetaProjectID: "meta-1", ShortRadix: 36, ShortWidth: 6,
	}, &ProjectOpenOut{AtUTCns: 1})
	appendRecord(t, w.nodes.store, "op:copy", &CopyRegisterAsk{
		Project:       operationProject,
		CopyID:        "copy-1",
		Registration:  &registration,
		ScopeHash:     "scope-1",
		Visibility:    "online",
		InitialV:      VersionRef{LineID: w.line, NodeID: w.node},
		BaselineImage: NodeImage{Kind: "existing", NodeID: w.node, Tree: w.tree},
	}, &CopyRegisterOut{
		AtUTCns: 2, NewCopyCodes: []uint64{1}, Generation: 1, CopyCode: 1,
		Node: w.node, Line: w.line,
	})
	appendRecord(t, w.nodes.store, "op:bind", &BindAsk{
		Project: operationProject,
		Effect: BindEffect{
			Reason: "register", CopyID: "copy-1", NewR: registration, NewGeneration: 1,
			NewV:   VersionRef{LineID: w.line, NodeID: w.node},
			Thread: w.thread(),
			ExpectedAfter: Expectation{
				CopyID: "copy-1", ExpectedLine: w.line,
				ExpectedGeneration: 1, AnchorNode: w.node,
			},
		},
	}, &BindOut{AtUTCns: 3, Generation: 1})
	requireOK(t, registry.RegisterCopy(t.Context(), registration.RegistrationID, "copy-1"))
	if withDuty {
		appendRecord(t, w.nodes.store, "op:obligation", &ObligationOpenAsk{
			Project:          operationProject,
			Obligation:       "ob-1",
			Thread:           w.thread(),
			Copy:             w.copyState(),
			Version:          VersionRef{LineID: w.line, NodeID: w.node},
			Owner:            Owner{HolderID: "holder-1", ClaimEpoch: 1},
			Mode:             "managed",
			ThreadHeadBefore: VersionRef{LineID: w.line, NodeID: w.node},
			PrepareOp:        "op:prepare",
			SaveOp:           "op:save",
			InputPrefix:      "hello",
		}, &ObligationOpenOut{AtUTCns: 4, NewRunNos: []uint64{1}, HostRunNo: 1, Node: w.node})
	}
	w.nodes.store.syncAll(t)
	w.inc = w.incarnation(t)
	firstStore := w.nodes.store
	w.nodes.store = w.inc.workspace.store
	requireOK(t, firstStore.Close())
	w.set.events.reset()
	w.setupObjects = freshObjectBytes(t, w.dirs[domainRepo])
	w.set.events.reset()
	return w
}

// incarnation is one live process over the world: the model set it
// opened, the descriptor snapshot taken before it opened anything, the
// workspace and the seat. end kills it the way a power cut does.
type incarnation struct {
	set       *modelFSSet
	before    map[int]string
	workspace *Workspace
	seat      *Seat
}

// incarnation opens the first incarnation. Its descriptor snapshot was
// taken before the world existed, so every descriptor it opens inside the
// modeled filesystems is released by end.
func (w *crashWorld) incarnation(t *testing.T) *incarnation {
	t.Helper()
	workspace, seat := w.openIncarnation(t, w.set)
	if workspace == nil || (seat == nil && !w.seatless) {
		t.Fatalf("the first incarnation did not open: workspace=%v seat=%v", workspace != nil, seat != nil)
	}
	t.Cleanup(func() { _ = workspace.Close() })
	return &incarnation{set: w.set, before: w.before, workspace: workspace, seat: seat}
}

// end kills the incarnation: every model handle and every descriptor it
// opened inside the modeled filesystems is released, and the durable image
// is restored.
func (in *incarnation) end(t *testing.T) {
	t.Helper()
	if in.seat != nil && in.seat.release != nil {
		in.seat.release()
	}
	endIncarnation(t, in.set, in.before)
}

// reopen opens the next incarnation after this one ended. A nil seat means
// the workspace refused the seat (recovery mode, a frozen thread or a
// pending holder); the caller asserts which.
func (in *incarnation) reopen(t *testing.T, w *crashWorld) *incarnation {
	t.Helper()
	set := newModelFSSet(t, w.dirs[domainRepo], w.dirs[domainWS], w.dirs[domainSlot], w.dirs[domainSession])
	installModelWriteDir(t, set)
	before := snapshotFDs(t, set)
	workspace, seat := w.openIncarnation(t, set)
	if workspace != nil {
		t.Cleanup(func() { _ = workspace.Close() })
	}
	return &incarnation{set: set, before: before, workspace: workspace, seat: seat}
}

// createRepo creates the repository of the world through the model.
func (w *crashWorld) createRepo(t *testing.T) *Store {
	t.Helper()
	s, err := Create(t.Context(), w.dirs[domainRepo], withFS(w.set))
	requireOK(t, err)
	return s
}

// syncDir promotes the entries of one directory of one domain through the
// model.
func (w *crashWorld) syncDir(domain, dir string) {
	t := w.t
	t.Helper()
	m := w.model(domain)
	syncModelDir(t, m, dir)
}

// model returns the modeled filesystem of one domain.
func (w *crashWorld) model(domain string) *modelFS {
	for _, m := range w.set.models {
		if m.root == w.dirs[domain] {
			return m
		}
	}
	w.t.Fatalf("no modeled filesystem for domain %s", domain)
	return nil
}

func (w *crashWorld) thread() ThreadRef {
	return ThreadRef{StoreNamespace: "ns", ThreadID: "th-1"}
}

func (w *crashWorld) copyState() CopyState {
	return CopyState{CopyID: "copy-1", RegistrationID: w.registID, Generation: 1}
}

func (w *crashWorld) version() VersionRef {
	return VersionRef{LineID: w.line, NodeID: w.node}
}

// site reads one file of the managed tree.
func (w *crashWorld) site(name string) string {
	w.t.Helper()
	data, err := os.ReadFile(filepath.Join(w.dirs[domainWS], name))
	requireOK(w.t, err)
	return string(data)
}

// openIncarnation opens a fresh incarnation over the world's directories:
// a new model set, the repository reopened, the workspace opened and the
// seat taken. The seat of the earlier incarnation is gone with it.
func (w *crashWorld) openIncarnation(t *testing.T, set *modelFSSet) (*Workspace, *Seat) {
	t.Helper()
	workspace, err := OpenWorkspace(t.Context(), WorkspaceConfig{
		RepositoryPath:   w.dirs[domainRepo],
		RootRegistryPath: w.registryPath,
		WorkspacePath:    w.dirs[domainWS],
		Project:          operationProject,
		StoreNamespace:   "ns",
		ThreadID:         "th-1",
		Options:          []Option{withFS(set)},
	})
	if err != nil {
		return workspace, nil
	}
	if w.seatless {
		return workspace, nil
	}
	seat, err := workspace.Acquire(t.Context(), AdmissionRequest{
		CopyID: "copy-1", Thread: w.thread(), Mode: "write",
	})
	if err != nil {
		return workspace, nil
	}
	return workspace, seat
}

// syncAll makes every durable action so far durable: the log file and the
// directories of the repository. Used between the setup and the operation
// under test, so a cut never lands in the setup.
func (s *Store) syncAll(t *testing.T) {
	t.Helper()
	requireOK(t, s.withProject(t.Context(), func() error {
		if err := s.logFile.Sync(); err != nil {
			return err
		}
		return s.takeover(true)
	}))
}

// snapshotState renders the exact state of a live workspace as one
// canonical string: the copy (node, line, generation), the thread binding,
// the line head, every record of the ledger by operation and step, the
// bytes of every file of the site, the redirects of the thread and the
// recovery steps the survey reports. Two equal strings are the same
// state; a string that differs in any component is another state.
func snapshotState(t *testing.T, w *crashWorld, workspace *Workspace) string {
	t.Helper()
	var b strings.Builder
	s := workspace.store
	requireOK(t, s.withReadIndex(t.Context(), func(idx *index) error {
		c := idx.ext.copies["copy-1"]
		if c == nil {
			return errors.New("the copy is not in the projection")
		}
		fmt.Fprintf(&b, "copy=%s/%d/%v/%v;", c.CopyID, c.Generation, c.Line, c.Node)
		fmt.Fprintf(&b, "head=%v;", idx.lines[w.line].Head)
		if e, ok := idx.ext.threads[threadKey(w.thread())]; ok {
			fmt.Fprintf(&b, "binding=%s/%v/%d/%v;", e.CopyID, e.ExpectedLine, e.ExpectedGeneration, e.AnchorNode)
		} else {
			fmt.Fprintf(&b, "binding=none;")
		}
		keys := make([]string, 0, len(idx.receipts))
		for key := range idx.receipts {
			keys = append(keys, key.op+"|"+key.step)
		}
		slices.Sort(keys)
		for _, key := range keys {
			sep := strings.IndexByte(key, '|')
			r := idx.receipts[receiptKey{op: key[:sep], step: key[sep+1:]}]
			fmt.Fprintf(&b, "rec=%s:%s;", key, string(r.out))
		}
		return nil
	}))
	entries, err := os.ReadDir(w.dirs[domainWS])
	requireOK(t, err)
	for _, e := range entries {
		if e.IsDir() || e.Name() == rootMarkerName {
			continue
		}
		data, err := os.ReadFile(filepath.Join(w.dirs[domainWS], e.Name()))
		requireOK(t, err)
		fmt.Fprintf(&b, "site=%s:%q;", e.Name(), string(data))
	}
	redirects, err := workspace.RedirectsOfThread(t.Context(), w.thread())
	requireOK(t, err)
	for _, r := range redirects {
		fmt.Fprintf(&b, "redirect=%s:%s;", r.RedirectID, r.Stage)
	}
	steps, err := workspace.SurveyRecovery(t.Context())
	requireOK(t, err)
	for _, step := range steps {
		fmt.Fprintf(&b, "step=%s|%s|%d|%s;", step.Kind, step.Op, step.Seq, strings.Join(step.Reports, ","))
	}
	return b.String()
}

// assertAcknowledgedExact fails the test unless the state after the cut is
// exactly the acknowledged state. The comparison has one operand: the
// snapshot taken when the operation answered. An earlier state is a
// failure, as is any other state.
func assertAcknowledgedExact(t *testing.T, acknowledged, got string) {
	t.Helper()
	if acknowledged != got {
		t.Fatalf("the state after the acknowledged operation and the cut is not the acknowledged state\n got %s\nwant %s", got, acknowledged)
	}
}

// killSeam is a process-kill seam: when the operation reaches it, the
// goroutine running the operation parks forever, so no deferred cleanup of
// the operation runs, exactly as a killed process runs none. The test
// proceeds once entered is closed.
type killSeam struct {
	entered chan struct{}
	release chan struct{}
	fired   atomic.Bool
}

func newKillSeam() *killSeam {
	return &killSeam{entered: make(chan struct{}), release: make(chan struct{})}
}

// arm makes the hook function of the seam. The hook fires once; a second
// arrival passes through.
func (k *killSeam) arm() func() {
	return func() {
		if k.fired.Swap(true) {
			return
		}
		close(k.entered)
		<-k.release
	}
}

// skip reports whether the operation reached the seam.
func (k *killSeam) reached() bool {
	select {
	case <-k.entered:
		return true
	default:
		return false
	}
}

// finish releases the parked goroutine after the incarnation ended. The
// operation then meets discarded handles and returns; the deferred
// cleanups run against a dead incarnation and change nothing durable.
func (k *killSeam) finish() {
	select {
	case <-k.release:
	default:
		close(k.release)
	}
}

// probeTrace is used while developing the matrix: it runs one operation
// and returns the trace of its durable actions.
func probeTrace(t *testing.T, w *crashWorld, op func()) []string {
	t.Helper()
	w.set.events.reset()
	op()
	trace := w.set.events.trace
	w.set.events.reset()
	return trace
}

// ---- the model over the four domains ----

// TestWorkspaceModel_FourDomainsHaveIndependentImages pins the four-domain
// rule: a new ancestor chain in each domain is promoted only by its own
// directory syncs, and one crash cuts all four at the same durable action.
func TestWorkspaceModel_FourDomainsHaveIndependentImages(t *testing.T) {
	w := newCrashWorldOpts(t, false, false)
	made := map[string]string{}
	for i, domain := range []string{domainRepo, domainWS, domainSlot, domainSession} {
		chain := filepath.Join(w.dirs[domain], "a", "b")
		requireOK(t, w.set.Mkdir(filepath.Join(w.dirs[domain], "a"), 0o700))
		requireOK(t, w.set.Mkdir(chain, 0o700))
		made[domain] = chain
		switch i {
		case 0: // both levels synced
			w.syncDir(domain, filepath.Join(w.dirs[domain], "a"))
			w.syncDir(domain, w.dirs[domain])
		case 1: // the leaf only
			w.syncDir(domain, filepath.Join(w.dirs[domain], "a"))
		case 2: // nothing
		case 3: // the parent only
			w.syncDir(domain, w.dirs[domain])
		}
	}
	w.inc.end(t)
	want := map[string]bool{domainRepo: true, domainWS: false, domainSlot: false, domainSession: false}
	for domain, chain := range made {
		_, err := os.Stat(chain)
		present := err == nil
		if present != want[domain] {
			t.Fatalf("%s: chain present=%v after the cut, want %v (a directory entry lives only once its own parent was synced)", domain, present, want[domain])
		}
	}
	for domain, parent := range map[string]bool{domainWS: false, domainSession: true} {
		if _, err := os.Stat(filepath.Join(w.dirs[domain], "a")); (err == nil) != parent {
			t.Fatalf("%s: the synced parent entry present=%v, want %v", domain, err == nil, parent)
		}
	}
}

// TestWorkspaceModel_UnconfirmedWriteLostAndSurvives runs both verdicts of
// the model in every domain: an unsynced write is lost by a cut that drops
// the page cache and kept by one whose page cache had reached the disk.
func TestWorkspaceModel_UnconfirmedWriteLostAndSurvives(t *testing.T) {
	for _, survive := range []bool{false, true} {
		t.Run(map[bool]string{false: "lost", true: "survives"}[survive], func(t *testing.T) {
			w := newCrashWorldOpts(t, false, false)
			for _, m := range w.set.models {
				m.survive = survive
			}
			paths := map[string]string{}
			for i, domain := range []string{domainRepo, domainWS, domainSlot, domainSession} {
				paths[domain] = filepath.Join(w.dirs[domain], fmt.Sprintf("u%d.txt", i))
				modelWrite(t, w.model(domain), paths[domain], "unconfirmed", false)
			}
			w.inc.end(t)
			for domain, path := range paths {
				_, err := os.Stat(path)
				if (err == nil) != survive {
					t.Fatalf("%s: unsynced write present=%v with survive=%t", domain, err == nil, survive)
				}
			}
		})
	}
}

// TestWorkspaceModel_WriteServiceGoesThroughModel pins the adapter: every
// durable action of a write service replacement appears in the model's
// trace, so a cut can land between them.
func TestWorkspaceModel_WriteServiceGoesThroughModel(t *testing.T) {
	w := newCrashWorld(t)
	grant := w.prepare(t, "op:prepare")
	w.set.events.reset()
	receipt := w.write(t, grant, 1, "K1")
	if !receipt.Verified() {
		t.Fatalf("the write was not verified: %+v", receipt)
	}
	trace := w.set.events.trace
	var temp, candidate, intent, dir, receiptSync bool
	for _, e := range trace {
		kind, path := splitEntry(e)
		switch {
		case kind == "file" && strings.Contains(path, ".fv-write-"):
			temp = true
		case strings.Contains(path, objectsName+"/"):
			candidate = true
		case kind == "file" && strings.HasSuffix(path, "/log"):
			if !intent {
				intent = true
			} else {
				receiptSync = true
			}
		case kind == "dir" && path == w.dirs[domainWS]:
			dir = true
		}
	}
	if !temp || !candidate || !intent || !dir || !receiptSync {
		t.Fatalf("the write service's durable actions through the model: temp=%v candidate=%v intent=%v dir=%v receipt=%v trace=%v", temp, candidate, intent, dir, receiptSync, trace)
	}
	// The order the contract names: candidate, intent, installation's
	// directory sync, receipt.
	order := []string{}
	for _, e := range trace {
		kind, path := splitEntry(e)
		switch {
		case strings.Contains(path, objectsName+"/") && kind == "file":
			order = append(order, "candidate")
		case kind == "file" && strings.HasSuffix(path, "/log"):
			order = append(order, "log")
		case kind == "dir" && path == w.dirs[domainWS]:
			order = append(order, "dir")
		}
	}
	compact := []string{}
	for i, o := range order {
		if len(compact) == 0 || compact[len(compact)-1] != o {
			compact = append(compact, o)
		}
		_ = i
	}
	if got := strings.Join(compact, ","); got != "candidate,log,dir,log" {
		t.Fatalf("the durable order of a replacement is %q, want candidate,log,dir,log", got)
	}
}

// TestAcknowledgedStateIsExact pins the acknowledged-state rule: after an
// operation answered, a cut that loses every unpromoted byte leaves exactly
// the acknowledged operation and bytes. The comparison has one operand, the
// snapshot taken at the answer; an earlier state fails as does any other.
func TestAcknowledgedStateIsExact(t *testing.T) {
	const sw = "op:switch"
	operations := []struct {
		name string
		run  func(t *testing.T, w *crashWorld)
	}{
		{"write replace", func(t *testing.T, w *crashWorld) {
			grant := w.prepare(t, "op:prepare")
			w.write(t, grant, 1, "K1")
		}},
		{"capture prepare", func(t *testing.T, w *crashWorld) {
			_, err := w.inc.workspace.Prepare(t.Context(), w.captureRequest())
			requireOK(t, err)
		}},
		{"capture post", func(t *testing.T, w *crashWorld) { w.readyToPost(t); w.post(t) }},
		{"switch apply and commit", func(t *testing.T, w *crashWorld) {
			plan, outcome, apply := w.appliedSwitch(t, sw)
			_, err := w.inc.seat.CommitSwitch(t.Context(), SwitchCommitRequest{Seat: w.inc.seat, Plan: plan, Apply: outcome, Consent: apply.Consent, Writes: outcome.Writes})
			requireOK(t, err)
		}},
		{"redirect freeze, token and confirm", func(t *testing.T, w *crashWorld) {
			w.beginRedirectChain(t)
			w.freeze(t)
			w.recordToken(t)
			w.confirm(t)
		}},
	}
	for _, op := range operations {
		t.Run(op.name, func(t *testing.T) {
			w := newCrashWorld(t)
			op.run(t, w)
			acknowledged := snapshotState(t, w, w.inc.workspace)
			w.inc.end(t)
			next := w.inc.reopen(t, w)
			if next.workspace == nil {
				t.Fatalf("%s: the workspace did not reopen after the acknowledged operation", op.name)
			}
			assertAcknowledgedExact(t, acknowledged, snapshotState(t, w, next.workspace))
			assertInvariants(t, next.workspace.store)
		})
	}
}

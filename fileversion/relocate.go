package fileversion

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// The relocation lane: a copy whose directory was renamed, was moved to
// another filesystem or was copied, and the explicit registration of
// another directory that carries the marker of the copy.
//
// A copied marker grants nothing. The physical identity of a directory —
// its device and inode numbers — is the evidence, and the ledger says
// which registration a copy belongs to. Three kinds of relocation exist:
//
//   - move: the directory kept its physical identity under another name.
//     The old name must be demonstrably absent, the destination must be
//     the registered object and the user must confirm. The copy keeps its
//     number and its version, gets a fresh registration and the next
//     generation, and keeps its marker.
//   - migrate: the destination is another physical object that carries
//     the marker. It becomes the same copy only when the user confirmed
//     it as the sole source, a complete scan found its content equal to
//     the accepted saved manifest and the old writers are positively
//     excluded. Otherwise the call refuses; the caller registers the
//     directory as a copy or gives up. The destination gets a fresh
//     marker through the common writer.
//   - copy: the destination is another physical object with the copied
//     marker and is registered as an independent copy. Its actual
//     content is scanned, the baseline is committed on a line of its own
//     based on the node the caller selected, the differences are kept,
//     and the copy gets a new registration, a new number, a seat, a
//     thread and generation one. The original is not touched.
//
// The order of one relocation is fixed. The locks come in the order of
// the package: the registry lock, the copy locks of the affected copies
// in ID order, and the project lock per step. The facts are checked
// under the project lock against the ledger and against the registry.
// The preparation frame rehome_prepared is synced before any metadata
// write. A migration and a copy install the fresh marker through the
// write service against the verified old marker bytes, and the
// identities and the contents are checked again. The terminal frame
// rehome_commit opens the new registration: only this frame makes the
// new registration current. The registry learns the candidate and
// forgets the retired registration right after the frame.
//
// A retry of the same operation finds the preparation and reconciles at
// the prepared candidate: the destination must still be the candidate
// object, and its marker must be the old one or the fresh one. A marker
// alone opens neither path. Before the commit the new location is
// unavailable to ordinary writes, because the ledger still names the
// old registration; after the commit the retired registration cannot be
// used even if its old path returns, because the ledger and the registry
// no longer know it. No relocation deletes an old directory and no
// relocation copies a user file to make a failed verification pass.

// The kinds of relocation.
const (
	// RelocateMove is the relocation of a copy whose directory kept its
	// physical identity under another name.
	RelocateMove = "move"

	// RelocateMigrate is the relocation of a copy whose directory now
	// is another physical object.
	RelocateMigrate = "migrate"

	// RelocateCopy is the explicit registration of another physical
	// object that carries the marker of the copy as an independent copy.
	RelocateCopy = "copy"
)

// The two marker kinds of the labeled write authorization. A marker
// write is authorized by the record that prepared it, never by a model
// grant, and the authorization of one kind opens nothing of the other.
const (
	// authorizationDirectoryMarker authorizes the marker of a directory
	// the directory lane created.
	authorizationDirectoryMarker = "directory_marker"

	// authorizationRelocationMarker authorizes the fresh marker of a
	// relocation.
	authorizationRelocationMarker = "relocation_marker"
)

// relocateFault is the test seam of the lane. When set, it runs after
// the named stage became durable; an error it returns ends the call as
// a cut would. The stages are prepared, marker, registry and commit.
var relocateFault func(stage string) error

const (
	relocateStagePrepared = "prepared"
	relocateStageMarker   = "marker"
	relocateStageRegistry = "registry"
	relocateStageCommit   = "commit"
)

// RelocateRequest is one explicit relocation of a copy.
type RelocateRequest struct {
	// Operation names the relocation. A retry of the same relocation
	// uses the same name.
	Operation OperationID

	// Kind is one of move, migrate and copy.
	Kind string

	// Copy names the copy and the generation the caller expects it at.
	Copy CopyState

	// Thread is the thread that acts. Its expectation must be the one
	// the ledger holds for the copy.
	Thread ThreadRef

	// Expectation is the thread's expectation as the caller holds it.
	// A zero field is not compared; a set field must match the ledger.
	Expectation Expectation

	// Destination is the path of the destination directory. It must
	// exist: a relocation never creates a directory.
	Destination string

	// ConfirmationID is the user's decision that confirms the
	// relocation. One decision confirms one relocation.
	ConfirmationID string

	// SoleSource is the user's confirmation that the destination of a
	// migration is the sole source of the copy. A migration without it
	// is refused.
	SoleSource bool

	// SourceV is the node the baseline of a copy is based on. A copy
	// requires it; a move and a migration keep the version of the copy
	// and name none.
	SourceV VersionRef

	// NewT is the thread of the new copy of a copy relocation. An empty
	// thread gets a derived one in the namespace of the acting thread.
	NewT *ThreadRef

	// NewCopyID is the identifier of the new copy of a copy relocation.
	// An empty ID gets the default: r- plus the first 32 hex digits of
	// the digest of the operation.
	NewCopyID string

	// NewLineName is the name of the line of the new copy. An empty name
	// gets the default: the new copy ID.
	NewLineName string

	// Rules are the scope rules of the scan a migration or a copy runs.
	Rules Scope

	// Never are the absolute paths the scan must never read.
	Never []string
}

// RelocateResult is what a relocation installed.
type RelocateResult struct {
	// Operation names the relocation.
	Operation OperationID

	// Kind is the kind of the relocation.
	Kind string

	// Copy is the state of the copy after the relocation.
	Copy CopyState

	// Registration is the registration the copy belongs to after the
	// relocation.
	Registration Registration

	// Version is the version the copy shows after the relocation.
	Version VersionRef

	// Thread is the thread whose expectation moved: the acting thread
	// for a move and a migration, the new thread for a copy.
	Thread ThreadRef

	// Expectation is that thread's expectation after the relocation.
	Expectation Expectation

	// PrepareRef is the preparation frame.
	PrepareRef RecordRef

	// CommitRef is the terminal frame.
	CommitRef RecordRef

	// Marker is the receipt of the marker write of a migration or a
	// copy. A move keeps its marker and has none.
	Marker *WriteReceipt

	// Authorization is the labeled authorization the marker write ran
	// under: the relocation marker of the preparation, with no model
	// credential.
	Authorization WriteAuthorization
}

// relocateCopyID returns the identifier of the new copy of a copy
// relocation.
func relocateCopyID(req RelocateRequest) string {
	if req.NewCopyID != "" {
		return req.NewCopyID
	}
	sum := sha256.Sum256([]byte(req.Operation))
	return "r-" + hex.EncodeToString(sum[:16])
}

// checkRelocateShape validates the request before any lock is taken.
func checkRelocateShape(req RelocateRequest) error {
	if !req.Operation.Valid() {
		return fmt.Errorf("fileversion: the relocation names no operation: %w", ErrInvalid)
	}
	switch req.Kind {
	case RelocateMove, RelocateMigrate, RelocateCopy:
	default:
		return fmt.Errorf("fileversion: the relocation kind %q is unknown: %w", req.Kind, ErrInvalid)
	}
	if req.Copy.CopyID == "" || req.Copy.Generation == 0 {
		return fmt.Errorf("fileversion: the relocation names no copy or no generation: %w", ErrInvalid)
	}
	if req.Thread.ThreadID == "" || req.Thread.StoreNamespace == "" {
		return fmt.Errorf("fileversion: the relocation names no thread: %w", ErrInvalid)
	}
	if req.Destination == "" || !filepath.IsAbs(req.Destination) {
		return fmt.Errorf("fileversion: the destination %q is not an absolute path: %w", req.Destination, ErrInvalid)
	}
	if req.ConfirmationID == "" {
		return fmt.Errorf("fileversion: the relocation has no confirmation: %w", ErrApprovalRequired)
	}
	if req.Kind == RelocateCopy && req.SourceV.NodeID == 0 {
		return fmt.Errorf("fileversion: a copy relocation names no source node: %w", ErrInvalid)
	}
	if req.Kind == RelocateMigrate && !req.SoleSource {
		return fmt.Errorf("fileversion: the migration was not confirmed as the sole source: %w", ErrApprovalRequired)
	}
	if req.Kind != RelocateCopy && req.SourceV.NodeID != 0 {
		return fmt.Errorf("fileversion: a %s keeps the version of the copy and names no source node: %w", req.Kind, ErrInvalid)
	}
	if req.NewCopyID != "" && (req.Kind != RelocateCopy || !validCopyID(req.NewCopyID)) {
		return fmt.Errorf("fileversion: the copy ID %q is not usable for a %s: %w", req.NewCopyID, req.Kind, ErrInvalid)
	}
	if req.NewLineName != "" && (req.Kind != RelocateCopy || !validLineName(req.NewLineName)) {
		return fmt.Errorf("fileversion: the line name %q is not usable for a %s: %w", req.NewLineName, req.Kind, ErrInvalid)
	}
	if req.NewT != nil && (req.Kind != RelocateCopy || req.NewT.ThreadID == "" || req.NewT.StoreNamespace == "") {
		return fmt.Errorf("fileversion: the new thread %q is not usable for a %s: %w", req.NewT.ThreadID, req.Kind, ErrInvalid)
	}
	return nil
}

// Relocate relocates a copy: it moves the registration of a renamed or
// migrated directory, or registers a copied directory as an independent
// copy.
//
// The call starts without a copy lock and takes the registry lock, the
// copy locks of the affected copies in ID order and then the project
// lock per step. The copy of a move or a migration is claimed for the
// whole call, so no second run of this process seats it; a writer that
// still runs is refused from the ledger, never assumed stopped because
// a lock was free. A call that holds a copy lock or the project lock
// through this handle is refused by the order guard.
func (w *Workspace) Relocate(ctx context.Context, req RelocateRequest) (RelocateResult, error) {
	if err := checkRelocateShape(req); err != nil {
		return RelocateResult{}, err
	}
	newCopyID := relocateCopyID(req)
	locked := &relocateLocks{w: w}
	defer locked.release()
	seatCopy := req.Copy.CopyID
	if req.Kind == RelocateCopy {
		seatCopy = newCopyID
	}
	// The claim of the physical copy comes before any lock: a copy a
	// run of this process owns is refused, whoever holds its lock.
	if err := locked.claim(seatCopy); err != nil {
		return RelocateResult{}, err
	}
	releaseRegistry, err := w.acquireRegistry(ctx)
	if err != nil {
		return RelocateResult{}, err
	}
	defer releaseRegistry()
	if err := locked.lock(ctx, seatCopy); err != nil {
		return RelocateResult{}, err
	}
	r := &relocation{req: req, w: w, newCopyID: newCopyID}
	if err := r.run(ctx); err != nil {
		return RelocateResult{}, err
	}
	return r.result, nil
}

// relocateLocks holds the copy locks and the seat claims of one
// relocation.
type relocateLocks struct {
	w        *Workspace
	releases []func()
	keys     []seatKey
}

// claim takes the process-wide claim of a physical copy, so a copy a run
// owns is refused instead of waited for.
func (l *relocateLocks) claim(copyID string) error {
	key := seatKey{repo: l.w.store.info.id, copyID: copyID}
	if err := claimSeat(key); err != nil {
		return fmt.Errorf("fileversion: the copy %q is owned by a run: %w", copyID, ErrBusy)
	}
	l.keys = append(l.keys, key)
	return nil
}

// lock takes the copy lock of the claimed copy.
func (l *relocateLocks) lock(ctx context.Context, copyID string) error {
	release, err := l.w.acquireCopy(ctx, copyID)
	if err != nil {
		return err
	}
	l.releases = append(l.releases, release)
	return nil
}

// release gives the copy locks and the claims back.
func (l *relocateLocks) release() {
	for i := len(l.releases) - 1; i >= 0; i-- {
		l.releases[i]()
	}
	for _, key := range l.keys {
		releaseSeat(key)
	}
	l.releases, l.keys = nil, nil
}

// relocation is the state of one relocation call.
type relocation struct {
	req       RelocateRequest
	w         *Workspace
	newCopyID string

	oldR Registration
	oldC CopyState
	oldV VersionRef
	oldE Expectation

	site relocateSite

	candidateR    Registration
	destCopyID    string
	newV          VersionRef
	newGeneration uint64
	newT          *ThreadRef
	lineName      string
	baselineI     NodeImage
	observation   Observation
	oldMarkerF    FileState
	newMarkerF    FileState
	scope         ScanScope
	auth          WriteAuthorization
	staged        map[Hash]stagedObject

	preparedRef   RecordRef
	preparedAsk   RehomePreparedAsk
	markerReceipt *WriteReceipt
	markerRef     RecordRef
	reconciling   bool

	root   *os.File
	result RelocateResult
}

// relocateSite is what the destination is on disk.
type relocateSite struct {
	canonical   string
	identity    RootIdentity
	fsID        string
	markerID    string
	markerBytes []byte
	markerMode  uint32
}

// run performs the relocation in its fixed order.
func (r *relocation) run(ctx context.Context) error {
	if err := r.readLedger(ctx); err != nil {
		return err
	}
	if r.result.CommitRef.Seq != 0 {
		// The same operation already committed. The registry is published
		// after the frame, so a cut between them is closed here.
		r.candidateR, r.destCopyID = r.result.Registration, r.result.Copy.CopyID
		return r.publishRegistration()
	}
	if err := r.inspectSite(); err != nil {
		return err
	}
	if err := r.openRoot(); err != nil {
		return err
	}
	defer r.closeRoot()
	if err := r.prepareCandidate(ctx); err != nil {
		return err
	}
	if !r.reconciling {
		if err := r.appendPrepared(ctx); err != nil {
			return err
		}
	}
	if err := r.cut(relocateStagePrepared); err != nil {
		return err
	}
	if err := r.installMarker(ctx); err != nil {
		return err
	}
	if err := r.cut(relocateStageMarker); err != nil {
		return err
	}
	if err := r.recheck(ctx); err != nil {
		return err
	}
	if err := r.commit(ctx); err != nil {
		return err
	}
	if err := r.cut(relocateStageCommit); err != nil {
		return err
	}
	if err := r.publishRegistration(); err != nil {
		return err
	}
	return r.cut(relocateStageRegistry)
}

// cut runs the test seam after a stage became durable. A cut ends the
// call the way a power loss would: the frames before it stand and the
// work needs a recovery.
func (r *relocation) cut(stage string) error {
	if relocateFault == nil {
		return nil
	}
	if err := relocateFault(stage); err != nil {
		return fmt.Errorf("fileversion: the relocation %q was cut after %s: %v: %w",
			r.req.Operation, stage, err, ErrRecoveryRequired)
	}
	return nil
}

// readLedger checks the copy, the thread and the earlier work of the
// copy against the ledger and finds a preparation or a commit of this
// operation. A committed operation fills the result; a prepared one
// turns the call into a reconciliation at the candidate.
func (r *relocation) readLedger(ctx context.Context) error {
	w, req := r.w, r.req
	return w.withProject(ctx, func(idx *index) error {
		// The terminal frame of this operation answers the call before any
		// mutable fact is read: the committed relocation is the result.
		if err := r.findCommitted(idx); err != nil {
			return err
		}
		if r.result.CommitRef.Seq != 0 {
			return nil
		}
		state, ok := idx.ext.copies[req.Copy.CopyID]
		if !ok {
			return fmt.Errorf("fileversion: the copy %q is not registered: %w", req.Copy.CopyID, ErrNotFound)
		}
		if state.Generation != req.Copy.Generation {
			return fmt.Errorf("fileversion: the copy %q is at generation %d, the request names %d: %w",
				req.Copy.CopyID, state.Generation, req.Copy.Generation, ErrGenerationChanged)
		}
		if !idx.alive(state.Node) {
			return fmt.Errorf("fileversion: the node %v of the copy %q is not alive: %w", state.Node, req.Copy.CopyID, ErrNotFound)
		}
		recorded, ok := idx.ext.threads[threadKey(req.Thread)]
		if !ok || recorded.ExpectedGeneration != state.Generation || recorded.ExpectedLine != state.Line {
			return fmt.Errorf("fileversion: the thread %q expects generation %d on line %v, the copy is at %d on %v: %w",
				req.Thread.ThreadID, recorded.ExpectedGeneration, recorded.ExpectedLine, state.Generation, state.Line,
				ErrBindingConfirmationRequired)
		}
		expect := req.Expectation
		if (expect.ExpectedGeneration != 0 && expect.ExpectedGeneration != recorded.ExpectedGeneration) ||
			(expect.ExpectedLine != 0 && expect.ExpectedLine != recorded.ExpectedLine) ||
			(expect.AnchorNode != 0 && expect.AnchorNode != recorded.AnchorNode) ||
			(expect.CopyID != "" && expect.CopyID != req.Copy.CopyID) {
			return fmt.Errorf("fileversion: the expectation of the request is not the one the thread %q holds: %w",
				req.Thread.ThreadID, ErrBindingConfirmationRequired)
		}
		r.oldR = state.Registration
		r.oldC = CopyState{CopyID: state.CopyID, RegistrationID: state.Registration.RegistrationID, Generation: state.Generation}
		r.oldV = VersionRef{LineID: state.Line, NodeID: state.Node}
		r.oldE = recorded
		if err := r.findPrior(idx); err != nil {
			return err
		}
		if r.reconciling {
			return nil
		}
		if req.Kind != RelocateCopy {
			return checkRelocateIdle(idx, req.Copy.CopyID)
		}
		if _, taken := idx.ext.copies[r.newCopyID]; taken {
			return fmt.Errorf("fileversion: the copy %q is already registered: %w", r.newCopyID, ErrLineNameTaken)
		}
		return nil
	})
}

// findCommitted finds the terminal frame of this operation. A terminal
// frame answers the call with the relocation it committed.
func (r *relocation) findCommitted(idx *index) error {
	for key, stored := range idx.receipts {
		if stored.kind != "rehome_commit" {
			continue
		}
		var commit RehomeCommitAsk
		if err := decodeCanonicalShape(stored.ask, &commit); err != nil {
			return err
		}
		if commit.PrepareRef.Op != string(r.req.Operation) {
			continue
		}
		var out RehomeCommitOut
		if err := decodeCanonicalShape(stored.out, &out); err != nil {
			return err
		}
		if commit.Bind.OldR != nil {
			r.oldR = *commit.Bind.OldR
		}
		r.result = RelocateResult{
			Operation: r.req.Operation, Kind: r.req.Kind,
			Copy:         CopyState{CopyID: commit.Bind.CopyID, RegistrationID: commit.CandidateR.RegistrationID, Generation: out.Generation},
			Registration: commit.CandidateR, Version: commit.Bind.NewV,
			Thread: commit.Bind.Thread, Expectation: commit.Bind.ExpectedAfter,
			PrepareRef: commit.PrepareRef,
			CommitRef:  RecordRef{Seq: idx.ext.records[recordKey(key.op, "rehome_commit")].Seq, Op: key.op, Step: "rehome_commit"},
		}
		return nil
	}
	return nil
}

// findPrior finds the preparation of this operation, if any. A
// preparation without a commit is reconciled: it must describe this
// relocation and the copy must still be where the preparation saw it. A
// confirmation that another relocation consumed is an old credential.
func (r *relocation) findPrior(idx *index) error {
	req, op := r.req, string(r.req.Operation)
	for key, stored := range idx.receipts {
		if stored.kind != "rehome_prepared" || key.op == op {
			continue
		}
		var other RehomePreparedAsk
		if err := decodeCanonicalShape(stored.ask, &other); err != nil {
			return err
		}
		if other.ConfirmationID == req.ConfirmationID {
			return fmt.Errorf("fileversion: the confirmation %q already confirmed the relocation %q: %w",
				req.ConfirmationID, key.op, ErrApprovalStale)
		}
	}
	info, ok := idx.ext.records[recordKey(op, "rehome_prepared")]
	if !ok {
		return nil
	}
	var prior RehomePreparedAsk
	if err := decodeCanonicalShape(idx.receipts[receiptKey{op, "rehome_prepared"}].ask, &prior); err != nil {
		return err
	}
	if prior.Kind != req.Kind || prior.OldC.CopyID != req.Copy.CopyID || prior.ConfirmationID != req.ConfirmationID ||
		(req.Kind == RelocateCopy && prior.DestCopyID != r.newCopyID) {
		return fmt.Errorf("fileversion: the relocation %q was prepared as another relocation: %w", req.Operation, ErrOperationMismatch)
	}
	if r.oldR.RegistrationID != prior.OldR.RegistrationID || r.oldC.Generation != prior.OldC.Generation {
		return fmt.Errorf("fileversion: the copy %q moved since the relocation %q was prepared: %w", req.Copy.CopyID, req.Operation, ErrRootChanged)
	}
	r.preparedAsk = prior
	r.preparedRef = RecordRef{Seq: info.Seq, Op: op, Step: "rehome_prepared"}
	r.reconciling = true
	return nil
}

// checkRelocateIdle refuses a relocation over a copy whose earlier work
// is still open: a duty that is not finished or whose run did not exit,
// an export save whose intent stands without a start, a restore write
// without a receipt, a pending restore, directory change or relocation,
// and a resident program with unsaved changes or a live writer
// credential. Each refusal names the record that has to be settled at
// the verified original registration or disposed of explicitly, with
// its evidence kept; nothing here settles or disposes it.
func checkRelocateIdle(idx *index, copyID string) error {
	for id, duty := range idx.ext.obligations {
		if duty.Copy.CopyID != copyID {
			continue
		}
		if duty.Established && !duty.Exited {
			return fmt.Errorf("fileversion: the run of the duty %q of the copy %q did not exit: %w", id, copyID, ErrStopPending)
		}
		if !duty.Finished {
			return fmt.Errorf("fileversion: the duty %q of the copy %q is not finished: settle it at its registration first: %w", id, copyID, ErrBusy)
		}
	}
	for op, holder := range idx.ext.holders {
		switch holder.Kind {
		case "save_intent":
			ask, ok := idx.saveIntentAsk(op)
			if !ok || ask.Copy.CopyID != copyID {
				continue
			}
			if _, started := idx.receipts[receiptKey{string(ask.AttemptOp), "program_start"}]; !started {
				return fmt.Errorf("fileversion: the export save %q of the copy %q was intended and never started: settle it at its registration first: %w",
					op, copyID, ErrPendingWork)
			}
		case "write_intent":
			if copyOfWriteIntent(idx, op) == copyID {
				return fmt.Errorf("fileversion: the write %q of the copy %q left no receipt: recover it at its registration first: %w",
					op, copyID, ErrRecoveryRequired)
			}
		case "restore_prepared", "dir_intent", "rehome_prepared":
			if copyOfPreparation(idx, op, holder.Kind) == copyID {
				return fmt.Errorf("fileversion: the %s %q of the copy %q is still pending: settle or dispose of it at its registration first: %w",
					holder.Kind, op, copyID, ErrRecoveryRequired)
			}
		}
	}
	for _, program := range idx.ext.programs {
		if program.Copy.CopyID != copyID {
			continue
		}
		if credential, pending := idx.pendingProgramWriter(program.InstanceID); pending {
			return fmt.Errorf("fileversion: the program %q still holds the credential %q: %w", program.InstanceID, credential, ErrStopPending)
		}
		if program.High != program.SavedThrough || len(program.Outstanding) > 0 || len(program.Abandoned) > 0 {
			return fmt.Errorf("fileversion: the program %q of the copy %q holds unsaved changes: %w", program.InstanceID, copyID, ErrStopPending)
		}
	}
	return nil
}

// copyOfPreparation returns the copy a pending preparation of a switch,
// a directory change or a relocation belongs to.
func copyOfPreparation(idx *index, op, kind string) string {
	stored, ok := idx.receipts[receiptKey{op, kind}]
	if !ok {
		return ""
	}
	switch kind {
	case "restore_prepared":
		request, ok := idx.receipts[receiptKey{strings.TrimSuffix(op, ":prepare"), "switch_request"}]
		if !ok {
			return ""
		}
		var ask SwitchRequestAsk
		if err := decodeCanonicalShape(request.ask, &ask); err != nil {
			return ""
		}
		return ask.Base.Copy.CopyID
	case "dir_intent":
		var ask DirIntentAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			return ""
		}
		return ask.Copy.CopyID
	case "rehome_prepared":
		var ask RehomePreparedAsk
		if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
			return ""
		}
		return ask.OldC.CopyID
	}
	return ""
}

// copyOfWriteIntent returns the copy a write intent belongs to.
func copyOfWriteIntent(idx *index, op string) string {
	stored, ok := idx.receipts[receiptKey{op, "write_intent"}]
	if !ok {
		return ""
	}
	var ask WriteIntentAsk
	if err := decodeCanonicalShape(stored.ask, &ask); err != nil {
		return ""
	}
	return ask.Copy.CopyID
}

// inspectSite checks both named roots against the persistent physical
// identities, the marker contents, the overlaps and the aliases.
func (r *relocation) inspectSite() error {
	w, req, oldR := r.w, r.req, r.oldR
	canonical, identity, fsID, err := resolveRootPath(req.Destination)
	if err != nil {
		return fmt.Errorf("fileversion: the destination of the relocation %q: %w", req.Operation, err)
	}
	oldIdentity, ok := parseIdentity(oldR.PersistentRootHandle)
	if !ok {
		return fmt.Errorf("fileversion: the registration %q has no usable handle: %w", oldR.RegistrationID, ErrCorruptLog)
	}
	if canonical == oldR.CanonicalPath {
		return fmt.Errorf("fileversion: the destination %s is the registered path of the copy %q: the name did not move: %w",
			canonical, req.Copy.CopyID, ErrRootChanged)
	}
	if req.Kind == RelocateCopy {
		if err := w.verifyRoot(); err != nil {
			return err
		}
	} else if _, err := os.Lstat(oldR.CanonicalPath); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("fileversion: the old name %s of the copy %q still exists: %w", oldR.CanonicalPath, req.Copy.CopyID, ErrRootChanged)
	}
	if req.Kind == RelocateMove {
		if identity != oldIdentity || fsID != oldR.FsID {
			return fmt.Errorf("fileversion: the destination %s is another object than the registered root %s: a move needs the same physical identity: %w",
				canonical, oldR.CanonicalPath, ErrRootChanged)
		}
		if w.registration.RegistrationID == oldR.RegistrationID && w.rootID != identity {
			return fmt.Errorf("fileversion: the destination %s is not the object this handle holds: %w", canonical, ErrRootChanged)
		}
	} else if identity == oldIdentity {
		return fmt.Errorf("fileversion: the destination %s is the registered root %s itself: a %s needs another object: %w",
			canonical, oldR.CanonicalPath, req.Kind, ErrRootChanged)
	}
	id, data, mode, err := readMarkerState(canonical)
	if err != nil {
		return fmt.Errorf("fileversion: the destination %s of the relocation %q: %w", canonical, req.Operation, err)
	}
	// The destination carries the marker of the copy: the retained one
	// of a move, the copied one of a migration or a copy. A copied
	// marker is evidence of nothing beyond the directory's origin. A
	// reconciliation may also meet the fresh marker a cut left behind.
	want := oldR.MarkerID
	if r.reconciling && id == r.preparedAsk.CandidateR.MarkerID {
		want = id
	}
	if id != want {
		return fmt.Errorf("fileversion: the destination %s carries another marker than the copy %q: %w", canonical, req.Copy.CopyID, ErrRootChanged)
	}
	file, err := w.registry.read()
	if err != nil {
		return err
	}
	for _, existing := range file.Roots {
		if existing.Registration.RegistrationID == oldR.RegistrationID {
			if req.Kind == RelocateCopy && overlapsPath(existing.Registration.CanonicalPath, canonical) {
				return fmt.Errorf("fileversion: the destination %s overlaps the registered root %s: %w",
					canonical, existing.Registration.CanonicalPath, ErrRootOverlap)
			}
			continue
		}
		other, _ := parseIdentity(existing.Registration.PersistentRootHandle)
		if r.reconciling && existing.Registration.CanonicalPath == canonical && other == identity &&
			existing.Registration.MarkerID == r.preparedAsk.CandidateR.MarkerID {
			// An alias a host registered at the candidate after the cut:
			// the same object with the candidate's marker. The reconciliation
			// owns that object and replaces the alias when it publishes.
			continue
		}
		switch {
		case existing.Registration.CanonicalPath == canonical:
			return fmt.Errorf("fileversion: the destination %s is the registered root %q: %w", canonical, existing.Registration.RegistrationID, ErrRootChanged)
		case other == identity:
			return fmt.Errorf("fileversion: the destination %s is the same object as the registered root %s: %w",
				canonical, existing.Registration.CanonicalPath, ErrRootOverlap)
		case existing.Registration.MarkerID == id:
			return fmt.Errorf("fileversion: the destination %s carries the marker of the registered root %s: %w",
				canonical, existing.Registration.CanonicalPath, ErrRootOverlap)
		case overlapsPath(existing.Registration.CanonicalPath, canonical):
			return fmt.Errorf("fileversion: the destination %s overlaps the registered root %s: %w",
				canonical, existing.Registration.CanonicalPath, ErrRootOverlap)
		}
	}
	if req.Kind != RelocateCopy && len(w.copies) > 1 {
		return fmt.Errorf("fileversion: the root %s holds the copies %v: a %s moves the registration of the whole root: %w",
			oldR.CanonicalPath, w.copies, req.Kind, ErrBusy)
	}
	r.site = relocateSite{canonical: canonical, identity: identity, fsID: fsID, markerID: id, markerBytes: data, markerMode: mode}
	return nil
}

// readMarkerState reads the marker of a root: its identity, its bytes
// and its permission bits.
func readMarkerState(canonical string) (string, []byte, uint32, error) {
	path := filepath.Join(canonical, rootMarkerName)
	info, err := os.Lstat(path)
	if err != nil {
		return "", nil, 0, fmt.Errorf("fileversion: read the marker %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return "", nil, 0, fmt.Errorf("fileversion: the marker %s is not an ordinary file: %w", path, ErrUnsupportedPathType)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", nil, 0, fmt.Errorf("fileversion: read the marker %s: %w", path, err)
	}
	id := strings.TrimSpace(string(data))
	if !isLowerHex(id, 32) {
		return "", nil, 0, fmt.Errorf("fileversion: the marker %s is not an identity: %w", path, ErrCorruptLog)
	}
	return id, data, uint32(info.Mode().Perm()), nil
}

// openRoot holds the destination root through a descriptor, so the
// marker write and the recheck read the object the site described.
func (r *relocation) openRoot() error {
	file, identity, err := openRootDirectory(r.site.canonical)
	if err != nil {
		return err
	}
	if identity != r.site.identity {
		file.Close()
		return fmt.Errorf("fileversion: the destination %s was replaced: %w", r.site.canonical, ErrRootChanged)
	}
	r.root = file
	return nil
}

func (r *relocation) closeRoot() {
	if r.root != nil {
		_ = r.root.Close()
		r.root = nil
	}
}

// prepareCandidate derives the candidate registration, the version, the
// generation, the thread and the marker endpoints of the relocation. A
// reconciliation takes them from the preparation and checks that the
// destination is still the candidate.
func (r *relocation) prepareCandidate(ctx context.Context) error {
	if r.reconciling {
		return r.reconcileCandidate(ctx)
	}
	w, req, site := r.w, r.req, r.site
	r.destCopyID = req.Copy.CopyID
	if req.Kind == RelocateCopy {
		r.destCopyID = r.newCopyID
	}
	r.candidateR = Registration{
		RegistrationID: newRegistrationID(), CanonicalPath: site.canonical, FsID: site.fsID,
		HandleType: "dir", PersistentRootHandle: site.identity.handle(), MarkerID: site.markerID,
	}
	if req.Kind != RelocateMove {
		// The fresh marker belongs to the candidate from the start: the
		// new copy of a copy is registered under it, unpublished.
		id, err := randHex(16)
		if err != nil {
			return err
		}
		r.candidateR.MarkerID = id
	}
	scope, err := NewScanScope(site.canonical, req.Rules, w.neverPaths(req.Never))
	if err != nil {
		return err
	}
	r.scope = scope
	switch req.Kind {
	case RelocateMove:
		r.newV, r.newGeneration = r.oldV, r.oldC.Generation+1
	case RelocateMigrate:
		if err := r.verifyMigrateContents(ctx); err != nil {
			return err
		}
		r.newV, r.newGeneration = r.oldV, r.oldC.Generation+1
	default:
		if err := r.prepareCopy(ctx); err != nil {
			return err
		}
	}
	if req.Kind != RelocateCopy {
		tree, err := w.nodeRoot(ctx, r.oldV.NodeID)
		if err != nil {
			return fmt.Errorf("fileversion: read the tree of the copy %q: %w", req.Copy.CopyID, err)
		}
		r.baselineI = NodeImage{Kind: "existing", NodeID: r.oldV.NodeID, Tree: tree.String()}
	}
	return r.markerEndpoints()
}

// reconcileCandidate takes the candidate of a reconciliation from its
// preparation.
func (r *relocation) reconcileCandidate(ctx context.Context) error {
	prior, req, site := r.preparedAsk, r.req, r.site
	r.candidateR, r.destCopyID, r.newT, r.lineName = prior.CandidateR, prior.DestCopyID, prior.NewT, prior.NewLineName
	r.baselineI, r.observation = prior.BaselineI, prior.Observation
	r.oldMarkerF, r.newMarkerF = prior.OldMarkerF, prior.NewMarkerF
	if prior.CandidateR.PersistentRootHandle != site.identity.handle() || prior.CandidateR.CanonicalPath != site.canonical {
		return fmt.Errorf("fileversion: the destination %s is no longer the candidate of the relocation %q: %w",
			site.canonical, req.Operation, ErrRootChanged)
	}
	if prior.OldMarkerF.Blob == nil || prior.NewMarkerF.Blob == nil {
		return fmt.Errorf("fileversion: the relocation %q was prepared without marker endpoints: %w", req.Operation, ErrCorruptLog)
	}
	switch req.Kind {
	case RelocateCopy:
		state, err := r.newCopyState(ctx)
		if err != nil {
			return err
		}
		r.newV, r.newGeneration = VersionRef{LineID: state.Line, NodeID: state.Node}, 1
		if state.Registration.RegistrationID != prior.CandidateR.RegistrationID {
			return fmt.Errorf("fileversion: the copy %q is registered to another root than the candidate of the relocation %q: %w",
				r.newCopyID, req.Operation, ErrRootChanged)
		}
	default:
		r.newV, r.newGeneration = r.oldV, r.oldC.Generation+1
	}
	return nil
}

// markerEndpoints pins both ends of the marker: the verified old bytes,
// staged for the preparation to publish and root, and the fresh bytes.
// A move keeps its marker, so both ends are the same file.
func (r *relocation) markerEndpoints() error {
	data := r.site.markerBytes
	if r.req.Kind != RelocateMove {
		data = []byte(r.candidateR.MarkerID)
	}
	hash, raw, stored, tmp, err := r.w.store.stageObject(blobKind, Source{Data: r.site.markerBytes})
	if err != nil {
		return fmt.Errorf("fileversion: stage the old marker of the relocation %q: %w", r.req.Operation, err)
	}
	r.staged = map[Hash]stagedObject{hash: {tmp: tmp, stored: stored, raw: raw}}
	oldHash := hash.String()
	r.oldMarkerF = FileState{Type: fileTypeRegular, Blob: &oldHash, Size: uint64(len(r.site.markerBytes)), Mode: r.site.markerMode}
	r.newMarkerF = candidateState(writeActionReplace, WriteRequest{Data: data, Mode: r.site.markerMode})
	return nil
}

// verifyMigrateContents verifies the candidate of a migration against
// the accepted saved manifest: a complete scan of the destination
// against the current node of the copy must find no difference. The
// scan reads the destination and nothing else; a failed verification
// changes nothing and copies nothing.
func (r *relocation) verifyMigrateContents(ctx context.Context) error {
	dest, seat := r.destination()
	scan, err := dest.FullScan(ctx, seat, ScanRequest{
		Occasion: ScanManualSave, Rules: r.req.Rules, Never: r.req.Never, Base: r.oldV,
	})
	if err != nil {
		return fmt.Errorf("fileversion: verify the destination of the migration %q: %w", r.req.Operation, err)
	}
	r.observation = Observation{Window: scan.Window}
	if n := len(scan.Added) + len(scan.Modified) + len(scan.Removed); n > 0 {
		return fmt.Errorf("fileversion: the destination %s differs from the saved manifest of the copy %q in %d paths: register it as a copy or refuse: %w",
			r.site.canonical, r.req.Copy.CopyID, n, ErrWriteConflict)
	}
	return nil
}

// prepareCopy scans the actual content of the destination, commits the
// baseline on a line of its own based on the selected node with the
// differences the scan found, and registers the new copy unpublished at
// generation one.
func (r *relocation) prepareCopy(ctx context.Context) error {
	w, req := r.w, r.req
	r.lineName = req.NewLineName
	if r.lineName == "" {
		r.lineName = r.newCopyID
	}
	r.newT = req.NewT
	if r.newT == nil {
		r.newT = &ThreadRef{StoreNamespace: req.Thread.StoreNamespace, ThreadID: string(ChildOperationID(req.Operation, "thread", 1))[:16]}
	}
	dest, seat := r.destination()
	scan, err := dest.FullScan(ctx, seat, ScanRequest{
		Occasion: ScanFirstBaseline, Rules: req.Rules, Never: req.Never, Base: req.SourceV,
	})
	if err != nil {
		return fmt.Errorf("fileversion: scan the destination of the copy %q: %w", req.Operation, err)
	}
	r.observation = Observation{Window: scan.Window}
	changes := make([]Change, 0, len(scan.Added)+len(scan.Modified)+len(scan.Removed))
	for _, path := range slices.Concat(scan.Added, scan.Modified) {
		file, ok := scan.Files[path]
		if !ok {
			return fmt.Errorf("fileversion: the scan found no file for %q: %w", path, ErrInvalid)
		}
		changes = append(changes, Change{
			Path: path, Src: Source{Path: filepath.Join(r.site.canonical, path)}, Hash: file.Hash, Mode: file.Mode,
		})
	}
	for _, path := range scan.Removed {
		changes = append(changes, Change{Path: path, Delete: true})
	}
	result, err := w.store.CommitNode(ctx, string(req.Operation)+":baseline", NodeRequest{
		NewLine: r.lineName, Parent: req.SourceV.NodeID, Changes: changes,
		Desc: Description{By: ByAuto, Text: "copy at " + r.site.canonical},
	})
	if err != nil {
		return fmt.Errorf("fileversion: commit the baseline of the copy %q: %w", req.Operation, err)
	}
	r.newV, r.newGeneration = VersionRef{LineID: result.Line, NodeID: result.ID}, 1
	tree, err := w.nodeRoot(ctx, result.ID)
	if err != nil {
		return err
	}
	r.baselineI = NodeImage{Kind: "existing", NodeID: result.ID, Tree: tree.String()}
	return w.withProject(ctx, func(idx *index) error {
		code := idx.ext.nextCopyCode + 1
		ask := &CopyRegisterAsk{
			Project: w.project, CopyID: r.newCopyID, Registration: &r.candidateR,
			ScopeHash: r.scope.Hash, Visibility: copyVisibilityUnpublished,
			InitialV: r.newV, BaselineImage: r.baselineI, DirectoryIntentID: req.Operation,
		}
		out := &CopyRegisterOut{
			AtUTCns: timeNow().UnixNano(), Generation: 1,
			NewCopyCodes: []uint64{code}, CopyCode: code, Node: r.newV.NodeID, Line: r.newV.LineID,
		}
		_, err := w.appendSwitchRecord(OperationID(string(req.Operation)+":copy"), ask, out, nil)
		return err
	})
}

// newCopyState reads the ledger state of the new copy of a copy
// relocation.
func (r *relocation) newCopyState(ctx context.Context) (*copyState, error) {
	var state *copyState
	err := r.w.withProject(ctx, func(idx *index) error {
		found, ok := idx.ext.copies[r.newCopyID]
		if !ok {
			return fmt.Errorf("fileversion: the copy %q of the relocation %q is not registered: %w", r.newCopyID, r.req.Operation, ErrNotFound)
		}
		state = found
		return nil
	})
	if err != nil {
		return nil, err
	}
	return state, nil
}

// destination returns the handle over the destination root and the seat
// of the copy the relocation writes through.
//
// The handle carries the registration the ledger names for that copy
// right now: the old one until the terminal frame, the candidate of a
// copy that was registered unpublished. Its root descriptor is the
// destination's, so the write service compares, installs and verifies
// through the object the site described.
func (r *relocation) destination() (*Workspace, *Seat) {
	w := r.w
	registration := r.oldR
	if r.req.Kind == RelocateCopy {
		registration = r.candidateR
	}
	thread := r.req.Thread
	if r.newT != nil {
		thread = *r.newT
	}
	dest := &Workspace{
		store: w.store, registry: w.registry, project: w.project, thread: thread,
		path: r.site.canonical, root: r.root, rootID: r.site.identity,
		registration: registration, copies: []string{r.destCopyID},
	}
	return dest, &Seat{copyID: r.destCopyID, identity: r.site.identity, mode: "write", workspace: dest}
}

// appendPrepared syncs the preparation frame before any metadata write.
// The frame publishes the old marker object and roots it.
func (r *relocation) appendPrepared(ctx context.Context) error {
	w, req := r.w, r.req
	ask := &RehomePreparedAsk{
		Project: w.project, Kind: req.Kind,
		OldR: r.oldR, OldC: r.oldC, OldV: r.oldV, ActorT: req.Thread, OldE: r.oldE,
		CandidateR: r.candidateR, DestCopyID: r.destCopyID, ScopeHash: r.scope.Hash,
		BaselineI: r.baselineI, Observation: r.observation,
		ConfirmationID: req.ConfirmationID, SoleSource: req.SoleSource,
		OldMarkerF: r.oldMarkerF, NewMarkerF: r.newMarkerF,
		NewT: r.newT, NewLineName: r.lineName,
	}
	r.preparedAsk = *ask
	return w.withProject(ctx, func(idx *index) error {
		out := &RehomePreparedOut{AtUTCns: timeNow().UnixNano()}
		if _, err := w.appendSwitchRecord(req.Operation, ask, out, r.staged); err != nil {
			return err
		}
		r.preparedRef = foldedRef(idx, string(req.Operation), "rehome_prepared")
		return nil
	})
}

// installMarker installs the fresh marker of a migration or a copy
// through the common writer, against the verified old marker bytes.
//
// A move keeps its marker. On a reconciliation the destination may
// already carry the fresh marker: then the write already happened and
// is not repeated, and its receipt must be in the log. Any other marker
// is a third state and refuses the call.
func (r *relocation) installMarker(ctx context.Context) error {
	if r.req.Kind == RelocateMove {
		return nil
	}
	id, _, _, err := readMarkerState(r.site.canonical)
	if err != nil {
		return err
	}
	switch id {
	case r.candidateR.MarkerID:
		return r.findMarkerReceipt(ctx)
	case r.oldR.MarkerID:
	default:
		return fmt.Errorf("fileversion: the destination %s carries a marker that is neither the old nor the fresh one: %w",
			r.site.canonical, ErrRootChanged)
	}
	r.auth = WriteAuthorization{
		Kind: authorizationRelocationMarker, ParentRef: r.preparedRef, RelocationMarker: &r.preparedRef,
	}
	if err := checkRelocationAuthorization(r.auth, r.preparedRef); err != nil {
		return err
	}
	dest, seat := r.destination()
	copyAtLedger := CopyState{CopyID: r.destCopyID, RegistrationID: dest.registration.RegistrationID, Generation: r.oldC.Generation}
	version := r.oldV
	if r.req.Kind == RelocateCopy {
		copyAtLedger.Generation, version = 1, r.newV
	}
	read, err := dest.ReadForUpdate(ctx, seat, UpdateRequest{Path: rootMarkerName, Copy: copyAtLedger})
	if err != nil {
		return fmt.Errorf("fileversion: read the marker of the destination %s: %w", r.site.canonical, err)
	}
	if read.Absent || !slices.Equal(read.Data, r.site.markerBytes) {
		return fmt.Errorf("fileversion: the marker of the destination %s is not the verified old marker: %w", r.site.canonical, ErrRootChanged)
	}
	if read.Credential.State.Blob == nil || *read.Credential.State.Blob != *r.oldMarkerF.Blob {
		return fmt.Errorf("fileversion: the old marker of the destination %s is not the verified object: %w", r.site.canonical, ErrRootChanged)
	}
	target := version.NodeID
	grant := Grant{
		GrantID:        string(ChildOperationID(r.req.Operation, "relocation-marker", 1)),
		RegistrationID: dest.registration.RegistrationID, SourceC: copyAtLedger, SourceV: version,
		TargetNode: &target, PlanOrScopeDigest: r.scope.Hash,
	}
	desired := r.newMarkerF
	row := PlanRow{
		Path: rootMarkerName, AllowedActions: []string{writeActionReplace},
		ExpectedF: r.oldMarkerF, DesiredF: &desired, MaxNewBytes: int64(len(r.candidateR.MarkerID)), ReadID: read.Credential.ReadID,
	}
	receipt, err := dest.Replace(ctx, seat, WriteRequest{
		Operation: r.req.Operation, Ordinal: 1, Row: row, Read: read.Credential, Grant: grant,
		Limits: CaptureLimits{MaxWrites: 1, MaxFileBytes: 1 << 10},
		Data:   []byte(r.candidateR.MarkerID), Mode: r.oldMarkerF.Mode,
	})
	if err != nil {
		return fmt.Errorf("fileversion: install the marker of the destination %s: %w", r.site.canonical, err)
	}
	if !receipt.Verified() {
		return fmt.Errorf("fileversion: the marker of the destination %s was not installed: %w", r.site.canonical, ErrRecoveryRequired)
	}
	r.markerReceipt = &receipt
	return r.recordMarkerRef(ctx)
}

// findMarkerReceipt finds the receipt of a marker write a cut left
// behind.
func (r *relocation) findMarkerReceipt(ctx context.Context) error {
	receipt, found := r.w.storedReceipt(r.req.Operation, 1)
	if !found || !receipt.Verified() {
		return fmt.Errorf("fileversion: the destination %s carries the fresh marker without a verified write: %w",
			r.site.canonical, ErrRecoveryRequired)
	}
	r.markerReceipt = &receipt
	return r.recordMarkerRef(ctx)
}

// recordMarkerRef records the reference of the receipt of the marker
// write.
func (r *relocation) recordMarkerRef(ctx context.Context) error {
	op := writeOpID(r.req.Operation, writePurposeReceipt, 1)
	return r.w.withProject(ctx, func(idx *index) error {
		info, ok := idx.ext.records[recordKey(op, writePurposeReceipt)]
		if !ok {
			return fmt.Errorf("fileversion: the receipt of the marker write of %q is not in the log: %w", r.req.Operation, ErrRecoveryRequired)
		}
		r.markerRef = RecordRef{Seq: info.Seq, Op: op, Step: writePurposeReceipt}
		return nil
	})
}

// checkRelocationAuthorization checks the labeled authorization of a
// marker write: it must be the relocation marker of the preparation it
// names, carry the parent reference of that preparation, and carry no
// other authority.
func checkRelocationAuthorization(auth WriteAuthorization, prepared RecordRef) error {
	if auth.Kind != authorizationRelocationMarker {
		return fmt.Errorf("fileversion: a %s authorization installs no relocation marker: %w", auth.Kind, ErrApprovalRequired)
	}
	if auth.ParentRef != prepared || auth.RelocationMarker == nil || *auth.RelocationMarker != prepared {
		return fmt.Errorf("fileversion: the relocation marker authorization names another preparation: %w", ErrApprovalStale)
	}
	if auth.ModelGrant != nil || auth.ModelCall != nil || auth.ProgramCredential != nil ||
		auth.UIRef != nil || auth.RecoveryRef != nil || auth.DirectoryMarker != nil {
		return fmt.Errorf("fileversion: the relocation marker authorization carries another authority: %w", ErrInvalid)
	}
	return nil
}

// recheck checks the identities and the contents again after the marker
// write: the destination is still the candidate object, its marker is
// the one the candidate names, the old name is still absent, the
// original of a copy is still the registered root, and the ledger still
// holds the copy where the preparation saw it.
func (r *relocation) recheck(ctx context.Context) error {
	canonical, identity, fsID, err := resolveRootPath(r.site.canonical)
	if err != nil || canonical != r.site.canonical || identity != r.site.identity || fsID != r.site.fsID {
		return fmt.Errorf("fileversion: the destination %s changed under the relocation %q: %w", r.site.canonical, r.req.Operation, ErrRootChanged)
	}
	info, err := r.root.Stat()
	if err != nil {
		return fmt.Errorf("fileversion: stat the destination %s: %w", r.site.canonical, err)
	}
	held, ok := devInoOf(info)
	if !ok || (RootIdentity{Dev: held.Dev, Ino: held.Ino}) != r.site.identity {
		return fmt.Errorf("fileversion: the destination %s was replaced under the relocation %q: %w", r.site.canonical, r.req.Operation, ErrRootChanged)
	}
	if id, _, _, err := readMarkerState(r.site.canonical); err != nil || id != r.candidateR.MarkerID {
		return fmt.Errorf("fileversion: the marker of the destination %s is not the candidate's: %w", r.site.canonical, ErrRootChanged)
	}
	if r.req.Kind == RelocateCopy {
		if err := r.w.verifyRoot(); err != nil {
			return err
		}
	} else if _, err := os.Lstat(r.oldR.CanonicalPath); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("fileversion: the old name %s came back under the relocation %q: %w", r.oldR.CanonicalPath, r.req.Operation, ErrRootChanged)
	}
	return r.w.withProject(ctx, func(idx *index) error {
		state, ok := idx.ext.copies[r.destCopyID]
		if !ok {
			return fmt.Errorf("fileversion: the copy %q is not registered: %w", r.destCopyID, ErrNotFound)
		}
		if state.Registration.RegistrationID != r.oldR.RegistrationID && state.Registration.RegistrationID != r.candidateR.RegistrationID {
			return fmt.Errorf("fileversion: the copy %q moved under the relocation %q: %w", r.destCopyID, r.req.Operation, ErrRootChanged)
		}
		if r.req.Kind != RelocateCopy && state.Registration.RegistrationID != r.oldR.RegistrationID {
			return fmt.Errorf("fileversion: the copy %q moved under the relocation %q: %w", r.destCopyID, r.req.Operation, ErrRootChanged)
		}
		return nil
	})
}

// publishRegistration teaches the registry the candidate registration
// and forgets the retired one. It runs after the terminal frame, under
// the registry lock the caller holds, so no other process registers or
// looks up a root in between: before the frame the registry does not
// know the candidate, and the new location is unavailable to ordinary
// writes. A cut between the frame and this write leaves the candidate
// refused by the registry until a retry of the same operation, which
// finds the frame and publishes the registry again. An entry another
// host registered at the candidate object after a cut is the
// candidate's alias and is replaced.
func (r *relocation) publishRegistration() error {
	w := r.w
	w.registry.mu.Lock()
	defer w.registry.mu.Unlock()
	file, err := w.registry.read()
	if err != nil {
		return err
	}
	roots := make([]RegisteredRoot, 0, len(file.Roots)+1)
	present := false
	candidate, _ := parseIdentity(r.candidateR.PersistentRootHandle)
	for _, existing := range file.Roots {
		other, _ := parseIdentity(existing.Registration.PersistentRootHandle)
		if existing.Registration.RegistrationID != r.candidateR.RegistrationID &&
			existing.Registration.CanonicalPath == r.candidateR.CanonicalPath && other == candidate {
			continue
		}
		switch existing.Registration.RegistrationID {
		case r.candidateR.RegistrationID:
			present = true
			roots = append(roots, RegisteredRoot{Registration: r.candidateR, CopyIDs: []string{r.destCopyID}})
		case r.oldR.RegistrationID:
			if r.req.Kind == RelocateCopy {
				roots = append(roots, existing)
			}
		default:
			roots = append(roots, existing)
		}
	}
	if !present {
		roots = append(roots, RegisteredRoot{Registration: r.candidateR, CopyIDs: []string{r.destCopyID}})
	}
	file.Roots = roots
	return w.registry.write(file)
}

// commit appends and syncs the terminal frame. Only this frame opens
// the new registration.
func (r *relocation) commit(ctx context.Context) error {
	w, req := r.w, r.req
	thread := req.Thread
	var before *Expectation
	after := Expectation{CopyID: r.destCopyID, ExpectedLine: r.newV.LineID, ExpectedGeneration: r.newGeneration, AnchorNode: r.newV.NodeID}
	reason := BindCauseMigration
	effect := LineEffect{Kind: "unchanged", Line: r.newV.LineID, Head: r.newV.NodeID, NewHead: r.newV.NodeID}
	if req.Kind == RelocateCopy {
		thread, before, reason = *r.newT, nil, BindCauseRegister
		effect = LineEffect{Kind: "newReservedLine", Line: r.newV.LineID, Name: r.lineName, Head: r.newV.NodeID, NewHead: r.newV.NodeID}
	} else {
		before = &r.oldE
	}
	contentRef := r.preparedRef
	if r.markerRef.Seq != 0 {
		contentRef = r.markerRef
	}
	ask := &RehomeCommitAsk{
		Project: w.project, PrepareRef: r.preparedRef, CandidateR: r.candidateR,
		MarkerCheck: EndCheck{
			Direction: "forward", ScopeHash: r.scope.Hash, ObservationTree: r.baselineI.Tree, Window: r.observation.Window,
			RootRegistrationID: r.candidateR.RegistrationID,
		},
		ContentCheckRef: contentRef,
		Bind: BindPlus{
			Reason: reason, CopyID: r.destCopyID, OldR: &r.oldR, NewR: r.candidateR,
			OldGeneration: &r.oldC.Generation, NewGeneration: r.newGeneration, OldV: &r.oldV, NewV: r.newV,
			Thread: thread, ExpectedBefore: before, ExpectedAfter: after, DecisionID: req.ConfirmationID,
		},
		LineEffect: effect,
	}
	commitOp := OperationID(string(req.Operation) + ":commit")
	return w.withProject(ctx, func(idx *index) error {
		out := &RehomeCommitOut{AtUTCns: timeNow().UnixNano(), Generation: r.newGeneration}
		if _, err := w.appendSwitchRecord(commitOp, ask, out, nil); err != nil {
			return err
		}
		r.result = RelocateResult{
			Operation: req.Operation, Kind: req.Kind,
			Copy:         CopyState{CopyID: r.destCopyID, RegistrationID: r.candidateR.RegistrationID, Generation: r.newGeneration},
			Registration: r.candidateR, Version: r.newV, Thread: thread, Expectation: after,
			PrepareRef: r.preparedRef, CommitRef: foldedRef(idx, string(commitOp), "rehome_commit"),
			Marker: r.markerReceipt, Authorization: r.auth,
		}
		return nil
	})
}

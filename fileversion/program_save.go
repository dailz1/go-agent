package fileversion

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// The managed save of a resident program.
//
// Two paths reach the same savepoint, and both of them are checked before
// the paired commit.
//
// The private export gives the program an exclusive directory outside the
// managed scope and outside the object store. The program writes only
// there, and the bytes it wrote are read back and turned into a tree
// again: the receipt of the program is compared with the tree this side
// rebuilt, and the export is believed only when the two agree.
//
// The qualified in-place replacement captures the pre-image of every
// approved path before the program is dispatched. The capture is synced
// and pinned, and the replacement of a path goes through the write
// service, which compares the live bytes with the pinned pre-image at the
// mutation point. A path whose pre-image became J2 is left alone.
//
// Three facts hold on both paths. The credential of an attempt is
// redeemed once, before any side effect of the program. The dirty
// versions are cleared by the paired commit and by nothing else. A
// refused or a late receipt changes no ledger state.

// The modes of a managed save.
const (
	// programSaveExport is a private export: the program writes into an
	// exclusive directory and the bytes are read back afterwards.
	programSaveExport = "export"

	// programSaveInPlace is a qualified replacement: every approved path
	// is replaced through the write service.
	programSaveInPlace = "inPlace"
)

// DirtyRequest is the request of one dirty bump.
type DirtyRequest struct {
	// Obligation names the duty the program belongs to.
	Obligation ObligationID

	// Program is the resident program that may change.
	Program Program

	// CausingOp names the operation that may change the resident state.
	// The retry of a bump returns the version the first bump committed.
	CausingOp OperationID

	// Copy is the copy the program runs on.
	Copy CopyState
}

// DirtyVersion is the version one dirty bump committed.
type DirtyVersion struct {
	// InstanceID names the program the bump belongs to.
	InstanceID string

	// Previous is the version the program carried before the bump.
	Previous uint64

	// Version is the version the program carries now.
	Version uint64
}

// MarkDirty persists the next dirty version before an operation may modify
// the resident state.
//
// The bump is committed before the mutation that may change the resident
// state, and a failed mutation leaves the version outstanding. The counter
// of the versions never moves back: a save does not reset it.
//
// The retry of a bump returns the version the first bump committed, never
// a second one.
func (s *Seat) MarkDirty(ctx context.Context, req DirtyRequest) (DirtyVersion, error) {
	w := s.workspace
	if w == nil {
		return DirtyVersion{}, fmt.Errorf("fileversion: the seat holds no workspace: %w", ErrInvalid)
	}
	if req.CausingOp == "" {
		return DirtyVersion{}, fmt.Errorf("fileversion: the dirty request names no operation: %w", ErrInvalid)
	}
	if req.Program.InstanceID == "" {
		return DirtyVersion{}, fmt.Errorf("fileversion: the dirty request names no program: %w", ErrInvalid)
	}
	var out DirtyVersion
	err := w.withProject(ctx, func(idx *index) error {
		program, ok := idx.ext.programs[req.Program.InstanceID]
		if !ok {
			return fmt.Errorf("fileversion: the program instance %q is not attached: %w",
				req.Program.InstanceID, ErrNotFound)
		}
		if program.EngineeringProjectID != req.Program.EngineeringProjectID {
			return fmt.Errorf("fileversion: the program instance %q holds the engineering project %q, not %q: %w",
				req.Program.InstanceID, program.EngineeringProjectID, req.Program.EngineeringProjectID,
				ErrProgramIdentityMismatch)
		}
		if program.Copy.CopyID != req.Copy.CopyID {
			return fmt.Errorf("fileversion: the program holds the copy %q, not %q: %w",
				program.Copy.CopyID, req.Copy.CopyID, ErrInvalid)
		}
		if committed, ok := idx.committedDirtyVersion(string(req.CausingOp)); ok {
			out = committed
			return nil
		}
		previous := program.High
		next, err := nextDirtyVersion(previous)
		if err != nil {
			return err
		}
		ask := &DirtyBumpAsk{
			Project: w.project, Obligation: req.Obligation, CausingOp: req.CausingOp,
			Copy: req.Copy, Program: req.Program, PreviousVersion: previous, NewVersion: next,
		}
		if _, err := w.appendProgramRecord(req.CausingOp, ask,
			&DirtyBumpOut{AtUTCns: timeNow().UnixNano()}, nil); err != nil {
			return err
		}
		out = DirtyVersion{InstanceID: program.InstanceID, Previous: previous, Version: next}
		return nil
	})
	if err != nil {
		return DirtyVersion{}, err
	}
	return out, nil
}

// committedDirtyVersion returns the version a committed bump carries.
//
// The retry of a bump returns the version the first bump committed, never
// a second one.
func (idx *index) committedDirtyVersion(op string) (DirtyVersion, bool) {
	r, ok := idx.receipts[receiptKey{op, "dirty_bump"}]
	if !ok {
		return DirtyVersion{}, false
	}
	var ask DirtyBumpAsk
	if err := decodeCanonicalShape(r.ask, &ask); err != nil {
		return DirtyVersion{}, false
	}
	return DirtyVersion{
		InstanceID: ask.Program.InstanceID,
		Previous:   ask.PreviousVersion,
		Version:    ask.NewVersion,
	}, true
}

// ManagedSaveRequest is one managed save of a resident program.
//
// The request names the duty that owns the save, the program that is
// saved and the adapter that saves it. A private export names the
// exclusive directory the program writes into; a qualified in-place
// replacement names the approved plan and the grant of its writes.
type ManagedSaveRequest struct {
	// Obligation names the duty that owns the save.
	Obligation ObligationID

	// SaveOp names the save operation of the duty. It owns the intent of
	// the attempt.
	SaveOp OperationID

	// AttemptOp names this attempt of the save. A new attempt needs a
	// new operation ID and a new credential.
	AttemptOp OperationID

	// Owner is the holder of the seat that saves.
	Owner Owner

	// Program is the resident program that is saved.
	Program Program

	// Copy is the copy the program runs on.
	Copy CopyState

	// Adapter is the program itself.
	Adapter ProgramAdapter

	// Mode is "export" for a private export and "inPlace" for a
	// qualified replacement.
	Mode string

	// ExportDir is the exclusive directory of a private export. It lies
	// outside the managed scope and outside the object store.
	ExportDir string

	// Stage describes the private area of the save.
	Stage ProgramStage

	// Plan is the approved plan of an in-place replacement: one row per
	// path the program may replace.
	Plan []PlanRow

	// PlanSeal is the seal of the approved plan.
	PlanSeal *PlanSeal

	// Grant authorizes the writes of an in-place replacement.
	Grant Grant

	// Limits are the bounds of the writes of an in-place replacement.
	Limits CaptureLimits

	// Proof is the stop proof of the writers of the program.
	Proof RecordRef
}

// ProgramExport is the verified result of one managed save.
//
// The receipt is the report of the program with the facts this side
// verified: the actual hash is the tree the exported bytes form, not the
// one the program reported.
type ProgramExport struct {
	// Receipt is the verified receipt of the save.
	Receipt ProgramReceipt

	// Files are the files the export holds, in path order.
	Files []ProgramFile

	// Tree is the root of the tree the exported bytes form.
	Tree string

	// Writes are the receipts of the verified writes of an in-place
	// replacement, in ordinal order.
	Writes []WriteReceipt
}

// SaveProgram saves a resident program under the managed path.
//
// The intent of the attempt is committed before the adapter sees the
// credential, the credential is redeemed once before any side effect of
// the program, and the verified save is committed only after the bytes
// were read back and checked. The dirty versions are cleared by the
// paired commit and by nothing else.
func (s *Seat) SaveProgram(ctx context.Context, req ManagedSaveRequest) (ProgramExport, error) {
	w := s.workspace
	if w == nil {
		return ProgramExport{}, fmt.Errorf("fileversion: the seat holds no workspace: %w", ErrInvalid)
	}
	if req.Adapter == nil {
		return ProgramExport{}, fmt.Errorf("fileversion: the save names no adapter: %w", ErrInvalid)
	}
	if req.AttemptOp == "" || req.SaveOp == "" {
		return ProgramExport{}, fmt.Errorf("fileversion: the save names no attempt or no save operation: %w", ErrInvalid)
	}
	switch req.Mode {
	case programSaveExport, programSaveInPlace:
	default:
		return ProgramExport{}, fmt.Errorf("fileversion: unknown save mode %q: %w", req.Mode, ErrInvalid)
	}
	// The intent is committed before the adapter gets the credential.
	credential, err := w.beginProgramSave(ctx, req)
	if err != nil {
		return ProgramExport{}, err
	}
	// The credential is redeemed once, before any side effect of the
	// program. A second redemption, a replayed receipt and a start after
	// the retirement are all refused.
	started, err := s.StartProgram(ctx, ProgramStartRequest{
		Obligation: req.Obligation,
		IntentOp:   req.SaveOp,
		Credential: credential,
		Owner:      req.Owner,
		Copy:       req.Copy,
		Action:     req.Mode,
		ArmID:      string(req.AttemptOp) + ":arm",
	})
	if err != nil {
		return ProgramExport{}, err
	}
	if !started.Started {
		return ProgramExport{}, fmt.Errorf("fileversion: the attempt %q was already redeemed: %w",
			req.AttemptOp, ErrInvalid)
	}
	switch req.Mode {
	case programSaveExport:
		return s.saveProgramExport(ctx, req, credential)
	default:
		return s.saveProgramInPlace(ctx, req, credential)
	}
}

// beginProgramSave registers the attempt of one save.
//
// The intent is committed before the adapter gets its credential: the
// dirty interval and the credential must agree, and the exclusive stage
// and the sealed plan are pinned with the intent.
func (w *Workspace) beginProgramSave(ctx context.Context, req ManagedSaveRequest) (ProgramCredential, error) {
	var credential ProgramCredential
	err := w.withProject(ctx, func(idx *index) error {
		program, ok := idx.ext.programs[req.Program.InstanceID]
		if !ok {
			return fmt.Errorf("fileversion: the program instance %q is not attached: %w",
				req.Program.InstanceID, ErrNotFound)
		}
		duty, ok := idx.ext.obligations[string(req.Obligation)]
		if !ok {
			return fmt.Errorf("fileversion: the duty %q is not open: %w", req.Obligation, ErrNotFound)
		}
		if program.High == 0 {
			return fmt.Errorf("fileversion: the program %q carries no dirty version: %w",
				req.Program.InstanceID, ErrInvalid)
		}
		if duty.RunNo == 0 {
			return fmt.Errorf("fileversion: the duty %q has no host run number: %w",
				req.Obligation, ErrInvalid)
		}
		copyState, ok := idx.ext.copies[req.Copy.CopyID]
		if !ok {
			return fmt.Errorf("fileversion: the copy %q is not registered: %w", req.Copy.CopyID, ErrNotFound)
		}
		credential = ProgramCredential{
			CredentialID: string(req.AttemptOp) + ":credential",
			Project:      w.project,
			Copy:         req.Copy,
			HostRunNo:    duty.RunNo,
			OperationID:  req.AttemptOp,
			Program:      req.Program,
			DirtyVersion: program.High,
			ExportDirID:  req.Stage.StageID,
		}
		ask := &SaveIntentAsk{
			Project: w.project, Obligation: req.Obligation,
			SaveOp: req.SaveOp, AttemptOp: req.AttemptOp, Owner: req.Owner, Copy: req.Copy,
			SourceV:      VersionRef{LineID: copyState.Line, NodeID: copyState.Node},
			Program:      req.Program,
			SavedThrough: program.SavedThrough, High: program.High,
			Credential: credential,
			Mode:       req.Mode,
			Stage:      req.Stage,
			PlanSeal:   req.PlanSeal,
		}
		_, err := w.appendProgramRecord(req.SaveOp, ask,
			&SaveIntentOut{AtUTCns: timeNow().UnixNano()}, nil)
		return err
	})
	if err != nil {
		return ProgramCredential{}, err
	}
	return credential, nil
}

// saveProgramExport runs the private export of one save.
//
// The export is believed only after this side read the bytes back and
// rebuilt the tree of the export: the receipt of the program is compared
// with the tree, and the objects of the export are published before the
// verified save names them.
func (s *Seat) saveProgramExport(ctx context.Context, req ManagedSaveRequest, credential ProgramCredential) (ProgramExport, error) {
	w := s.workspace
	if err := w.checkPrivateStage(req.ExportDir); err != nil {
		return ProgramExport{}, err
	}
	// The reservation of the private area is the bound of the export.
	limits, err := w.stageLimits(ctx, req.Stage)
	if err != nil {
		return ProgramExport{}, err
	}
	receipt, err := req.Adapter.Save(ctx, SaveRequest{
		Credential: credential,
		Mode:       programSaveExport,
		ExportDir:  req.ExportDir,
	})
	if err != nil {
		return ProgramExport{}, fmt.Errorf("fileversion: the program did not save: %w", err)
	}
	verified, err := checkProgramReceipt(receipt, credential, programSaveExport)
	if err != nil {
		return ProgramExport{}, err
	}
	files, objects, err := exportObjects(req.ExportDir, limits)
	if err != nil {
		return ProgramExport{}, err
	}
	tree := objects[0].Hash.String()
	if verified.FilesTree != tree {
		return ProgramExport{}, fmt.Errorf("fileversion: the export holds the tree %q, the receipt names %q: %w",
			tree, verified.FilesTree, ErrSaveUnconfirmed)
	}
	if verified.ActualHash != "" && verified.ActualHash != tree {
		return ProgramExport{}, fmt.Errorf("fileversion: the export holds the tree %q, the receipt claims the hash %q: %w",
			tree, verified.ActualHash, ErrSaveUnconfirmed)
	}
	verified.ActualHash = tree
	return w.commitVerifiedSave(ctx, req, credential, verified, files, objects, nil, nil)
}

// saveProgramInPlace runs the qualified in-place replacement of one save.
//
// The pre-image of every approved path is captured and pinned before the
// program is dispatched. The replacement of a path goes through the write
// service, which compares the live bytes with the pinned pre-image at the
// mutation point: a path whose pre-image became J2 is left untouched, the
// dirty duty stays, and a fresh capture, a fresh authorization and a new
// attempt are needed to replace it.
func (s *Seat) saveProgramInPlace(ctx context.Context, req ManagedSaveRequest, credential ProgramCredential) (ProgramExport, error) {
	w := s.workspace
	if req.PlanSeal == nil {
		return ProgramExport{}, fmt.Errorf("fileversion: the in-place save names no sealed plan: %w", ErrInvalid)
	}
	if len(req.Plan) == 0 {
		return ProgramExport{}, fmt.Errorf("fileversion: the in-place save approves no path: %w", ErrInvalid)
	}
	if req.Grant.GrantID == "" {
		return ProgramExport{}, fmt.Errorf("fileversion: the in-place save has no grant: %w", ErrApprovalRequired)
	}
	prepared, err := s.prepareInPlace(ctx, req, credential)
	if err != nil {
		return ProgramExport{}, err
	}
	var writes []WriteReceipt
	var written []programExportFile
	replace := func(ctx context.Context, path string, data []byte, mode uint32) (WriteReceipt, error) {
		ordinal, row, pre, ok := preparedPath(prepared, path)
		if !ok {
			return WriteReceipt{}, fmt.Errorf("fileversion: the path %q is not approved: %w", path, ErrApprovalStale)
		}
		action := writeActionReplace
		if pre.J.Type == fileTypeAbsent {
			action = writeActionCreate
		}
		approved := row
		approved.ExpectedF = pre.J
		approved.ReadID = pre.Read.ReadID
		receipt, err := w.write(ctx, s, WriteRequest{
			Operation: req.SaveOp,
			Ordinal:   ordinal,
			Row:       approved,
			Read:      pre.Read,
			Grant:     req.Grant,
			Limits:    req.Limits,
			Data:      data,
			Mode:      mode,
		}, action)
		if receipt.Operation != "" {
			writes = append(writes, receipt)
		}
		if err != nil {
			return receipt, err
		}
		// The file is the state the write service installed.
		file, ok := programWrittenFile(receipt, path, data)
		if !ok {
			return receipt, fmt.Errorf("fileversion: the write of %q installed no file: %w", path, ErrSaveUnconfirmed)
		}
		written = append(written, file)
		return receipt, nil
	}
	receipt, err := req.Adapter.Save(ctx, SaveRequest{
		Credential: credential,
		Mode:       programSaveInPlace,
		Paths:      prepared,
		Replace:    replace,
	})
	if err != nil {
		return ProgramExport{}, fmt.Errorf("fileversion: the program did not save: %w", err)
	}
	verified, err := checkProgramReceipt(receipt, credential, programSaveInPlace)
	if err != nil {
		return ProgramExport{}, err
	}
	if len(writes) != len(req.Plan) {
		return ProgramExport{}, fmt.Errorf("fileversion: the in-place save wrote %d of the %d approved paths: %w",
			len(writes), len(req.Plan), ErrSaveUnconfirmed)
	}
	refs := make([]RecordRef, 0, len(writes))
	for i, write := range writes {
		if !write.Verified() {
			return ProgramExport{}, fmt.Errorf("fileversion: the write of %q is %q: %w",
				write.Path, write.Status, ErrSaveUnconfirmed)
		}
		refs = append(refs, RecordRef{
			Op:   writeOpID(req.SaveOp, writePurposeReceipt, uint64(i+1)),
			Step: writePurposeReceipt,
		})
	}
	// The program tree is the tree of the bytes this side wrote: the
	// program does not name it. A program that reports a tree may report
	// it, and a report that does not match the bytes is refused.
	files := programWrittenFiles(written)
	objects, err := programTreeObjects(programFileList(files))
	if err != nil {
		return ProgramExport{}, err
	}
	tree := objects[0].Hash.String()
	if verified.FilesTree != "" && verified.FilesTree != tree {
		return ProgramExport{}, fmt.Errorf("fileversion: the in-place save wrote the tree %q, the receipt names %q: %w",
			tree, verified.FilesTree, ErrSaveUnconfirmed)
	}
	if verified.ActualHash != "" && verified.ActualHash != tree {
		return ProgramExport{}, fmt.Errorf("fileversion: the in-place save wrote the tree %q, the receipt claims the hash %q: %w",
			tree, verified.ActualHash, ErrSaveUnconfirmed)
	}
	return w.commitVerifiedSave(ctx, req, credential, verified, files, objects, refs, writes)
}

// prepareInPlace captures the pre-image of every approved path.
//
// The capture reads the path and publishes its bytes with the
// preparation, so the pinned pre-image is a durable object: the write
// that replaces the path compares the live bytes with that object at the
// mutation point.
func (s *Seat) prepareInPlace(ctx context.Context, req ManagedSaveRequest, credential ProgramCredential) ([]PreparedPath, error) {
	w := s.workspace
	prepared := make([]PreparedPath, 0, len(req.Plan))
	for i, row := range req.Plan {
		pre, err := w.capturePreImage(ctx, s, UpdateRequest{Path: row.Path, Copy: req.Copy})
		if err != nil {
			return nil, err
		}
		staged := map[Hash]stagedObject{}
		if pre.J.Blob != nil {
			hash, err := parseHash(*pre.J.Blob)
			if err != nil {
				return nil, err
			}
			data, err := w.captureBlob(*pre.J.Blob)
			if err != nil {
				return nil, err
			}
			if _, err := w.stageProgramObject(staged, blobKind, data); err != nil {
				return nil, err
			}
			if _, ok := staged[hash]; !ok {
				return nil, fmt.Errorf("fileversion: the content object %s does not match its bytes: %w",
					hash.String(), ErrInvalid)
			}
		}
		image, err := w.sourceImage(ctx, req.Copy)
		if err != nil {
			return nil, err
		}
		ask := &SavePreparedAsk{
			Project: w.project, Obligation: req.Obligation, SaveOp: req.SaveOp,
			Copy: req.Copy, Path: row.Path, J: pre.J, ImageJ: image,
			Credential: credential, PlanSeal: *req.PlanSeal,
		}
		op := OperationID(fmt.Sprintf("%s:prepared:%d", req.SaveOp, i+1))
		if _, err := w.appendProgramRecord(op, ask,
			&SavePreparedOut{AtUTCns: timeNow().UnixNano()}, staged); err != nil {
			return nil, err
		}
		prepared = append(prepared, PreparedPath{
			Path: row.Path,
			J:    pre.J,
			Read: pre.Read,
			Row:  row,
		})
	}
	return prepared, nil
}

// preparedPath returns the ordinal, the row and the pre-image of one
// approved path.
func preparedPath(prepared []PreparedPath, path string) (uint64, PlanRow, PreparedPath, bool) {
	for i, entry := range prepared {
		if entry.Path == path {
			return uint64(i + 1), entry.Row, entry, true
		}
	}
	return 0, PlanRow{}, PreparedPath{}, false
}

// capturePreImage reads one path and captures its pre-image.
//
// The pre-image is the state the path held: its kind, its existence, its
// size and its permission bits, and the content object of its bytes. The
// object is published with the preparation, so the write that replaces
// the path compares the live bytes with a durable object.
func (w *Workspace) capturePreImage(ctx context.Context, seat *Seat, req UpdateRequest) (PreparedPath, error) {
	read, err := w.ReadForUpdate(ctx, seat, req)
	if err != nil {
		return PreparedPath{}, err
	}
	state := FileState{Type: fileTypeAbsent}
	if !read.Absent {
		hash := contentIDOf(read.Data)
		state = FileState{Type: fileTypeRegular, Blob: &hash, Size: uint64(len(read.Data)), Mode: read.Mode}
	}
	credential := ReadCredential{
		ReadID:    readIDOf(req, state),
		HostRunNo: read.Credential.HostRunNo,
		Copy:      read.Credential.Copy,
		Path:      read.Credential.Path,
		State:     state,
	}
	return PreparedPath{Path: req.Path, J: state, Read: credential}, nil
}

// sourceImage returns the image of the version the copy shows.
//
// The preparation pins the image the pre-image was captured against, so
// the pin names the node the capture was taken from.
func (w *Workspace) sourceImage(ctx context.Context, copy CopyState) (NodeImage, error) {
	var image NodeImage
	err := w.withProject(ctx, func(idx *index) error {
		state, ok := idx.ext.copies[copy.CopyID]
		if !ok {
			return fmt.Errorf("fileversion: the copy %q is not registered: %w", copy.CopyID, ErrNotFound)
		}
		image = NodeImage{Kind: "existing", NodeID: state.Node, Tree: nodeTreeOf(idx, state.Node)}
		return nil
	})
	if err != nil {
		return NodeImage{}, err
	}
	return image, nil
}

// checkPrivateStage checks that the private area of a save lies outside
// the managed scope and outside the object store.
//
// The export of a program lies outside both: the program may write there
// while the managed tree stays untouched, and the bytes it writes never
// enter the library before they were read back and checked.
func (w *Workspace) checkPrivateStage(dir string) error {
	if dir == "" {
		return fmt.Errorf("fileversion: the private save names no directory: %w", ErrInvalid)
	}
	clean, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("fileversion: the private save names no directory: %w", ErrInvalid)
	}
	scope, err := filepath.Abs(w.path)
	if err != nil {
		return fmt.Errorf("fileversion: the managed scope has no path: %w", ErrInvalid)
	}
	library, err := filepath.Abs(w.store.root)
	if err != nil {
		return fmt.Errorf("fileversion: the object store has no path: %w", ErrInvalid)
	}
	for _, forbidden := range []string{scope, library} {
		if withinPath(forbidden, clean) {
			return fmt.Errorf("fileversion: the private save lies inside %q: %w", forbidden, ErrInvalid)
		}
	}
	return nil
}

// withinPath reports whether a path lies inside a directory.
func withinPath(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// exportObjects reads the complete output of a private export.
//
// The enumeration walks the exclusive directory of the export and returns
// the normalized relative regular files it holds, together with the tree
// objects they form. A link, a special file, a path outside the directory
// and a file that is not there are all refused: the export is either
// complete or it is not an export.
func exportObjects(dir string, limits programStageLimits) ([]programExportFile, []programTreeObject, error) {
	files, err := exportFiles(dir, limits)
	if err != nil {
		return nil, nil, err
	}
	objects, err := programTreeObjects(programFileList(files))
	if err != nil {
		return nil, nil, err
	}
	return files, objects, nil
}

// programExportFile is one file of a private export with its bytes.
type programExportFile struct {
	// File is the entry of the file list.
	File ProgramFile

	// Data are the bytes of the file.
	Data []byte
}

// programFileList returns the file list of the exported files.
func programFileList(files []programExportFile) []ProgramFile {
	list := make([]ProgramFile, 0, len(files))
	for _, file := range files {
		list = append(list, file.File)
	}
	return list
}

// programStageLimits are the bounds of the private area of a save.
//
// The bounds come from the reservation that holds the area: the export
// holds no more bytes and no more files than the reservation carries.
type programStageLimits struct {
	// Bytes is the capacity of the reservation in bytes.
	Bytes int64

	// Files is the number of files the reservation holds.
	Files uint64
}

// stageLimits returns the bounds of the private area of a save.
//
// The reservation of the area is the bound of the export: the area holds
// no more bytes and no more files than the reservation carries.
func (w *Workspace) stageLimits(ctx context.Context, stage ProgramStage) (programStageLimits, error) {
	var limits programStageLimits
	err := w.withProject(ctx, func(idx *index) error {
		state, ok := idx.ext.reservations[stage.ReservationID]
		if !ok {
			return fmt.Errorf("fileversion: the private save names the reservation %q, which does not exist: %w",
				stage.ReservationID, ErrInvalid)
		}
		limits = programStageLimits{Bytes: state.Bytes, Files: state.Inodes}
		return nil
	})
	if err != nil {
		return programStageLimits{}, err
	}
	return limits, nil
}

// programWrittenFile returns the file entry of one verified write.
//
// The entry is the state the write service installed: its size, its
// permission bits and the content object of its bytes.
func programWrittenFile(receipt WriteReceipt, path string, data []byte) (programExportFile, bool) {
	if receipt.New == nil || receipt.New.Type != fileTypeRegular || receipt.New.Blob == nil {
		return programExportFile{}, false
	}
	return programExportFile{
		File: ProgramFile{
			Path:      path,
			Size:      receipt.New.Size,
			Mode:      receipt.New.Mode,
			ContentID: *receipt.New.Blob,
		},
		Data: data,
	}, true
}

// programWrittenFiles returns the file list of the verified writes, in
// path order.
func programWrittenFiles(written []programExportFile) []programExportFile {
	files := slices.Clone(written)
	slices.SortFunc(files, func(a, b programExportFile) int {
		return strings.Compare(a.File.Path, b.File.Path)
	})
	return files
}

// checkProgramTreesPublished refuses program receipts whose tree is not a
// published object.
//
// The paired commit clears the dirty versions the receipts cover, so a
// receipt that names a tree nobody published clears nothing.
func (w *Workspace) checkProgramTreesPublished(receipts []ProgramReceipt) error {
	for _, receipt := range receipts {
		if receipt.ActualHash == "" {
			continue
		}
		hash, err := parseHash(receipt.ActualHash)
		if err != nil {
			return fmt.Errorf("fileversion: the program receipt of %q names the tree %q: %w",
				receipt.Credential.CredentialID, receipt.ActualHash, ErrInvalid)
		}
		if _, err := w.store.fs.Stat(w.store.objectPath(hash)); err != nil {
			return fmt.Errorf("fileversion: the tree %q of the program receipt is not published: %w",
				receipt.ActualHash, ErrSaveUnconfirmed)
		}
	}
	return nil
}

// exportFiles lists the regular files of a private export.
//
// The paths are the normalized relative paths of the files, and every
// entry is read: the export is compared with the receipt byte for byte,
// not by its own report.
func exportFiles(dir string, limits programStageLimits) ([]programExportFile, error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("fileversion: the private export has no path: %w", ErrInvalid)
	}
	var files []programExportFile
	var total int64
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("fileversion: the private export may not be read: %w", err)
		}
		if path == root {
			return nil
		}
		if !withinPath(root, path) {
			return fmt.Errorf("fileversion: the private export holds %q outside its directory: %w",
				path, ErrUnsupportedPathType)
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return fmt.Errorf("fileversion: the private export holds %q outside its directory: %w",
				path, ErrUnsupportedPathType)
		}
		name := filepath.ToSlash(rel)
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("fileversion: the private export holds %q, which may not be stat'ed: %w",
				name, ErrUnsupportedPathType)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("fileversion: the private export holds %q, which is not an ordinary file: %w",
				name, ErrUnsupportedPathType)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("fileversion: the private export holds %q, which may not be read: %w",
				name, ErrUnsupportedPathType)
		}
		total += int64(len(data))
		if limits.Bytes > 0 && total > limits.Bytes {
			return fmt.Errorf("fileversion: the private export holds %d bytes, more than the %d its reservation holds: %w",
				total, limits.Bytes, ErrSaveUnconfirmed)
		}
		files = append(files, programExportFile{
			File: ProgramFile{
				Path:      name,
				Size:      uint64(len(data)),
				Mode:      uint32(info.Mode().Perm()),
				ContentID: contentIDOf(data),
			},
			Data: data,
		})
		if limits.Files > 0 && uint64(len(files)) > limits.Files {
			return fmt.Errorf("fileversion: the private export holds %d files, more than the %d its reservation holds: %w",
				len(files), limits.Files, ErrSaveUnconfirmed)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(files, func(a, b programExportFile) int {
		return strings.Compare(a.File.Path, b.File.Path)
	})
	return files, nil
}

// ProgramReceipts returns the receipts of the verified saves of one duty.
//
// The ordinary tree and the complete program tree are committed in the
// same savepoint, and the receipts are what the paired commit checks the
// cleared versions against. A receipt of another duty is never returned,
// and a receipt of a boundary duty belongs to the run it shares the seat
// with.
func (w *Workspace) ProgramReceipts(ctx context.Context, obligation ObligationID) ([]ProgramReceipt, error) {
	var blobs []string
	err := w.withProject(ctx, func(idx *index) error {
		for key, r := range idx.receipts {
			if key.step != "save_verified" {
				continue
			}
			var ask SaveVerifiedAsk
			if err := decodeCanonicalShape(r.ask, &ask); err != nil {
				continue
			}
			if !idx.ownsDuty(ask.Obligation, obligation) {
				continue
			}
			blobs = append(blobs, ask.ReceiptBlob)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(blobs)
	receipts := make([]ProgramReceipt, 0, len(blobs))
	for _, blob := range blobs {
		receipt, err := w.readProgramReceipt(blob)
		if err != nil {
			return nil, err
		}
		receipts = append(receipts, receipt)
	}
	return receipts, nil
}

// ownsDuty reports whether a duty belongs to another duty.
//
// A boundary duty shares the seat of the run it belongs to, and the
// program of that run is saved under the boundary duty. The receipts of
// that save belong to the run.
func (idx *index) ownsDuty(duty, parent ObligationID) bool {
	if duty == parent {
		return true
	}
	state, ok := idx.ext.obligations[string(duty)]
	if !ok {
		return false
	}
	return state.ParentO != nil && *state.ParentO == parent
}

// checkProgramReceipt verifies the receipt of a save against the attempt
// it answers for.
//
// The receipt must repeat the identity of the credential, name the
// instance and the engineering project the attempt drives, carry the
// dirty version of the attempt and report that the save completed. A
// receipt of another attempt changes nothing.
func checkProgramReceipt(receipt ProgramReceipt, credential ProgramCredential, mode string) (ProgramReceipt, error) {
	if receipt.Outcome != "complete" {
		return receipt, fmt.Errorf("fileversion: the program reported %q: %w", receipt.Outcome, ErrSaveUnconfirmed)
	}
	if receipt.Action != mode {
		return receipt, fmt.Errorf("fileversion: the receipt reports the action %q, the save is a %q: %w",
			receipt.Action, mode, ErrProgramReceiptMismatch)
	}
	if !sameProgramIdentity(receipt.Credential, credential) {
		return receipt, fmt.Errorf("fileversion: the receipt names another attempt than the credential: %w",
			ErrProgramIdentityMismatch)
	}
	if receipt.ActualInstanceID != credential.Program.InstanceID {
		return receipt, fmt.Errorf("fileversion: the receipt names the instance %q, not %q: %w",
			receipt.ActualInstanceID, credential.Program.InstanceID, ErrProgramIdentityMismatch)
	}
	if receipt.ActualEngineeringProjectID != credential.Program.EngineeringProjectID {
		return receipt, fmt.Errorf("fileversion: the receipt names the engineering project %q, not %q: %w",
			receipt.ActualEngineeringProjectID, credential.Program.EngineeringProjectID,
			ErrProgramIdentityMismatch)
	}
	if receipt.ActualDirtyVersion != credential.DirtyVersion {
		return receipt, fmt.Errorf("fileversion: the receipt carries the dirty version %d, not %d: %w",
			receipt.ActualDirtyVersion, credential.DirtyVersion, ErrDirtyVersionChanged)
	}
	return receipt, nil
}

// commitVerifiedSave records the verified save.
//
// The objects of the export and the receipt of the program become durable
// with the record that names them. The record clears no dirty version and
// advertises no node: the paired commit does that.
func (w *Workspace) commitVerifiedSave(ctx context.Context, req ManagedSaveRequest, credential ProgramCredential,
	receipt ProgramReceipt, files []programExportFile, objects []programTreeObject, writeRefs []RecordRef,
	writes []WriteReceipt) (ProgramExport, error) {
	var out ProgramExport
	err := w.withProject(ctx, func(idx *index) error {
		staged := map[Hash]stagedObject{}
		for _, file := range files {
			if _, err := w.stageProgramObject(staged, blobKind, file.Data); err != nil {
				return err
			}
		}
		for _, object := range objects {
			if _, err := w.stageProgramObject(staged, treeKind, object.Raw); err != nil {
				return err
			}
		}
		// The tree the verified save names is the tree this save
		// publishes: the program does not name it.
		if len(objects) > 0 {
			tree := objects[0].Hash.String()
			if receipt.FilesTree != "" && receipt.FilesTree != tree {
				return fmt.Errorf("fileversion: the save holds the tree %q, the receipt names %q: %w",
					tree, receipt.FilesTree, ErrSaveUnconfirmed)
			}
			if receipt.ActualHash != "" && receipt.ActualHash != tree {
				return fmt.Errorf("fileversion: the save holds the tree %q, the receipt claims the hash %q: %w",
					tree, receipt.ActualHash, ErrSaveUnconfirmed)
			}
			receipt.FilesTree = tree
			receipt.ActualHash = tree
		}
		blob, err := encodeCanonical(&receipt)
		if err != nil {
			return fmt.Errorf("fileversion: encode the receipt: %w", err)
		}
		receiptHash, err := w.stageProgramObject(staged, blobKind, blob)
		if err != nil {
			return err
		}
		ask := &SaveVerifiedAsk{
			Project: w.project, Obligation: req.Obligation, SaveOp: req.SaveOp,
			AttemptOp: req.SaveOp, Owner: req.Owner, Copy: req.Copy,
			Credential:       credential,
			ReceiptBlob:      receiptHash.String(),
			ProgramTree:      receipt.ActualHash,
			ProofRef:         req.Proof,
			WriteReceiptRefs: writeRefs,
		}
		if _, err := w.appendProgramRecord(req.AttemptOp, ask,
			&SaveVerifiedOut{AtUTCns: timeNow().UnixNano()}, staged); err != nil {
			return err
		}
		out = ProgramExport{
			Receipt: receipt,
			Files:   programFileList(files),
			Tree:    receipt.ActualHash,
			Writes:  writes,
		}
		return nil
	})
	if err != nil {
		return ProgramExport{}, err
	}
	return out, nil
}

// appendProgramRecord appends one typed record under the project lock the
// caller holds.
//
// The objects the record roots become durable with the frame that names
// them, so a record never names an object that is not there. The retry of
// the same operation returns the committed result instead of a second
// one.
func (w *Workspace) appendProgramRecord(op OperationID, ask RecordAsk, out RecordOut, staged map[Hash]stagedObject) (RecordOut, error) {
	if err := emptyAssignmentArrays(out); err != nil {
		return nil, err
	}
	askBytes, err := encodeCanonical(ask)
	if err != nil {
		return nil, fmt.Errorf("fileversion: encode the %s ask: %w", ask.AskKind(), err)
	}
	outBytes, err := encodeCanonical(out)
	if err != nil {
		return nil, fmt.Errorf("fileversion: encode the %s result: %w", ask.AskKind(), err)
	}
	kind := ask.AskKind()
	prior, err := w.store.idx.lookupReceipt(string(op), kind, kind, askBytes)
	if err != nil {
		return nil, err
	}
	if prior.seq != 0 {
		result, ok := newOutValue(kind)
		if !ok {
			return nil, fmt.Errorf("fileversion: unknown record kind %q: %w", kind, ErrUnsupportedFormat)
		}
		if err := DecodeOut(prior.out, result); err != nil {
			return nil, err
		}
		return result, nil
	}
	// The new bytes are admitted against the quota before they are
	// published.
	if _, added, err := w.store.planPublication(staged); err != nil {
		return nil, err
	} else if err := w.store.admit(added); err != nil {
		return nil, err
	}
	rec := record{
		Seq:  w.store.idx.seq + 1,
		Fmt:  logFormat,
		Op:   string(op),
		Step: kind,
		Kind: kind,
		Ask:  askBytes,
		Out:  outBytes,
	}
	prepared, err := prepareRecord(rec)
	if err != nil {
		return nil, err
	}
	committed, err := w.store.commitRecord(prepared, nil, staged)
	if err != nil {
		return nil, err
	}
	result, ok := newOutValue(kind)
	if !ok {
		return nil, fmt.Errorf("fileversion: unknown record kind %q: %w", kind, ErrUnsupportedFormat)
	}
	if err := DecodeOut(committed.out, result); err != nil {
		return nil, err
	}
	return result, nil
}

// stageProgramObject stages one object of a program save.
//
// The object is staged under its own name and published with the record
// that roots it.
func (w *Workspace) stageProgramObject(staged map[Hash]stagedObject, kind byte, data []byte) (Hash, error) {
	hash, raw, stored, tmp, err := w.store.stageObject(kind, Source{Data: data})
	if err != nil {
		return Hash{}, err
	}
	if _, done := staged[hash]; done {
		_ = removeObjectTemp(w.store.fs, tmp)
		return hash, nil
	}
	staged[hash] = stagedObject{tmp: tmp, raw: raw, stored: stored + objectHeaderSize}
	return hash, nil
}

// contentIDOf returns the name of the content object of some bytes.
func contentIDOf(data []byte) string {
	digest := newObjectDigest(blobKind)
	digest.Write(data)
	var hash Hash
	digest.Sum(hash[:0])
	return hash.String()
}

package fileversion

import (
	"errors"
	"fmt"
)

// The storage core's sentinel errors. Callers classify outcomes with
// errors.Is; typed details such as *QuotaError additionally match with
// errors.As.
var (
	// ErrClosed is returned by every operation on a closed store handle.
	ErrClosed = errors.New("fileversion: store closed")

	// ErrNotInitialized is returned when a repository's meta is missing or
	// invalid: the directory is not a version repository, or an interrupted
	// Create left it unfinished.
	ErrNotInitialized = errors.New("fileversion: repository not initialized")

	// ErrUnsupported is returned for operations the current platform or
	// filesystem cannot provide (flock, hard links, or sync).
	ErrUnsupported = errors.New("fileversion: not supported here")

	// ErrUnsupportedFormat is returned when stored formats are newer than
	// this build understands. Such a store is never mutated.
	ErrUnsupportedFormat = errors.New("fileversion: format too new")

	// ErrCorruptLog is returned when the log fails structural or semantic
	// verification in a way tail truncation may not repair.
	ErrCorruptLog = errors.New("fileversion: log corrupt")

	// ErrCorruptObject is returned when a stored object fails its hash,
	// header, or length verification.
	ErrCorruptObject = errors.New("fileversion: object corrupt")

	// ErrObjectMissing is returned when a referenced object is absent;
	// verification stops writes instead of guessing.
	ErrObjectMissing = errors.New("fileversion: object missing")

	// ErrBlobTooLarge is returned when content exceeds the configured
	// single-object admission cap.
	ErrBlobTooLarge = errors.New("fileversion: object too large")

	// ErrRecordTooLarge is returned when a log frame would exceed the
	// 1 MiB frame bound.
	ErrRecordTooLarge = errors.New("fileversion: log record too large")

	// ErrInvalid is returned for requests and states that are invalid on
	// their face.
	ErrInvalid = errors.New("fileversion: invalid")

	// ErrNotFound is returned when a referenced node, line, or path does
	// not exist.
	ErrNotFound = errors.New("fileversion: not found")

	// ErrProtected is returned when deletion would remove a protected
	// version.
	ErrProtected = errors.New("fileversion: protected")

	// ErrLineAdvanced is returned when a commit expects one line head but
	// the line has advanced past it.
	ErrLineAdvanced = errors.New("fileversion: line head advanced")

	// ErrLineNameTaken is returned when a line name is already in use.
	ErrLineNameTaken = errors.New("fileversion: line name taken")

	// ErrOperationMismatch is returned when a retried operation carries
	// different content than the record already committed under the same
	// (op, step).
	ErrOperationMismatch = errors.New("fileversion: operation mismatch")

	// ErrBusy is returned when a lock or gate cannot be taken without
	// blocking and the caller asked not to block.
	ErrBusy = errors.New("fileversion: busy")

	// ErrDescriptionTooLong is returned when a description revision
	// exceeds the 256-code-point limit.
	ErrDescriptionTooLong = errors.New("fileversion: description too long")

	// ErrObligationClosed is returned when a caller tries to open a duty
	// that was already closed. The caller names the next duty instead.
	ErrObligationClosed = errors.New("fileversion: obligation closed")

	// ErrProgramIdentityMismatch is returned when a program credential
	// names another project, copy, instance or engineering project than
	// the attempt it was issued for.
	ErrProgramIdentityMismatch = errors.New("fileversion: program identity mismatch")

	// ErrProgramReceiptMismatch is returned when a receipt or a live
	// status names another operation or another content hash than the
	// attempt it answers for.
	ErrProgramReceiptMismatch = errors.New("fileversion: program receipt mismatch")

	// ErrDirtyVersionChanged is returned when a credential or a live
	// status carries another dirty version than the one the attempt was
	// issued for.
	ErrDirtyVersionChanged = errors.New("fileversion: dirty version changed")

	// ErrSaveUnconfirmed is returned when a save cannot be believed: the
	// receipt is incomplete, the exported bytes do not match the receipt,
	// or the verified tree was not published.
	ErrSaveUnconfirmed = errors.New("fileversion: save unconfirmed")

	// ErrLoadUnconfirmed is returned when a load cannot be believed: the
	// receipt is incomplete, the program holds another content hash than
	// the target, the instance holds unresolved dirt, or the workspace
	// writes of the materialization are not durable.
	ErrLoadUnconfirmed = errors.New("fileversion: load unconfirmed")

	// ErrInPlaceSaveUnsupported is returned when an in-place save is asked
	// of an adapter that cannot replace a path through the write service.
	ErrInPlaceSaveUnsupported = errors.New("fileversion: in-place save unsupported")
)

// ErrQuotaExceeded is the sentinel every *QuotaError matches with
// errors.Is.
var ErrQuotaExceeded = errors.New("fileversion: quota exceeded")

// QuotaError reports a commit rejected because it would exceed the quota.
// A rejected commit published no object and appended no record.
type QuotaError struct {
	// Usage is the byte total counted at check time.
	Usage int64

	// Need is the bytes the rejected commit would have added.
	Need int64

	// Quota is the configured limit; -1 when unlimited.
	Quota int64
}

func (e *QuotaError) Error() string {
	return fmt.Sprintf("fileversion: quota exceeded: usage %d + need %d exceeds quota %d", e.Usage, e.Need, e.Quota)
}

// Is makes errors.Is(err, ErrQuotaExceeded) true for every *QuotaError.
func (e *QuotaError) Is(target error) bool { return target == ErrQuotaExceeded }

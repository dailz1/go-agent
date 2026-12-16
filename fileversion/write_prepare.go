package fileversion

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
)

// The preparation of one write.
//
// The candidate is written into a private file of the directory that will
// hold the target. The file is synced and its descriptor is kept, so the
// installation is verified through the bytes that were written. The
// candidate bytes are published in the repository and the intent is
// appended, so the expected state and the proposed state are both durable
// before the live tree is touched.

// stagedCandidate is the staged object of the candidate bytes.
type stagedCandidate struct {
	hash   Hash
	raw    int64
	stored int64
	tmp    string
}

// prepareCandidate writes the proposed bytes into a private file of the
// parent directory.
func prepareCandidate(dir writeDir, plan writePlan, req WriteRequest) (*preparedTemp, error) {
	name, err := candidateName()
	if err != nil {
		return nil, err
	}
	file, err := dir.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("fileversion: create the candidate of %q: %w", plan.path, err)
	}
	// A zero-length write keeps an empty, non-nil slice: the object store
	// takes the presence of the data as the source of the object, and a nil
	// slice would read as no source at all.
	data := make([]byte, len(req.Data))
	copy(data, req.Data)
	temp := &preparedTemp{name: name, file: file, data: data}
	if err := writeCandidate(temp, plan); err != nil {
		temp.close()
		_ = dir.Remove(name)
		return nil, err
	}
	return temp, nil
}

// writeCandidate writes the bytes, sets the mode and syncs the candidate.
func writeCandidate(temp *preparedTemp, plan writePlan) error {
	if _, err := temp.file.Write(temp.data); err != nil {
		return fmt.Errorf("fileversion: write the candidate of %q: %w", plan.path, err)
	}
	if err := temp.file.Chmod(os.FileMode(plan.proposed.Mode)); err != nil {
		return fmt.Errorf("fileversion: set the mode of the candidate of %q: %w", plan.path, err)
	}
	if err := temp.file.Sync(); err != nil {
		return fmt.Errorf("fileversion: sync the candidate of %q: %w", plan.path, err)
	}
	info, err := temp.file.Stat()
	if err != nil {
		return fmt.Errorf("fileversion: stat the candidate of %q: %w", plan.path, err)
	}
	id, ok := identityOf(info)
	if !ok {
		return fmt.Errorf("fileversion: the identity of the candidate of %q is not available: %w",
			plan.path, ErrUnsupported)
	}
	temp.identity = id
	return nil
}

// candidateName names a private candidate of a write.
func candidateName() (string, error) {
	var suffix [16]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", fmt.Errorf("fileversion: name the candidate: %w", err)
	}
	return ".fv-write-" + hex.EncodeToString(suffix[:]), nil
}

// stageCandidate stages the candidate bytes as an object of the
// repository. The object is staged outside the project lock and published
// inside it.
func (w *Workspace) stageCandidate(data []byte) (stagedCandidate, error) {
	hash, raw, stored, tmp, err := w.store.stageObject(blobKind, Source{Data: data})
	if err != nil {
		return stagedCandidate{}, err
	}
	return stagedCandidate{hash: hash, raw: raw, stored: stored + objectHeaderSize, tmp: tmp}, nil
}

// appendIntent publishes the candidate object and appends the intent of
// the write. The intent pins the old and the candidate object, so both
// ends of the write survive a sweep until the receipt settles them.
//
// The caller holds the project lock.
func (w *Workspace) appendIntent(plan writePlan, req WriteRequest, temp *preparedTemp, candidate FileState, staged stagedCandidate) error {
	if err := w.store.requirePublished(fileStateRoots(&plan.old)); err != nil {
		return fmt.Errorf("fileversion: the expected state of %q is not in the library: %w: %w",
			plan.path, ErrUnreadablePreimage, err)
	}
	ask := &WriteIntentAsk{
		Project:                 w.project,
		OwnerOp:                 req.Operation,
		Copy:                    plan.copy,
		Ordinal:                 req.Ordinal,
		Path:                    plan.path,
		Action:                  plan.action,
		PreviousVerifiedOrdinal: plan.previous,
		Read:                    req.Read,
		GrantID:                 req.Grant.GrantID,
		ExpectedOld:             plan.old,
		CandidateNew:            candidate,
		ParentIdentity:          plan.parentID,
	}
	if temp != nil {
		ask.TempRef = &TempRef{Name: temp.name, FileIdentity: temp.identity}
	}
	out := &WriteIntentOut{AtUTCns: timeNow().UnixNano()}
	return w.appendWriteRecord(writePurposeIntent, req.Operation, req.Ordinal, ask, out, staged)
}

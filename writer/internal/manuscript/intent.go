package manuscript

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Commit-intent error sentinels.
var (
	// ErrJobConflict rejects re-committing a job with different bytes or
	// a different target: one job admits exactly one committed write.
	ErrJobConflict = errors.New("manuscript: job committed different bytes")
	// ErrPendingIntent rejects a commit while an uncleared intent from an
	// earlier interrupted commit is present; recover it first.
	ErrPendingIntent = errors.New("manuscript: uncleared commit intent")
	// ErrManualConflict reports a recovery that found neither the
	// pre-image nor the post-image on the target: the scene (intent record
	// and file) is preserved for a human decision.
	ErrManualConflict = errors.New("manuscript: manual conflict")
	// ErrInvalidTarget rejects a commit target that is not a clean
	// article-relative path.
	ErrInvalidTarget = errors.New("manuscript: invalid commit target")
)

// Failure steps reported to a FailureInjector. Each names the durable
// state the protocol has reached, so a test can abort exactly between two
// steps and then recover.
const (
	// StepIntentRecorded: pending.json is durably written; the target is
	// untouched.
	StepIntentRecorded = "intent_recorded"
	// StepTargetApplied: the target holds the post-image bytes; the
	// credential is not yet recorded, the intent not yet cleared.
	StepTargetApplied = "target_applied"
	// StepCredentialRecorded: the ledger holds the credential; the intent
	// is not yet cleared.
	StepCredentialRecorded = "credential_recorded"
)

// FailureInjector aborts a durable operation at a named step, simulating a
// process crash between two steps: disk state stays exactly as the
// protocol left it, and the returned error surfaces the abort to the
// caller. Tests inject failures; production passes nil.
type FailureInjector interface {
	// Fail returns an error to abort at step, or nil to continue.
	Fail(step string) error
}

// Intent is the durable record written before any file mutation. It
// carries the complete post-image, so recovery can finish a write whose
// author — model or process — is gone.
type Intent struct {
	JobID string `json:"job_id"`
	// Target is the article-relative path being written.
	Target string `json:"target"`
	// PreImageDigest is the sha256 hex digest of the target's bytes when
	// the intent was frozen; PreImageExists records whether the target
	// existed at all.
	PreImageDigest string `json:"pre_image_digest"`
	PreImageExists bool   `json:"pre_image_exists"`
	// TargetBytes is the complete new content of the target.
	TargetBytes []byte `json:"target_bytes"`
	// PostImageDigest is the sha256 hex digest of TargetBytes.
	PostImageDigest string `json:"post_image_digest"`
}

// Credential is the durable completion proof of one committed write. It
// is the only progress authority: event text and tool output never
// substitute for it.
type Credential struct {
	JobID           string `json:"job_id"`
	Target          string `json:"target"`
	PreImageDigest  string `json:"pre_image_digest"`
	PreImageExists  bool   `json:"pre_image_exists"`
	PostImageDigest string `json:"post_image_digest"`
}

// credential projects the intent into its completion proof.
func (i Intent) credential() Credential {
	return Credential{
		JobID:           i.JobID,
		Target:          i.Target,
		PreImageDigest:  i.PreImageDigest,
		PreImageExists:  i.PreImageExists,
		PostImageDigest: i.PostImageDigest,
	}
}

// Ledger durably records issued commit credentials and answers lookups by
// job ID. The state store implements it over state.json; the committer
// consults it for idempotent recall and records through it before
// clearing an intent.
type Ledger interface {
	// Lookup returns the durable credential previously issued for jobID.
	Lookup(jobID string) (Credential, bool, error)
	// Record durably records cred. It must be idempotent: recovery may
	// call it twice for the same credential.
	Record(cred Credential) error
}

// RecoveryState classifies what one Recover call found.
type RecoveryState string

const (
	// RecoveryNone: no uncleared intent is present.
	RecoveryNone RecoveryState = "none"
	// RecoveryApplied: the target still held the pre-image (or did not
	// exist and had none); the frozen bytes were written now.
	RecoveryApplied RecoveryState = "applied"
	// RecoveryVerified: the target already held the post-image; nothing
	// was written, the credential was only recorded.
	RecoveryVerified RecoveryState = "verified"
	// RecoveryConflict: the target holds unexpected bytes (or a
	// pre-image disappeared); the scene is preserved for a human.
	RecoveryConflict RecoveryState = "conflict"
)

// RecoveryResult reports what one Recover call found and did.
type RecoveryResult struct {
	State      RecoveryState
	Credential Credential
}

// CommitterOption configures a Committer.
type CommitterOption func(*Committer)

// WithFailureInjector sets the crash-simulation seam on the committer.
func WithFailureInjector(f FailureInjector) CommitterOption {
	return func(c *Committer) { c.fail = f }
}

// Committer executes the commit-intent protocol for one article
// directory: record the intent, apply the write through a same-directory
// temp file + fsync + rename + directory fsync, record the credential in
// the ledger, then clear the intent.
type Committer struct {
	dir    string
	ledger Ledger
	fail   FailureInjector
}

// PreImage binds both the contents and presence of a target before a job writes it.
type PreImage struct {
	Digest string
	Exists bool
}

func (p PreImage) matches(data []byte, exists bool) bool {
	return p.Exists == exists && p.Digest == sha256Hex(data)
}

// NewCommitter builds a committer over one article directory. A nil
// ledger skips external credential recording (the returned credential is
// still authoritative for the caller).
func NewCommitter(dir string, ledger Ledger, opts ...CommitterOption) *Committer {
	c := &Committer{dir: dir, ledger: ledger}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// Commit durably writes data to target and returns the completion
// credential. Re-calling with the same jobID and the same bytes returns
// the previously issued credential without writing anything; re-calling
// with the same jobID but different bytes or a different target is a hard
// rejection (ErrJobConflict). While an uncleared intent from an earlier
// interrupted commit is present, Commit fails with ErrPendingIntent —
// recover it first.
func (c *Committer) Commit(jobID string, target string, data []byte, expected PreImage) (Credential, error) {
	if jobID == "" {
		return Credential{}, fmt.Errorf("manuscript: commit carries no job id: %w", ErrInvalidTarget)
	}
	if err := validTarget(target); err != nil {
		return Credential{}, err
	}
	if c.ledger != nil {
		cred, found, err := c.ledger.Lookup(jobID)
		if err != nil {
			return Credential{}, fmt.Errorf("manuscript: lookup job %q: %w", jobID, err)
		}
		if found {
			if cred.Target != target || cred.PostImageDigest != sha256Hex(data) {
				return Credential{}, fmt.Errorf("manuscript: job %q already committed different bytes: %w", jobID, ErrJobConflict)
			}
			return cred, nil
		}
	}
	pending, err := c.loadPending()
	if err != nil {
		return Credential{}, err
	}
	if pending != nil {
		return Credential{}, fmt.Errorf("manuscript: commit blocked by uncleared intent for job %q: %w", pending.JobID, ErrPendingIntent)
	}
	pre, exists, err := readTargetFile(c.targetPath(target))
	if err != nil {
		return Credential{}, err
	}
	if !expected.matches(pre, exists) {
		return Credential{}, fmt.Errorf("manuscript: target %q differs from frozen pre-image: %w", target, ErrTargetChanged)
	}
	intent := Intent{
		JobID:           jobID,
		Target:          target,
		PreImageDigest:  expected.Digest,
		PreImageExists:  expected.Exists,
		TargetBytes:     data,
		PostImageDigest: sha256Hex(data),
	}
	if err := c.writePending(intent); err != nil {
		return Credential{}, err
	}
	if err := c.failAt(StepIntentRecorded); err != nil {
		return Credential{}, err
	}
	if err := c.applyTarget(intent); err != nil {
		return Credential{}, err
	}
	if err := c.failAt(StepTargetApplied); err != nil {
		return Credential{}, err
	}
	cred := intent.credential()
	if err := c.record(cred); err != nil {
		return Credential{}, err
	}
	if err := c.failAt(StepCredentialRecorded); err != nil {
		return Credential{}, err
	}
	if err := c.clearPending(); err != nil {
		return Credential{}, err
	}
	return cred, nil
}

// Recover completes or diagnoses an uncleared intent:
//
//   - the target still holds the pre-image (or is absent with no
//     pre-image): the frozen bytes are applied, the credential recorded,
//     the intent cleared — RecoveryApplied;
//   - the target already holds the post-image: verified, recorded,
//     cleared — RecoveryVerified;
//   - anything else (foreign bytes, or a pre-image that vanished):
//     ErrManualConflict, and both the intent record and the target are
//     left untouched for a human — RecoveryConflict.
//
// With no uncleared intent the result is RecoveryNone. Recover is safe to
// call repeatedly; a crash during recovery is recovered by the next call.
func (c *Committer) Recover() (RecoveryResult, error) {
	intent, err := c.loadPending()
	if err != nil {
		return RecoveryResult{}, err
	}
	if intent == nil {
		return RecoveryResult{State: RecoveryNone}, nil
	}
	cur, exists, err := readTargetFile(c.targetPath(intent.Target))
	if err != nil {
		return RecoveryResult{}, err
	}
	state := RecoveryApplied
	switch {
	case exists && sha256Hex(cur) == intent.PostImageDigest:
		state = RecoveryVerified
	case !(PreImage{Digest: intent.PreImageDigest, Exists: intent.PreImageExists}).matches(cur, exists):
		return c.conflict(*intent, "target holds bytes that are neither the pre-image nor the post-image")
	}
	if state == RecoveryApplied {
		if err := c.applyTarget(*intent); err != nil {
			if errors.Is(err, ErrManualConflict) {
				return RecoveryResult{State: RecoveryConflict}, err
			}
			return RecoveryResult{}, err
		}
		if err := c.failAt(StepTargetApplied); err != nil {
			return RecoveryResult{}, err
		}
	}
	cred := intent.credential()
	if err := c.record(cred); err != nil {
		return RecoveryResult{}, err
	}
	if err := c.failAt(StepCredentialRecorded); err != nil {
		return RecoveryResult{}, err
	}
	if err := c.clearPending(); err != nil {
		return RecoveryResult{}, err
	}
	return RecoveryResult{State: state, Credential: cred}, nil
}

// ArchiveIntent retires a known job's uncommitted intent without writing its
// target. The archive is inert and retains the interrupted output for inspection.
func (c *Committer) ArchiveIntent(jobID, target string) error {
	intent, err := c.loadPending()
	if err != nil || intent == nil {
		return err
	}
	if intent.JobID != jobID || intent.Target != target {
		return fmt.Errorf("manuscript: pending intent does not match retired job %q: %w", jobID, ErrPendingIntent)
	}
	if err := ValidSlug(jobID); err != nil {
		return err
	}
	archive := filepath.Join(c.dir, "retired-intent-"+jobID+".json")
	if err := os.Rename(c.pendingPath(), archive); err != nil {
		return fmt.Errorf("manuscript: archive retired intent: %w", err)
	}
	return syncDir(c.dir)
}

// applyTarget creates the target's parent directories and durably
// writes the bytes.
func (c *Committer) applyTarget(intent Intent) error {
	target := c.targetPath(intent.Target)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return fmt.Errorf("manuscript: create target dir: %w", err)
	}
	return atomicWriteChecked(target, intent.TargetBytes, func() error {
		cur, exists, err := readTargetFile(target)
		if err != nil {
			return err
		}
		expected := PreImage{Digest: intent.PreImageDigest, Exists: intent.PreImageExists}
		if !expected.matches(cur, exists) {
			_, err := c.conflict(intent, "target changed before replacement")
			return err
		}
		return nil
	})
}

// conflict reports a manual conflict while preserving the scene.
func (c *Committer) conflict(intent Intent, detail string) (RecoveryResult, error) {
	res := RecoveryResult{State: RecoveryConflict}
	return res, fmt.Errorf("manuscript: target %q for job %q: %s: %w", intent.Target, intent.JobID, detail, ErrManualConflict)
}

// record stores the credential through the ledger, if one is present.
func (c *Committer) record(cred Credential) error {
	if c.ledger == nil {
		return nil
	}
	if err := c.ledger.Record(cred); err != nil {
		return fmt.Errorf("manuscript: record credential for job %q: %w", cred.JobID, err)
	}
	return nil
}

// failAt consults the failure injector at a named step.
func (c *Committer) failAt(step string) error {
	if c.fail == nil {
		return nil
	}
	if err := c.fail.Fail(step); err != nil {
		return fmt.Errorf("manuscript: injected failure at %s: %w", step, err)
	}
	return nil
}

// targetPath resolves an article-relative target inside the directory.
func (c *Committer) targetPath(target string) string {
	return filepath.Join(c.dir, filepath.FromSlash(target))
}

// pendingPath is the intent record's path.
func (c *Committer) pendingPath() string {
	return filepath.Join(c.dir, pendingFile)
}

// loadPending returns the uncleared intent, or nil when none exists.
func (c *Committer) loadPending() (*Intent, error) {
	data, err := os.ReadFile(c.pendingPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("manuscript: read pending intent: %w", err)
	}
	var intent Intent
	if err := json.Unmarshal(data, &intent); err != nil {
		return nil, fmt.Errorf("manuscript: parse pending intent: %w", err)
	}
	if intent.JobID == "" {
		return nil, fmt.Errorf("manuscript: pending intent has no job id: %w", ErrCorruptState)
	}
	if err := validTarget(intent.Target); err != nil {
		return nil, err
	}
	return &intent, nil
}

// writePending durably records the intent before any target mutation.
func (c *Committer) writePending(intent Intent) error {
	data, err := json.MarshalIndent(intent, "", "  ")
	if err != nil {
		return fmt.Errorf("manuscript: encode pending intent: %w", err)
	}
	if err := atomicWrite(c.pendingPath(), data); err != nil {
		return err
	}
	return nil
}

// clearPending removes the intent record durably.
func (c *Committer) clearPending() error {
	if err := os.Remove(c.pendingPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("manuscript: clear pending intent: %w", err)
	}
	if err := syncDir(c.dir); err != nil {
		return err
	}
	return nil
}

// validTarget enforces the protocol's path rules: a clean,
// article-relative slash path that stays inside the directory and is not
// the intent record itself.
func validTarget(target string) error {
	if target == "" {
		return fmt.Errorf("manuscript: commit target is empty: %w", ErrInvalidTarget)
	}
	if path.IsAbs(target) {
		return fmt.Errorf("manuscript: commit target %q is absolute: %w", target, ErrInvalidTarget)
	}
	clean := path.Clean(target)
	if clean != target {
		return fmt.Errorf("manuscript: commit target %q is not clean: %w", target, ErrInvalidTarget)
	}
	if clean == pendingFile {
		return fmt.Errorf("manuscript: commit target %q is the intent record: %w", target, ErrInvalidTarget)
	}
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("manuscript: commit target %q escapes the directory: %w", target, ErrInvalidTarget)
	}
	return nil
}

// readTargetFile reads a target path, reporting existence separately from
// content so an empty file and a missing file stay distinct.
func readTargetFile(path string) ([]byte, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("manuscript: read target: %w", err)
	}
	return data, true, nil
}

// sha256Hex returns the hex-encoded SHA-256 digest of b.
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// atomicWrite durably replaces the file at path with data: a
// same-directory temporary file, an fsync of that file, a rename over the
// target, then an fsync of the directory. A crash mid-write leaves the
// previous bytes in place.
func atomicWrite(path string, data []byte) error {
	return atomicWriteChecked(path, data, nil)
}

func atomicWriteChecked(path string, data []byte, check func() error) (err error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("manuscript: create temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			tmp.Close()
			os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("manuscript: write temp file %s: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("manuscript: sync temp file %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("manuscript: close temp file %s: %w", tmpName, err)
	}
	if check != nil {
		if err := check(); err != nil {
			return err
		}
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("manuscript: rename %s: %w", path, err)
	}
	if err := syncDir(dir); err != nil {
		return err
	}
	return nil
}

// syncDir fsyncs a directory so renames and removes below it are durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("manuscript: open dir %s: %w", dir, err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("manuscript: sync dir %s: %w", dir, err)
	}
	return nil
}

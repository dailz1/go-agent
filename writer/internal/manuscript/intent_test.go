package manuscript

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stepFail builds a FailureInjector that aborts at exactly one step.
type stepFail struct {
	step string
}

// Fail returns an error at the watched step, nil elsewhere.
func (f stepFail) Fail(step string) error {
	if step == f.step {
		return errors.New("injected crash at " + step)
	}
	return nil
}

// writeTargetRaw places pre-existing target bytes without the committer,
// standing in for content that predates or bypasses the protocol.
func writeTargetRaw(t *testing.T, dir, target, content string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(target))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// readTargetRaw reads the target's current bytes, or "" when absent.
func readTargetRaw(t *testing.T, dir, target string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(target)))
	if errors.Is(err, os.ErrNotExist) {
		return "\x00absent\x00"
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// newTestLedger builds a persisted state ledger over a fresh article dir.
func newTestLedger(t *testing.T, dir string) *StateLedger {
	t.Helper()
	s, err := NewState("recover-test")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, stateFile)
	if err := SaveState(path, s); err != nil {
		t.Fatal(err)
	}
	return &StateLedger{State: s, Path: path}
}

const (
	recTarget = "sections/sec-a.md"
	recPost   = "## Section A\n\nThe fence holds a single writer at a time.\n"
	recPre    = "## Section A (old)\n"
)

// TestCommitRecovery drives the acceptance row "commit-intent recovery is
// repeatedly recoverable": every interrupt point, every initial target
// state, all three recovery outcomes including the manual-conflict branch.
func TestCommitRecovery(t *testing.T) {
	tests := []struct {
		name     string
		initial  string // "", recPre, recPost, or foreign content
		deleted  bool   // remove the target before Recover
		tamper   string // overwrite the target with these bytes after the crash
		failStep string // "" = no injected crash
		want     RecoveryState
		wantErr  error
		wantBody string
	}{
		{
			name:     "absent target, crash after intent recorded",
			failStep: StepIntentRecorded,
			want:     RecoveryApplied,
			wantBody: recPost,
		},
		{
			name:     "pre-image target, crash after intent recorded",
			initial:  recPre,
			failStep: StepIntentRecorded,
			want:     RecoveryApplied,
			wantBody: recPost,
		},
		{
			name:     "crash after target applied",
			failStep: StepTargetApplied,
			want:     RecoveryVerified,
			wantBody: recPost,
		},
		{
			name:     "crash after credential recorded",
			failStep: StepCredentialRecorded,
			want:     RecoveryVerified,
			wantBody: recPost,
		},
		{
			name:     "no crash leaves nothing to recover",
			failStep: "",
			want:     RecoveryNone,
			wantBody: recPost,
		},
		{
			name:     "foreign bytes under an uncleared intent",
			initial:  recPre,
			tamper:   "hand edit nobody committed",
			failStep: StepIntentRecorded,
			want:     RecoveryConflict,
			wantErr:  ErrManualConflict,
			wantBody: "hand edit nobody committed",
		},
		{
			name:     "pre-image deleted under an uncleared intent",
			initial:  recPre,
			deleted:  true,
			failStep: StepIntentRecorded,
			want:     RecoveryConflict,
			wantErr:  ErrManualConflict,
			wantBody: "\x00absent\x00",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			ledger := newTestLedger(t, dir)
			if tt.initial != "" {
				writeTargetRaw(t, dir, recTarget, tt.initial)
			}

			crashed := NewCommitter(dir, ledger, WithFailureInjector(stepFail{step: tt.failStep}))
			pre := testPreImage(tt.initial, tt.initial != "")
			_, err := crashed.Commit("job-1", recTarget, []byte(recPost), pre)
			if tt.failStep != "" && err == nil {
				t.Fatalf("expected the injected crash at %s to fail the commit", tt.failStep)
			}

			if tt.tamper != "" {
				writeTargetRaw(t, dir, recTarget, tt.tamper)
			}
			if tt.deleted {
				if err := os.Remove(filepath.Join(dir, filepath.FromSlash(recTarget))); err != nil {
					t.Fatal(err)
				}
			}

			recovered := NewCommitter(dir, ledger)
			res, err := recovered.Recover()
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("Recover() error = %v, want %v", err, tt.wantErr)
				}
				if res.State != tt.want {
					t.Fatalf("Recover() state = %q, want %q", res.State, tt.want)
				}
			} else if err != nil {
				t.Fatalf("Recover() error = %v, want nil", err)
			}
			if res.State != tt.want {
				t.Fatalf("Recover() state = %q, want %q", res.State, tt.want)
			}
			if body := readTargetRaw(t, dir, recTarget); body != tt.wantBody {
				t.Fatalf("target content = %q, want %q", body, tt.wantBody)
			}

			// The scene is preserved on conflict, cleared on completion.
			pending := readTargetRaw(t, dir, pendingFile)
			if tt.want == RecoveryConflict {
				if pending == "\x00absent\x00" {
					t.Fatal("conflict must preserve the pending intent record")
				}
				// A further commit stays blocked until a human decides.
				if _, err := recovered.Commit("job-2", recTarget, []byte(recPost), pre); !errors.Is(err, ErrPendingIntent) {
					t.Fatalf("commit during conflict = %v, want ErrPendingIntent", err)
				}
				// Repeated recovery reports the same conflict, still preserving the scene.
				if _, err := recovered.Recover(); !errors.Is(err, ErrManualConflict) {
					t.Fatalf("repeated Recover() = %v, want ErrManualConflict", err)
				}
				return
			}
			if pending != "\x00absent\x00" {
				t.Fatalf("pending intent = %q, want absent", pending)
			}

			// Repeated recovery is a no-op.
			if res, err := recovered.Recover(); err != nil || res.State != RecoveryNone {
				t.Fatalf("repeated Recover() = (%+v, %v), want (none, nil)", res, err)
			}

			// The credential is durable; recall is idempotent; different
			// bytes for the same job are a hard rejection.
			wantCred := res.Credential
			if tt.failStep == "" {
				wantCred, err = crashed.Commit("job-1", recTarget, []byte(recPost), pre)
				if err != nil {
					t.Fatal(err)
				}
			}
			if wantCred.JobID != "job-1" || wantCred.PostImageDigest != sha256Hex([]byte(recPost)) {
				t.Fatalf("credential = %+v, want job-1 with the post-image digest", wantCred)
			}
			cred, err := recovered.Commit("job-1", recTarget, []byte(recPost), pre)
			if err != nil {
				t.Fatalf("idempotent recall failed: %v", err)
			}
			if cred != wantCred {
				t.Fatalf("recall credential = %+v, want %+v", cred, wantCred)
			}
			if _, err := recovered.Commit("job-1", recTarget, []byte("different bytes"), pre); !errors.Is(err, ErrJobConflict) {
				t.Fatalf("re-commit with different bytes = %v, want ErrJobConflict", err)
			}
			if _, err := recovered.Commit("job-1", "outline.md", []byte(recPost), pre); !errors.Is(err, ErrJobConflict) {
				t.Fatalf("re-commit with different target = %v, want ErrJobConflict", err)
			}
		})
	}
}

func testPreImage(text string, exists bool) PreImage {
	return PreImage{Digest: sha256Hex([]byte(text)), Exists: exists}
}

type intentEdit func(string) error

func (f intentEdit) Fail(step string) error { return f(step) }

func TestCommitPreservesEditAfterRecordingIntent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeTargetRaw(t, dir, recTarget, recPre)
	ledger := newTestLedger(t, dir)
	const edit = "hand-edited after the intent"
	c := NewCommitter(dir, ledger, WithFailureInjector(intentEdit(func(step string) error {
		if step == StepIntentRecorded {
			writeTargetRaw(t, dir, recTarget, edit)
		}
		return nil
	})))
	_, err := c.Commit("job-1", recTarget, []byte(recPost), testPreImage(recPre, true))
	if !errors.Is(err, ErrManualConflict) {
		t.Errorf("Commit() = %v, want manual conflict", err)
	}
	if got := readTargetRaw(t, dir, recTarget); got != edit {
		t.Fatalf("commit replaced edit with %q", got)
	}
	result, err := NewCommitter(dir, ledger).Recover()
	if !errors.Is(err, ErrManualConflict) || result.State != RecoveryConflict {
		t.Fatalf("Recover() = %+v, %v; want preserved conflict", result, err)
	}
	if got := readTargetRaw(t, dir, recTarget); got != edit {
		t.Fatalf("recovery replaced edit with %q", got)
	}
}

func TestCommitRejectsUnexpectedEmptyFileBeforeRecordingIntent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeTargetRaw(t, dir, recTarget, "")
	c := NewCommitter(dir, nil)
	_, err := c.Commit("job-1", recTarget, []byte(recPost), testPreImage("", false))
	if !errors.Is(err, ErrTargetChanged) {
		t.Fatalf("Commit() = %v, want target changed", err)
	}
	if res, err := c.Recover(); err != nil || res.State != RecoveryNone {
		t.Fatalf("Recover() = %+v, %v; mismatched pre-image must leave no intent", res, err)
	}
	if got := readTargetRaw(t, dir, recTarget); got != "" {
		t.Fatalf("existing empty file became %q", got)
	}
}

// TestRecoverCrashDuringRecovery proves a crash inside recovery itself is
// recovered by the next call.
func TestRecoverCrashDuringRecovery(t *testing.T) {
	dir := t.TempDir()
	ledger := newTestLedger(t, dir)
	crashed := NewCommitter(dir, ledger, WithFailureInjector(stepFail{step: StepTargetApplied}))
	if _, err := crashed.Commit("job-1", recTarget, []byte(recPost), testPreImage("", false)); err == nil {
		t.Fatal("expected the injected crash to fail the commit")
	}

	// Recovery gets partway (applies the write, fails while recording).
	partial := NewCommitter(dir, ledger, WithFailureInjector(stepFail{step: StepCredentialRecorded}))
	if _, err := partial.Recover(); err == nil {
		t.Fatal("expected the injected crash to fail the recovery")
	}
	if body := readTargetRaw(t, dir, recTarget); body != recPost {
		t.Fatalf("target content = %q, want the post-image already applied", body)
	}
	if readTargetRaw(t, dir, pendingFile) == "\x00absent\x00" {
		t.Fatal("pending intent must survive the crashed recovery")
	}

	// The next, clean recovery verifies and clears.
	recovered := NewCommitter(dir, ledger)
	res, err := recovered.Recover()
	if err != nil {
		t.Fatalf("Recover() error = %v, want nil", err)
	}
	if res.State != RecoveryVerified {
		t.Fatalf("Recover() state = %q, want %q", res.State, RecoveryVerified)
	}
	if body := readTargetRaw(t, dir, recTarget); body != recPost {
		t.Fatalf("target content = %q, want %q", body, recPost)
	}
	if readTargetRaw(t, dir, pendingFile) != "\x00absent\x00" {
		t.Fatal("pending intent must be cleared")
	}
}

// TestCommitInterruptRecoverCycles chains write → interrupt → recover
// cycles over one target: each cycle starts from the previous cycle's
// post-image and the file ends at the last committed bytes.
func TestCommitInterruptRecoverCycles(t *testing.T) {
	dir := t.TempDir()
	ledger := newTestLedger(t, dir)

	cycles := []struct {
		job      string
		data     string
		failStep string
	}{
		{job: "job-1", data: "revision one\n", failStep: StepIntentRecorded},
		{job: "job-2", data: "revision two\n", failStep: StepTargetApplied},
		{job: "job-3", data: "revision three\n", failStep: ""},
	}
	pre := testPreImage("", false)
	for _, cyc := range cycles {
		crashed := NewCommitter(dir, ledger, WithFailureInjector(stepFail{step: cyc.failStep}))
		_, err := crashed.Commit(cyc.job, recTarget, []byte(cyc.data), pre)
		if cyc.failStep != "" && err == nil {
			t.Fatalf("cycle %s: expected the injected crash to fail", cyc.job)
		}
		if cyc.failStep == "" && err != nil {
			t.Fatalf("cycle %s: clean commit failed: %v", cyc.job, err)
		}
		recovered := NewCommitter(dir, ledger)
		if _, err := recovered.Recover(); err != nil {
			t.Fatalf("cycle %s: Recover() error = %v", cyc.job, err)
		}
		if body := readTargetRaw(t, dir, recTarget); body != cyc.data {
			t.Fatalf("cycle %s: target = %q, want %q", cyc.job, body, cyc.data)
		}
		pre = testPreImage(cyc.data, true)
	}

	if body := readTargetRaw(t, dir, recTarget); body != "revision three\n" {
		t.Fatalf("final target = %q, want the last committed bytes", body)
	}
	for _, job := range []string{"job-1", "job-2", "job-3"} {
		if _, ok := ledger.State.Commits[job]; !ok {
			t.Fatalf("job %s has no durable credential", job)
		}
	}
}

// TestCommitWithoutLedger checks the nil-ledger committer still applies
// and recovers; recall tracking is then the caller's job.
func TestCommitWithoutLedger(t *testing.T) {
	dir := t.TempDir()
	crashed := NewCommitter(dir, nil, WithFailureInjector(stepFail{step: StepTargetApplied}))
	if _, err := crashed.Commit("job-1", recTarget, []byte(recPost), testPreImage("", false)); err == nil {
		t.Fatal("expected the injected crash to fail the commit")
	}
	recovered := NewCommitter(dir, nil)
	res, err := recovered.Recover()
	if err != nil {
		t.Fatalf("Recover() error = %v, want nil", err)
	}
	if res.State != RecoveryVerified {
		t.Fatalf("Recover() state = %q, want %q", res.State, RecoveryVerified)
	}
	if body := readTargetRaw(t, dir, recTarget); body != recPost {
		t.Fatalf("target content = %q, want %q", body, recPost)
	}
}

// TestCommitTargetValidation rejects protocol-illegal targets.
func TestCommitTargetValidation(t *testing.T) {
	dir := t.TempDir()
	ledger := newTestLedger(t, dir)
	c := NewCommitter(dir, ledger)
	bad := []string{
		"",
		"/etc/passwd",
		"../escape.md",
		"sections/../escape.md",
		"./sections/sec-a.md",
		"sections//sec-a.md",
		pendingFile,
	}
	for _, target := range bad {
		if _, err := c.Commit("job-1", target, []byte("data"), testPreImage("", false)); !errors.Is(err, ErrInvalidTarget) {
			t.Errorf("Commit(target %q) error = %v, want ErrInvalidTarget", target, err)
		}
	}
	if _, err := c.Commit("", "sections/sec-a.md", []byte("data"), testPreImage("", false)); !errors.Is(err, ErrInvalidTarget) {
		t.Errorf("Commit with no job id = %v, want ErrInvalidTarget", err)
	}
}

// TestCommitFreshJobAfterCompleted ensures a new job may commit the same
// target again, with the previous post-image as its pre-image.
func TestCommitFreshJobAfterCompleted(t *testing.T) {
	dir := t.TempDir()
	ledger := newTestLedger(t, dir)
	c := NewCommitter(dir, ledger)

	first, err := c.Commit("job-1", recTarget, []byte("one\n"), testPreImage("", false))
	if err != nil {
		t.Fatal(err)
	}
	if first.PreImageExists {
		t.Fatal("first commit must record an absent pre-image")
	}
	second, err := c.Commit("job-2", recTarget, []byte("two\n"), testPreImage("one\n", true))
	if err != nil {
		t.Fatal(err)
	}
	if !second.PreImageExists || second.PreImageDigest != first.PostImageDigest {
		t.Fatalf("second commit pre-image = (%v, %s), want the first post-image", second.PreImageExists, second.PreImageDigest)
	}
	if body := readTargetRaw(t, dir, recTarget); body != "two\n" {
		t.Fatalf("target content = %q, want %q", body, "two\\n")
	}
}

// TestAtomicWriteCrashSafety checks the primitive's rename semantics: a
// failed write leaves the previous bytes in place and no temp litter.
func TestAtomicWriteCrashSafety(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := atomicWrite(path, []byte("first")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := atomicWrite(path, []byte("second")); err == nil {
		t.Fatal("expected the read-only directory to fail the write")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if body := readTargetRaw(t, dir, "state.json"); body != "first" {
		t.Fatalf("content = %q, want the untouched first write", body)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Fatalf("temp file %s left behind", e.Name())
		}
	}
}

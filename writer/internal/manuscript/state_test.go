package manuscript

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var (
	testReader     = "a backend newcomer who knows Go and SQL"
	testFastRole   = ModelRole{Tier: "fast", Provider: "glm", Model: "glm-4.7"}
	testStrongRole = ModelRole{Tier: "strong", Provider: "openai", Model: "gpt-5.2"}
)

// digestOf hashes fixture content for digest-valued fields.
func digestOf(s string) string { return sha256Hex([]byte(s)) }

// researchJob builds a valid research-stage job.
func researchJob(id string) Job {
	return Job{
		JobID:          id,
		Stage:          StageResearch,
		PreImageDigest: digestOf("outline v1"),
		FrozenInput:    "collect evidence and draft the outline",
		Role:           testFastRole,
	}
}

// outlineCred builds the outline.md commit credential of a job.
func outlineCred(jobID string) Credential {
	return Credential{
		JobID:           jobID,
		Target:          "outline.md",
		PreImageDigest:  digestOf(""),
		PostImageDigest: digestOf("outline v1"),
	}
}

// sectionJob builds a valid drafting job for one section.
func sectionJob(id, sectionID, preImage string) Job {
	return Job{
		JobID:          id,
		Stage:          StageDrafting,
		SectionID:      sectionID,
		PreImageDigest: digestOf(preImage),
		FrozenInput:    "write section " + sectionID,
		Role:           testStrongRole,
	}
}

// sectionCred builds the sections/<id>.md commit credential of a job.
func sectionCred(jobID, sectionID, preImage, postImage string) Credential {
	return Credential{
		JobID:           jobID,
		Target:          "sections/" + sectionID + ".md",
		PreImageDigest:  digestOf(preImage),
		PostImageDigest: digestOf(postImage),
	}
}

// buildTo advances a fresh state to the wanted stage through legal
// transitions only. The resulting state has two approved sections
// (sec-a, sec-b), sec-a completed when drafting or later.
func buildTo(t *testing.T, stage Stage) *State {
	t.Helper()
	s, err := NewState("gate-test")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetReader(testReader); err != nil {
		t.Fatal(err)
	}
	if stage == StageResearch {
		return s
	}
	// research → outlined
	if err := s.StartJob(researchJob("job-r1")); err != nil {
		t.Fatal(err)
	}
	if err := s.SubmitOutline(outlineCred("job-r1"), []string{"sec-a", "sec-b"}); err != nil {
		t.Fatal(err)
	}
	if stage == StageOutlined {
		return s
	}
	// outlined → drafting
	if err := s.Approve(digestOf("outline v1")); err != nil {
		t.Fatal(err)
	}
	if stage == StageDrafting {
		return s
	}
	// drafting → reviewing
	if err := s.StartJob(sectionJob("job-s1", "sec-a", "")); err != nil {
		t.Fatal(err)
	}
	if err := s.CompleteSection(sectionCred("job-s1", "sec-a", "", "section a body")); err != nil {
		t.Fatal(err)
	}
	if err := s.StartJob(sectionJob("job-s2", "sec-b", "")); err != nil {
		t.Fatal(err)
	}
	if err := s.CompleteSection(sectionCred("job-s2", "sec-b", "", "section b body")); err != nil {
		t.Fatal(err)
	}
	if stage == StageReviewing {
		return s
	}
	// reviewing → done
	if err := s.RecordReview(true, digestOf("sources v1"), digestOf("assembled v1")); err != nil {
		t.Fatal(err)
	}
	if stage == StageDone {
		return s
	}
	t.Fatalf("buildTo does not support stage %s", stage)
	return nil
}

// TestLegalLifecycle walks the full happy path — research → outlined →
// drafting → reviewing → done — including a failed round, a revision
// batch and a passing re-review, checking every stage along the way.
func TestLegalLifecycle(t *testing.T) {
	s := buildTo(t, StageReviewing)

	if s.Stage != StageReviewing || s.Review == nil {
		t.Fatalf("stage = %s, review = %v, want reviewing with review state", s.Stage, s.Review)
	}
	if rec := s.Sections["sec-a"]; rec.Revision != 0 || rec.JobID != "job-s1" {
		t.Fatalf("sec-a credential = %+v, want the original job at revision 0", rec)
	}

	// Round 1 fails with rounds remaining: stay reviewing, open batch 1.
	if err := s.RecordReview(false, digestOf("sources v1"), digestOf("assembled v1")); err != nil {
		t.Fatal(err)
	}
	if s.Stage != StageReviewing || s.Review.Rounds != 1 || s.Review.LastPass {
		t.Fatalf("after round 1: stage = %s, review = %+v", s.Stage, s.Review)
	}
	if err := s.RegisterRevision([]string{"sec-b"}); err != nil {
		t.Fatal(err)
	}
	if s.Review.CurrentBatch != 1 || !reflect.DeepEqual(s.Review.BatchSections, []string{"sec-b"}) {
		t.Fatalf("revision batch = %+v", s.Review)
	}

	// The revision job re-credentials sec-b at revision 1 and closes the batch.
	revJob := Job{
		JobID:          "job-s3",
		Stage:          StageReviewing,
		SectionID:      "sec-b",
		PreImageDigest: digestOf("section b body"),
		FrozenInput:    "fix section sec-b per the review findings",
		Role:           testStrongRole,
	}
	if err := s.StartJob(revJob); err != nil {
		t.Fatal(err)
	}
	if err := s.CompleteSection(sectionCred("job-s3", "sec-b", "section b body", "section b body v2")); err != nil {
		t.Fatal(err)
	}
	if rec := s.Sections["sec-b"]; rec.Revision != 1 || rec.JobID != "job-s3" {
		t.Fatalf("sec-b credential = %+v, want job-s3 at revision 1", rec)
	}
	if s.Review.CurrentBatch != 0 || s.Review.BatchSections != nil {
		t.Fatalf("batch not closed: %+v", s.Review)
	}
	if s.ActiveJob != nil {
		t.Fatalf("active job = %+v, want cleared on completion", s.ActiveJob)
	}

	// Round 2 passes: done, and the state round-trips through state.json.
	if err := s.RecordReview(true, digestOf("sources v2"), digestOf("assembled v2")); err != nil {
		t.Fatal(err)
	}
	if s.Stage != StageDone || s.Review.Rounds != 2 || !s.Review.LastPass {
		t.Fatalf("after round 2: stage = %s, review = %+v", s.Stage, s.Review)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, stateFile)
	if err := SaveState(path, s); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(loaded, s) {
		t.Fatalf("loaded state =\n%+v\nwant\n%+v", loaded, s)
	}
}

func TestOverlappingRevisionBatchesSurviveReload(t *testing.T) {
	t.Parallel()
	s := buildTo(t, StageReviewing)
	reviewAndRegister := func(sections ...string) {
		t.Helper()
		if err := s.RecordReview(false, digestOf("source"), digestOf("output")); err != nil {
			t.Fatal(err)
		}
		if err := s.RegisterRevision(sections); err != nil {
			t.Fatal(err)
		}
	}
	revise := func(id, jobID, before, after string) {
		t.Helper()
		if err := s.StartJob(Job{
			JobID: jobID, Stage: StageReviewing, SectionID: id,
			PreImageDigest: digestOf(before), FrozenInput: "revise " + id, Role: testStrongRole,
		}); err != nil {
			t.Fatal(err)
		}
		cred := sectionCred(jobID, id, before, after)
		if err := s.CompleteSection(cred); err != nil {
			t.Fatal(err)
		}
	}

	reviewAndRegister("sec-b")
	revise("sec-b", "job-r1-b", "b0", "b1")
	reviewAndRegister("sec-a", "sec-b")
	revise("sec-a", "job-r2-a", "a0", "a1")

	path := filepath.Join(t.TempDir(), stateFile)
	if err := SaveState(path, s); err != nil {
		t.Fatal(err)
	}
	var err error
	s, err = LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.Review.CurrentBatch != 2 || s.Sections["sec-a"].Revision != 2 || s.Sections["sec-b"].Revision != 1 {
		t.Fatalf("second batch lost on reload: review=%+v, sections=%+v", s.Review, s.Sections)
	}
	revise("sec-b", "job-r2-b", "b1", "b2")
	if s.Review.CurrentBatch != 0 || s.Sections["sec-b"].Revision != 2 {
		t.Fatalf("second batch not completed: review=%+v, sections=%+v", s.Review, s.Sections)
	}
}

// TestGateSkips drives the acceptance row "the state machine rejects gate
// skips": every shortcut across a gate fails with a classifiable error.
func TestGateSkips(t *testing.T) {
	tests := []struct {
		name    string
		stage   Stage
		prepare func(s *State) error
		action  func(s *State) error
		want    error
	}{
		{
			name:  "research: complete a section without approval",
			stage: StageResearch,
			action: func(s *State) error {
				return s.CompleteSection(sectionCred("job-x", "sec-a", "", "body"))
			},
			want: ErrInvalidTransition,
		},
		{
			name:  "research: approve without a submission",
			stage: StageResearch,
			action: func(s *State) error {
				return s.Approve(digestOf("outline v1"))
			},
			want: ErrInvalidTransition,
		},
		{
			name:  "research: record a review",
			stage: StageResearch,
			action: func(s *State) error {
				return s.RecordReview(true, digestOf("s"), digestOf("o"))
			},
			want: ErrInvalidTransition,
		},
		{
			name:  "research: start a drafting job",
			stage: StageResearch,
			action: func(s *State) error {
				return s.StartJob(sectionJob("job-x", "sec-a", ""))
			},
			want: ErrInvalidTransition,
		},
		{
			name:  "research: submit without an audience",
			stage: StageResearch,
			prepare: func(s *State) error {
				s.Reader = ""
				return s.StartJob(researchJob("job-r2"))
			},
			action: func(s *State) error {
				return s.SubmitOutline(outlineCred("job-r2"), []string{"sec-a"})
			},
			want: ErrMissingAudience,
		},
		{
			name:  "outlined: complete a section before approval",
			stage: StageOutlined,
			action: func(s *State) error {
				return s.CompleteSection(sectionCred("job-x", "sec-a", "", "body"))
			},
			want: ErrInvalidTransition,
		},
		{
			name:  "outlined: approve stale bytes",
			stage: StageOutlined,
			action: func(s *State) error {
				return s.Approve(digestOf("outline v2"))
			},
			want: ErrOutlineChanged,
		},
		{
			name:  "drafting: submit an outline again",
			stage: StageDrafting,
			action: func(s *State) error {
				return s.SubmitOutline(outlineCred("job-x"), []string{"sec-a"})
			},
			want: ErrInvalidTransition,
		},
		{
			name:  "drafting: record a review before all sections land",
			stage: StageDrafting,
			action: func(s *State) error {
				return s.RecordReview(true, digestOf("s"), digestOf("o"))
			},
			want: ErrInvalidTransition,
		},
		{
			name:  "drafting: revise without a review round",
			stage: StageDrafting,
			action: func(s *State) error {
				return s.RegisterRevision([]string{"sec-a"})
			},
			want: ErrInvalidTransition,
		},
		{
			name:  "done: start another job",
			stage: StageDone,
			action: func(s *State) error {
				return s.StartJob(sectionJob("job-x", "sec-a", "section a body"))
			},
			want: ErrInvalidTransition,
		},
		{
			name:  "drafting: section written over changed bytes",
			stage: StageDrafting,
			prepare: func(s *State) error {
				return s.StartJob(sectionJob("job-x", "sec-b", "expected pre-image"))
			},
			action: func(s *State) error {
				return s.CompleteSection(sectionCred("job-x", "sec-b", "other pre-image", "body"))
			},
			want: ErrTargetChanged,
		},
		{
			name:  "drafting: section outside the approved order",
			stage: StageDrafting,
			action: func(s *State) error {
				return s.StartJob(sectionJob("job-x", "sec-zz", ""))
			},
			want: ErrInvalidTransition,
		},
		{
			name:  "drafting: start a job for a completed section",
			stage: StageDrafting,
			prepare: func(s *State) error {
				if err := s.StartJob(sectionJob("job-s1", "sec-a", "")); err != nil {
					return err
				}
				return s.CompleteSection(sectionCred("job-s1", "sec-a", "", "section a body"))
			},
			action: func(s *State) error {
				return s.StartJob(sectionJob("job-x", "sec-a", "section a body"))
			},
			want: ErrInvalidTransition,
		},
		{
			name:  "reviewing: revision job without an open batch",
			stage: StageReviewing,
			action: func(s *State) error {
				return s.StartJob(Job{
					JobID: "job-x", Stage: StageReviewing, SectionID: "sec-a",
					PreImageDigest: digestOf("section a body"), FrozenInput: "fix",
					Role: testStrongRole,
				})
			},
			want: ErrInvalidTransition,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := buildTo(t, tt.stage)
			if tt.prepare != nil {
				if err := tt.prepare(s); err != nil {
					t.Fatalf("prepare failed: %v", err)
				}
			}
			if err := tt.action(s); !errors.Is(err, tt.want) {
				t.Fatalf("action error = %v, want %v (stage after = %s)", err, tt.want, s.Stage)
			}
		})
	}
}

// TestNeedsReviewRequiresPass drives the acceptance row "needs_review →
// done without a passing review": every non-pass path stays out of done.
func TestNeedsReviewRequiresPass(t *testing.T) {
	s := buildTo(t, StageReviewing)

	// Spend the whole budget: one first round plus two revision rounds.
	for round := 1; round <= MaxReviewRounds; round++ {
		if err := s.RecordReview(false, digestOf("sources v1"), digestOf("assembled v1")); err != nil {
			t.Fatal(err)
		}
		if round < MaxReviewRounds {
			if s.Stage != StageReviewing {
				t.Fatalf("round %d left stage %s, want reviewing", round, s.Stage)
			}
			if err := s.RegisterRevision([]string{"sec-b"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if s.Stage != StageNeedsReview || s.NeedsReviewReason != ReasonRoundsExhausted {
		t.Fatalf("stage = %s, reason = %q, want needs_review/rounds_exhausted", s.Stage, s.NeedsReviewReason)
	}
	rounds := s.Review.Rounds
	if rounds != MaxReviewRounds {
		t.Fatalf("rounds = %d, want %d", rounds, MaxReviewRounds)
	}

	// Resuming repairs the article but never resets the budget and never
	// reaches done by itself.
	if err := s.ResumeReview(); err != nil {
		t.Fatal(err)
	}
	if s.Stage != StageReviewing || s.Review.Rounds != rounds {
		t.Fatalf("after resume: stage = %s, rounds = %d", s.Stage, s.Review.Rounds)
	}
	if err := s.RegisterRevision([]string{"sec-b"}); err != nil {
		t.Fatal(err)
	}
	// A failing round re-parks, a passing round is the only way to done.
	if err := s.RecordReview(false, digestOf("sources v2"), digestOf("assembled v2")); err != nil {
		t.Fatal(err)
	}
	if s.Stage != StageNeedsReview {
		t.Fatalf("failing round after resume left stage %s, want needs_review", s.Stage)
	}
	if err := s.ResumeReview(); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordReview(true, digestOf("sources v3"), digestOf("assembled v3")); err != nil {
		t.Fatal(err)
	}
	if s.Stage != StageDone || s.NeedsReviewReason != "" {
		t.Fatalf("passing round left stage %s, want done", s.Stage)
	}
}

// TestNeedsReviewReasons parks the article from reviewing and from done
// with the explicit machine-readable reasons.
func TestNeedsReviewReasons(t *testing.T) {
	s := buildTo(t, StageReviewing)
	if err := s.MarkNeedsReview(ReasonPreflightFailed); err != nil {
		t.Fatal(err)
	}
	if s.Stage != StageNeedsReview || s.NeedsReviewReason != ReasonPreflightFailed {
		t.Fatalf("stage = %s, reason = %q", s.Stage, s.NeedsReviewReason)
	}

	d := buildTo(t, StageDone)
	if err := d.MarkNeedsReview(ReasonFilesChanged); err != nil {
		t.Fatal(err)
	}
	if d.Stage != StageNeedsReview || d.NeedsReviewReason != ReasonFilesChanged {
		t.Fatalf("stage = %s, reason = %q", d.Stage, d.NeedsReviewReason)
	}
	// From needs_review the files-changed marking itself is rejected.
	if err := d.MarkNeedsReview(ReasonFilesChanged); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("marking from needs_review = %v, want ErrInvalidTransition", err)
	}
}

// TestGateRevisionResubmission keeps the stage at outlined while a
// revision run refreshes the submission, and approval binds the fresh
// bytes.
func TestGateRevisionResubmission(t *testing.T) {
	s := buildTo(t, StageOutlined)

	revJob := Job{
		JobID:          "job-r2",
		Stage:          StageOutlined,
		PreImageDigest: digestOf("outline v1"),
		FrozenInput:    "move the fence section first",
		Role:           testFastRole,
	}
	if err := s.StartJob(revJob); err != nil {
		t.Fatal(err)
	}
	revCred := Credential{
		JobID:           "job-r2",
		Target:          "outline.md",
		PreImageDigest:  digestOf("outline v1"),
		PostImageDigest: digestOf("outline v2"),
	}
	if err := s.SubmitOutline(revCred, []string{"sec-b", "sec-a"}); err != nil {
		t.Fatal(err)
	}
	if s.Stage != StageOutlined {
		t.Fatalf("gate revision moved stage to %s, want outlined", s.Stage)
	}
	if s.ActiveJob != nil {
		t.Fatalf("active job = %+v, want cleared by the submission", s.ActiveJob)
	}
	if err := s.Approve(digestOf("outline v1")); !errors.Is(err, ErrOutlineChanged) {
		t.Fatalf("approving the stale digest = %v, want ErrOutlineChanged", err)
	}
	if err := s.Approve(digestOf("outline v2")); err != nil {
		t.Fatal(err)
	}
	if s.Stage != StageDrafting || !reflect.DeepEqual(s.Approval.Sections, []string{"sec-b", "sec-a"}) {
		t.Fatalf("approval = %+v, want the refreshed section order", s.Approval)
	}
}

// TestImmutableReaderAndThread pins the once-only semantics of the reader
// profile and the thread ID.
func TestImmutableReaderAndThread(t *testing.T) {
	s, err := NewState("immutable-test")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetReader(""); !errors.Is(err, ErrMissingAudience) {
		t.Fatalf("empty reader = %v, want ErrMissingAudience", err)
	}
	if err := s.SetReader("first profile"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetReader("second profile"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("second reader = %v, want ErrInvalidTransition", err)
	}

	if err := s.SetThread("thread-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetThread("thread-1"); err != nil {
		t.Fatalf("re-recording the same thread = %v, want nil", err)
	}
	if err := s.SetThread("thread-2"); !errors.Is(err, ErrCorruptState) {
		t.Fatalf("second thread = %v, want ErrCorruptState", err)
	}
}

// TestStateLoadValidation rejects corrupt and unsupported state files.
func TestStateLoadValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, stateFile)

	s, err := NewState("corrupt-test")
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveState(path, s); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadState(path); err != nil {
		t.Fatalf("valid state load = %v, want nil", err)
	}

	bad := []struct {
		name  string
		patch string
	}{
		{"unknown schema", `{"schema": 99, "slug": "corrupt-test", "article_id": "a", "stage": "research"}`},
		{"unknown stage", `{"schema": 1, "slug": "corrupt-test", "article_id": "a", "stage": "limbo"}`},
		{"bad slug", `{"schema": 1, "slug": "../escape", "article_id": "a", "stage": "research"}`},
		{"reason outside needs_review", `{"schema": 1, "slug": "corrupt-test", "article_id": "a", "stage": "research", "needs_review_reason": "files_changed"}`},
	}
	for _, tt := range bad {
		t.Run(tt.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tt.patch), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadState(path); err == nil {
				t.Fatal("LoadState succeeded, want an error")
			}
		})
	}
}

// TestStateLedger covers the Ledger adapter: record, idempotent re-record
// and lookup, all persisted through state.json.
func TestStateLedger(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, stateFile)
	s := buildTo(t, StageOutlined)
	l := &StateLedger{State: s, Path: path}

	cred := Credential{
		JobID:           "job-x",
		Target:          "sections/sec-a.md",
		PreImageDigest:  digestOf(""),
		PostImageDigest: digestOf("body"),
	}
	if err := l.Record(cred); err != nil {
		t.Fatal(err)
	}
	if err := l.Record(cred); err != nil {
		t.Fatalf("idempotent re-record = %v, want nil", err)
	}
	got, ok, err := l.Lookup("job-x")
	if err != nil || !ok || got != cred {
		t.Fatalf("lookup = (%+v, %v, %v), want the recorded credential", got, ok, err)
	}
	if _, ok, _ := l.Lookup("job-zz"); ok {
		t.Fatal("lookup of an unknown job found something")
	}

	loaded, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Commits["job-x"] != cred {
		t.Fatalf("persisted credential = %+v, want %+v", loaded.Commits["job-x"], cred)
	}
}

// TestJobIDRandomness sanity-checks the minted ID shape and uniqueness.
func TestJobIDRandomness(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 64; i++ {
		id, err := NewJobID()
		if err != nil {
			t.Fatal(err)
		}
		if len(id) != len("job-")+32 || seen[id] {
			t.Fatalf("job ID %q is malformed or repeated", id)
		}
		seen[id] = true
	}
}

// TestValidSlug pins the article-directory naming rules.
func TestValidSlug(t *testing.T) {
	good := []string{"a", "my-article", "a1-b2", "tech-2026-notes", "trailing-"}
	bad := []string{"", "-leading", "Upper", "under_score", "dot.name", "spa ce", "slash/name", strings.Repeat("x", 65)}
	for _, slug := range good {
		if err := ValidSlug(slug); err != nil {
			t.Errorf("ValidSlug(%q) = %v, want nil", slug, err)
		}
	}
	for _, slug := range bad {
		if err := ValidSlug(slug); !errors.Is(err, ErrInvalidSlug) {
			t.Errorf("ValidSlug(%q) = %v, want ErrInvalidSlug", slug, err)
		}
	}
}

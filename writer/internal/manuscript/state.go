// Package manuscript owns the on-disk article artifacts of the writer
// satellite: the stage state machine persisted in state.json, the
// restricted-Markdown outline (outline.md), the evidence book
// (evidence.json), and the durable commit-intent protocol that makes every
// file mutation recoverable across crashes.
//
// The package is stdlib-only. It never talks to a model or a thread log:
// the engine drives it, and every durable write it performs is either an
// atomic replace or an intent-protected commit.
package manuscript

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Fixed file and directory names inside one article's private directory.
const (
	stateFile    = "state.json"
	outlineFile  = "outline.md"
	evidenceFile = "evidence.json"
	sectionsDir  = "sections"
	threadDir    = "thread"
	pendingFile  = "pending.json"
)

// stateSchema is the schema version of state.json. A mismatch on load is
// a hard error, never silently migrated.
const stateSchema = 1

// Stage is the article's lifecycle stage, persisted in state.json and
// advanced only by the state machine's credential-checked methods.
type Stage string

const (
	// StageResearch collects evidence and shapes the outline. No section
	// may be written and no approval exists yet.
	StageResearch Stage = "research"
	// StageOutlined holds a submitted outline at the approval gate; gate
	// revisions re-submit and refresh the submission in place.
	StageOutlined Stage = "outlined"
	// StageDrafting writes sections in approved order after an explicit
	// approve bound the outline bytes.
	StageDrafting Stage = "drafting"
	// StageReviewing runs cold-read review rounds and, on failure,
	// revision batches over flagged sections.
	StageReviewing Stage = "reviewing"
	// StageNeedsReview parks the article with an explicit reason (files
	// changed, rounds exhausted, preflight failed); the manuscript is
	// kept and an explicit user action resumes.
	StageNeedsReview Stage = "needs_review"
	// StageDone is reached only by a passing review round.
	StageDone Stage = "done"
)

// valid reports whether st is one of the defined stages.
func (st Stage) valid() bool {
	switch st {
	case StageResearch, StageOutlined, StageDrafting, StageReviewing, StageNeedsReview, StageDone:
		return true
	}
	return false
}

// State error sentinels. Gate rejections wrap ErrInvalidTransition or the
// gate-specific sentinel so callers can classify with errors.Is.
var (
	// ErrInvalidSlug rejects a slug that cannot name an article directory.
	ErrInvalidSlug = errors.New("manuscript: invalid slug")
	// ErrCorruptState rejects a state.json that fails structural checks.
	ErrCorruptState = errors.New("manuscript: corrupt state")
	// ErrUnsupportedSchema rejects a persisted schema this package cannot
	// read. Migrations are explicit user decisions, never silent.
	ErrUnsupportedSchema = errors.New("manuscript: unsupported schema")
	// ErrInvalidTransition rejects an action taken from a stage that does
	// not allow it — including every gate skip.
	ErrInvalidTransition = errors.New("manuscript: invalid transition")
	// ErrMissingAudience rejects an outline submission before the reader
	// profile is confirmed by user input; the model cannot supply it.
	ErrMissingAudience = errors.New("manuscript: missing audience")
	// ErrOutlineChanged rejects approving outline bytes that differ from
	// the last submitted submission; the file must be refreshed first.
	ErrOutlineChanged = errors.New("manuscript: outline changed since submission")
	// ErrTargetChanged rejects completing a section whose file bytes
	// changed between the job freeze and the commit: the write landed over
	// unseen changes and the run must stop for a human decision.
	ErrTargetChanged = errors.New("manuscript: target changed under the job")
)

// Reasons recorded in NeedsReviewReason. They are machine values for the
// status surface; the frontends translate them for display.
const (
	ReasonRoundsExhausted = "rounds_exhausted"
	ReasonFilesChanged    = "files_changed"
	ReasonPreflightFailed = "preflight_failed"
)

// ModelRole is the frozen model selection for one job: which tier picked
// it and the resolved provider+model pair actually used. Recovery reopens
// the run with the frozen pair, never with newer CLI defaults.
type ModelRole struct {
	Tier     string `json:"tier"` // "fast" or "strong"
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// Job is the active job frozen in state.json before the model acts, so a
// restart reopens the same run instead of guessing. The write target is
// derived from the stage: research and outlined jobs target outline.md;
// drafting and reviewing jobs target sections/<SectionID>.md.
type Job struct {
	JobID string `json:"job_id"`
	Stage Stage  `json:"stage"`
	// SectionID is the target section for drafting and revision jobs;
	// empty for research and gate-revision jobs.
	SectionID string `json:"section_id,omitempty"`
	// PreImageDigest is the sha256 hex digest of the job's write target
	// as it stood when the job was frozen (the empty-input digest when
	// the target did not exist yet).
	PreImageDigest string    `json:"pre_image_digest"`
	PreImageExists bool      `json:"pre_image_exists"`
	OutlineComment *string   `json:"outline_comment,omitempty"`
	FrozenInput    string    `json:"frozen_input"`
	Role           ModelRole `json:"role"`
}

// OutlineSubmission is the credential recorded when submit_outline passes:
// which job wrote outline.md, the digest of the bytes it wrote, and the
// section order those bytes carried.
type OutlineSubmission struct {
	JobID    string   `json:"job_id"`
	Digest   string   `json:"digest"`
	Sections []string `json:"sections"`
}

// Approval is the outline gate's passage record: the exact outline bytes
// (by digest) and section order bound by the user's explicit approve.
type Approval struct {
	Digest   string   `json:"digest"`
	Sections []string `json:"sections"`
}

// SectionCredential is the completion proof for one section: the job that
// wrote it, its revision batch (0 = original draft, N = the Nth registered
// revision batch), and the before/after digests of the section file.
type SectionCredential struct {
	JobID           string `json:"job_id"`
	Revision        int    `json:"revision"`
	PreImageDigest  string `json:"pre_image_digest"`
	PostImageDigest string `json:"post_image_digest"`
}

// MaxReviewRounds is the review budget: one cold read plus at most two
// automatic revision rounds. The counter is never reset by a resume.
const MaxReviewRounds = 3

// ReviewState tracks the cold-read review across the article's life.
type ReviewState struct {
	// Rounds counts completed review rounds, passing or failing.
	Rounds int `json:"rounds"`
	// SourceDigest digests the ordered section-source bytes the round
	// reviewed; OutputDigest is the expected digest of the assembled
	// candidate. Both are recomputed by the application, never taken
	// from model output or file mtimes.
	SourceDigest string `json:"source_digest"`
	OutputDigest string `json:"output_digest"`
	LastPass     bool   `json:"last_pass"`
	// CurrentBatch is the active revision batch (0 = none);
	// BatchSections lists the sections the batch must re-credential
	// before the next cold read.
	CurrentBatch  int      `json:"current_batch"`
	BatchSections []string `json:"batch_sections,omitempty"`
}

// State is the article's state.json document. Every mutation runs through
// the state machine methods below; the engine persists the result with
// SaveState. Credentials are the only progress authority — event text and
// tool output are display material and never advance the stage.
type State struct {
	Schema    int    `json:"schema"`
	Slug      string `json:"slug"`
	ArticleID string `json:"article_id"`
	// Title is fixed at creation. Legacy articles may omit it.
	Title string `json:"title,omitempty"`
	// ResearchBrief is the optional original writing request, recorded at creation.
	ResearchBrief string `json:"research_brief,omitempty"`
	// SourceDir is the optional per-article root for local research excerpts.
	SourceDir string `json:"source_dir,omitempty"`
	// ThreadID is the kernel thread ID, recorded once when the first run
	// opens the article's durable writing thread.
	ThreadID string `json:"thread_id,omitempty"`
	Stage    Stage  `json:"stage"`
	// Reader is the confirmed reader profile. Only user input lands here
	// (--audience or the TUI's explicit :audience action); once set it is
	// immutable for the article.
	Reader string `json:"reader,omitempty"`
	// Outline is the latest submission credential; OutlineApproval binds
	// the approved bytes.
	Outline   *OutlineSubmission `json:"outline,omitempty"`
	Approval  *Approval          `json:"approval,omitempty"`
	ActiveJob *Job               `json:"active_job,omitempty"`
	// Sections maps section ID to its latest completion credential.
	Sections map[string]SectionCredential `json:"sections,omitempty"`
	Review   *ReviewState                 `json:"review,omitempty"`
	// Commits maps job ID to the commit credential the intent protocol
	// issued; it backs idempotent recall.
	Commits map[string]Credential `json:"commits,omitempty"`
	// NeedsReviewReason is set exactly when Stage is needs_review.
	NeedsReviewReason string `json:"needs_review_reason,omitempty"`
}

// NewJobID mints a random job ID for one frozen job.
func NewJobID() (string, error) {
	return newRandomID("job")
}

// newRandomID returns a random prefixed ID.
func newRandomID(prefix string) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("manuscript: generate %s id: %w", prefix, err)
	}
	return prefix + "-" + hex.EncodeToString(b[:]), nil
}

// ValidSlug reports whether slug can name an article directory: 1–64
// characters of lowercase letters, digits and hyphens, starting with a
// letter or digit.
func ValidSlug(slug string) error {
	if slug == "" || len(slug) > 64 {
		return fmt.Errorf("manuscript: slug %q: %w", slug, ErrInvalidSlug)
	}
	for i := 0; i < len(slug); i++ {
		c := slug[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '-' && i > 0:
		default:
			return fmt.Errorf("manuscript: slug %q: %w", slug, ErrInvalidSlug)
		}
	}
	return nil
}

// ArticleDir is the article's private directory under the manuscript root.
func ArticleDir(root, slug string) string {
	return filepath.Join(root, slug)
}

// StatePath is the article's state.json path.
func StatePath(root, slug string) string {
	return filepath.Join(ArticleDir(root, slug), stateFile)
}

// OutlinePath is the article's outline.md path.
func OutlinePath(root, slug string) string {
	return filepath.Join(ArticleDir(root, slug), outlineFile)
}

// EvidencePath is the article's evidence.json path.
func EvidencePath(root, slug string) string {
	return filepath.Join(ArticleDir(root, slug), evidenceFile)
}

// SectionPath is the section file path for sectionID. The caller has
// already validated the ID against the outline.
func SectionPath(root, slug, sectionID string) string {
	return filepath.Join(ArticleDir(root, slug), sectionsDir, sectionID+".md")
}

// NewState creates the initial research state for a fresh article with a
// random article ID. ThreadID is recorded later, once the first run opens
// the durable thread.
func NewState(slug string) (*State, error) {
	if err := ValidSlug(slug); err != nil {
		return nil, err
	}
	id, err := newRandomID("art")
	if err != nil {
		return nil, err
	}
	return &State{
		Schema:    stateSchema,
		Slug:      slug,
		ArticleID: id,
		Stage:     StageResearch,
	}, nil
}

// LoadState reads and validates state.json. A missing file is an error:
// the article directory, not this function, decides existence.
func LoadState(path string) (*State, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("manuscript: read state: %w", err)
	}
	var s State
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("manuscript: parse state: %w", ErrCorruptState)
	}
	if s.Schema != stateSchema {
		return nil, fmt.Errorf("manuscript: state schema %d: %w", s.Schema, ErrUnsupportedSchema)
	}
	if !s.Stage.valid() {
		return nil, fmt.Errorf("manuscript: stage %q: %w", s.Stage, ErrCorruptState)
	}
	if err := ValidSlug(s.Slug); err != nil {
		return nil, err
	}
	if s.NeedsReviewReason != "" && s.Stage != StageNeedsReview {
		return nil, fmt.Errorf("manuscript: reason set in stage %s: %w", s.Stage, ErrCorruptState)
	}
	return &s, nil
}

// SaveState atomically replaces state.json with s. state.json is the
// ledger itself, so it takes the plain atomic replace: the intent window
// of a target-file commit covers the state commit that records that
// target's credential, and a crash mid-replace replays this save.
func SaveState(path string, s *State) error {
	if err := ValidSlug(s.Slug); err != nil {
		return err
	}
	if !s.Stage.valid() {
		return fmt.Errorf("manuscript: stage %q: %w", s.Stage, ErrCorruptState)
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("manuscript: encode state: %w", err)
	}
	data = append(data, '\n')
	if err := atomicWrite(path, data); err != nil {
		return err
	}
	return nil
}

// SetTitle records a nonblank title once, before the article reserves a thread.
func (s *State) SetTitle(title string) error {
	if s.Title != "" || s.ThreadID != "" || s.Stage != StageResearch {
		return fmt.Errorf("manuscript: title can only be set at creation: %w", ErrInvalidTransition)
	}
	if strings.TrimSpace(title) == "" {
		return fmt.Errorf("manuscript: empty title: %w", ErrInvalidTransition)
	}
	s.Title = title
	return nil
}

// SetReader confirms the reader profile. It only lands user input, and
// only once: after confirmation the profile is immutable for the article
// because every later artifact was shaped around it.
func (s *State) SetReader(profile string) error {
	if strings.TrimSpace(profile) == "" {
		return fmt.Errorf("manuscript: empty reader profile: %w", ErrMissingAudience)
	}
	if s.Reader != "" {
		return fmt.Errorf("manuscript: reader profile already confirmed: %w", ErrInvalidTransition)
	}
	s.Reader = profile
	return nil
}

// SetThread records the kernel thread ID once, when the first run opens
// the article's durable thread. Recording a different ID later is a bug
// and fails; recording the same ID again is a no-op.
func (s *State) SetThread(threadID string) error {
	if threadID == "" {
		return fmt.Errorf("manuscript: empty thread id: %w", ErrCorruptState)
	}
	if s.ThreadID == "" {
		s.ThreadID = threadID
		return nil
	}
	if s.ThreadID != threadID {
		return fmt.Errorf("manuscript: thread %q over recorded %q: %w", threadID, s.ThreadID, ErrCorruptState)
	}
	return nil
}

// requireStage fails with ErrInvalidTransition unless the stage is one of
// the allowed stages.
func (s *State) requireStage(stages ...Stage) error {
	for _, want := range stages {
		if s.Stage == want {
			return nil
		}
	}
	return fmt.Errorf("manuscript: stage %s: %w", s.Stage, ErrInvalidTransition)
}

// SubmitOutline records a passed submit_outline: it lands the submission
// credential and moves research → outlined. At the gate (already
// outlined), a revision run re-submits and refreshes the credential while
// the stage stays outlined. The reader profile must already be confirmed
// — the model never supplies it — and the credential must be the active
// job's commit of outline.md.
func (s *State) SubmitOutline(cred Credential, sections []string) error {
	if err := s.requireStage(StageResearch, StageOutlined); err != nil {
		return err
	}
	if s.Reader == "" {
		return fmt.Errorf("manuscript: submit outline without a confirmed audience: %w", ErrMissingAudience)
	}
	if err := s.requireActiveJob(cred.JobID, ""); err != nil {
		return err
	}
	if cred.Target != outlineFile {
		return fmt.Errorf("manuscript: outline credential targets %q: %w", cred.Target, ErrInvalidTransition)
	}
	if cred.PostImageDigest == "" {
		return fmt.Errorf("manuscript: outline credential has no digest: %w", ErrCorruptState)
	}
	if err := validateSectionList(sections); err != nil {
		return err
	}
	s.Outline = &OutlineSubmission{
		JobID:    cred.JobID,
		Digest:   cred.PostImageDigest,
		Sections: sections,
	}
	s.recordCommit(cred)
	if s.Stage == StageResearch {
		s.Stage = StageOutlined
	}
	s.ActiveJob = nil
	return nil
}

// Approve binds the outline gate: the digest must match the currently
// submitted outline bytes — an externally changed file fails with
// ErrOutlineChanged and requires a refresh run first — and the approval
// records the bound section order, moving outlined → drafting.
func (s *State) Approve(digest string) error {
	if err := s.requireStage(StageOutlined); err != nil {
		return err
	}
	if s.Outline == nil {
		return fmt.Errorf("manuscript: approve without an outline submission: %w", ErrInvalidTransition)
	}
	if digest != s.Outline.Digest {
		return fmt.Errorf("manuscript: approve digest %q over submitted %q: %w", digest, s.Outline.Digest, ErrOutlineChanged)
	}
	s.Approval = &Approval{
		Digest:   digest,
		Sections: append([]string(nil), s.Outline.Sections...),
	}
	s.Stage = StageDrafting
	s.ActiveJob = nil
	return nil
}

// StartJob freezes a job before the model acts. The job's stage must
// match the state's stage; drafting jobs must target a not-yet-completed
// approved section; reviewing jobs must target a section of the active
// revision batch.
func (s *State) StartJob(job Job) error {
	if err := s.requireStage(StageResearch, StageOutlined, StageDrafting, StageReviewing); err != nil {
		return err
	}
	if job.JobID == "" || job.FrozenInput == "" {
		return fmt.Errorf("manuscript: job lacks id or frozen input: %w", ErrCorruptState)
	}
	if job.Stage != s.Stage {
		return fmt.Errorf("manuscript: job stage %s in state stage %s: %w", job.Stage, s.Stage, ErrInvalidTransition)
	}
	if job.Role.Provider == "" || job.Role.Model == "" {
		return fmt.Errorf("manuscript: job role carries no provider or model: %w", ErrCorruptState)
	}
	if job.PreImageDigest == "" {
		return fmt.Errorf("manuscript: job carries no pre-image digest: %w", ErrCorruptState)
	}
	switch s.Stage {
	case StageDrafting:
		if s.Approval == nil {
			return fmt.Errorf("manuscript: drafting job without an approval: %w", ErrInvalidTransition)
		}
		if !contains(s.Approval.Sections, job.SectionID) {
			return fmt.Errorf("manuscript: section %q outside the approved order: %w", job.SectionID, ErrInvalidTransition)
		}
		if _, done := s.Sections[job.SectionID]; done {
			return fmt.Errorf("manuscript: section %q already completed: %w", job.SectionID, ErrInvalidTransition)
		}
	case StageReviewing:
		if job.SectionID == "" {
			return fmt.Errorf("manuscript: reviewing job carries no section: %w", ErrInvalidTransition)
		}
		if s.Review == nil || s.Review.CurrentBatch == 0 {
			return fmt.Errorf("manuscript: reviewing job without an active revision batch: %w", ErrInvalidTransition)
		}
		if !contains(s.Review.BatchSections, job.SectionID) {
			return fmt.Errorf("manuscript: section %q outside revision batch: %w", job.SectionID, ErrInvalidTransition)
		}
	default:
		if job.SectionID != "" {
			return fmt.Errorf("manuscript: stage %s job carries section %q: %w", s.Stage, job.SectionID, ErrInvalidTransition)
		}
	}
	s.ActiveJob = &job
	return nil
}

// ClearActiveJob abandons the frozen job so a new StartJob may follow.
// Completion paths clear the job themselves; this is the explicit
// give-up path for a job whose run closed without any credential.
func (s *State) ClearActiveJob() {
	s.ActiveJob = nil
}

// CompleteSection records a section's completion credential from the
// active job. In drafting, the credential must be the active job's write
// of an approved, not-yet-completed section, and the last missing section
// flips the stage to reviewing. In reviewing, the credential must carry
// the active revision batch; when every batch section is re-credentialed
// the batch closes and the next cold read may run.
func (s *State) CompleteSection(cred Credential) error {
	if err := s.requireStage(StageDrafting, StageReviewing); err != nil {
		return err
	}
	if s.Approval == nil {
		return fmt.Errorf("manuscript: section credential without an approval: %w", ErrInvalidTransition)
	}
	sectionID, err := sectionIDFromTarget(cred.Target)
	if err != nil {
		return err
	}
	if !contains(s.Approval.Sections, sectionID) {
		return fmt.Errorf("manuscript: section %q outside the approved order: %w", sectionID, ErrInvalidTransition)
	}
	if err := s.requireActiveJob(cred.JobID, sectionID); err != nil {
		return err
	}
	if cred.PreImageDigest != s.ActiveJob.PreImageDigest {
		return fmt.Errorf("manuscript: section %q written over changed bytes: %w", sectionID, ErrTargetChanged)
	}
	rec := SectionCredential{
		JobID:           cred.JobID,
		Revision:        0,
		PreImageDigest:  cred.PreImageDigest,
		PostImageDigest: cred.PostImageDigest,
	}
	switch s.Stage {
	case StageDrafting:
		if _, done := s.Sections[sectionID]; done {
			return fmt.Errorf("manuscript: section %q already completed: %w", sectionID, ErrInvalidTransition)
		}
		s.setSection(sectionID, rec)
		s.recordCommit(cred)
		if s.allSectionsDone(0) {
			s.Review = &ReviewState{}
			s.Stage = StageReviewing
		}
	case StageReviewing:
		batch := s.Review.CurrentBatch
		if batch == 0 {
			return fmt.Errorf("manuscript: no active revision batch: %w", ErrInvalidTransition)
		}
		if !contains(s.Review.BatchSections, sectionID) {
			return fmt.Errorf("manuscript: section %q outside revision batch: %w", sectionID, ErrInvalidTransition)
		}
		rec.Revision = batch
		s.setSection(sectionID, rec)
		s.recordCommit(cred)
		s.closeBatchIfDone(batch)
	}
	s.ActiveJob = nil
	return nil
}

// RegisterRevision opens the next revision batch over the given sections
// after a failed review round with rounds remaining. The batch number is
// the state's own counter; the application registers the sections, the
// state owns the numbering.
func (s *State) RegisterRevision(sections []string) error {
	if err := s.requireStage(StageReviewing); err != nil {
		return err
	}
	if s.Review == nil {
		return fmt.Errorf("manuscript: revision without review state: %w", ErrCorruptState)
	}
	if err := validateSectionList(sections); err != nil {
		return err
	}
	for _, id := range sections {
		if !contains(s.Approval.Sections, id) {
			return fmt.Errorf("manuscript: section %q outside the approved order: %w", id, ErrInvalidTransition)
		}
	}
	s.Review.CurrentBatch = s.Review.Rounds
	s.Review.BatchSections = sections
	return nil
}

// RecordReview lands one cold-read outcome. A pass moves reviewing or
// needs_review → done. A fail keeps reviewing for another revision round,
// or parks the article in needs_review with ReasonRoundsExhausted once
// the round budget is spent; the manuscript and findings are kept.
func (s *State) RecordReview(pass bool, sourceDigest, outputDigest string) error {
	if err := s.requireStage(StageReviewing, StageNeedsReview); err != nil {
		return err
	}
	if s.Review == nil {
		s.Review = &ReviewState{}
	}
	if sourceDigest == "" || outputDigest == "" {
		return fmt.Errorf("manuscript: review round without binding digests: %w", ErrCorruptState)
	}
	s.Review.Rounds++
	s.Review.SourceDigest = sourceDigest
	s.Review.OutputDigest = outputDigest
	s.Review.LastPass = pass
	if pass {
		s.Review.CurrentBatch = 0
		s.Review.BatchSections = nil
		s.Stage = StageDone
		s.NeedsReviewReason = ""
		return nil
	}
	if s.Review.Rounds >= MaxReviewRounds {
		s.Stage = StageNeedsReview
		s.NeedsReviewReason = ReasonRoundsExhausted
	}
	return nil
}

// MarkNeedsReview parks the article with an explicit reason: the files
// changed under review (digest mismatch) or the final preflight failed.
// From done it marks the delivered draft as changed, waiting for the next
// writing run to re-review.
func (s *State) MarkNeedsReview(reason string) error {
	if err := s.requireStage(StageReviewing, StageDone); err != nil {
		return err
	}
	if reason == "" {
		return fmt.Errorf("manuscript: needs_review without a reason: %w", ErrCorruptState)
	}
	s.Stage = StageNeedsReview
	s.NeedsReviewReason = reason
	return nil
}

// ResumeReview continues from needs_review after an explicit user repair.
// The round counter is kept — a resume never resets the revision budget.
func (s *State) ResumeReview() error {
	if err := s.requireStage(StageNeedsReview); err != nil {
		return err
	}
	s.Stage = StageReviewing
	s.NeedsReviewReason = ""
	return nil
}

// RetireRevision clears stale work after its run and intent have been retired.
// The review history and committed section credentials are left intact.
func (s *State) RetireRevision() error {
	if err := s.requireStage(StageNeedsReview); err != nil {
		return err
	}
	if s.Review == nil || s.Review.CurrentBatch == 0 {
		return fmt.Errorf("manuscript: no parked revision batch: %w", ErrInvalidTransition)
	}
	s.Review.CurrentBatch = 0
	s.Review.BatchSections = nil
	s.ActiveJob = nil
	return nil
}

// requireActiveJob checks that the completing write came from the frozen
// active job, and that a section job matches the job's section.
func (s *State) requireActiveJob(jobID, sectionID string) error {
	if s.ActiveJob == nil {
		return fmt.Errorf("manuscript: no active job for %q: %w", jobID, ErrInvalidTransition)
	}
	if s.ActiveJob.JobID != jobID {
		return fmt.Errorf("manuscript: job %q is not the active job %q: %w", jobID, s.ActiveJob.JobID, ErrInvalidTransition)
	}
	if sectionID != "" && s.ActiveJob.SectionID != sectionID {
		return fmt.Errorf("manuscript: job %q targets section %q, not %q: %w", jobID, s.ActiveJob.SectionID, sectionID, ErrInvalidTransition)
	}
	return nil
}

// setSection records a section credential, initializing the map on first use.
func (s *State) setSection(id string, rec SectionCredential) {
	if s.Sections == nil {
		s.Sections = map[string]SectionCredential{}
	}
	s.Sections[id] = rec
}

// recordCommit files an issued commit credential for idempotent recall.
func (s *State) recordCommit(cred Credential) {
	if s.Commits == nil {
		s.Commits = map[string]Credential{}
	}
	s.Commits[cred.JobID] = cred
}

// allSectionsDone reports whether every approved section carries a
// credential at revision at least floor.
func (s *State) allSectionsDone(floor int) bool {
	if s.Approval == nil {
		return false
	}
	for _, id := range s.Approval.Sections {
		rec, done := s.Sections[id]
		if !done || rec.Revision < floor {
			return false
		}
	}
	return true
}

// closeBatchIfDone clears the revision batch once every batch section is
// re-credentialed at the batch's revision.
func (s *State) closeBatchIfDone(batch int) {
	for _, id := range s.Review.BatchSections {
		rec, done := s.Sections[id]
		if !done || rec.Revision < batch {
			return
		}
	}
	s.Review.CurrentBatch = 0
	s.Review.BatchSections = nil
}

// validateSectionList rejects empty, duplicate or malformed section lists.
func validateSectionList(sections []string) error {
	if len(sections) == 0 {
		return fmt.Errorf("manuscript: empty section list: %w", ErrCorruptState)
	}
	seen := make(map[string]bool, len(sections))
	for _, id := range sections {
		if id == "" {
			return fmt.Errorf("manuscript: empty section id: %w", ErrCorruptState)
		}
		if seen[id] {
			return fmt.Errorf("manuscript: duplicate section %q: %w", id, ErrCorruptState)
		}
		seen[id] = true
	}
	return nil
}

// sectionIDFromTarget maps a "sections/<id>.md" target back to its ID.
func sectionIDFromTarget(target string) (string, error) {
	prefix := sectionsDir + "/"
	if !strings.HasPrefix(target, prefix) || !strings.HasSuffix(target, ".md") {
		return "", fmt.Errorf("manuscript: credential target %q is not a section: %w", target, ErrInvalidTransition)
	}
	id := strings.TrimSuffix(strings.TrimPrefix(target, prefix), ".md")
	if id == "" {
		return "", fmt.Errorf("manuscript: credential target %q has no section id: %w", target, ErrCorruptState)
	}
	return id, nil
}

// contains reports whether list holds v.
func contains(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}

// StateLedger adapts a State plus its state.json path to the Committer's
// Ledger: credentials land in the state document and persist with an
// atomic replace. Record is idempotent, so a recovery may repeat it.
type StateLedger struct {
	State *State
	Path  string
}

// Lookup returns the durable credential previously issued for jobID.
func (l *StateLedger) Lookup(jobID string) (Credential, bool, error) {
	cred, ok := l.State.Commits[jobID]
	return cred, ok, nil
}

// Record files cred into the state and persists it.
func (l *StateLedger) Record(cred Credential) error {
	l.State.recordCommit(cred)
	return SaveState(l.Path, l.State)
}

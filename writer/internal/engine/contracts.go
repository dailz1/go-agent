// Package engine holds the writer satellite's cross-package contracts:
// the Engine surface the TUI and CLI consume, the event vocabulary they
// render, and the injection seams (clock, failure injection, fake source)
// that later batches and their tests build on. Batch B adds explicit
// outline approval to the frozen surface per proposal §3.2.
package engine

import (
	"context"
	"encoding/json"
	"iter"
	"time"

	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

// Engine is the writing engine's cross-package contract. Run, Status and
// Steer return application data only: the frontends never depend on the
// kernel's history representation. One Engine serves many articles; per
// article only one engine run may be active (the article run lock),
// while Steer works from a second terminal at any time.
type Engine interface {
	// Run advances one article by one writing run: it freezes the job
	// and its input, drives the model side through the Source, lands
	// durable artifacts through the manuscript package, and streams
	// events until the run closes — at the outline gate, at completion,
	// or parked in needs_review. A canceled context stops the run; the
	// durable state stays resumable. The caller owns iteration: breaking
	// early stops the run.
	Run(ctx context.Context, slug string, opts ...RunOption) iter.Seq2[Event, error]
	// Approve performs the explicit outline-gate approval: it reads the
	// current outline.md bytes, delegates to the manuscript state machine's
	// Approve (outlined stage + digest match enforced there), and advances
	// to drafting. It starts no model work — drafting begins on the next
	// Run. Conversation text never reaches this method.
	Approve(ctx context.Context, slug string) (Status, error)
	// ApprovePreview adds a check that the committed bytes are the exact
	// version an interactive caller displayed.
	ApprovePreview(ctx context.Context, slug, outline string) (Status, error)
	// Status reports the article's current stage, needs_review reason,
	// reader profile, section progress and review progress. An unknown
	// slug returns an error.
	Status(ctx context.Context, slug string) (Status, error)
	// Preview reads the committed outline, sections or delivered draft.
	Preview(ctx context.Context, slug string) (string, error)
	// Transcript reads the durable writing conversation and current artifacts.
	Transcript(ctx context.Context, slug string) ([]Turn, error)
	// Steer queues a steering input for the article from a second
	// terminal and returns the queued input ID. The same key retries the
	// same logical send and returns the same ID without queueing twice.
	Steer(ctx context.Context, slug, key, text string) (string, error)
	// NewArticle creates a fresh article directory under the manuscript
	// root and returns its slug. An exclusive directory claim rejects
	// collisions and path-alias conflicts.
	NewArticle(ctx context.Context, opts ...NewOption) (string, error)
	// List returns the article index's metadata, newest first, with the
	// stage each article can resume from.
	List(ctx context.Context) ([]ArticleMeta, error)
}

// Turn is a display item, in conversation order. Tool text is the tool name;
// artifact text is the current body, with an optional heading.
type Turn struct {
	Role      TurnRole
	Text      string
	Artifact  ArtifactKind
	Heading   string
	SectionID string // set only for section artifacts
}

type TurnRole string

const (
	TurnUser      TurnRole = "user"
	TurnAssistant TurnRole = "assistant"
	TurnTool      TurnRole = "tool"
	TurnArtifact  TurnRole = "artifact"
	TurnError     TurnRole = "error"
)

type ArtifactKind string

const (
	ArtifactOutline ArtifactKind = "outline"
	ArtifactSection ArtifactKind = "section"
	ArtifactReview  ArtifactKind = "review"
)

// AudienceQuestion is the writer's opening question when no profile is set.
const AudienceQuestion = "读者已经知道什么？这篇文章要帮他们解决什么问题？"

// Event is the sealed event vocabulary Engine.Run streams. Only the
// types defined in this package implement it; consumers use a type
// switch. Tool and preview events are display material: durable
// credentials, not events, decide progress.
type Event interface {
	eventType() string
}

// StageEvent announces one stage transition observed during the run.
type StageEvent struct {
	From manuscript.Stage
	To   manuscript.Stage
	// Reason names the transition driver: "outline submitted",
	// "approved", "section completed", "review passed", and so on.
	Reason string
}

func (StageEvent) eventType() string { return "stage" }

// PreviewEvent carries an incremental fragment of the model's streaming
// draft text. It is unsaved preview material and never a section
// credential.
type PreviewEvent struct {
	Text string
}

func (PreviewEvent) eventType() string { return "preview" }

// ToolEvent announces a tool call observed in the run, for the activity
// transcript. The call being announced does not imply execution or success.
type ToolEvent struct {
	Tool string
	Args json.RawMessage
}

func (ToolEvent) eventType() string { return "tool" }

// GateEvent announces the outline gate: the run stopped and released the
// article lock, and Outline carries the outline.md bytes to preview.
// Only the user's explicit approve action (never conversation text)
// passes this gate.
type GateEvent struct {
	Outline []byte
	// Refreshed marks a validated disk-only refresh. Revised confirms this
	// invocation's comment produced a durable replacement outline.
	Refreshed bool
	Revised   bool
}

func (GateEvent) eventType() string { return "gate" }

// AudienceEvent confirms the reader profile has been durably saved.
type AudienceEvent struct{}

func (AudienceEvent) eventType() string { return "audience" }

// SectionEvent announces one section's durable completion credential.
type SectionEvent struct {
	SectionID  string
	Credential manuscript.Credential
}

func (SectionEvent) eventType() string { return "section" }

// ReviewEvent announces one cold-read review round's outcome.
type ReviewEvent struct {
	Round int
	Pass  bool
	// Reason carries the needs_review reason code when Pass is false and
	// the article parks.
	Reason string
}

func (ReviewEvent) eventType() string { return "review" }

// ClosedEvent announces the run's terminal outcome; the event stream ends
// after it.
type ClosedEvent struct {
	Outcome Outcome
	// Reason carries the needs_review reason code or an empty string.
	Reason string
}

func (ClosedEvent) eventType() string { return "closed" }

// Outcome is a run's terminal outcome.
type Outcome string

const (
	// OutcomeGate: the run stopped at the outline gate awaiting approval.
	OutcomeGate Outcome = "gate"
	// OutcomeDone: the article reached done (or a passing re-review).
	OutcomeDone Outcome = "done"
	// OutcomeNeedsReview: the run parked the article in needs_review.
	OutcomeNeedsReview Outcome = "needs_review"
)

// Status is the article's current state as reported to the frontends.
type Status struct {
	Slug              string
	Title             string
	Stage             manuscript.Stage
	NeedsReviewReason string
	Reader            string
	ThreadID          string
	Approved          bool
	Sections          []SectionProgress
	Review            ReviewProgress
}

// SectionProgress reports one approved section's completion.
type SectionProgress struct {
	ID        string
	Completed bool
	Revision  int
}

// ReviewProgress reports the review budget's state.
type ReviewProgress struct {
	Rounds   int
	MaxRound int
	LastPass bool
}

// ArticleMeta is one entry of the article index List returns.
type ArticleMeta struct {
	Slug  string
	Title string
	Stage manuscript.Stage
}

// RunOption configures a single Run invocation; it never mutates the
// engine and is unrelated to any constructor-level option. Repeated
// options: the last one wins.
type RunOption func(*runSpec)

// runSpec is the normalized per-run configuration.
type runSpec struct {
	audience    string
	audienceSet bool
	auto        bool
	autoSet     bool
	comment     string
	commentSet  bool
	outputDir   string
	outputSet   bool
}

// newRunSpec applies the options in order.
func newRunSpec(opts []RunOption) *runSpec {
	spec := &runSpec{}
	for _, opt := range opts {
		if opt != nil {
			opt(spec)
		}
	}
	return spec
}

// WithAudience answers the opening question with the reader profile:
// only user input lands the profile, and it is immutable once confirmed.
func WithAudience(profile string) RunOption {
	return func(rs *runSpec) {
		rs.audience = profile
		rs.audienceSet = true
	}
}

// WithAutoApproval replaces only the outline-gate approval with an
// automatic approval of the file that this run reads back and validates
// through the same checks; the audience must still be confirmed and the
// research run still closes before drafting starts.
func WithAutoApproval() RunOption {
	return func(rs *runSpec) {
		rs.auto = true
		rs.autoSet = true
	}
}

// WithComment feeds the text as this run's input — the gate-revision
// channel for natural-language outline feedback. It is not a steering
// envelope: job input is frozen and unbounded.
func WithComment(text string) RunOption {
	return func(rs *runSpec) {
		rs.comment = text
		rs.commentSet = true
	}
}

// WithOutputDir delivers the finished article to
// <dir>/<slug>/article.md instead of the private directory, leaving
// conversations and evidence excerpts out of the delivery tree.
func WithOutputDir(dir string) RunOption {
	return func(rs *runSpec) {
		rs.outputDir = dir
		rs.outputSet = true
	}
}

// NewOption configures one NewArticle invocation.
type NewOption func(*newSpec)

// newSpec is the normalized creation configuration.
type newSpec struct {
	title       string
	titleSet    bool
	brief       string
	sourceDir   string
	sourceSet   bool
	audience    string
	audienceSet bool
	outputDir   string
	outputSet   bool
}

// newNewSpec applies the options in order.
func newNewSpec(opts []NewOption) *newSpec {
	spec := &newSpec{}
	for _, opt := range opts {
		if opt != nil {
			opt(spec)
		}
	}
	return spec
}

// WithTitle sets the article's immutable title at creation.
func WithTitle(title string) NewOption {
	return func(ns *newSpec) {
		ns.title = title
		ns.titleSet = true
	}
}

// WithResearchBrief preserves the original writing request for research jobs.
func WithResearchBrief(brief string) NewOption {
	return func(ns *newSpec) {
		ns.brief = brief
	}
}

// WithSourceDir sets a private, per-article root for local material.
func WithSourceDir(dir string) NewOption {
	return func(ns *newSpec) {
		ns.sourceDir = dir
		ns.sourceSet = true
	}
}

// WithInitialAudience confirms the reader profile at creation, with the
// same semantics as answering the opening question on first run.
func WithInitialAudience(profile string) NewOption {
	return func(ns *newSpec) {
		ns.audience = profile
		ns.audienceSet = true
	}
}

// WithInitialOutputDir sets the delivery directory at creation.
func WithInitialOutputDir(dir string) NewOption {
	return func(ns *newSpec) {
		ns.outputDir = dir
		ns.outputSet = true
	}
}

// Clock reports wall-clock time. The engine constructor injects it; tests
// inject a fixed clock so collection times and run bookkeeping stay
// deterministic.
type Clock interface {
	Now() time.Time
}

// FailureInjector aborts a durable operation at a named step, simulating
// a process crash between steps. The engine calls it at its own
// persistence points and passes it through to the manuscript protocol;
// the manuscript package defines a structurally identical interface, so
// one injector serves both. Production passes nil.
type FailureInjector interface {
	// Fail returns an error to abort at step, or nil to continue.
	Fail(step string) error
}

// Source executes the model side of one job on the article's writing
// thread. Batch B implements it over the kernel agent (durable thread
// runs, stage registries, the provider projection wrapper); tests
// implement scripted fakes. The engine owns job state, credentials and
// gates; the source only moves the conversation.
type Source interface {
	// RunJob streams one conversation run: a fresh run carrying
	// req.Input, or a resume of the already-open run when req.Resume is
	// set (the frozen input is not re-sent). The stream ends when the
	// run closes.
	RunJob(ctx context.Context, req JobRequest) iter.Seq2[SourceEvent, error]
}

// JobRequest is the engine's ask to the model side for one job.
type JobRequest struct {
	Slug     string
	ThreadID string
	// Input is the frozen job input; it embeds the job's random jobID.
	Input string
	// Role is the frozen model selection for this job.
	Role manuscript.ModelRole
	// Resume resumes the open run instead of opening a new one.
	Resume bool
}

// SourceEvent is the sealed vocabulary a Source streams: the observed
// conversation activity the engine translates into its own events. The
// engine may add variants in later batches without breaking consumers
// that default unknown variants.
type SourceEvent interface {
	sourceEventType() string
}

// SourceTextEvent carries an incremental fragment of the model's reply.
type SourceTextEvent struct {
	Text string
}

func (SourceTextEvent) sourceEventType() string { return "text" }

// SourceToolEvent announces a tool call observed in the conversation.
type SourceToolEvent struct {
	Tool string
	Args json.RawMessage
}

func (SourceToolEvent) sourceEventType() string { return "tool" }

// SourceRunClosedEvent announces the conversation run closed; Truncated
// reports an iteration-limit close.
type SourceRunClosedEvent struct {
	Truncated bool
}

func (SourceRunClosedEvent) sourceEventType() string { return "closed" }

// UsageEvent reports actual model usage without anchoring kernel history estimates.
type UsageEvent struct{ Usage llm.Usage }

func (UsageEvent) eventType() string       { return "usage" }
func (UsageEvent) sourceEventType() string { return "usage" }

// EvidenceGapEvent identifies an approved gap carried into a drafting job.
type EvidenceGapEvent struct {
	SectionID string
	Gap       string
}

func (EvidenceGapEvent) eventType() string { return "evidence_gap" }

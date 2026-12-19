package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"slices"
	"strings"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/modelmeta"
	"github.com/dailz1/go-agent/store"
	"github.com/dailz1/go-agent/tool"
	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

type kernelSource struct {
	providers []llm.Provider
	prompt    string
	window    int
	maxIter   int
	logger    *slog.Logger
}

var _ Source = (*kernelSource)(nil)

type runtimeKey struct{}

type jobRuntime struct {
	log       store.Store
	registry  *tool.Registry
	readOnly  map[string]bool
	submitted func() (bool, error)
}

func (s *kernelSource) makeAgent(req JobRequest, rt jobRuntime, usage func(llm.Usage)) (*agent.Agent, error) {
	providers := make([]llm.Provider, 0, len(s.providers))
	for _, p := range s.providers {
		providers = append(providers, projectedProvider{Provider: p, input: req.Input, window: s.window, usage: usage})
	}
	role := req.Role
	for _, p := range providers {
		if p.Name() == role.Provider {
			return agent.New(
				p,
				rt.registry,
				agent.WithStore(rt.log),
				s.loggerOption(),
				agent.WithProviders(providers...),
				agent.WithSystemPrompt(s.prompt),
				agent.WithLLMOptions(llm.WithModel(role.Model)),
				agent.WithContextWindowTokens(s.window),
				agent.WithMaxIter(s.maxIter),
				agent.WithOverflowRecovery(false),
				agent.WithCompactor(jobCompactor(req.Input)),
				agent.WithApprovalFn(func(info tool.ToolInfo, _ json.RawMessage) bool {
					return rt.readOnly[info.Name]
				}),
				agent.WithFinishRound(func(context.Context, agent.FinishRoundContext) (agent.FinishRoundDecision, error) {
					if rt.submitted == nil {
						return agent.FinishRoundDecision{}, nil
					}
					ok, err := rt.submitted()
					if ok {
						return agent.FinishRoundDecision{Action: agent.FinishRoundEnd}, err
					}
					return agent.FinishRoundDecision{}, err
				}),
			), nil
		}
	}
	return nil, fmt.Errorf("writer provider %q: %w", role.Provider, agent.ErrUnknownProvider)
}

func (s *kernelSource) knowsProvider(name string) bool {
	return slices.ContainsFunc(s.providers, func(p llm.Provider) bool { return p.Name() == name })
}

func (s *kernelSource) RunJob(ctx context.Context, req JobRequest) iter.Seq2[SourceEvent, error] {
	return func(yield func(SourceEvent, error) bool) {
		rt, ok := ctx.Value(runtimeKey{}).(jobRuntime)
		if !ok {
			yield(nil, errors.New("writer: no job runtime"))
			return
		}
		if req.Resume {
			control := s.controlAgent(req.Role, rt.log)
			token, err := control.SettlementTarget(ctx, req.ThreadID)
			if err != nil {
				yield(nil, err)
				return
			}
			req.Input, err = runInput(ctx, rt.log, req.ThreadID, token.RunID)
			if err != nil {
				yield(nil, err)
				return
			}
		}
		if req.Input == "" {
			yield(nil, errors.New("writer: empty frozen job input"))
			return
		}
		pending := []llm.Usage{}
		flush := func() bool {
			for _, usage := range pending {
				if !yield(UsageEvent{Usage: usage}, nil) {
					return false
				}
			}
			pending = pending[:0]
			return true
		}
		a, err := s.makeAgent(req, rt, func(usage llm.Usage) { pending = append(pending, usage) })
		if err != nil {
			yield(nil, err)
			return
		}
		if req.Resume {
			res, err := a.ResumeThread(ctx, req.ThreadID)
			if !flush() {
				return
			}
			if err != nil {
				yield(nil, err)
				return
			}
			if res.Cancelled {
				yield(nil, agent.ErrNothingToResume)
				return
			}
			if text := textOf(res.Message); text != "" && !yield(SourceTextEvent{Text: text}, nil) {
				return
			}
			yield(SourceRunClosedEvent{Truncated: res.Truncated}, nil)
			return
		}
		seq, err := a.RunStream(ctx, req.Input, agent.WithThread(req.ThreadID))
		if err != nil {
			yield(nil, err)
			return
		}
		for event, err := range seq {
			if !flush() {
				return
			}
			if err != nil {
				yield(nil, err)
				return
			}
			switch ev := event.(type) {
			case agent.TextDeltaEvent:
				if !yield(SourceTextEvent{Text: ev.Text}, nil) {
					return
				}
			case agent.ToolCallEvent:
				if !yield(SourceToolEvent{Tool: ev.Name, Args: ev.Args}, nil) {
					return
				}
			case agent.DoneEvent:
				yield(SourceRunClosedEvent{Truncated: ev.Truncated}, nil)
				return
			case agent.ToolResultEvent, agent.ThinkingDeltaEvent, agent.RetryEvent, agent.CompactionEvent:
				// The frozen writer vocabulary does not expose these kernel details.
			}
		}
	}
}

func textOf(msg llm.Message) string {
	var out strings.Builder
	for _, block := range msg.Content {
		if text, ok := block.(*llm.TextBlock); ok {
			out.WriteString(text.Text)
		}
	}
	return out.String()
}

func (s *kernelSource) controlAgent(role manuscript.ModelRole, log store.Store) *agent.Agent {
	p := s.providers[0]
	for _, candidate := range s.providers {
		if candidate.Name() == role.Provider {
			p = candidate
			break
		}
	}
	return agent.New(
		p,
		tool.NewRegistry(),
		agent.WithStore(log),
		s.loggerOption(),
		agent.WithProviders(s.providers...),
		agent.WithContextWindowTokens(s.window),
		agent.WithLLMOptions(llm.WithModel(role.Model)),
	)
}

func (s *kernelSource) loggerOption() agent.Option {
	if s.logger != nil {
		return agent.WithLogger(s.logger)
	}
	return func(*agent.Agent) {}
}

// An injected Source needs no model for the kernel's control-plane methods.
type controlProvider struct{}

func (controlProvider) Name() string { return "writer-control-only" }

func (controlProvider) Chat(
	context.Context,
	[]llm.Message,
	[]tool.ToolInfo,
	...llm.Option,
) (*llm.Message, *llm.Usage, error) {
	return nil, nil, errors.New("writer: control-only provider cannot run a model")
}

func (controlProvider) ChatStream(
	context.Context,
	[]llm.Message,
	[]tool.ToolInfo,
	...llm.Option,
) (iter.Seq2[llm.Chunk, error], error) {
	return nil, errors.New("writer: control-only provider cannot run a model")
}

func newKernel(cfg Config) (*kernelSource, error) {
	providers := slices.Clone(cfg.Providers)
	if len(providers) == 0 && cfg.Source != nil {
		providers = []llm.Provider{controlProvider{}}
	}
	seen := make(map[string]bool, len(providers))
	for _, p := range providers {
		if p == nil || strings.TrimSpace(p.Name()) == "" || seen[p.Name()] {
			return nil, errors.New("writer: provider names must be nonempty and unique")
		}
		seen[p.Name()] = true
	}
	if len(providers) == 0 {
		return nil, errors.New("writer: no model providers configured")
	}
	if cfg.ContextWindow <= 0 {
		cfg.ContextWindow = defaultWindow
	}
	catalog := cfg.Catalog
	if catalog == nil {
		var err error
		catalog, err = modelmeta.Bundled()
		if err != nil {
			return nil, err
		}
	}
	if cfg.Clock != nil {
		for i, p := range providers {
			windows, err := catalog.Windows(p.Name(), cfg.Clock.Now(), 0)
			if err != nil && !errors.Is(err, modelmeta.ErrStale) && !errors.Is(err, modelmeta.ErrUnknownProvider) {
				return nil, err
			}
			guarded, err := catalog.Guard(catalogProvider{Provider: p, windows: windows}, 0)
			if err != nil {
				return nil, err
			}
			providers[i] = guarded
		}
	}
	return &kernelSource{
		providers: providers, prompt: cfg.SystemPrompt, window: cfg.ContextWindow, maxIter: cfg.MaxIter, logger: cfg.Logger,
	}, nil
}

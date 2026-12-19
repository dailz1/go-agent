package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/dailz1/go-agent/agent"
	"github.com/dailz1/go-agent/llm"
	"github.com/dailz1/go-agent/tool"
)

const (
	defaultWindow = 8192
	outputReserve = 1024
	steeringCount = 8
	steeringBytes = 2048
)

type projectedProvider struct {
	llm.Provider
	input  string
	window int
	usage  func(llm.Usage)
}

type catalogProvider struct {
	llm.Provider
	windows map[string]int
}

func (p catalogProvider) ContextWindow(model string) (int, bool) {
	n, ok := p.windows[model]
	return n, ok
}

func (p catalogProvider) DefaultModelName() string {
	return (projectedProvider{Provider: p.Provider}).DefaultModelName()
}

func (p projectedProvider) ContextWindow(model string) (int, bool) {
	if windows, ok := p.Provider.(llm.ContextWindowProvider); ok {
		if n, known := windows.ContextWindow(model); known && n > 0 {
			return n, true
		}
	}
	if p.window <= 0 {
		return defaultWindow, true
	}
	return p.window, true
}

func (p projectedProvider) DefaultModelName() string {
	if reporter, ok := p.Provider.(llm.DefaultModelReporter); ok {
		return reporter.DefaultModelName()
	}
	return ""
}

func (p projectedProvider) Chat(
	ctx context.Context, history []llm.Message, tools []tool.ToolInfo, opts ...llm.Option,
) (*llm.Message, *llm.Usage, error) {
	view, err := p.request(history, tools, opts)
	if err != nil {
		return nil, nil, err
	}
	msg, usage, err := p.Provider.Chat(ctx, view, tools, opts...)
	if usage != nil && p.usage != nil {
		p.usage(*usage)
	}
	return msg, nil, err
}

func (p projectedProvider) ChatStream(
	ctx context.Context, history []llm.Message, tools []tool.ToolInfo, opts ...llm.Option,
) (iter.Seq2[llm.Chunk, error], error) {
	view, err := p.request(history, tools, opts)
	if err != nil {
		return nil, err
	}
	seq, err := p.Provider.ChatStream(ctx, view, tools, opts...)
	if err != nil {
		return nil, err
	}
	return func(yield func(llm.Chunk, error) bool) {
		for chunk, err := range seq {
			if done, ok := chunk.(*llm.DoneChunk); ok && done != nil {
				copy := *done
				if done.Usage != nil && p.usage != nil {
					p.usage(*done.Usage)
				}
				copy.Usage = nil
				chunk = &copy
			}
			if !yield(chunk, err) {
				return
			}
		}
	}, nil
}

func (p projectedProvider) request(
	history []llm.Message, tools []tool.ToolInfo, opts []llm.Option,
) ([]llm.Message, error) {
	view := history
	if p.input != "" {
		var err error
		view, _, err = projectHistory(history, p.input)
		if err != nil {
			return nil, err
		}
	}
	cfg := llm.ApplyOptions(opts)
	model := cfg.Model
	if model == "" {
		model = p.DefaultModelName()
	}
	window, _ := p.ContextWindow(model)
	reserve := max(outputReserve, cfg.MaxTokens)
	if cfg.MaxCompletionTokens != nil && *cfg.MaxCompletionTokens > int64(reserve) {
		if *cfg.MaxCompletionTokens >= int64(window) {
			reserve = window
		} else {
			reserve = int(*cfg.MaxCompletionTokens)
		}
	}
	schema, err := json.Marshal(tools)
	if err != nil {
		return nil, fmt.Errorf("measure writer tool schemas: %w", err)
	}
	// Budget one token per serialized rune, including all message and schema framing.
	needed := historySize(view) + utf8.RuneCount(schema)
	if needed > window-reserve {
		return nil, fmt.Errorf("writer model %q needs %d input tokens plus %d reserved (window %d); "+
			"reduce approved evidence or configure a larger model window", model, needed, reserve, window)
	}
	return view, nil
}

func historySize(history []llm.Message) int {
	raw, err := json.Marshal(history)
	if err != nil {
		return int(^uint(0) >> 2) // Unknown size must not bypass preflight.
	}
	return utf8.RuneCount(raw)
}

func singleUserText(m llm.Message) string {
	if m.Role == llm.RoleUser && len(m.Content) == 1 {
		if block, ok := m.Content[0].(*llm.TextBlock); ok && block != nil {
			return block.Text
		}
	}
	return ""
}

func isSteering(m llm.Message) bool {
	raw, ok := strings.CutPrefix(singleUserText(m), steerPrefix)
	var text string
	return ok && strings.HasPrefix(raw, `"`) && json.Unmarshal([]byte(raw), &text) == nil
}

func projectHistory(history []llm.Message, input string) ([]llm.Message, int, error) {
	if input == "" {
		return nil, 0, errors.New("writer: empty frozen job input")
	}
	var prefix int
	for prefix < len(history) && history[prefix].Role == llm.RoleSystem {
		prefix++
	}
	job := -1
	for i := len(history) - 1; i >= prefix; i-- {
		if singleUserText(history[i]) == input {
			job = i
			break
		}
	}
	if job < 0 {
		return nil, 0, errors.New("writer: exact frozen job user message missing from request history")
	}
	steering := make([]llm.Message, 0, steeringCount)
	var size int
	for i := job - 1; i >= prefix && len(steering) < steeringCount; i-- {
		if !isSteering(history[i]) {
			continue
		}
		size += len(singleUserText(history[i]))
		if size > steeringBytes {
			break
		}
		steering = append(steering, history[i])
	}
	slices.Reverse(steering)
	view := slices.Concat(history[:prefix], steering, history[job:])
	return view, prefix + len(steering), nil
}

func jobCompactor(input string) agent.Compactor {
	return agent.CompactFunc(func(
		ctx context.Context, history []llm.Message, budget agent.CompactionBudget, _ llm.Provider, _ []llm.Option,
	) (agent.CompactionResult, error) {
		if err := ctx.Err(); err != nil {
			return agent.CompactionResult{}, err
		}
		view, job, err := projectHistory(history, input)
		if err != nil {
			return agent.CompactionResult{}, err
		}
		// The kernel hands the compactor valid groups. Adjacent tool replies
		// must drop with the assistant call; retain the most recent group.
		groups := 0
		for i := job + 1; i < len(view); i++ {
			if view[i].Role == llm.RoleAssistant {
				groups++
			}
		}
		for i := job + 1; i < len(view) && groups > 1 && historySize(view) > budget.MaxRunes; {
			if view[i].Role != llm.RoleAssistant {
				i++
				continue
			}
			end := i + 1
			for end < len(view) && view[end].Role == llm.RoleTool {
				end++
			}
			view = slices.Delete(view, i, end)
			groups--
		}
		for i := 0; i < len(view) && historySize(view) > budget.MaxRunes; {
			if isSteering(view[i]) {
				view = slices.Delete(view, i, i+1)
				continue
			}
			i++
		}
		return agent.CompactionResult{
			History: view, Changed: len(view) != len(history), Strategies: []string{"writer-job-boundary"},
		}, nil
	})
}

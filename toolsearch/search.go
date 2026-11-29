package toolsearch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dailz1/go-agent/tool"
)

var _ tool.Tool = (*searchTool)(nil)

// searchTool is the always-advertised entry tool. Execute ranks the source
// catalog with BM25 and publishes the top matches into exposed; it never
// executes a business tool itself.
type searchTool struct {
	s *Search
}

func searchInfo(name string, maxLimit int) tool.ToolInfo {
	no := false
	parameters := tool.NewParameterSchema()
	parameters.Properties["query"] = tool.Param("string",
		"Task keywords; use English words or CJK phrases.")
	parameters.Properties["limit"] = tool.Property{
		Type:        "integer",
		Description: "Maximum matches to load; omit for the configured default.",
		Keywords: []tool.SchemaKeyword{
			{Name: "minimum", Value: json.RawMessage("1")},
			{Name: "maximum", Value: json.RawMessage(strconv.Itoa(maxLimit))},
		},
	}
	parameters.Properties["mode"] = tool.ParamEnum("Retrieval mode; omit to use bm25.", "bm25")
	parameters.Required = []string{"query"}
	parameters.AdditionalProperties = &no
	return tool.ToolInfo{
		Name: name,
		Description: "Search deferred tools by task keywords. " +
			"Matching tools become available with full schemas next round. " +
			"Use those schemas before calling a loaded tool. " +
			"Result text may be truncated; loaded tools still appear in " +
			"the next round's advertised schemas. Use those schemas, " +
			"or search again with a smaller limit for a shorter summary. " +
			"If a tool from earlier history reports not found, stale, or an " +
			"unexpected approval error, search again here. This search does not " +
			"execute business tools.",
		Parameters:       parameters,
		RequiresApproval: false,
	}
}

type match struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	NewlyLoaded bool   `json:"newly_loaded"`
}

type searchOutput struct {
	Matches []match `json:"matches"`
	Message string  `json:"message"`
}

func (t *searchTool) Info() tool.ToolInfo {
	return searchInfo(t.s.cfg.toolName, t.s.cfg.limit)
}

// marshalInfo encodes a frozen ToolInfo into its normalized comparison
// form. It runs only for candidates selected for publication, so a search's
// serialization cost stays proportional to the load limit.
func marshalInfo(info tool.ToolInfo) ([]byte, error) {
	b, err := json.Marshal(info)
	if err != nil {
		return nil, err
	}
	return normalizeJSON(b), nil
}

// logRecord carries the completion-log payload out of publish so Execute
// logs after the lock is released, preserving today's unlock-then-log order.
type logRecord struct {
	names     []string
	refreshed []string
	removed   []string
	total     int
}

// publication is planPublication's output: what publish would apply to
// exposed and owned if executed. It only references fresh allocations, so
// an abandoned plan (soft error, failed Apply) leaves no trace.
type publication struct {
	added          []tool.Tool
	removed        []string
	pending        map[string]*forwardTool
	newNames       []string
	refreshedNames []string
	newSet         map[string]struct{}
}

func (t *searchTool) Execute(ctx context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	s := t.s
	query, limit, perr := parseSearchArgs(args, s.cfg.limit)
	if perr != nil {
		return tool.NewErrorResult("%s", perr.Error()), nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if muWaitHook != nil {
		muWaitHook()
	}
	result, rec, err := t.publish(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	if rec != nil {
		s.cfg.logger.Info("toolsearch loaded",
			slog.Any("tool_names", rec.names),
			slog.Any("refreshed_names", rec.refreshed),
			slog.Any("removed_names", rec.removed),
			slog.Int("loaded_total", rec.total))
	}
	return result, nil
}

// publish holds s.mu for its entire body; the deferred Unlock covers every
// exit, so early returns below never unlock by hand. Soft failures return
// (result, nil, nil); cancellation returns (nil, nil, err). rec is nil
// unless the publication changed the exposed registry.
func (t *searchTool) publish(ctx context.Context, query string, limit int) (*tool.ToolResult, *logRecord, error) {
	s := t.s
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("toolsearch publish: %w", err)
	}
	infos := s.source.List()
	source := sourceByName(infos)
	nextOwned := maps.Clone(s.owned)
	var unloaded []string
	for _, name := range sortedOwnedNames(s.owned) {
		if _, exists := source[name]; exists {
			continue
		}
		if current, ok := s.exposed.Get(name); ok && current == tool.Tool(s.owned[name]) {
			unloaded = append(unloaded, name)
		}
		delete(nextOwned, name)
	}
	if runes := catalogRunes(infos, int64(s.cfg.catalogLimit)); runes > int64(s.cfg.catalogLimit) {
		return tool.NewErrorResult("toolsearch catalog uses at least %d runes, exceeding the %d limit; shrink the deferred pool or raise WithCatalogLimit", runes, s.cfg.catalogLimit), nil, nil
	}
	tokens := tokenize(query)
	if len(tokens) == 0 {
		return tool.NewErrorResult("query produced no search tokens; use letters or numbers other than English stop words, or at least two adjacent CJK characters"), nil, nil
	}
	ranked := rankTools(infos, tokens)
	if len(ranked) > limit {
		ranked = ranked[:limit]
	}

	plan, soft := planPublication(s, ranked, nextOwned)
	if soft != nil {
		return soft, nil, nil
	}
	plan.removed = append(unloaded, plan.removed...)
	result := searchResult(ranked, plan.newSet, len(infos) == 0)
	if result.IsError() {
		return result, nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("toolsearch publish: %w", err)
	}
	delta := len(plan.added) > 0 || len(plan.removed) > 0
	if delta {
		if err := applyHook(s.exposed, plan.removed, plan.added); err != nil {
			return tool.NewErrorResult("toolsearch publish failed: %v", err), nil, nil
		}
	}
	for name, wrapper := range plan.pending {
		nextOwned[name] = wrapper
	}
	s.owned = nextOwned
	var rec *logRecord
	if delta {
		sort.Strings(plan.newNames)
		sort.Strings(plan.refreshedNames)
		rec = &logRecord{
			names: plan.newNames, refreshed: plan.refreshedNames,
			removed: unloaded, total: len(s.owned),
		}
	}
	return result, rec, nil
}

// planPublication decides, per ranked candidate, fresh load, in-place
// refresh, or skip, and reports conflicts or MaxLoaded overflow as a soft
// error. It reads s.exposed, the proposed owned view and s.cfg, so the caller must hold
// s.mu; every write targets fresh allocations inside the returned plan.
func planPublication(s *Search, ranked []rankedTool, owned map[string]*forwardTool) (*publication, *tool.ToolResult) {
	plan := &publication{
		pending: make(map[string]*forwardTool),
		newSet:  make(map[string]struct{}),
	}
	for _, r := range ranked {
		current, registered := s.exposed.Get(r.name)
		wrapper, wasOwned := owned[r.name]
		if wasOwned && (!registered || current != tool.Tool(wrapper)) {
			return nil, tool.NewErrorResult("toolsearch cannot load %q: the loaded name was taken over or removed outside this instance", r.name)
		}
		if registered && !wasOwned {
			return nil, tool.NewErrorResult("toolsearch cannot load %q: the name is registered outside this instance", r.name)
		}
		if registered {
			infoJSON, merr := marshalInfo(r.info)
			if merr != nil {
				return nil, tool.NewErrorResult("toolsearch cannot load %q: %v", r.name, merr)
			}
			if !bytes.Equal(infoJSON, wrapper.infoJSON) {
				fresh := &forwardTool{source: s.source, name: r.name, searchName: s.cfg.toolName, frozenInfo: r.info, infoJSON: infoJSON}
				plan.removed = append(plan.removed, r.name)
				plan.added = append(plan.added, fresh)
				plan.refreshedNames = append(plan.refreshedNames, r.name)
				plan.pending[r.name] = fresh
			}
			continue
		}
		if len(owned)+len(plan.newNames) >= s.cfg.maxLoaded {
			return nil, tool.NewErrorResult("toolsearch would exceed MaxLoaded (%d); raise the limit or start a fresh exposed registry", s.cfg.maxLoaded)
		}
		infoJSON, merr := marshalInfo(r.info)
		if merr != nil {
			return nil, tool.NewErrorResult("toolsearch cannot load %q: %v", r.name, merr)
		}
		plan.newNames = append(plan.newNames, r.name)
		plan.newSet[r.name] = struct{}{}
		fresh := &forwardTool{source: s.source, name: r.name, searchName: s.cfg.toolName, frozenInfo: r.info, infoJSON: infoJSON}
		plan.added = append(plan.added, fresh)
		plan.pending[r.name] = fresh
	}
	return plan, nil
}

// searchResult renders the ranked candidates as the model-visible summary.
// The loaded-set authority is the exposed registry: even if the kernel later
// truncates this text, the matches survive as next round's schemas.
func searchResult(ranked []rankedTool, newSet map[string]struct{}, emptyPool bool) *tool.ToolResult {
	out := searchOutput{Matches: []match{}}
	switch {
	case emptyPool:
		out.Message = "No deferred tools are available."
	case len(ranked) == 0:
		out.Message = "No matching tools; try different task keywords."
	default:
		out.Message = "Tools are available next round; use their advertised schemas."
	}
	for _, r := range ranked {
		_, fresh := newSet[r.name]
		out.Matches = append(out.Matches, match{
			Name:        r.name,
			Description: foldDescription(r.description),
			NewlyLoaded: fresh,
		})
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return tool.NewErrorResult("toolsearch failed to encode its summary: %v", err)
	}
	return tool.NewTextResult(string(encoded))
}

// foldDescription collapses whitespace runs and truncates to
// maxDescriptionRunes with an ellipsis; scoring always used the full text.
func foldDescription(description string) string {
	folded := strings.Join(strings.Fields(description), " ")
	if utf8.RuneCountInString(folded) <= maxDescriptionRunes {
		return folded
	}
	runes := []rune(folded)
	return string(runes[:maxDescriptionRunes-1]) + "…"
}

package toolsearch

import (
	"bytes"
	"context"
	"fmt"
	"sort"

	"github.com/dailz1/go-agent/tool"
)

// RefreshSummary reports one successful reconciliation. Categories are disjoint
// and sorted by name; empty categories stay nil.
type RefreshSummary struct {
	Removed   []string `json:"removed,omitempty"`
	Updated   []string `json:"updated,omitempty"`
	Conflicts []string `json:"conflicts,omitempty"`
}

type refreshPlan struct {
	summary   *RefreshSummary
	removed   []string
	added     []tool.Tool
	nextOwned map[string]*forwardTool
}

// Refresh removes vanished loaded tools and updates changed advertisements.
// Untracked source tools are never loaded. A failed call leaves both registries'
// advertisements and this instance's ownership unchanged. Hosts must serialize
// external writes to the same exposed names with search and Refresh.
func (s *Search) Refresh(ctx context.Context) (*RefreshSummary, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("toolsearch refresh: %w", err)
	}
	if muWaitHook != nil {
		muWaitHook()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("toolsearch refresh: %w", err)
	}
	plan, err := planRefresh(s.source.List(), s.owned, s.exposed.Get)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("toolsearch refresh: %w", err)
	}
	if len(plan.removed) > 0 || len(plan.added) > 0 {
		if err := applyHook(s.exposed, plan.removed, plan.added); err != nil {
			return nil, fmt.Errorf("apply toolsearch refresh: %w", err)
		}
	}
	s.owned = plan.nextOwned
	return plan.summary, nil
}

// planRefresh only reads its inputs; even conflicts remain tracked until the
// caller successfully commits the complete plan.
func planRefresh(infos []tool.ToolInfo, owned map[string]*forwardTool,
	get func(string) (tool.Tool, bool)) (*refreshPlan, error) {
	source := sourceByName(infos)
	plan := &refreshPlan{
		summary:   &RefreshSummary{},
		nextOwned: make(map[string]*forwardTool, len(owned)),
	}
	for _, name := range sortedOwnedNames(owned) {
		old := owned[name]
		current, registered := get(name)
		if !registered || current != tool.Tool(old) {
			plan.summary.Conflicts = append(plan.summary.Conflicts, name)
			continue
		}
		info, exists := source[name]
		if !exists {
			plan.removed = append(plan.removed, name)
			plan.summary.Removed = append(plan.summary.Removed, name)
			continue
		}
		infoJSON, err := marshalInfo(info)
		if err != nil {
			return nil, fmt.Errorf("marshal toolsearch tool %q: %w", name, err)
		}
		if bytes.Equal(infoJSON, old.infoJSON) {
			plan.nextOwned[name] = old
			continue
		}
		fresh := &forwardTool{
			source: old.source, name: name, searchName: old.searchName,
			frozenInfo: info, infoJSON: infoJSON,
		}
		plan.removed = append(plan.removed, name)
		plan.added = append(plan.added, fresh)
		plan.summary.Updated = append(plan.summary.Updated, name)
		plan.nextOwned[name] = fresh
	}
	return plan, nil
}

func sourceByName(infos []tool.ToolInfo) map[string]tool.ToolInfo {
	out := make(map[string]tool.ToolInfo, len(infos))
	for _, info := range infos {
		out[info.Name] = info
	}
	return out
}

func sortedOwnedNames(owned map[string]*forwardTool) []string {
	names := make([]string, 0, len(owned))
	for name := range owned {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

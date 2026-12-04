package toolsearch

import (
	"github.com/dailz1/go-agent/internal/bm25"
	"github.com/dailz1/go-agent/tool"
)

type rankedTool struct {
	info        tool.ToolInfo
	name        string
	description string
}

func rankTools(infos []tool.ToolInfo, tokens []string) []rankedTool {
	ordinals := bm25.RankOnce(infos, tokens)
	if ordinals == nil {
		return nil
	}
	ranked := make([]rankedTool, len(ordinals))
	for i, ordinal := range ordinals {
		info := infos[ordinal]
		ranked[i] = rankedTool{info: info, name: info.Name, description: info.Description}
	}
	return ranked
}

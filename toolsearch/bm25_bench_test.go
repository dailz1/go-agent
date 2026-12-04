package toolsearch

import (
	"fmt"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/tool"
)

func benchmarkCatalog(n int) []tool.ToolInfo {
	infos := make([]tool.ToolInfo, 0, n)
	for i := range n {
		parameters := tool.NewParameterSchema()
		for j := range 8 {
			parameters.Properties[fmt.Sprintf("param_%04d", j)] = tool.Param("string", strings.Repeat("value ", 10))
		}
		infos = append(infos, tool.ToolInfo{
			Name:        fmt.Sprintf("namespace__tool_%08d", i),
			Description: strings.Repeat("word ", 40),
			Parameters:  parameters,
		})
	}
	return infos
}

func BenchmarkRankToolsCatalog(b *testing.B) {
	infos := benchmarkCatalog(200)
	b.Run("full", func(b *testing.B) {
		query := tokenize("word value")
		b.ReportAllocs()
		for b.Loop() {
			catalogRunes(infos, 1<<62)
			rankTools(infos, query)
		}
	})
}

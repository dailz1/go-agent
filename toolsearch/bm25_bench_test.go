package toolsearch

import (
	"fmt"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/tool"
)

// benchmarkCatalog matches the 200-tool estimate in docs/TOOLSEARCH-DESIGN.md:
// 24-rune names, 200-rune descriptions, 8 properties of 10+60 runes = 802 runes per tool.
func benchmarkCatalog(n int) []tool.ToolInfo {
	infos := make([]tool.ToolInfo, 0, n)
	for i := 0; i < n; i++ {
		parameters := tool.NewParameterSchema()
		for j := 0; j < 8; j++ {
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

// BenchmarkRankToolsCatalog: full = budget count + ranking with a query every
// tool matches (word, value); full_regex_oracle is the same path with the
// regex oracle as tokenizer; tokenize/* isolates the two tokenizers.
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
	b.Run("full_regex_oracle", func(b *testing.B) {
		query := tokenizeRegexOracle("word value")
		b.ReportAllocs()
		for b.Loop() {
			catalogRunes(infos, 1<<62)
			rankToolsWithTokenizer(infos, query, tokenizeRegexOracle)
		}
	})
	corpora := make([]string, len(infos))
	for i, info := range infos {
		corpora[i] = toolCorpus(info)
	}
	b.Run("tokenize/single_pass", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for _, corpus := range corpora {
				tokenize(corpus)
			}
		}
	})
	b.Run("tokenize/regex_oracle", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for _, corpus := range corpora {
				tokenizeRegexOracle(corpus)
			}
		}
	})
}

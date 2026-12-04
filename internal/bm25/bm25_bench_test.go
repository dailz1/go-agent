package bm25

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

func BenchmarkIndex(b *testing.B) {
	infos := benchmarkCatalog(200)
	docs := make([]Document, len(infos))
	for i, info := range infos {
		docs[i] = Document{Name: info.Name, Text: Corpus(info)}
	}
	b.Run("build", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			New(docs, nil)
		}
	})
	b.Run("rank", func(b *testing.B) {
		idx, _ := New(docs, nil)
		query := Tokenize("word value")
		b.ReportAllocs()
		for b.Loop() {
			idx.Rank(query, nil)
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

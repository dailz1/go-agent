package toolsearch

import (
	"math"
	"sort"
	"strings"
	"unicode"

	"github.com/dailz1/go-agent/tool"
)

const (
	bm25K1 = 1.2
	bm25B  = 0.75
)

// isCJK reports whether r belongs to the CJK scripts the tokenizer handles
// (Han, Hiragana, Katakana, Hangul).
func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r)
}

// tokenize splits text into BM25 tokens in one pass over the runes. ASCII
// camelCase boundaries end the current word before any lowercasing; Unicode
// letters and digits form words lowercased rune by rune, a combining mark
// only extends a started non-CJK word, everything else separates. Each word
// passes through foldToken. Contiguous CJK characters become adjacent-
// character bigrams, split at the boundary to non-CJK text; a lone CJK
// character yields no token. Queries and documents share this function.
func tokenize(text string) []string {
	tokens := []string{}
	cjk := []rune{}
	var word strings.Builder
	var prev rune
	flushWord := func() {
		w := word.String()
		word.Reset()
		if folded, ok := foldToken(w); ok {
			tokens = append(tokens, folded)
		}
	}
	flushCJK := func() {
		for i := 0; i+1 < len(cjk); i++ {
			tokens = append(tokens, string(cjk[i:i+2]))
		}
		cjk = cjk[:0]
	}
	for i, r := range text {
		if isCamelBoundary(text, i, r, prev) {
			flushWord()
		}
		prev = r
		if isCJK(r) {
			flushWord()
			cjk = append(cjk, r)
			continue
		}
		flushCJK()
		wordRune := unicode.IsLetter(r) || unicode.IsNumber(r)
		combiningMark := unicode.IsMark(r) && word.Len() > 0
		if !wordRune && !combiningMark {
			flushWord()
			continue
		}
		word.WriteRune(unicode.ToLower(r))
	}
	flushCJK()
	flushWord()
	return tokens
}

// isCamelBoundary reports whether the ASCII uppercase letter r at byte index
// i starts a new word: the previous rune is an ASCII lowercase letter or
// digit, or an ASCII uppercase letter whose successor is an ASCII lowercase
// letter. Only ASCII letters take part, so other scripts get no camelCase
// split, and acronyms with a plural s (IDs, PDFs) split exactly like pi's
// regexes.
func isCamelBoundary(text string, i int, r, prev rune) bool {
	if r < 'A' || r > 'Z' {
		return false
	}
	prevLower := prev >= 'a' && prev <= 'z'
	prevDigit := prev >= '0' && prev <= '9'
	prevUpper := prev >= 'A' && prev <= 'Z'
	nextLower := i+1 < len(text) && text[i+1] >= 'a' && text[i+1] <= 'z'
	return prevLower || prevDigit || (prevUpper && nextLower)
}

// foldToken drops an English stopword (ok=false) and otherwise returns w
// with the plural rules applied when w is lowercase ASCII letters or digits
// only. The rules mirror pi's naive stem in this order: ies becomes y past
// length 4, ches/shes/sses/xes/zes lose es past length 4, then a trailing s
// that is not ss is dropped past length 3.
func foldToken(w string) (string, bool) {
	switch w {
	case "", "a", "an", "and", "are", "as", "at", "be", "by", "for", "from",
		"in", "is", "it", "of", "on", "or", "that", "the", "this", "to", "with":
		return "", false
	}
	if !isASCIIWord(w) {
		return w, true
	}
	pluralS := strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss")
	switch {
	case len(w) > 4 && strings.HasSuffix(w, "ies"):
		return w[:len(w)-3] + "y", true
	case len(w) > 4 && hasPluralESSuffix(w):
		return w[:len(w)-2], true
	case len(w) > 3 && pluralS:
		return w[:len(w)-1], true
	}
	return w, true
}

func hasPluralESSuffix(w string) bool {
	for _, suffix := range []string{"ches", "shes", "sses", "xes", "zes"} {
		if strings.HasSuffix(w, suffix) {
			return true
		}
	}
	return false
}

func isASCIIWord(w string) bool {
	for i := 0; i < len(w); i++ {
		c := w[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// rankedTool is one positive-score candidate: the frozen identity for
// publication plus the display description for the search result.
type rankedTool struct {
	info        tool.ToolInfo
	name        string
	description string
	score       float64
}

// toolCorpus is the retrieval text of one tool: its name and description,
// the root parameter description when non-empty, and every top-level
// property name and description in ascending name order, one field per
// line. Nested properties, items, variants and constraints stay out; the
// catalog budget counts exactly these fields (see catalogRunes).
func toolCorpus(info tool.ToolInfo) string {
	var b strings.Builder
	add := func(text string) {
		b.WriteString(text)
		b.WriteByte('\n')
	}
	add(info.Name)
	add(info.Description)
	if info.Parameters.Description != "" {
		add(info.Parameters.Description)
	}
	keys := make([]string, 0, len(info.Parameters.Properties))
	for name := range info.Parameters.Properties {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	for _, name := range keys {
		add(name)
		add(info.Parameters.Properties[name].Description)
	}
	return b.String()
}

// rankTools scores the source catalog against the query tokens with BM25
// and returns the positive matches ordered by score descending, ties broken
// by ascending tool name. Token accumulation runs over a fixed query order,
// so scores are deterministic across calls.
func rankTools(infos []tool.ToolInfo, query []string) []rankedTool {
	if len(infos) == 0 || len(query) == 0 {
		return nil
	}
	// Duplicate query tokens would double-count in the score sum; keep
	// one copy per token, in first-seen order.
	unique := make([]string, 0, len(query))
	seenQuery := make(map[string]struct{}, len(query))
	for _, q := range query {
		if _, dup := seenQuery[q]; dup {
			continue
		}
		seenQuery[q] = struct{}{}
		unique = append(unique, q)
	}

	docs := make([][]string, len(infos))
	counts := make([]map[string]int, len(infos))
	total := 0
	df := make(map[string]int, len(unique))
	for i, info := range infos {
		docs[i] = tokenize(toolCorpus(info))
		total += len(docs[i])
		m := make(map[string]int, len(docs[i]))
		for _, tok := range docs[i] {
			m[tok]++
		}
		counts[i] = m
		for _, q := range unique {
			if m[q] > 0 {
				df[q]++
			}
		}
	}
	avgdl := float64(total) / float64(len(infos))
	if avgdl == 0 {
		return nil
	}

	out := make([]rankedTool, 0, len(infos))
	for i, info := range infos {
		dl := float64(len(docs[i]))
		var score float64
		for _, q := range unique {
			tf := float64(counts[i][q])
			if tf == 0 {
				continue
			}
			// Standard BM25 term: Lucene-variant IDF times TF saturation
			// with document-length normalization (dl/avgdl).
			idf := math.Log(1 + (float64(len(infos))-float64(df[q])+0.5)/(float64(df[q])+0.5))
			score += idf * tf * (bm25K1 + 1) / (tf + bm25K1*(1-bm25B+bm25B*dl/avgdl))
		}
		// Every IDF is positive under this variant, so the score is zero
		// exactly when no query token matched; dropping non-positive
		// scores leaves positive matches only.
		if score <= 0 {
			continue
		}
		out = append(out, rankedTool{
			info:        info,
			name:        info.Name,
			description: info.Description,
			score:       score,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score > out[j].score
		}
		return out[i].name < out[j].name
	})
	return out
}

// Package bm25 provides the shared tool corpus, tokenizer and ranking.
package bm25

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

// Tokenize splits text into BM25 tokens in one pass over the runes. ASCII
// camelCase boundaries end the current word before any lowercasing; Unicode
// letters and digits form words lowercased rune by rune, a combining mark
// only extends a started non-CJK word, everything else separates. Each word
// passes through foldToken. Contiguous CJK characters become adjacent-
// character bigrams, split at the boundary to non-CJK text; a lone CJK
// character yields no token. Queries and documents share this function.
func Tokenize(text string) []string {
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

// Corpus is the retrieval text of one tool: its name and description,
// the root parameter description when non-empty, and every top-level
// property name and description in ascending name order, one field per
// line. Nested properties, items, variants and constraints stay out; the
// catalog budget counts exactly these fields (see catalogRunes).
func Corpus(info tool.ToolInfo) string {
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

// EmptyQueryMessage is shared by the two discovery entry points.
const EmptyQueryMessage = "query produced no search tokens; use letters or numbers other than English stop words, or at least two adjacent CJK characters"

// Document supplies a name (for ties) and retrieval text.
type Document struct {
	Name string
	Text string
}

type indexedDocument struct {
	name   string
	length int
	counts map[string]int
}

type scoredMatch struct {
	ordinal int
	score   float64
}

// Index is an immutable corpus index. It does not retain document text.
type Index struct {
	docs  []indexedDocument
	df    map[string]int
	avgdl float64
}

// New indexes documents in input order and discards partial work on stop.
func New(docs []Document, stop func() bool) (*Index, bool) {
	idx := &Index{docs: make([]indexedDocument, len(docs)), df: make(map[string]int)}
	total := 0
	for i, doc := range docs {
		if stopped(stop) {
			return nil, true
		}
		indexed := indexDocument(doc.Name, Tokenize(doc.Text))
		idx.docs[i] = indexed
		total += indexed.length
		for tok := range indexed.counts {
			idx.df[tok]++
		}
	}
	if stopped(stop) {
		return nil, true
	}
	if len(docs) != 0 {
		idx.avgdl = float64(total) / float64(len(docs))
	}
	return idx, false
}

// Rank returns the input ordinals of positive matches in score-descending,
// name-ascending order. A stop discards the entire ranking.
func (idx *Index) Rank(tokens []string, stop func() bool) ([]int, bool) {
	matches, interrupted := idx.rank(uniqueTokens(tokens), stop)
	return ordinals(matches), interrupted
}

// RankOnce ranks a live tool catalog without computing document frequencies
// for words outside the query.
func RankOnce(infos []tool.ToolInfo, tokens []string) []int {
	return ordinals(rankOnce(infos, tokens, Tokenize))
}

func ordinals(matches []scoredMatch) []int {
	if matches == nil {
		return nil
	}
	out := make([]int, len(matches))
	for i, match := range matches {
		out[i] = match.ordinal
	}
	return out
}

func stopped(stop func() bool) bool { return stop != nil && stop() }

func indexDocument(name string, tokens []string) indexedDocument {
	counts := make(map[string]int, len(tokens))
	for _, tok := range tokens {
		counts[tok]++
	}
	return indexedDocument{name: name, length: len(tokens), counts: counts}
}

func uniqueTokens(query []string) []string {
	unique := make([]string, 0, len(query))
	seenQuery := make(map[string]struct{}, len(query))
	for _, q := range query {
		if _, dup := seenQuery[q]; dup {
			continue
		}
		seenQuery[q] = struct{}{}
		unique = append(unique, q)
	}
	return unique
}

func rankOnce(infos []tool.ToolInfo, query []string, tokenize func(string) []string) []scoredMatch {
	if len(infos) == 0 || len(query) == 0 {
		return nil
	}
	unique := uniqueTokens(query)
	idx := Index{docs: make([]indexedDocument, len(infos)), df: make(map[string]int, len(unique))}
	total := 0
	for i, info := range infos {
		doc := indexDocument(info.Name, tokenize(Corpus(info)))
		idx.docs[i] = doc
		total += doc.length
		for _, q := range unique {
			if doc.counts[q] > 0 {
				idx.df[q]++
			}
		}
	}
	idx.avgdl = float64(total) / float64(len(infos))
	matches, _ := idx.rankInto(unique, nil, make([]scoredMatch, 0, len(infos)))
	return matches
}

func (idx *Index) rank(unique []string, stop func() bool) ([]scoredMatch, bool) {
	return idx.rankInto(unique, stop, nil)
}

func (idx *Index) rankInto(unique []string, stop func() bool, out []scoredMatch) ([]scoredMatch, bool) {
	if stopped(stop) {
		return nil, true
	}
	if idx.avgdl == 0 || len(unique) == 0 {
		return nil, false
	}

	for i, doc := range idx.docs {
		if stopped(stop) {
			return nil, true
		}
		dl := float64(doc.length)
		var score float64
		for _, q := range unique {
			tf := float64(doc.counts[q])
			if tf == 0 {
				continue
			}
			// Standard BM25 term: Lucene-variant IDF times TF saturation
			// with document-length normalization (dl/avgdl).
			idf := math.Log(1 + (float64(len(idx.docs))-float64(idx.df[q])+0.5)/(float64(idx.df[q])+0.5))
			score += idf * tf * (bm25K1 + 1) / (tf + bm25K1*(1-bm25B+bm25B*dl/idx.avgdl))
		}
		// Every IDF is positive under this variant, so the score is zero
		// exactly when no query token matched; dropping non-positive
		// scores leaves positive matches only.
		if score <= 0 {
			continue
		}
		out = append(out, scoredMatch{ordinal: i, score: score})
	}
	if stopped(stop) {
		return nil, true
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score > out[j].score
		}
		return idx.docs[out[i].ordinal].name < idx.docs[out[j].ordinal].name
	})
	if stopped(stop) {
		return nil, true
	}
	return out, false
}

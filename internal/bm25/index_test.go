package bm25

import (
	"math"
	"slices"
	"testing"
)

func TestIndexParityAndStop(t *testing.T) {
	infos := recallCatalog()
	docs := make([]Document, len(infos))
	for i, info := range infos {
		docs[i] = Document{Name: info.Name, Text: Corpus(info)}
	}
	stopAt := func(n int) func() bool {
		count := 0
		return func() bool {
			count++
			return count >= n
		}
	}
	if idx, stopped := New(docs, stopAt(2)); idx != nil || !stopped {
		t.Fatalf("stopped New returned a partial index: %p", idx)
	}
	idx, stopped := New(docs, nil)
	if stopped {
		t.Fatal("unexpected index stop")
	}
	for _, text := range []string{"the projectId project project", "github", "invoice", "notfound"} {
		tokens := Tokenize(text)
		got, stopped := idx.rank(uniqueTokens(tokens), nil)
		want := rankOnce(infos, tokens, Tokenize)
		if stopped || !slices.EqualFunc(got, want, func(a, b scoredMatch) bool {
			return a.ordinal == b.ordinal && math.Float64bits(a.score) == math.Float64bits(b.score)
		}) {
			t.Errorf("%q: got %+v, want %+v", text, got, want)
		}
	}
	for _, at := range []int{1, 3, len(docs) + 2, len(docs) + 3} {
		if got, stopped := idx.Rank(Tokenize("project"), stopAt(at)); !stopped || got != nil {
			t.Errorf("stop at check %d returned %v, stopped=%v", at, got, stopped)
		}
	}
}

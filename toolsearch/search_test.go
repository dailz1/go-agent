package toolsearch

import (
	"strconv"
	"strings"
	"testing"
)

func TestSearchNoTokensMessage(t *testing.T) {
	_, _, st := connectTest(t)
	const want = "query produced no search tokens; use letters or numbers other than English stop words, or at least two adjacent CJK characters"
	for _, query := range []string{"中", "the and", "---"} {
		t.Run(query, func(t *testing.T) {
			result := callSearch(t, st, `{"query":`+strconv.Quote(query)+`}`)
			if !result.IsError() {
				t.Fatalf("query %q produced tokens %q and succeeded", query, tokenize(query))
			}
			if result.Content != want {
				t.Errorf("query %q: content = %q, want %q", query, result.Content, want)
			}
		})
	}
	result := callSearch(t, st, `{"query":"   "}`)
	if !result.IsError() || !strings.Contains(result.Content, "query must be a non-empty string") {
		t.Errorf("blank query: content = %q, want the parseSearchArgs rejection", result.Content)
	}
}

func TestSearchConfiguredLimit(t *testing.T) {
	s, exposed, st := connectTest(t, WithLimit(2))
	for _, name := range []string{"gamma", "alpha", "beta"} {
		s.source.MustRegister(newStub(name, "pdf tool"))
	}
	out := decodeOutput(t, callSearch(t, st, `{"query":"pdf"}`))
	if len(out.Matches) != 2 || out.Matches[0].Name != "alpha" || out.Matches[1].Name != "beta" {
		t.Fatalf("default limit matches = %+v", out.Matches)
	}
	if res := callSearch(t, st, `{"query":"pdf","limit":3}`); !res.IsError() || !strings.Contains(res.Content, "limit must be between 1 and 2") {
		t.Fatalf("explicit limit 3 = %+v", res)
	}
	if _, ok := exposed.Get("gamma"); ok {
		t.Fatal("third match was loaded")
	}
}

func TestSearchCatalogBudgetPrecedesNoTokens(t *testing.T) {
	s, _, st := connectTest(t, WithCatalogLimit(50))
	s.source.MustRegister(newStub("big", strings.Repeat("word ", 30)))
	res := callSearch(t, st, `{"query":"the and"}`)
	const want = "toolsearch catalog uses at least 51 runes, exceeding the 50 limit; shrink the deferred pool or raise WithCatalogLimit"
	if !res.IsError() || res.Content != want {
		t.Fatalf("result = %+v, want %q", res, want)
	}
}

func TestSearchSchemaMetadataRefresh(t *testing.T) {
	s, exposed, st := connectTest(t)
	s.source.MustRegister(&stubTool{info: paramInfo("api", "call the api", map[string]string{"mode": "use legacy layout"})})
	out := decodeOutput(t, callSearch(t, st, `{"query":"legacy"}`))
	if len(out.Matches) != 1 || out.Matches[0].Name != "api" || !out.Matches[0].NewlyLoaded {
		t.Fatalf("legacy match = %+v, want one fresh load", out.Matches)
	}
	if err := s.source.Replace(&stubTool{info: paramInfo("api", "call the api", map[string]string{"mode": "use modern layout"})}); err != nil {
		t.Fatal(err)
	}
	out = decodeOutput(t, callSearch(t, st, `{"query":"modern"}`))
	if len(out.Matches) != 1 || out.Matches[0].Name != "api" || out.Matches[0].NewlyLoaded {
		t.Fatalf("modern match = %+v, want in-place refresh with NewlyLoaded=false", out.Matches)
	}
	out = decodeOutput(t, callSearch(t, st, `{"query":"legacy"}`))
	if len(out.Matches) != 0 {
		t.Fatalf("legacy still matched after replace: %+v", out.Matches)
	}
	refreshed, _ := exposed.Get("api")
	if got := refreshed.Info().Parameters.Properties["mode"].Description; got != "use modern layout" {
		t.Fatalf("refreshed schema description = %q", got)
	}
}

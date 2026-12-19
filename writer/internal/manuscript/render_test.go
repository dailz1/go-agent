package manuscript

import (
	"strings"
	"testing"
	"time"
)

func TestRenderRanksCitationsInReadingOrder(t *testing.T) {
	t.Parallel()
	book := &Book{}
	first, _, err := book.Add(Evidence{
		Kind: SourceLocal, Source: "first.txt", Locator: "1", Excerpt: "first", CollectedAt: time.Unix(1, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := book.Add(Evidence{
		Kind: SourceLocal, Source: "second.txt", Locator: "2-3", Excerpt: "second", CollectedAt: time.Unix(2, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	literal := "`` `[e:no]` `` \\[e:missing]\n\n~~~go\n[e:bad]\n\n## 引用\n\n~~~\n"
	a := SectionSource{ID: "a", Title: "One", Markdown: []byte("Claim [e:" + first + "]")}
	b := SectionSource{
		ID: "b", Title: "Two", Markdown: []byte("Claim [e:" + second + "][e:" + first + "]\n\n" + literal),
	}
	for _, tc := range []struct {
		name, body, first string
		sources           []SectionSource
	}{
		{name: "original", body: "Claim [2][1]", first: first, sources: []SectionSource{a, b}},
		{name: "reordered", body: "Claim [1][2]", first: second, sources: []SectionSource{b, a}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			meta := Metadata{Title: "Title", Slug: "test", Date: "2026-11-30"}
			got, err := Render(meta, tc.sources, book)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Cited) != 2 || got.Cited[0].ID != tc.first {
				t.Fatalf("citation map = %+v", got.Cited)
			}
			if text := string(got.Markdown); !strings.Contains(text, tc.body) || !strings.Contains(text, literal) {
				t.Fatalf("citation numbering or literal code changed:\n%s", text)
			}
			if _, err := Preflight(got.Markdown, "test", t.TempDir(), got.Cited); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSectionMarkerDiagnostics(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, marker string }{
		{name: "unknown", marker: "[e:missing]"},
		{name: "invalid", marker: "[e:BAD]"},
		{name: "unclosed", marker: "[e:known"},
		{name: "link", marker: "[e:known](somewhere)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateSection("intro", []byte("first line\nxx "+tc.marker), []string{"known"})
			if err == nil || !strings.Contains(err.Error(), "section intro line 2 byte 4") {
				t.Fatalf("marker diagnostics = %v", err)
			}
		})
	}
}

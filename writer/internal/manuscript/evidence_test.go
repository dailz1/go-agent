package manuscript

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// fixedTime keeps collection timestamps deterministic.
var fixedTime = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

// webEvidence builds a well-formed web record.
func webEvidence(source, locator, excerpt string) Evidence {
	return Evidence{
		Kind:        SourceWeb,
		Source:      source,
		DocDigest:   digestOf("doc " + source),
		Locator:     locator,
		Excerpt:     excerpt,
		CollectedAt: fixedTime,
	}
}

// TestEvidenceIDStability pins the stable-ID derivation: the normalized
// key of source + locator + excerpt, insensitive to formatting noise,
// sensitive to any real change, and unambiguous under length prefixes.
func TestEvidenceIDStability(t *testing.T) {
	base := EvidenceID("https://example.com/fence", "12-40", "the fence holds\none writer at a time")

	same := []struct {
		name            string
		source, locator string
		excerpt         string
	}{
		{"identical", "https://example.com/fence", "12-40", "the fence holds\none writer at a time"},
		{"surrounding whitespace", "  https://example.com/fence  ", " 12-40 ", "  the fence holds\none writer at a time  "},
		{"locator inner spaces", "https://example.com/fence", "12 - 40", "the fence holds\none writer at a time"},
		{"CRLF excerpt", "https://example.com/fence", "12-40", "the fence holds\r\none writer at a time"},
	}
	for _, tt := range same {
		t.Run(tt.name, func(t *testing.T) {
			if got := EvidenceID(tt.source, tt.locator, tt.excerpt); got != base {
				t.Fatalf("EvidenceID = %s, want the merged ID %s", got, base)
			}
		})
	}

	different := []struct {
		name            string
		source, locator string
		excerpt         string
	}{
		{"source updated around the excerpt", "https://example.com/fence-v2", "12-40", "the fence holds\none writer at a time"},
		{"locator shifted", "https://example.com/fence", "13-41", "the fence holds\none writer at a time"},
		{"excerpt changed", "https://example.com/fence", "12-40", "the fence holds\ntwo writers at a time"},
	}
	for _, tt := range different {
		t.Run(tt.name, func(t *testing.T) {
			if got := EvidenceID(tt.source, tt.locator, tt.excerpt); got == base {
				t.Fatalf("EvidenceID merged a changed key into %s", base)
			}
		})
	}

	// Length prefixes keep field boundaries unambiguous.
	a := EvidenceID("ab", "c", "xx")
	b := EvidenceID("a", "bc", "xx")
	if a == b {
		t.Fatal("different field splits produced the same ID")
	}
}

// TestBookAddMerge covers the merge policy: an identical normalized key
// keeps the first record's provenance, a source update appends a new ID.
func TestBookAddMerge(t *testing.T) {
	book := &Book{}

	id1, added, err := book.Add(webEvidence("https://example.com/fence", "12-40", "the fence holds"))
	if err != nil || !added {
		t.Fatalf("first add = (%s, %v, %v), want a new record", id1, added, err)
	}

	later := webEvidence("https://example.com/fence", "12-40", "the fence holds")
	later.CollectedAt = fixedTime.Add(24 * time.Hour)
	later.DocDigest = digestOf("doc updated")
	id2, added, err := book.Add(later)
	if err != nil || added || id2 != id1 {
		t.Fatalf("re-add = (%s, %v, %v), want the same ID with no change", id2, added, err)
	}
	rec, ok := book.Get(id1)
	if !ok {
		t.Fatal("merged record disappeared")
	}
	if !rec.CollectedAt.Equal(fixedTime) || rec.DocDigest != digestOf("doc "+rec.Source) {
		t.Fatalf("merge moved provenance: collected at %v, digest %s", rec.CollectedAt, rec.DocDigest)
	}
	if book.Len() != 1 {
		t.Fatalf("book length = %d, want 1", book.Len())
	}

	// A source update changes the excerpt, so a new record appears and
	// the old one survives with its citations.
	id3, added, err := book.Add(webEvidence("https://example.com/fence", "12-40", "the fence holds; v2 clarifies the bound"))
	if err != nil || !added || id3 == id1 {
		t.Fatalf("source update = (%s, %v, %v), want a new ID appended", id3, added, err)
	}
	if book.Len() != 2 || !book.Has(id1) {
		t.Fatalf("book = %d records, old ID present = %v, want 2 with the old record kept", book.Len(), book.Has(id1))
	}
}

// TestBookRoundTrip persists insertion order through evidence.json.
func TestBookRoundTrip(t *testing.T) {
	book := &Book{}
	added := []Evidence{
		webEvidence("https://example.com/fence", "12-40", "the fence holds"),
		webEvidence("https://example.com/amplify", "3", "bypass writes rewrite the log"),
		{Kind: SourceLocal, Source: "notes/observability.md", Locator: "7-9", Excerpt: "the tail latency doubles", CollectedAt: fixedTime},
	}
	for _, ev := range added {
		if _, ok, err := book.Add(ev); err != nil || !ok {
			t.Fatalf("add %q = (%v, %v), want a new record", ev.Source, ok, err)
		}
	}

	path := filepath.Join(t.TempDir(), evidenceFile)
	if err := book.Save(path); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadBook(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.Records(); !reflect.DeepEqual(got, book.Records()) {
		t.Fatalf("loaded records =\n%+v\nwant the insertion order\n%+v", got, book.Records())
	}
	for _, rec := range loaded.Records() {
		if rec.ID == "" {
			t.Fatal("loaded record carries no ID")
		}
	}

	// A missing file is an empty book, not an error.
	fresh, err := LoadBook(filepath.Join(t.TempDir(), evidenceFile))
	if err != nil || fresh.Len() != 0 {
		t.Fatalf("missing file = (%d records, %v), want an empty book", fresh.Len(), err)
	}
}

// TestAddValidation rejects records whose fields cannot carry meaning.
func TestAddValidation(t *testing.T) {
	tests := []struct {
		name string
		ev   Evidence
	}{
		{"unknown kind", Evidence{Kind: "gossip", Source: "s", Locator: "1", Excerpt: "e"}},
		{"empty kind", Evidence{Source: "s", Locator: "1", Excerpt: "e"}},
		{"empty source", webEvidence("", "1", "e")},
		{"empty locator", webEvidence("https://x", "", "e")},
		{"locator not a span", webEvidence("https://x", "12-40-7", "e")},
		{"locator not numeric", webEvidence("https://x", "top of page", "e")},
		{"empty excerpt", webEvidence("https://x", "1", "   ")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			book := &Book{}
			if _, _, err := book.Add(tt.ev); !errors.Is(err, ErrInvalidEvidence) {
				t.Fatalf("Add() error = %v, want ErrInvalidEvidence", err)
			}
		})
	}
}

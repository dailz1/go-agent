package manuscript

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// evidenceSchema is the schema version of evidence.json.
const evidenceSchema = 1

// ErrInvalidEvidence rejects an evidence record that fails its field
// checks before any ID derivation.
var ErrInvalidEvidence = errors.New("manuscript: invalid evidence")

// SourceKind classifies where an evidence record came from.
type SourceKind string

const (
	// SourceWeb is an excerpt captured from a fetched page; Source is the
	// final URL.
	SourceWeb SourceKind = "web"
	// SourceLocal is an excerpt read from a file under the configured
	// local root; Source is the local relative path.
	SourceLocal SourceKind = "local"
)

// Evidence is one durable excerpt record in the article's evidence book.
type Evidence struct {
	ID     string     `json:"id"`
	Kind   SourceKind `json:"kind"`
	Source string     `json:"source"`
	// DocDigest is the digest of the cleaned document text the excerpt
	// was cut from (or a source revision); a changed digest with the same
	// excerpt means the source updated around it.
	DocDigest   string    `json:"doc_digest,omitempty"`
	Locator     string    `json:"locator"`
	Excerpt     string    `json:"excerpt"`
	CollectedAt time.Time `json:"collected_at"`
}

// EvidenceID derives the stable evidence ID from the normalized key of
// source + locator + excerpt: surrounding whitespace is trimmed, excerpt
// line endings normalize to LF, and the three parts are joined with byte
// length prefixes before hashing. Identical triples therefore merge to
// one ID; a source update that changes the excerpt yields a different
// ID, so the old record survives with the citations that used it.
func EvidenceID(source, locator, excerpt string) string {
	var b strings.Builder
	for _, part := range []string{
		strings.TrimSpace(source),
		strings.ReplaceAll(strings.TrimSpace(locator), " ", ""),
		strings.TrimSpace(strings.ReplaceAll(excerpt, "\r\n", "\n")),
	} {
		fmt.Fprintf(&b, "%d:%s", len(part), part)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return "e-" + hex.EncodeToString(sum[:8])
}

// evidenceDoc is the persisted envelope of evidence.json.
type evidenceDoc struct {
	Schema  int        `json:"schema"`
	Records []Evidence `json:"records"`
}

// Book is the article's evidence book: the ordered set of records, keyed
// by ID for merges. Adds are idempotent by ID, so the book persists with
// a plain atomic replace and takes no part in the commit-intent protocol.
type Book struct {
	records []Evidence
	index   map[string]int
}

// LoadBook reads evidence.json; a missing file is an empty book. The
// record order on disk is the insertion order and is preserved.
func LoadBook(path string) (*Book, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &Book{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("manuscript: read evidence book: %w", err)
	}
	var f evidenceDoc
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("manuscript: parse evidence book: %w", ErrCorruptState)
	}
	if f.Schema != evidenceSchema {
		return nil, fmt.Errorf("manuscript: evidence schema %d: %w", f.Schema, ErrUnsupportedSchema)
	}
	b := &Book{index: make(map[string]int, len(f.Records))}
	for i, rec := range f.Records {
		if rec.ID == "" {
			return nil, fmt.Errorf("manuscript: evidence record without ID: %w", ErrCorruptState)
		}
		if _, dup := b.index[rec.ID]; dup {
			return nil, fmt.Errorf("manuscript: duplicate evidence ID %q: %w", rec.ID, ErrCorruptState)
		}
		b.index[rec.ID] = i
	}
	b.records = f.Records
	return b, nil
}

// Save atomically replaces evidence.json with the records in insertion
// order.
func (b *Book) Save(path string) error {
	f := evidenceDoc{Schema: evidenceSchema, Records: b.records}
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return fmt.Errorf("manuscript: encode evidence book: %w", err)
	}
	data = append(data, '\n')
	if err := atomicWrite(path, data); err != nil {
		return err
	}
	return nil
}

// Add merges one record: the ID is derived from the normalized key, an
// identical key returns the existing record unchanged — the first write
// keeps its provenance, so re-collecting the same excerpt does not move
// collection time or digest — and a new key appends in order.
func (b *Book) Add(ev Evidence) (id string, added bool, err error) {
	if err := validateEvidence(ev); err != nil {
		return "", false, err
	}
	id = EvidenceID(ev.Source, ev.Locator, ev.Excerpt)
	if _, ok := b.index[id]; ok {
		return id, false, nil
	}
	ev.ID = id
	if b.index == nil {
		b.index = map[string]int{}
	}
	b.index[id] = len(b.records)
	b.records = append(b.records, ev)
	return id, true, nil
}

// Get returns the record for id.
func (b *Book) Get(id string) (Evidence, bool) {
	i, ok := b.index[id]
	if !ok {
		return Evidence{}, false
	}
	return b.records[i], true
}

// Has reports whether the book holds id.
func (b *Book) Has(id string) bool {
	_, ok := b.index[id]
	return ok
}

// Len returns the record count.
func (b *Book) Len() int {
	return len(b.records)
}

// Records returns a copy of the records in insertion order.
func (b *Book) Records() []Evidence {
	out := make([]Evidence, len(b.records))
	copy(out, b.records)
	return out
}

// validateEvidence checks the record fields that must hold before an ID
// can mean anything: a known kind, non-empty source, locator and
// excerpt, and a line-span locator.
func validateEvidence(ev Evidence) error {
	if ev.Kind != SourceWeb && ev.Kind != SourceLocal {
		return fmt.Errorf("manuscript: evidence kind %q: %w", ev.Kind, ErrInvalidEvidence)
	}
	if strings.TrimSpace(ev.Source) == "" {
		return fmt.Errorf("manuscript: evidence source is empty: %w", ErrInvalidEvidence)
	}
	if !validLocator(ev.Locator) {
		return fmt.Errorf("manuscript: evidence locator %q is not a line span: %w", ev.Locator, ErrInvalidEvidence)
	}
	if strings.TrimSpace(ev.Excerpt) == "" {
		return fmt.Errorf("manuscript: evidence excerpt is empty: %w", ErrInvalidEvidence)
	}
	return nil
}

// validLocator accepts line spans: "12" or "12-40".
func validLocator(locator string) bool {
	locator = strings.TrimSpace(locator)
	lo, hi, hasHi := strings.Cut(locator, "-")
	if lo == "" || !allDigits(lo) {
		return false
	}
	if !hasHi {
		return true
	}
	return hi != "" && allDigits(hi)
}

// allDigits reports whether s consists only of ASCII digits.
func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

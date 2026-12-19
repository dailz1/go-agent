package manuscript

import (
	"fmt"
	"strings"
)

// The outline's fixed block headings. A section ID may not collide with
// either reserved name.
const (
	questionsHeading = "## questions"
	glossaryHeading  = "## glossary"
)

// Section is one ordered section of the outline. Section order in the
// document is the writing order.
type Section struct {
	ID    string
	Title string
	// Thesis is the 论点 field: the claim the section argues.
	Thesis string
	// Carries is the 承接 field: what this section picks up from the
	// questions or the section before it.
	Carries string
	// Evidence lists the section's approved evidence IDs, in the order
	// the section will use them.
	Evidence []string
	// Gap is the 缺口 field: the explicit justification when the section
	// carries no evidence. Empty when evidence is present.
	Gap string
	// Line is the 1-based line of the section's header.
	Line int
}

// Term is one glossary entry.
type Term struct {
	Name string
	// Aliases are alternative names for the term; each must be unique
	// across the whole glossary (terms and aliases together).
	Aliases []string
	// DefinedIn is the section ID where the term is defined; it must
	// reference a section of this outline.
	DefinedIn  string
	Definition string
	// Line is the 1-based line of the entry.
	Line int
}

// Outline is the parsed structure of outline.md: the whole-article
// questions, the ordered sections, and the global glossary.
type Outline struct {
	Questions []string
	Sections  []Section
	Glossary  []Term
}

// ParseError is a line-located outline format error. Every rejection the
// parser makes carries the 1-based line it decided on.
type ParseError struct {
	Line int
	Msg  string
}

// Error formats the location and the reason.
func (e *ParseError) Error() string {
	return fmt.Sprintf("manuscript: outline line %d: %s", e.Line, e.Msg)
}

// parseErrf builds a located parse error.
func parseErrf(line int, format string, args ...any) error {
	return &ParseError{Line: line, Msg: fmt.Sprintf(format, args...)}
}

// sectionFieldLabels are the field labels a section accepts, in the
// canonical order Format emits.
var sectionFieldLabels = []string{"论点", "承接", "证据", "缺口"}

// parseConfig carries parse options.
type parseConfig struct {
	knownEvidence map[string]bool
}

// ParseOption adjusts outline parsing.
type ParseOption func(*parseConfig)

// KnownEvidence enables dangling-evidence checking: every evidence ID a
// section references must appear in ids. Without this option the parser
// checks only the ID syntax; resolution against the evidence book is the
// submission gate's job.
func KnownEvidence(ids ...string) ParseOption {
	known := make(map[string]bool, len(ids))
	for _, id := range ids {
		known[id] = true
	}
	return func(c *parseConfig) { c.knownEvidence = known }
}

// Parse reads a restricted-Markdown outline. The grammar is three fixed
// blocks in order — questions, one or more sections, glossary:
//
//	## questions
//	- <question>
//
//	## <section-id> <title>
//	论点: <thesis>
//	承接: <carries>
//	证据: <id>, <id>
//	缺口: <gap>                (optional; required when 证据 is empty)
//
//	## glossary
//	- <term> | <alias, alias> | <defining-section-id> | <definition>
//
// Blank lines are ignored. The parser rejects duplicate section IDs, empty
// 论点, dangling references (glossary section IDs always; evidence IDs
// when a known set is supplied), and evidence lists that are empty
// without a 缺口 justification — every error carries its line.
func Parse(data []byte, opts ...ParseOption) (*Outline, error) {
	var cfg parseConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	n := len(lines)
	o := &Outline{}

	i := skipBlank(lines, 0)
	if i >= n || lines[i] != questionsHeading {
		return nil, parseErrf(eofLine(n, i), "outline must start with %q", questionsHeading)
	}
	questionsLine := i + 1
	i++
	for i < n {
		t := strings.TrimRight(lines[i], " \t")
		if t == "" {
			i++
			continue
		}
		if strings.HasPrefix(t, "## ") {
			break
		}
		if t == "-" {
			return nil, parseErrf(i+1, "empty question item")
		}
		if !strings.HasPrefix(t, "- ") {
			return nil, parseErrf(i+1, "question item must start with %q, got %q", "- ", t)
		}
		q := strings.TrimSpace(t[2:])
		if q == "" {
			return nil, parseErrf(i+1, "empty question item")
		}
		o.Questions = append(o.Questions, q)
		i++
	}
	if len(o.Questions) == 0 {
		return nil, parseErrf(questionsLine, "questions block lists no questions")
	}

	seenSections := map[string]bool{}
	glossaryReached := false
	glossaryLine := 0
	for i < n && !glossaryReached {
		t := strings.TrimRight(lines[i], " \t")
		if t == "" {
			i++
			continue
		}
		if !strings.HasPrefix(t, "## ") {
			return nil, parseErrf(i+1, "expected a section header %q, got %q", "## <id> <title>", t)
		}
		header := strings.TrimSpace(t[3:])
		if header == "questions" {
			return nil, parseErrf(i+1, "questions block repeats")
		}
		if header == "glossary" {
			glossaryReached = true
			glossaryLine = i + 1
			i++
			continue
		}
		sec, next, err := parseSection(lines, i, seenSections, &cfg)
		if err != nil {
			return nil, err
		}
		o.Sections = append(o.Sections, sec)
		i = next
	}
	if len(o.Sections) == 0 {
		line := eofLine(n, i)
		if glossaryReached {
			line = glossaryLine
		}
		return nil, parseErrf(line, "outline carries no sections")
	}
	if !glossaryReached {
		return nil, parseErrf(eofLine(n, i), "outline ends without a %q block", glossaryHeading)
	}

	if err := parseGlossary(lines, i, n, seenSections, o); err != nil {
		return nil, err
	}
	return o, nil
}

// parseSection reads one section block starting at headerIdx and returns
// the section plus the index of the first unconsumed line.
func parseSection(lines []string, headerIdx int, seenSections map[string]bool, cfg *parseConfig) (Section, int, error) {
	header := strings.TrimSpace(lines[headerIdx][3:])
	id, title, ok := strings.Cut(header, " ")
	if !ok {
		return Section{}, 0, parseErrf(headerIdx+1, "section header %q carries no title", header)
	}
	if err := validSectionID(id); err != nil {
		return Section{}, 0, parseErrf(headerIdx+1, "section ID %q: %v", id, err)
	}
	if reservedSectionID(id) {
		return Section{}, 0, parseErrf(headerIdx+1, "section ID %q is reserved", id)
	}
	if seenSections[id] {
		return Section{}, 0, parseErrf(headerIdx+1, "duplicate section ID %q", id)
	}
	seenSections[id] = true
	title = strings.TrimSpace(title)
	if title == "" {
		return Section{}, 0, parseErrf(headerIdx+1, "section %q carries an empty title", id)
	}

	sec := Section{ID: id, Title: title, Line: headerIdx + 1}
	seen := map[string]bool{}
	i := headerIdx + 1
	for i < len(lines) {
		t := strings.TrimRight(lines[i], " \t")
		if t == "" {
			i++
			continue
		}
		if strings.HasPrefix(t, "## ") {
			break
		}
		label, value, ok := splitField(t)
		if !ok {
			return Section{}, 0, parseErrf(i+1, "unrecognized line %q, want one of 论点:/承接:/证据:/缺口:", t)
		}
		if seen[label] {
			return Section{}, 0, parseErrf(i+1, "duplicate field %s:", label)
		}
		seen[label] = true
		switch label {
		case "论点":
			if value == "" {
				return Section{}, 0, parseErrf(i+1, "论点 is empty")
			}
			sec.Thesis = value
		case "承接":
			if value == "" {
				return Section{}, 0, parseErrf(i+1, "承接 is empty")
			}
			sec.Carries = value
		case "证据":
			ids, err := parseEvidenceList(value, i+1, cfg)
			if err != nil {
				return Section{}, 0, err
			}
			sec.Evidence = ids
		case "缺口":
			if value == "" {
				return Section{}, 0, parseErrf(i+1, "缺口 is empty")
			}
			sec.Gap = value
		}
		i++
	}
	if !seen["论点"] {
		return Section{}, 0, parseErrf(sec.Line, "section %q has no 论点 field", id)
	}
	if !seen["承接"] {
		return Section{}, 0, parseErrf(sec.Line, "section %q has no 承接 field", id)
	}
	if len(sec.Evidence) == 0 && sec.Gap == "" {
		return Section{}, 0, parseErrf(sec.Line, "section %q lists no evidence and carries no 缺口 justification", id)
	}
	return sec, i, nil
}

// parseEvidenceList splits and validates a 证据 value.
func parseEvidenceList(value string, line int, cfg *parseConfig) ([]string, error) {
	if value == "" {
		return nil, nil
	}
	raw := strings.Split(value, ",")
	ids := make([]string, 0, len(raw))
	seen := map[string]bool{}
	for _, part := range raw {
		id := strings.TrimSpace(part)
		if id == "" {
			return nil, parseErrf(line, "证据 carries an empty ID")
		}
		if !validEvidenceID(id) {
			return nil, parseErrf(line, "证据 ID %q is malformed", id)
		}
		if seen[id] {
			return nil, parseErrf(line, "证据 lists ID %q twice", id)
		}
		if cfg.knownEvidence != nil && !cfg.knownEvidence[id] {
			return nil, parseErrf(line, "证据 references unknown evidence %q", id)
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids, nil
}

// parseGlossary reads the glossary block starting at idx.
func parseGlossary(lines []string, idx, n int, seenSections map[string]bool, o *Outline) error {
	names := map[string]bool{}
	for i := idx; i < n; i++ {
		t := strings.TrimRight(lines[i], " \t")
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, "## ") {
			return parseErrf(i+1, "block %q follows the glossary, which must end the outline", strings.TrimSpace(t[3:]))
		}
		if t == "-" {
			return parseErrf(i+1, "empty glossary entry")
		}
		if !strings.HasPrefix(t, "- ") {
			return parseErrf(i+1, "glossary entry must start with %q, got %q", "- ", t)
		}
		entry := t[2:]
		parts := strings.Split(entry, "|")
		if len(parts) != 4 {
			return parseErrf(i+1, "glossary entry needs four fields (term | aliases | section ID | definition), got %d", len(parts))
		}
		name := strings.TrimSpace(parts[0])
		if name == "" {
			return parseErrf(i+1, "glossary entry has an empty term")
		}
		definedIn := strings.TrimSpace(parts[2])
		if !seenSections[definedIn] {
			return parseErrf(i+1, "glossary term %q references unknown section %q", name, definedIn)
		}
		definition := strings.TrimSpace(parts[3])
		if definition == "" {
			return parseErrf(i+1, "glossary term %q has an empty definition", name)
		}
		var aliases []string
		aliasesCSV := strings.TrimSpace(parts[1])
		if aliasesCSV != "" {
			for _, part := range strings.Split(aliasesCSV, ",") {
				alias := strings.TrimSpace(part)
				if alias == "" {
					return parseErrf(i+1, "glossary term %q has an empty alias", name)
				}
				aliases = append(aliases, alias)
			}
		}
		for _, alias := range append([]string{name}, aliases...) {
			if names[alias] {
				return parseErrf(i+1, "glossary name %q is used twice", alias)
			}
			names[alias] = true
		}
		o.Glossary = append(o.Glossary, Term{
			Name:       name,
			Aliases:    aliases,
			DefinedIn:  definedIn,
			Definition: definition,
			Line:       i + 1,
		})
	}
	return nil
}

// Format renders the outline in its canonical restricted-Markdown form;
// Parse(Format(o)) round-trips to an equal outline. Sections with a gap
// emit an empty 证据 field so the justification stays visible.
func Format(o *Outline) []byte {
	var b strings.Builder
	b.WriteString(questionsHeading + "\n")
	for _, q := range o.Questions {
		fmt.Fprintf(&b, "- %s\n", q)
	}
	b.WriteString("\n")
	for i, sec := range o.Sections {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "## %s %s\n", sec.ID, sec.Title)
		fmt.Fprintf(&b, "论点: %s\n", sec.Thesis)
		fmt.Fprintf(&b, "承接: %s\n", sec.Carries)
		if len(sec.Evidence) > 0 {
			fmt.Fprintf(&b, "证据: %s\n", strings.Join(sec.Evidence, ", "))
		} else {
			b.WriteString("证据:\n")
		}
		if sec.Gap != "" {
			fmt.Fprintf(&b, "缺口: %s\n", sec.Gap)
		}
	}
	b.WriteString("\n" + glossaryHeading + "\n")
	for _, t := range o.Glossary {
		fmt.Fprintf(&b, "- %s | %s | %s | %s\n", t.Name, strings.Join(t.Aliases, ", "), t.DefinedIn, t.Definition)
	}
	return []byte(b.String())
}

// splitField splits a section field line "label: value"; the space after
// the colon is optional.
func splitField(t string) (label, value string, ok bool) {
	for _, label := range sectionFieldLabels {
		if rest, found := strings.CutPrefix(t, label+":"); found {
			return label, strings.TrimSpace(rest), true
		}
	}
	return "", "", false
}

// skipBlank advances past blank (whitespace-only) lines.
func skipBlank(lines []string, i int) int {
	for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
		i++
	}
	return i
}

// eofLine picks the reported line for a failure at or past the end.
func eofLine(n, i int) int {
	if i < n {
		return i + 1
	}
	return n
}

// reservedSectionID reports whether id collides with a fixed block name.
func reservedSectionID(id string) bool {
	return id == "questions" || id == "glossary"
}

// validSectionID checks the stable section ID charset: 1–64 characters of
// lowercase letters, digits and hyphens, starting with a letter or digit.
func validSectionID(id string) error {
	if id == "" || len(id) > 64 {
		return fmt.Errorf("must be 1-64 characters")
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '-' && i > 0:
		default:
			return fmt.Errorf("only lowercase letters, digits and hyphens are allowed")
		}
	}
	return nil
}

// validEvidenceID checks an evidence ID token's syntax. The canonical
// shape is "e-" plus hex, but the parser only enforces the shared token
// charset so the ID derivation stays free to change.
func validEvidenceID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '-' && i > 0:
		default:
			return false
		}
	}
	return true
}

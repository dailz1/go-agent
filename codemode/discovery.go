package codemode

import (
	"bytes"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dailz1/go-agent/internal/bm25"
	"github.com/dailz1/go-agent/tool"
)

type optedDiscoveryExecutor struct{ DiscoveryExecutor }

const gojaDiscoveryInstructions = gojaInstructions + "\n" +
	"Sync discovery (try/catch): searchTools(query,limit=5) returns ranked {name,description}[]; no tokens: throw args_invalid; no match: []. listTools(offset=0,limit=16) returns {items:[{name,descriptionPreview}],nextOffset}; reuse non-null offsets in this gen. describeTool(name) returns {name,description,declaration,notes}. Return only relevant metadata.\n" +
	"Return found declarations, then call the tool in a later script once its arguments are known."

func discoveryInstructions(exec Executor) (string, bool) {
	switch e := exec.(type) {
	case *GojaExecutor, *SubprocessExecutor:
		return gojaDiscoveryInstructions, true
	case optedDiscoveryExecutor:
		return e.DiscoveryInstructions(), true
	default:
		return "", false
	}
}

// jsonText projects invalid UTF-8 byte by byte, as encoding/json does.
func jsonText(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		b.WriteRune(r)
	}
	return b.String()
}

func validateDiscoveryNames(descs []ToolDescriptor) error {
	projected := make(map[string]string, len(descs))
	var invalid string
	for _, desc := range descs {
		name := desc.Name
		key := jsonText(name)
		if prev, ok := projected[key]; ok {
			return fmt.Errorf("codemode discovery: tool names %q and %q collide after JSON encoding; rename or filter the tools", prev, name)
		}
		projected[key] = name
		if invalid == "" && !utf8.ValidString(name) {
			invalid = name
		}
	}
	if invalid != "" {
		return fmt.Errorf("codemode discovery: tool name %q is not valid UTF-8; rename or exclude it with WithToolFilter", invalid)
	}
	return nil
}

func descriptionPreview(s string) string {
	const maxBytes, maxRunes = 4096, 120
	var preview [maxRunes + 1]rune
	n, offset := 0, 0
	space := false
	end := min(len(s), maxBytes)
	for offset < end && n <= maxRunes {
		bounded := s[offset:end]
		if !utf8.FullRuneInString(bounded) {
			break
		}
		r, size := utf8.DecodeRuneInString(bounded)
		offset += size
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			space = n > 0
			continue
		}
		if space {
			preview[n] = ' '
			n++
			space = false
		}
		if n <= maxRunes {
			preview[n] = r
			n++
		}
	}
	if offset < len(s) || n > maxRunes {
		return string(preview[:min(n, maxRunes-1)]) + "…"
	}
	return string(preview[:n])
}

func renderDiscovery(exec Executor, descs []ToolDescriptor, stop func() bool) ([]DiscoveryTool, APIDocument, error) {
	catalog := make([]DiscoveryTool, len(descs))
	var docs APIDocument
	for i, desc := range descs {
		if stop != nil && stop() {
			return nil, APIDocument{}, nil
		}
		desc.Description = jsonText(desc.Description)
		desc.InputSchema = bytes.Clone(desc.InputSchema)
		rendered, err := exec.RenderAPI([]ToolDescriptor{desc})
		if err != nil {
			return nil, APIDocument{}, fmt.Errorf("render API: %w", err)
		}
		if strings.TrimSpace(rendered.Declarations) == "" {
			return nil, APIDocument{}, fmt.Errorf("render API: tool %q has a blank declaration", desc.Name)
		}
		notes := make([]string, 0, len(rendered.Notes)+len(rendered.Diagnostics))
		notes = append(notes, rendered.Notes...)
		notes = append(notes, rendered.Diagnostics...)
		catalog[i] = DiscoveryTool{
			Name: desc.Name, Description: desc.Description, DescriptionPreview: descriptionPreview(desc.Description),
			Declaration: rendered.Declarations, Notes: notes,
		}
		docs.Notes = append(docs.Notes, rendered.Notes...)
		docs.Diagnostics = append(docs.Diagnostics, rendered.Diagnostics...)
	}
	return catalog, docs, nil
}

// residentLess orders WithResidentTools names by their position in the list,
// then every other name ascending. Descriptors and candidates come from one
// loop with the same names in the same order, so one comparator keeps them
// index-aligned: the catalog, the ranking index and the subprocess corpus all
// map by position.
func (m *CodeMode) residentLess(a, b string) bool {
	ia, oka := m.residentRank[a]
	ib, okb := m.residentRank[b]
	switch {
	case oka && okb:
		return ia < ib
	case oka:
		return true
	case okb:
		return false
	default:
		return a < b
	}
}

func (m *CodeMode) buildDiscoveryGeneration(descs []ToolDescriptor, candidates []tool.ToolInfo, allow map[string]bool, fp map[string]string, instructions string) (*generation, error) {
	sort.Slice(descs, func(i, j int) bool { return m.residentLess(descs[i].Name, descs[j].Name) })
	if err := validateDiscoveryNames(descs); err != nil {
		return nil, err
	}
	sort.Slice(candidates, func(i, j int) bool { return m.residentLess(candidates[i].Name, candidates[j].Name) })
	for i := range descs {
		descs[i].Description = jsonText(descs[i].Description)
	}
	catalog, docs, err := renderDiscovery(m.executor, descs, nil)
	if err != nil {
		return nil, err
	}
	docs.Instructions = instructions
	p := m.executor.Profile()
	version := fmt.Sprintf("gen-%d", m.genSeq.Add(1))
	description, declarations, err := m.assembleDiscoveryDescription(version, p, docs, catalog)
	if err != nil {
		return nil, err
	}
	docs.Declarations = declarations
	documents := make([]bm25.Document, len(candidates))
	var corpus []string
	if _, subprocess := m.executor.(*SubprocessExecutor); subprocess {
		corpus = make([]string, len(candidates))
	}
	for i, info := range candidates {
		text := jsonText(bm25.Corpus(info))
		documents[i] = bm25.Document{Name: info.Name, Text: text}
		if corpus != nil {
			corpus[i] = text
		}
	}
	idx, _ := bm25.New(documents, nil)
	return &generation{
		version: version, tools: descs, allowSet: allow, paramsFP: fp, docs: docs, description: description,
		profile: p, discovery: catalog, searchIndex: idx, searchCorpus: corpus,
	}, nil
}

func discoveryCatalogLine(version string, total, listed int) string {
	return fmt.Sprintf("Catalog %s. Tools exposed: %d (%d listed, %d omitted). Use searchTools(query) or listTools() to find tools; use describeTool(name) for full declarations.\n",
		version, total, listed, total-listed)
}

func discoveryDeclaration(t DiscoveryTool) string {
	unit := t.Declaration
	if !strings.HasSuffix(unit, "\n") {
		unit += "\n"
	}
	if len(t.Notes) != 0 {
		unit += "Declaration notes: " + strings.Join(t.Notes, "; ") + ".\n"
	}
	return unit
}

func (m *CodeMode) assembleDiscoveryDescription(version string, p ExecutorProfile, docs APIDocument, catalog []DiscoveryTool) (string, string, error) {
	var preamble, tail, units strings.Builder
	m.writeDescriptionPreamble(&preamble, p)
	if len(docs.Diagnostics) != 0 {
		fmt.Fprintf(&tail, "Declaration notes: %d schema constructs are degraded across exposed tools; see per-tool notes.\n", len(docs.Diagnostics))
	}
	tail.WriteString(docs.Instructions)
	tail.WriteByte('\n')
	wait := m.waitDescriptionRunes()
	fixed := utf8.RuneCountInString(preamble.String()) + utf8.RuneCountInString(tail.String()) + wait
	line := discoveryCatalogLine(version, len(catalog), 0)
	used := fixed + utf8.RuneCountInString(line)
	limit := m.cfg.descriptionBudget
	if used > limit {
		return "", "", &descriptionBudgetError{needed: int64(used), limit: int64(limit), headOnly: true}
	}
	if need, ok := m.residentNeed(version, catalog, fixed, limit); !ok {
		return "", "", &descriptionBudgetError{needed: need, limit: int64(limit), resident: true}
	}
	listed, unitRunes := 0, 0
	for _, t := range catalog {
		unit := discoveryDeclaration(t)
		trialLine := discoveryCatalogLine(version, len(catalog), listed+1)
		n := utf8.RuneCountInString(unit)
		trial := fixed + utf8.RuneCountInString(trialLine) + unitRunes + n
		if trial <= limit {
			listed++
			unitRunes += n
			units.WriteString(unit)
			line, used = trialLine, trial
		}
	}
	out := preamble.String() + line + tail.String() + units.String()
	return verifyDiscoveryDescription(out, units.String(), wait, used)
}

// residentNeed returns the runes the description needs to inline every
// resident catalog entry, and whether that fits the budget. The sum is int64:
// many large resident units overflow a 32-bit int, and a wrapped total would
// pass this check and publish a catalog without its residents. Resident entries
// are placed first, and the running total grows with every entry — each unit
// is at least two runes while the catalog line moves by at most one digit — so
// this total bounds every resident placement. A catalog with no resident entry
// needs nothing extra.
func (m *CodeMode) residentNeed(version string, catalog []DiscoveryTool, fixed, limit int) (int64, bool) {
	if len(m.residentRank) == 0 {
		return 0, true
	}
	count := 0
	var units int64
	for _, t := range catalog {
		if _, resident := m.residentRank[t.Name]; !resident {
			continue
		}
		count++
		units += int64(utf8.RuneCountInString(discoveryDeclaration(t)))
	}
	if count == 0 {
		return 0, true
	}
	need := int64(fixed) + int64(utf8.RuneCountInString(discoveryCatalogLine(version, len(catalog), count))) + units
	return need, need <= int64(limit)
}

func verifyDiscoveryDescription(description, declarations string, wait, used int) (string, string, error) {
	if total := utf8.RuneCountInString(description) + wait; total != used {
		return "", "", fmt.Errorf("codemode discovery: description assembly counted %d runes, expected %d", total, used)
	}
	return description, declarations, nil
}

func cloneDiscovery(catalog []DiscoveryTool) []DiscoveryTool {
	out := slices.Clone(catalog)
	for i := range out {
		out[i].Notes = slices.Clone(out[i].Notes)
	}
	return out
}

func rankDiscovery(idx *bm25.Index, catalog []DiscoveryTool, stop func() bool) DiscoveryRank {
	return func(query string, limit int) ([]DiscoveryMatch, *Failure, bool) {
		if stop != nil && stop() {
			return nil, nil, true
		}
		if limit <= 0 || utf8.RuneCountInString(query) > 256 {
			return nil, &Failure{Kind: FailureArgsInvalid, Message: "query must be at most 256 runes and limit must be positive"}, false
		}
		tokens := bm25.Tokenize(query)
		if len(tokens) == 0 {
			return nil, &Failure{Kind: FailureArgsInvalid, Message: bm25.EmptyQueryMessage}, false
		}
		ordinals, stopped := idx.Rank(tokens, stop)
		if stopped {
			return nil, nil, true
		}
		matches := make([]DiscoveryMatch, min(len(ordinals), limit, 100))
		for i := range matches {
			t := catalog[ordinals[i]]
			matches[i] = DiscoveryMatch{Name: t.Name, Description: t.Description}
		}
		return matches, nil, false
	}
}

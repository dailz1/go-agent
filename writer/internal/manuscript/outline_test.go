package manuscript

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// canonicalOutline is a complete outline: two evidenced sections, one
// gap-justified section, a glossary with aliases. Its bytes are exactly
// what Format emits for its own parse.
const canonicalOutline = `## questions
- What forces a rewrite of the storage layer?
- How does a lease fence keep writers apart?

## sec-context Why the old layout breaks
论点: The old single-writer layout serializes every flush.
承接: Opens from the question of what forces the rewrite.
证据: e-1111111111111111, e-2222222222222222

## sec-fence The lease fence in one picture
论点: A lease fence gives each writer a non-overlapping interval.
承接: Follows the failure mode the previous section pinned down.
证据: e-3333333333333333
缺口: The bounded-clock proof needs the original paper.

## sec-open What stays open
论点: The proof obligations are separable.
承接: Names the questions the fence picture leaves open.
证据:
缺口: The bounded-clock proof is cited, not reproduced.

## glossary
- lease fence | fence | sec-fence | A writer's exclusive interval on the log.
- write amplification | 旁路写放大 | sec-context | Rewrites caused by a write bypassing the layout.
`

// stripLines zeroes the Line fields so semantic comparisons ignore
// source positions.
func stripLines(o *Outline) Outline {
	out := Outline{
		Questions: append([]string(nil), o.Questions...),
		Sections:  append([]Section(nil), o.Sections...),
		Glossary:  append([]Term(nil), o.Glossary...),
	}
	for i := range out.Sections {
		out.Sections[i].Line = 0
	}
	for i := range out.Glossary {
		out.Glossary[i].Line = 0
	}
	return out
}

// TestOutlineRoundTrip drives the acceptance row "outline round-trip
// reports line-located errors": a canonical document parses, its Format
// output is byte-identical, and the re-parse is semantically equal.
func TestOutlineRoundTrip(t *testing.T) {
	o, err := Parse([]byte(canonicalOutline), KnownEvidence(
		"e-1111111111111111", "e-2222222222222222", "e-3333333333333333",
	))
	if err != nil {
		t.Fatalf("Parse() error = %v, want nil", err)
	}

	want := Outline{
		Questions: []string{
			"What forces a rewrite of the storage layer?",
			"How does a lease fence keep writers apart?",
		},
		Sections: []Section{
			{
				ID:       "sec-context",
				Title:    "Why the old layout breaks",
				Thesis:   "The old single-writer layout serializes every flush.",
				Carries:  "Opens from the question of what forces the rewrite.",
				Evidence: []string{"e-1111111111111111", "e-2222222222222222"},
			},
			{
				ID:       "sec-fence",
				Title:    "The lease fence in one picture",
				Thesis:   "A lease fence gives each writer a non-overlapping interval.",
				Carries:  "Follows the failure mode the previous section pinned down.",
				Evidence: []string{"e-3333333333333333"},
				Gap:      "The bounded-clock proof needs the original paper.",
			},
			{
				ID:      "sec-open",
				Title:   "What stays open",
				Thesis:  "The proof obligations are separable.",
				Carries: "Names the questions the fence picture leaves open.",
				Gap:     "The bounded-clock proof is cited, not reproduced.",
			},
		},
		Glossary: []Term{
			{
				Name:       "lease fence",
				Aliases:    []string{"fence"},
				DefinedIn:  "sec-fence",
				Definition: "A writer's exclusive interval on the log.",
			},
			{
				Name:       "write amplification",
				Aliases:    []string{"旁路写放大"},
				DefinedIn:  "sec-context",
				Definition: "Rewrites caused by a write bypassing the layout.",
			},
		},
	}
	if got := stripLines(o); !reflect.DeepEqual(got, want) {
		t.Fatalf("Parse() outline =\n%+v\nwant\n%+v", got, want)
	}

	rendered := Format(o)
	if string(rendered) != canonicalOutline {
		t.Fatalf("Format() is not byte-identical to the canonical form:\n%s", rendered)
	}
	again, err := Parse(rendered, KnownEvidence(
		"e-1111111111111111", "e-2222222222222222", "e-3333333333333333",
	))
	if err != nil {
		t.Fatalf("re-Parse() error = %v, want nil", err)
	}
	if !reflect.DeepEqual(stripLines(again), stripLines(o)) {
		t.Fatal("re-Parse() differs from the first parse")
	}
}

// TestParseLenientVariants accepts hand-edited documents that differ from
// the canonical form only cosmetically: reordered fields, no space after
// the colon, extra blank lines, CRLF endings.
func TestParseLenientVariants(t *testing.T) {
	lenient := strings.ReplaceAll(`## questions
- What forces a rewrite of the storage layer?
- How does a lease fence keep writers apart?
## sec-context Why the old layout breaks
证据:e-1111111111111111, e-2222222222222222
承接: Opens from the question of what forces the rewrite.

论点: The old single-writer layout serializes every flush.
## sec-fence The lease fence in one picture
论点: A lease fence gives each writer a non-overlapping interval.
承接: Follows the failure mode the previous section pinned down.
证据: e-3333333333333333
缺口: The bounded-clock proof needs the original paper.
## sec-open What stays open
论点: The proof obligations are separable.
承接: Names the questions the fence picture leaves open.
证据:
缺口: The bounded-clock proof is cited, not reproduced.
## glossary
- lease fence | fence | sec-fence | A writer's exclusive interval on the log.
- write amplification | 旁路写放大 | sec-context | Rewrites caused by a write bypassing the layout.
`, "\n", "\r\n")
	base, err := Parse([]byte(canonicalOutline))
	if err != nil {
		t.Fatal(err)
	}
	got, err := Parse([]byte(lenient))
	if err != nil {
		t.Fatalf("Parse() error = %v, want nil for a cosmetically edited document", err)
	}
	if !reflect.DeepEqual(stripLines(got), stripLines(base)) {
		t.Fatal("lenient parse differs semantically from the canonical parse")
	}
}

// TestParseErrors drives the acceptance row for line-located rejection:
// every rejection class reports the exact line it decided on.
func TestParseErrors(t *testing.T) {
	head := `## questions
- q

`
	tests := []struct {
		name     string
		doc      string
		opts     []ParseOption
		wantLine int
		wantMsg  string
	}{
		{
			name:     "duplicate section ID",
			doc:      head + "## sec-a One\n论点: t\n承接: c\n证据: e-1\n\n## sec-a Two\n",
			wantLine: 9,
			wantMsg:  `duplicate section ID "sec-a"`,
		},
		{
			name:     "empty 论点 value",
			doc:      head + "## sec-a One\n论点:\n承接: c\n证据: e-1\n",
			wantLine: 5,
			wantMsg:  "论点 is empty",
		},
		{
			name:     "missing 论点 field",
			doc:      head + "## sec-a One\n承接: c\n证据: e-1\n\n## glossary\n",
			wantLine: 4,
			wantMsg:  `no 论点 field`,
		},
		{
			name:     "missing 承接 field",
			doc:      head + "## sec-a One\n论点: t\n证据: e-1\n\n## glossary\n",
			wantLine: 4,
			wantMsg:  `no 承接 field`,
		},
		{
			name:     "dangling glossary section reference",
			doc:      head + "## sec-a One\n论点: t\n承接: c\n证据: e-1\n\n## glossary\n- term | alias | sec-b | def\n",
			wantLine: 10,
			wantMsg:  `references unknown section "sec-b"`,
		},
		{
			name:     "dangling evidence reference",
			doc:      head + "## sec-a One\n论点: t\n承接: c\n证据: e-9\n",
			opts:     []ParseOption{KnownEvidence("e-1")},
			wantLine: 7,
			wantMsg:  `references unknown evidence "e-9"`,
		},
		{
			name:     "empty evidence without gap justification",
			doc:      head + "## sec-a One\n论点: t\n承接: c\n证据:\n\n## glossary\n",
			wantLine: 4,
			wantMsg:  "no 缺口 justification",
		},
		{
			name:     "unknown field label",
			doc:      head + "## sec-a One\n标题: t\n承接: c\n证据: e-1\n",
			wantLine: 5,
			wantMsg:  "unrecognized line",
		},
		{
			name:     "duplicate field",
			doc:      head + "## sec-a One\n论点: t\n论点: again\n",
			wantLine: 6,
			wantMsg:  "duplicate field",
		},
		{
			name:     "header without title",
			doc:      head + "## sec-a\n",
			wantLine: 4,
			wantMsg:  "carries no title",
		},
		{
			name:     "reserved section ID",
			doc:      head + "## questions Extra\n",
			wantLine: 4,
			wantMsg:  `"questions" is reserved`,
		},
		{
			name:     "malformed section ID",
			doc:      head + "## Sec_A One\n",
			wantLine: 4,
			wantMsg:  `section ID "Sec_A"`,
		},
		{
			name:     "empty questions block",
			doc:      "## questions\n\n## sec-a One\n",
			wantLine: 1,
			wantMsg:  "lists no questions",
		},
		{
			name:     "empty question item",
			doc:      "## questions\n- \n",
			wantLine: 2,
			wantMsg:  "empty question item",
		},
		{
			name:     "non-list line inside questions",
			doc:      "## questions\nwhat is the fence?\n",
			wantLine: 2,
			wantMsg:  `must start with "- "`,
		},
		{
			name:     "wrong first heading",
			doc:      "# My article\n",
			wantLine: 1,
			wantMsg:  `must start with "## questions"`,
		},
		{
			name:     "outline ends without glossary",
			doc:      head + "## sec-a One\n论点: t\n承接: c\n证据: e-1\n",
			wantLine: 8,
			wantMsg:  "ends without a \"## glossary\" block",
		},
		{
			name:     "block after glossary",
			doc:      head + "## sec-a One\n论点: t\n承接: c\n证据: e-1\n\n## glossary\n- term | | sec-a | def\n\n## extra\n",
			wantLine: 12,
			wantMsg:  "follows the glossary",
		},
		{
			name:     "glossary entry with wrong field count",
			doc:      head + "## sec-a One\n论点: t\n承接: c\n证据: e-1\n\n## glossary\n- term | sec-a | def\n",
			wantLine: 10,
			wantMsg:  "four fields",
		},
		{
			name:     "duplicate glossary term",
			doc:      head + "## sec-a One\n论点: t\n承接: c\n证据: e-1\n\n## glossary\n- term | | sec-a | one\n- term | | sec-a | two\n",
			wantLine: 11,
			wantMsg:  `"term" is used twice`,
		},
		{
			name:     "alias colliding with a term",
			doc:      head + "## sec-a One\n论点: t\n承接: c\n证据: e-1\n\n## glossary\n- term | | sec-a | def\n- other | term | sec-a | def\n",
			wantLine: 11,
			wantMsg:  `"term" is used twice`,
		},
		{
			name:     "malformed evidence token",
			doc:      head + "## sec-a One\n论点: t\n承接: c\n证据: e-1 e-2\n",
			wantLine: 7,
			wantMsg:  `ID "e-1 e-2" is malformed`,
		},
		{
			name:     "duplicate evidence ID within a section",
			doc:      head + "## sec-a One\n论点: t\n承接: c\n证据: e-1, e-1\n",
			wantLine: 7,
			wantMsg:  `lists ID "e-1" twice`,
		},
		{
			name:     "empty glossary entry",
			doc:      head + "## sec-a One\n论点: t\n承接: c\n证据: e-1\n\n## glossary\n- \n",
			wantLine: 10,
			wantMsg:  "empty glossary entry",
		},
		{
			name:     "no sections before glossary",
			doc:      "## questions\n- q\n\n## glossary\n- term | | sec-a | def\n",
			wantLine: 4,
			wantMsg:  "carries no sections",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.doc), tt.opts...)
			if err == nil {
				t.Fatal("Parse() succeeded, want a line-located error")
			}
			var pe *ParseError
			if !errors.As(err, &pe) {
				t.Fatalf("Parse() error = %v (%T), want a *ParseError", err, err)
			}
			if pe.Line != tt.wantLine {
				t.Fatalf("error line = %d, want %d (message: %s)", pe.Line, tt.wantLine, pe.Msg)
			}
			if !strings.Contains(pe.Msg, tt.wantMsg) {
				t.Fatalf("error message %q does not contain %q", pe.Msg, tt.wantMsg)
			}
		})
	}
}

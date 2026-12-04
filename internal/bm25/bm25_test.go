package bm25

import (
	"encoding/json"
	"math"
	"math/rand/v2"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"unicode"

	"github.com/dailz1/go-agent/tool"
)

type rankedTool struct {
	info              tool.ToolInfo
	name, description string
	score             float64
}

func tokenize(text string) []string        { return Tokenize(text) }
func toolCorpus(info tool.ToolInfo) string { return Corpus(info) }
func equalStrings(a, b []string) bool      { return slices.Equal(a, b) }

func rankTools(infos []tool.ToolInfo, tokens []string) []rankedTool {
	matches := rankOnce(infos, tokens, Tokenize)
	var ranked []rankedTool
	for _, match := range matches {
		info := infos[match.ordinal]
		ranked = append(ranked, rankedTool{info: info, name: info.Name, description: info.Description, score: match.score})
	}
	return ranked
}

func rankedNames(ranked []rankedTool) []string {
	names := make([]string, len(ranked))
	for i, r := range ranked {
		names[i] = r.name
	}
	return names
}

func TestTokenizeIdentifiersAndWords(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{"mcp style name", "github__create_issue", []string{"github", "create", "issue"}},
		{"camel case", "projectId", []string{"project", "id"}},
		{"acronym", "PDF", []string{"pdf"}},
		{"latin cjk latin", "pdf表单", []string{"pdf", "表单"}},
		{"three scripts", "mixed中文text", []string{"mixed", "中文", "text"}},
		{"single cjk", "中", []string{}},
		{"whitespace", "  spaced   out  ", []string{"spaced", "out"}},
		{"hyphen", "web-search", []string{"web", "search"}},
		{"glued uppercase", "WEBSEARCH", []string{"websearch"}},
		{"plural", "searches", []string{"search"}},
		{"empty", "", []string{}},
		{"repeated words keep repeats", "pdf pdf PDF", []string{"pdf", "pdf", "pdf"}},
		{"digits split on punctuation", "1.5", []string{"1", "5"}},
		{"stop words only", "the and a", []string{}},
		{"every stop word", "a an and are as at be by for from in is it of on or that the this to with", []string{}},
		{"lone combining mark", "\u0301", []string{}},
		{"nfc precomposed", "café", []string{"café"}},
		{"nfd decomposed", "cafe\u0301", []string{"cafe\u0301"}},
		{"non latin scripts keep case", "ПРИВЕТМир", []string{"приветмир"}},
		{"emoji separates", "pdf😀form", []string{"pdf", "form"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tokenize(tc.in); !equalStrings(got, tc.want) {
				t.Errorf("tokenize(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// IDs and PDFs are pinned as split: the acronym-plural loss is documented, not a bug.
func TestTokenizeBoundaryParity(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{"acronym then word", "HTTPServer", []string{"http", "server"}},
		{"digit then upper", "v2Client", []string{"v2", "client"}},
		{"stacked acronyms", "XMLHttpRequest", []string{"xml", "http", "request"}},
		{"acronym plural", "IDs", []string{"i", "ds"}},
		{"acronym plural pdf", "PDFs", []string{"pd", "fs"}},
		{"single upper before lower", "Ab", []string{"ab"}},
		{"lower before upper", "xBc", []string{"x", "bc"}},
		{"cjk latin boundary", "pdf表单", []string{"pdf", "表单"}},
		{"mixed scripts", "mixed中文text", []string{"mixed", "中文", "text"}},
		{"cjk then stop word", "中A", []string{}},
		{"stop word then cjk", "A中", []string{}},
		{"cjk then letter", "中B", []string{"b"}},
		{"cross cjk scripts share buffer", "漢カ", []string{"漢カ"}},
		{"combining kana splits cjk run", "か\u3099き", []string{}},
		{"precomposed kana", "がき", []string{"がき"}},
		{"hangul syllable pair", "가나", []string{"가나"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tokenize(tc.in)
			if !equalStrings(got, tc.want) {
				t.Errorf("tokenize(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if oracle := tokenizeRegexOracle(tc.in); !equalStrings(got, oracle) {
				t.Errorf("tokenize(%q) = %q, regex oracle = %q", tc.in, got, oracle)
			}
		})
	}
}

// Sampled equivalence only; the exact boundary cases are in TestTokenizeBoundaryParity.
func TestTokenizeSingleLoopParity(t *testing.T) {
	alphabet := []rune("aAbBzZ09 _-.,中汉かがカ한가\u0301\u0430\u0410αΑé")
	rng := rand.New(rand.NewPCG(31, 2026))
	for i := 0; i < 20000; i++ {
		runes := make([]rune, rng.IntN(80))
		for j := range runes {
			runes[j] = alphabet[rng.IntN(len(alphabet))]
		}
		in := string(runes)
		got, want := tokenize(in), tokenizeRegexOracle(in)
		if !equalStrings(got, want) {
			t.Fatalf("sample %d: tokenize(%q) = %q, regex oracle = %q", i, in, got, want)
		}
	}
}

func TestTokenizePluralRules(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"issues", "issue"},
		{"queries", "query"},
		{"searches", "search"},
		{"brushes", "brush"},
		{"classes", "class"},
		{"boxes", "box"},
		{"sizes", "siz"},
		{"cats", "cat"},
		{"glass", "glass"},
		{"status", "statu"},
		{"ties", "tie"},
		{"pies", "pie"},
		{"flies", "fly"},
		{"searching", "searching"},
		{"searched", "searched"},
		{"ies", "ies"},
		{"v2s", "v2s"},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			got := tokenize(tc.in)
			if len(got) != 1 || got[0] != tc.want {
				t.Errorf("tokenize(%q) = %q, want [%q]", tc.in, got, tc.want)
			}
		})
	}
}

// The zero-hit queries are the documented acronym-plural loss.
func TestRankToolsAcronymCaseMismatch(t *testing.T) {
	infos := []tool.ToolInfo{
		{Name: "lookup", Description: "generic", Parameters: tool.NewParameterSchema()},
		{Name: "a_tool", Description: "IDs", Parameters: tool.NewParameterSchema()},
		{Name: "b_tool", Description: "PDFs", Parameters: tool.NewParameterSchema()},
	}
	for query, wantTokens := range map[string][]string{
		"IDs":  {"i", "ds"},
		"PDFs": {"pd", "fs"},
		"ids":  {"ids"},
		"pdfs": {"pdf"},
	} {
		if got := tokenize(query); !equalStrings(got, wantTokens) {
			t.Errorf("tokenize(%q) = %q, want %q", query, got, wantTokens)
		}
	}
	cases := []struct {
		query string
		want  []string
	}{
		{"IDs", []string{"a_tool"}},
		{"PDFs", []string{"b_tool"}},
		{"ids", nil},
		{"pdfs", nil},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			if got := rankedNames(rankTools(infos, tokenize(tc.query))); !equalStrings(got, tc.want) {
				t.Errorf("rankTools(%q) = %q, want %q", tc.query, got, tc.want)
			}
		})
	}
}

// Scores mirror the worked example in docs/TOOLSEARCH-WALKTHROUGH.md.
func TestRankToolsPDFExample(t *testing.T) {
	infos := []tool.ToolInfo{
		{Name: "pdf_fill", Description: "Fill PDF forms", Parameters: tool.NewParameterSchema()},
		{Name: "pdf_flatten", Description: "Flatten PDF form fields", Parameters: tool.NewParameterSchema()},
		{Name: "weather", Description: "Weather lookup", Parameters: tool.NewParameterSchema()},
	}
	wantTokens := [][]string{
		{"pdf", "fill", "fill", "pdf", "form"},
		{"pdf", "flatten", "flatten", "pdf", "form", "field"},
		{"weather", "weather", "lookup"},
	}
	for i, info := range infos {
		if got := tokenize(toolCorpus(info)); !equalStrings(got, wantTokens[i]) {
			t.Errorf("tokens of %s = %q, want %q", info.Name, got, wantTokens[i])
		}
	}
	ranked := rankTools(infos, tokenize("pdf form"))
	if got := rankedNames(ranked); !equalStrings(got, []string{"pdf_fill", "pdf_flatten"}) {
		t.Fatalf("rankTools(pdf form) = %q, want [pdf_fill pdf_flatten]", got)
	}
	wantScores := []float64{1.090187545494, 1.019003640151}
	for i, want := range wantScores {
		if math.Abs(ranked[i].score-want) > 1e-9 {
			t.Errorf("%s score = %v, want %v", ranked[i].name, ranked[i].score, want)
		}
	}
}

func paramInfo(name, description string, props map[string]string) tool.ToolInfo {
	parameters := tool.NewParameterSchema()
	for p, d := range props {
		parameters.Properties[p] = tool.Param("string", d)
	}
	return tool.ToolInfo{Name: name, Description: description, Parameters: parameters}
}

func sameNames(got, want []string) bool {
	sorted := append([]string(nil), got...)
	slices.Sort(sorted)
	return equalStrings(sorted, want)
}

func TestToolCorpusFields(t *testing.T) {
	parameters := tool.NewParameterSchema()
	parameters.Description = "Root purpose"
	for _, name := range []string{"zeta", "eta", "theta", "delta", "alpha", "iota", "beta", "gamma"} {
		parameters.Properties[name] = tool.Param("string", "Property "+name)
	}
	parameters.Properties["empty"] = tool.Param("string", "")
	want := "tool\nTool description\nRoot purpose\nalpha\nProperty alpha\nbeta\nProperty beta\ndelta\nProperty delta\nempty\n\neta\nProperty eta\ngamma\nProperty gamma\niota\nProperty iota\ntheta\nProperty theta\nzeta\nProperty zeta\n"
	for i := 0; i < 20; i++ {
		if got := toolCorpus(tool.ToolInfo{Name: "tool", Description: "Tool description", Parameters: parameters}); got != want {
			t.Fatalf("toolCorpus = %q, want %q", got, want)
		}
	}

	noRoot := tool.NewParameterSchema()
	noRoot.Properties["p"] = tool.Param("string", "")
	if got, want := toolCorpus(tool.ToolInfo{Name: "n", Description: "d", Parameters: noRoot}), "n\nd\np\n\n"; got != want {
		t.Errorf("toolCorpus without root description = %q, want %q", got, want)
	}
}

func TestToolCorpusExcludedSchemaFields(t *testing.T) {
	parameters := tool.NewParameterSchema()
	parameters.Properties["top"] = tool.Property{
		Type:        "object",
		Description: "top_description",
		Properties:  map[string]tool.Property{"nested_name": {Type: "string", Description: "nested_inner"}},
		Items:       &tool.Property{Type: "string", Description: "items_description"},
	}
	parameters.Properties["list"] = tool.Property{
		Type:  "array",
		Items: &tool.Property{Type: "string", Description: "items_description2"},
		Enum:  []string{"enum_value"},
	}
	parameters.Properties["variant"] = tool.Property{
		AnyOf: []*tool.Property{{Type: "string", Description: "anyof_description"}, {Type: "string"}},
		OneOf: []*tool.Property{{Type: "string", Description: "prop_oneof"}},
		AllOf: []*tool.Property{{Type: "string", Description: "prop_allof"}},
	}
	parameters.Required = []string{"top", "ghost"}
	parameters.AnyOf = []*tool.Property{{Type: "object", Description: "root_anyof"}}
	parameters.OneOf = []*tool.Property{{Type: "object", Description: "root_oneof"}}
	parameters.AllOf = []*tool.Property{{Type: "object", Description: "root_allof"}}
	parameters.AdditionalPropertiesSchema = &tool.Property{Type: "string", Description: "additional_description"}
	parameters.Ref = "ref_target"
	parameters.Keywords = []tool.SchemaKeyword{{Name: "keyword_name", Value: json.RawMessage(`"keyword_value"`)}}
	corpus := toolCorpus(tool.ToolInfo{Name: "n", Description: "d", Parameters: parameters})
	for _, included := range []string{"top_description", "top", "list", "variant"} {
		if !strings.Contains(corpus, included) {
			t.Errorf("toolCorpus missing %q: %q", included, corpus)
		}
	}
	if got := strings.Count(corpus, "\ntop\n"); got != 1 {
		t.Errorf("property name top appears %d times as a line, want 1 (Required must not add tf): %q", got, corpus)
	}
	for _, excluded := range []string{"nested_name", "nested_inner", "items_description", "items_description2", "enum_value", "anyof_description", "prop_oneof", "prop_allof", "root_anyof", "root_oneof", "root_allof", "additional_description", "ref_target", "keyword_name", "keyword_value", "ghost"} {
		if strings.Contains(corpus, excluded) {
			t.Errorf("toolCorpus leaked %q: %q", excluded, corpus)
		}
	}
}

func recallCatalog() []tool.ToolInfo {
	infos := []tool.ToolInfo{
		paramInfo("github__create_issue", "Open a new issue in a repository", map[string]string{"owner": "", "repo": "", "title": ""}),
		paramInfo("github__list_pulls", "List pull requests", map[string]string{"owner": "", "repo": ""}),
		paramInfo("slack__post_message", "Send a message to a channel", map[string]string{"channel": "", "text": ""}),
		paramInfo("db_query", "Run a read-only SQL statement against the configured database", map[string]string{"projectId": "", "sql": ""}),
		paramInfo("db_migrate", "Apply pending schema migrations", map[string]string{"targetVersion": "", "dryRun": ""}),
		paramInfo("deploy", "Ship the current build to an environment", map[string]string{"env": "", "region": ""}),
		paramInfo("billing_export", "Export records", map[string]string{"format": "Include the invoice total"}),
	}
	astro := paramInfo("astro", "Compute positions", nil)
	astro.Parameters.Description = "astronomy ephemeris"
	return append(infos, astro)
}

func TestRankToolsRecall(t *testing.T) {
	infos := recallCatalog()
	cases := []struct {
		query string
		want  []string
	}{
		{"github", []string{"github__create_issue", "github__list_pulls"}},
		{"project id", []string{"db_query"}},
		{"invoice", []string{"billing_export"}},
		{"astronomy", []string{"astro"}},
		{"projectid", nil},
		{"dryrun", nil},
		{"WEBSEARCH", nil},
		{"unrelated", nil},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			if got := rankedNames(rankTools(infos, tokenize(tc.query))); !sameNames(got, tc.want) {
				t.Errorf("rankTools(%q) = %q, want %q", tc.query, got, tc.want)
			}
		})
	}
	if got := rankedNames(rankTools(infos, tokenize("dry run"))); len(got) == 0 || got[0] != "db_migrate" {
		t.Errorf("rankTools(dry run) = %q, want db_migrate first", got)
	}
}

func TestRankToolsDeterminism(t *testing.T) {
	schema := func(names []string) tool.ParameterSchema {
		parameters := tool.NewParameterSchema()
		for _, name := range names {
			parameters.Properties[name] = tool.Param("string", "")
		}
		return parameters
	}
	tool1 := func(name string, names []string) tool.ToolInfo {
		return tool.ToolInfo{Name: name, Description: "pdf form handler", Parameters: schema(names)}
	}
	order1 := []tool.ToolInfo{tool1("aaa", []string{"path", "output", "overwrite"}), tool1("bbb", []string{"path", "output", "overwrite"})}
	order2 := []tool.ToolInfo{tool1("bbb", []string{"overwrite", "output", "path"}), tool1("aaa", []string{"overwrite", "path", "output"})}
	if toolCorpus(order1[0]) != toolCorpus(order2[1]) || toolCorpus(order1[1]) != toolCorpus(order2[0]) {
		t.Fatal("toolCorpus depends on property insertion order")
	}
	for _, order := range [][]tool.ToolInfo{order1, order2} {
		if got := rankedNames(rankTools(order, tokenize("pdf form"))); !equalStrings(got, []string{"aaa", "bbb"}) {
			t.Errorf("tie order = %q, want aaa before bbb", got)
		}
	}
	// Map order can only leak through the integer inputs (tf, df, dl), which
	// then change the bits; the float sum follows the query's first-seen
	// token order, so bits are pinned per query order only (see
	// TestRankToolsQueryOrderBits).
	query := []string{"pdf", "form", "handler", "bbb"}
	a := rankTools(order1, query)
	b := rankTools(order2, query)
	deduped := rankTools(order1, []string{"pdf", "pdf", "form", "handler", "bbb"})
	if got := rankedNames(a); !equalStrings(got, []string{"bbb", "aaa"}) {
		t.Fatalf("order = %q, want bbb before aaa", got)
	}
	for i := range a {
		if math.Float64bits(a[i].score) != math.Float64bits(b[i].score) || math.Float64bits(a[i].score) != math.Float64bits(deduped[i].score) {
			t.Errorf("%s score differs across catalog order or query dedup: %v / %v / %v", a[i].name, a[i].score, b[i].score, deduped[i].score)
		}
	}
	if got := rankedNames(rankTools(order1, []string{"bbb", "handler", "form", "pdf"})); !equalStrings(got, rankedNames(a)) {
		t.Errorf("query first-seen order changed the ranking: %q vs %q", got, rankedNames(a))
	}
}

// TestRankToolsParameterLength verifies with the BM25 formula that property
// tokens count toward dl: the same description with 8 properties scores
// lower than with 1, by exactly the length term.
func TestRankToolsParameterLength(t *testing.T) {
	long := map[string]string{}
	for _, p := range []string{"p1", "p2", "p3", "p4", "p5", "p6", "p7", "p8"} {
		long[p] = ""
	}
	infos := []tool.ToolInfo{
		paramInfo("pdf_short", "Fill PDF form fields", map[string]string{"path": ""}),
		paramInfo("pdf_long", "Fill PDF form fields", long),
	}
	dl := []float64{7, 14}
	avgdl := (dl[0] + dl[1]) / 2
	const n, df = 2.0, 2.0
	idf := math.Log(1 + (n-df+0.5)/(df+0.5))
	expected := func(i int) float64 {
		score := 0.0
		for _, tf := range []float64{2, 1} {
			score += idf * tf * (bm25K1 + 1) / (tf + bm25K1*(1-bm25B+bm25B*dl[i]/avgdl))
		}
		return score
	}
	ranked := rankTools(infos, tokenize("pdf form"))
	if got := rankedNames(ranked); !equalStrings(got, []string{"pdf_short", "pdf_long"}) {
		t.Fatalf("order = %q, want short before long", got)
	}
	for i, want := range []float64{expected(0), expected(1)} {
		if math.Abs(ranked[i].score-want) > 1e-12 {
			t.Errorf("%s score = %v, want %v from dl=%v", ranked[i].name, ranked[i].score, want, dl[i])
		}
	}
}

// Floating-point addition is not associative, so the contract pins the bits
// only for a fixed query token order: reordering the query keeps the ranking
// and differs by rounding at most. tf 1,1,4 with dl = avgdl makes the three
// terms round differently per order.
func TestRankToolsQueryOrderBits(t *testing.T) {
	infos := []tool.ToolInfo{paramInfo("lookup", "alpha beta gamma gamma gamma gamma", nil)}
	first := rankTools(infos, []string{"alpha", "beta", "gamma"})
	for i := 0; i < 10; i++ {
		if got := rankTools(infos, []string{"alpha", "beta", "gamma"}); math.Float64bits(got[0].score) != math.Float64bits(first[0].score) {
			t.Fatalf("same query order produced different bits: %v vs %v", got[0].score, first[0].score)
		}
	}
	reordered := rankTools(infos, []string{"alpha", "gamma", "beta"})
	if len(reordered) != 1 || reordered[0].name != "lookup" {
		t.Fatalf("reordered query = %+v, want lookup", reordered)
	}
	if delta := math.Abs(reordered[0].score - first[0].score); delta > 1e-12 {
		t.Fatalf("reordered query moved the score by %v, want rounding-level difference only", delta)
	}
}

// rankToolsWithTokenizer is an independent scoring oracle with a selectable
// tokenizer. TestRankToolsWithTokenizerMatchesRankTools compares its scores
// and order with the production ranker.
func rankToolsWithTokenizer(infos []tool.ToolInfo, query []string, tok func(string) []string) []rankedTool {
	if len(infos) == 0 || len(query) == 0 {
		return nil
	}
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
		docs[i] = tok(toolCorpus(info))
		total += len(docs[i])
		m := make(map[string]int, len(docs[i]))
		for _, t := range docs[i] {
			m[t]++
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
			idf := math.Log(1 + (float64(len(infos))-float64(df[q])+0.5)/(float64(df[q])+0.5))
			score += idf * tf * (bm25K1 + 1) / (tf + bm25K1*(1-bm25B+bm25B*dl/avgdl))
		}
		if score <= 0 {
			continue
		}
		out = append(out, rankedTool{info: info, name: info.Name, description: info.Description, score: score})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score > out[j].score
		}
		return out[i].name < out[j].name
	})
	return out
}

func TestRankToolsWithTokenizerMatchesRankTools(t *testing.T) {
	for _, tc := range []struct {
		name  string
		infos []tool.ToolInfo
		query string
	}{
		{"benchmark catalog", benchmarkCatalog(200), "word value"},
		{"recall catalog", recallCatalog(), "github project id dry run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := tokenize(tc.query)
			want := rankTools(tc.infos, query)
			got := rankToolsWithTokenizer(tc.infos, query, tokenize)
			if len(got) != len(want) || len(want) == 0 {
				t.Fatalf("lengths %d vs %d, want equal and non-zero", len(got), len(want))
			}
			for i := range want {
				if got[i].name != want[i].name || math.Float64bits(got[i].score) != math.Float64bits(want[i].score) {
					t.Fatalf("%v vs %v at %d", got[i], want[i], i)
				}
			}
		})
	}
}

var (
	oracleCamelLower = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	oracleCamelUpper = regexp.MustCompile(`([A-Z]+)([A-Z][a-z])`)
)

// tokenizeRegexOracle is the reference for the single-pass boundary check:
// pi's two regex rewrites, then the same rune loop without the check.
func tokenizeRegexOracle(text string) []string {
	text = oracleCamelLower.ReplaceAllString(text, "$1 $2")
	text = oracleCamelUpper.ReplaceAllString(text, "$1 $2")
	tokens := []string{}
	cjk := []rune{}
	var word strings.Builder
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
	for _, r := range text {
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

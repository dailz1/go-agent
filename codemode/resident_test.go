package codemode

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/dailz1/go-agent/internal/bm25"
	"github.com/dailz1/go-agent/tool"
)

func residentNames(gen *generation) []string {
	out := make([]string, len(gen.tools))
	for i, desc := range gen.tools {
		out[i] = desc.Name
	}
	return out
}

func TestResidentToolsFillFirst(t *testing.T) {
	src := tool.NewRegistry()
	for _, name := range []string{"alpha", "beta", "gamma"} {
		src.MustRegister(&refreshTestTool{name: name, description: "purpose " + name})
	}
	resident := []string{"gamma", "alpha"}
	probe := discoveryFixture(t, src, Config{DescriptionBudget: 1 << 20}, WithResidentTools(resident...))
	gen := probe.owned.gen
	tailUnit := 0
	for _, entry := range gen.discovery {
		if entry.Name == "beta" {
			tailUnit = utf8.RuneCountInString(discoveryDeclaration(entry))
		}
	}
	budget := utf8.RuneCountInString(gen.description) - tailUnit
	m := discoveryFixture(t, src, Config{DescriptionBudget: budget}, WithResidentTools(resident...))
	desc := m.ToolInfo().Description
	if !strings.Contains(desc, "2 listed, 1 omitted") {
		t.Fatalf("an exact-fit budget must list only the resident set: %q", desc)
	}
	decls := m.owned.gen.docs.Declarations
	gamma, alpha := strings.Index(decls, `tools["gamma"]`), strings.Index(decls, `tools["alpha"]`)
	if gamma < 0 || alpha < 0 || gamma > alpha || strings.Contains(decls, `tools["beta"]`) {
		t.Fatalf("resident declarations must lead in the given order: %q", decls)
	}
	_, err := Connect(t.Context(), src, tool.NewRegistry(), Config{DescriptionBudget: budget - 1}, WithResidentTools(resident...))
	var budgetErr *descriptionBudgetError
	if !errors.As(err, &budgetErr) || !budgetErr.resident {
		t.Fatalf("one rune below the resident cost must fail Connect: %v", err)
	}
}

func TestResidentNeedCountsWide(t *testing.T) {
	const residents = 2048
	unit := strings.Repeat("x", 1<<20) + "\n"
	catalog := make([]DiscoveryTool, residents)
	rank := make(map[string]int, residents)
	for i := range catalog {
		name := fmt.Sprintf("tool%04d", i)
		catalog[i] = DiscoveryTool{Name: name, Declaration: unit}
		rank[name] = i
	}
	m := &CodeMode{residentRank: rank}
	need, ok := m.residentNeed("gen-1", catalog, 0, DefaultDescriptionBudget)
	perUnit := int64(utf8.RuneCountInString(discoveryDeclaration(DiscoveryTool{Name: "probe", Declaration: unit})))
	want := int64(residents) * perUnit
	if ok {
		t.Fatalf("a resident set of %d runes must not fit an %d-rune budget", want, DefaultDescriptionBudget)
	}
	if need < want {
		t.Fatalf("resident need = %d, want at least the unit total %d", need, want)
	}
}

func TestResidentOptionCopiesNamesAtCreation(t *testing.T) {
	src := tool.NewRegistry()
	for _, name := range []string{"big", "small"} {
		src.MustRegister(&refreshTestTool{name: name, description: "purpose " + name})
	}
	names := []string{"small"}
	opt := WithResidentTools(names...)
	names[0] = "big"
	first := discoveryFixture(t, src, Config{DescriptionBudget: 1 << 20}, opt)
	if got := residentNames(first.owned.gen); got[0] != "small" {
		t.Fatalf("a saved option must keep the names it was created with: %v", got)
	}
	second := discoveryFixture(t, src, Config{DescriptionBudget: 1 << 20}, opt)
	if got := residentNames(second.owned.gen); got[0] != "small" {
		t.Fatalf("reusing the option must keep the same resident names: %v", got)
	}
}

func TestResidentMissesReportReasons(t *testing.T) {
	wrapperName := DefaultToolName
	src := tool.NewRegistry()
	for _, name := range []string{"alpha", "beta", "filtered", wrapperName} {
		src.MustRegister(&refreshTestTool{name: name, description: "purpose " + name})
	}
	m := discoveryFixture(t, src, Config{},
		WithToolFilter("alpha", "beta", wrapperName, "ghost"),
		WithResidentTools("beta", "ghost", "ghost", "filtered", wrapperName))
	want := []ResidentMiss{
		{Name: "filtered", Reason: ResidentFiltered},
		{Name: "ghost", Reason: ResidentNotInSource},
		{Name: wrapperName, Reason: ResidentWrapper},
	}
	if got := m.ResidentMisses(); !slices.Equal(got, want) {
		t.Fatalf("resident misses = %+v, want %+v", got, want)
	}
	decls := m.owned.gen.docs.Declarations
	if !strings.Contains(decls, `tools["beta"]`) || strings.Contains(decls, `tools["filtered"]`) {
		t.Fatalf("only the resident name in the catalog may be inlined: %q", decls)
	}
	for _, name := range []string{"filtered", wrapperName} {
		if m.owned.gen.allowSet[name] {
			t.Fatalf("%q must stay out of the allow set", name)
		}
	}
	res := runScript(t, m.owned, fmt.Sprintf(`return [typeof tools.beta, typeof tools.filtered, typeof tools[%q]];`, wrapperName))
	if res.IsError() || res.Content != `["function","undefined","undefined"]` {
		t.Fatalf("script bindings = %s", res.Content)
	}
	src.MustRegister(&refreshTestTool{name: "ghost", description: "purpose ghost"})
	if err := m.Refresh(); err != nil {
		t.Fatalf("refresh after registering the missing name: %v", err)
	}
	want = []ResidentMiss{
		{Name: "filtered", Reason: ResidentFiltered},
		{Name: wrapperName, Reason: ResidentWrapper},
	}
	if got := m.ResidentMisses(); !slices.Equal(got, want) {
		t.Fatalf("misses after refresh = %+v, want %+v", got, want)
	}
	if !src.Unregister("ghost") {
		t.Fatal("the registered name must be gone before the failing refresh")
	}
	if err := src.Replace(&refreshTestTool{name: "beta", description: strings.Repeat("长", 9000)}); err != nil {
		t.Fatal(err)
	}
	if err := m.Refresh(); err == nil {
		t.Fatal("an oversized resident declaration must fail the refresh")
	}
	if got := m.ResidentMisses(); !slices.Equal(got, want) {
		t.Fatalf("a failed refresh must keep the published report: %+v", got)
	}
}

func TestResidentOrderSurvivesRefresh(t *testing.T) {
	src := tool.NewRegistry()
	for _, name := range []string{"alpha", "beta"} {
		src.MustRegister(&refreshTestTool{name: name, description: "purpose " + name})
	}
	m := discoveryFixture(t, src, Config{DescriptionBudget: 1 << 20}, WithResidentTools("beta", "late"))
	src.MustRegister(&refreshTestTool{name: "tail", description: "purpose tail"})
	src.MustRegister(&refreshTestTool{name: "late", description: "purpose late"})
	if err := m.Refresh(); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	want := []string{"beta", "late", "alpha", "tail"}
	if got := residentNames(m.owned.gen); !slices.Equal(got, want) {
		t.Fatalf("catalog order after refresh = %v, want %v", got, want)
	}
	res := runScript(t, m.owned, `return [listTools(0,2).items.map(t=>t.name), listTools(0,2).nextOffset, listTools(2,2).items.map(t=>t.name), listTools(2,2).nextOffset];`)
	if res.IsError() || res.Content != `[["beta","late"],2,["alpha","tail"],null]` {
		t.Fatalf("listTools pages = %s", res.Content)
	}
}

func TestResidentDuplicateKeepsFirstPosition(t *testing.T) {
	src := tool.NewRegistry()
	for _, name := range []string{"a", "b", "z"} {
		src.MustRegister(&refreshTestTool{name: name, description: "purpose " + name})
	}
	m := discoveryFixture(t, src, Config{DescriptionBudget: 1 << 20}, WithResidentTools("z", "b", "z"))
	if got, want := residentNames(m.owned.gen), []string{"z", "b", "a"}; !slices.Equal(got, want) {
		t.Fatalf("catalog order = %v, want %v", got, want)
	}
}

func TestResidentOverBudgetFails(t *testing.T) {
	src := tool.NewRegistry()
	src.MustRegister(&refreshTestTool{name: "long", description: strings.Repeat("长", 9000)})
	src.MustRegister(&refreshTestTool{name: "short", description: "purpose short"})
	var budget *descriptionBudgetError
	_, err := Connect(t.Context(), src, tool.NewRegistry(), Config{}, WithResidentTools("long"))
	if !errors.As(err, &budget) || !budget.resident || budget.headOnly || budget.limit != DefaultDescriptionBudget {
		t.Fatalf("a resident set over the budget must fail Connect with the resident error: %v", err)
	}
	if !strings.Contains(err.Error(), "codemode resident tools need") {
		t.Fatalf("resident budget message = %v", err)
	}
	control, err := Connect(t.Context(), src, tool.NewRegistry(), Config{})
	if err != nil {
		t.Fatalf("without the option the long declaration is omitted, not an error: %v", err)
	}
	control.Close()

	src2 := tool.NewRegistry()
	src2.MustRegister(&refreshTestTool{name: "core", description: "purpose core"})
	src2.MustRegister(&refreshTestTool{name: "other", description: "purpose other"})
	var mu sync.Mutex
	var events []CallEvent
	m := discoveryFixture(t, src2, Config{}, WithResidentTools("core"),
		WithCallObserver(func(e CallEvent) {
			mu.Lock()
			events = append(events, e)
			mu.Unlock()
		}))
	version, old := m.CatalogVersion(), m.owned
	if err := src2.Replace(&refreshTestTool{name: "core", description: strings.Repeat("长", 9000)}); err != nil {
		t.Fatal(err)
	}
	budget = nil
	if err := m.Refresh(); !errors.As(err, &budget) || !budget.resident {
		t.Fatalf("manual Refresh must return the resident budget error: %v", err)
	}
	if m.CatalogVersion() != version || m.owned != old {
		t.Fatal("a failed refresh changed the published catalog")
	}
	m.runAutoRefresh()
	m.Close()
	mu.Lock()
	defer mu.Unlock()
	failures := 0
	for _, e := range events {
		if e.State != CallRefreshFailed {
			continue
		}
		failures++
		if e.Note != "catalog exceeds DescriptionBudget" || e.Tool != m.Name() {
			t.Fatalf("refresh failure event = %+v", e)
		}
	}
	if failures != 1 {
		t.Fatalf("only the auto-refresh path may emit the budget note, got %d: %+v", failures, events)
	}
}

func TestResidentKeepsOmittedTailCallable(t *testing.T) {
	src := tool.NewRegistry()
	long := &refreshTestTool{name: "long", description: strings.Repeat("needle ", 1300), result: "long-done", approval: true}
	src.MustRegister(&refreshTestTool{name: "core", description: "purpose core", result: "core-done"})
	src.MustRegister(long)
	src.MustRegister(&refreshTestTool{name: "short", description: "purpose short", result: "short-done"})
	m := discoveryFixture(t, src, Config{DescriptionBudget: 3000},
		WithResidentTools("core"),
		WithApproval(func(tool.ToolInfo, json.RawMessage) bool { return true }))
	if !strings.Contains(m.ToolInfo().Description, "2 listed, 1 omitted") {
		t.Fatalf("the resident and the short tail must be listed, the long one omitted: %q", m.ToolInfo().Description)
	}
	decls := m.owned.gen.docs.Declarations
	if !strings.Contains(decls, `tools["core"]`) || !strings.Contains(decls, `tools["short"]`) || strings.Contains(decls, `tools["long"]`) {
		t.Fatalf("declarations = %q", decls)
	}
	res := runScript(t, m.owned, `const d = describeTool("long"); return [d.declaration.length > 0, (await tools.long({})).value];`)
	if res.IsError() || res.Content != `[true,"long-done"]` || long.calls.Load() != 1 {
		t.Fatalf("an omitted tool must stay describable and callable: %s (calls=%d)", res.Content, long.calls.Load())
	}
}

func TestResidentKeepsSearchRanking(t *testing.T) {
	var f struct {
		Tools   []tool.ToolInfo
		Queries []struct {
			Query string
			Limit int
			Want  []string
		}
	}
	raw, err := os.ReadFile("testdata/discovery_rank.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	src := tool.NewRegistry()
	for _, info := range f.Tools {
		src.MustRegister(&backgroundHost{info: info})
	}
	q, err := json.Marshal(f.Queries)
	if err != nil {
		t.Fatal(err)
	}
	code := fmt.Sprintf(`return %s.map(q => searchTools(q.Query,q.Limit).map(x => x.name));`, q)
	opts := []Option{WithToolFilter("alpha", "lookup", "zeta"), WithResidentTools("zeta")}
	cfg := Config{DescriptionBudget: 1 << 20}
	m := discoveryFixture(t, src, cfg, opts...)
	sub := discoveryFixture(t, src, cfg, append(opts, WithExecutor(&SubprocessExecutor{}))...)
	for name, mode := range map[string]*CodeMode{"goja": m, "subprocess": sub} {
		if !strings.Contains(mode.ToolInfo().Description, `tools["zeta"]`) {
			t.Fatalf("%s: the resident set must be listed before ranking is compared", name)
		}
	}
	res := runScript(t, m.owned, code)
	if res.IsError() {
		t.Fatal(res.Content)
	}
	req := RunRequest{Source: code, Generation: sub.CatalogVersion(), Tools: sub.owned.gen.tools, Limits: Limits{
		SourceBytes: 65536, OutputBytes: 65536, ProjectionDepth: 32, ProjectionElements: 10000,
	}}
	body := subprocessInit(req, DefaultGuestMemory, true, sub.owned.gen.searchCorpus)
	hello, init := captureDiscoveryInit(t, req.Generation, body)
	guest := replayDiscoveryInit(t, req.Generation, hello, init)
	for _, tc := range []struct{ name, value string }{{"goja", res.Content}, {"guest", guest}} {
		var ranking [][]string
		if err := json.Unmarshal([]byte(tc.value), &ranking); err != nil || len(ranking) != len(f.Queries) {
			t.Fatalf("%s: ranking %s: %v", tc.name, tc.value, err)
		}
		for i, query := range f.Queries {
			if !slices.Equal(ranking[i], query.Want) {
				t.Errorf("%s query %q: got %v, want %v", tc.name, query.Query, ranking[i], query.Want)
			}
		}
	}
}

func TestResidentKeepsCorpusAlignment(t *testing.T) {
	src := tool.NewRegistry()
	for _, name := range []string{"alpha", "beta", "delta", "gamma"} {
		src.MustRegister(&refreshTestTool{name: name, description: "purpose " + name})
	}
	m := discoveryFixture(t, src, Config{DescriptionBudget: 1 << 20},
		WithResidentTools("gamma", "alpha"), WithExecutor(&SubprocessExecutor{}))
	gen := m.owned.gen
	if len(gen.searchCorpus) != len(gen.tools) {
		t.Fatalf("corpus has %d entries for %d tools", len(gen.searchCorpus), len(gen.tools))
	}
	infos := make(map[string]tool.ToolInfo, len(src.List()))
	for _, info := range src.List() {
		infos[info.Name] = info
	}
	for i, desc := range gen.tools {
		if gen.discovery[i].Name != desc.Name {
			t.Fatalf("catalog %d is %q, descriptor %d is %q", i, gen.discovery[i].Name, i, desc.Name)
		}
		if want := jsonText(bm25.Corpus(infos[desc.Name])); gen.searchCorpus[i] != want {
			t.Fatalf("corpus %d belongs to %q, want the text of %q", i, desc.Name, desc.Name)
		}
	}
}

func TestResidentEmptyAndLegacyControls(t *testing.T) {
	src := tool.NewRegistry()
	for _, name := range []string{"alpha", "beta", "gamma"} {
		src.MustRegister(&refreshTestTool{name: name, description: "purpose " + name})
	}
	empty := discoveryFixture(t, src, Config{DescriptionBudget: 1 << 20}, WithResidentTools())
	if got, want := residentNames(empty.owned.gen), []string{"alpha", "beta", "gamma"}; !slices.Equal(got, want) || len(empty.ResidentMisses()) != 0 {
		t.Fatalf("an empty resident list must keep name order and report nothing: %v, %+v", got, empty.ResidentMisses())
	}
	armed := discoveryFixture(t, src, Config{DescriptionBudget: 1 << 20}, WithResidentTools("gamma"))
	if got := residentNames(armed.owned.gen); got[0] != "gamma" {
		t.Fatalf("the option must change the order before the reset is asserted: %v", got)
	}
	reset := discoveryFixture(t, src, Config{DescriptionBudget: 1 << 20}, WithResidentTools("gamma"), WithResidentTools())
	if got, want := residentNames(reset.owned.gen), []string{"alpha", "beta", "gamma"}; !slices.Equal(got, want) || len(reset.ResidentMisses()) != 0 {
		t.Fatalf("a later empty list must clear the resident order: %v, %+v", got, reset.ResidentMisses())
	}
	recorder := &discoveryBatchRecorder{Executor: NewGojaExecutor()}
	legacy := &discoveryStaticEmbed{Executor: recorder}
	lm := discoveryFixture(t, src, Config{}, WithExecutor(legacy), WithResidentTools("ghost", "gamma"))
	if got, want := lm.ResidentMisses(), []ResidentMiss{{Name: "ghost", Reason: ResidentNotInSource}}; !slices.Equal(got, want) {
		t.Fatalf("legacy misses = %+v, want %+v", got, want)
	}
	if got, want := recorder.batches, [][]string{{"alpha", "beta", "gamma"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("a legacy executor must render the source order in one batch: %v", got)
	}
	cost := utf8.RuneCountInString(lm.ToolInfo().Description)
	exposed := tool.NewRegistry()
	_, err := Connect(t.Context(), src, exposed, Config{DescriptionBudget: cost - 1},
		WithExecutor(&discoveryStaticEmbed{Executor: NewGojaExecutor()}), WithResidentTools("ghost", "gamma"))
	var budgetErr *descriptionBudgetError
	if !errors.As(err, &budgetErr) || budgetErr.resident || budgetErr.headOnly {
		t.Fatalf("a legacy executor must keep its full-catalog budget error with residents set: %v", err)
	}
	if len(exposed.List()) != 0 {
		t.Fatal("a failed Connect must register nothing")
	}
}

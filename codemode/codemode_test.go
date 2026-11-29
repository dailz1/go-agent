package codemode

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dailz1/go-agent/tool"
)

type listIssuesTool struct{}

func (t *listIssuesTool) Info() tool.ToolInfo {
	ps := tool.NewParameterSchema()
	ps.Properties["projectId"] = tool.Property{Type: "string"}
	ps.Required = []string{"projectId"}
	return tool.ToolInfo{Name: "listIssues", Description: "lists issues for a project", Parameters: ps}
}

func (t *listIssuesTool) Execute(_ context.Context, args json.RawMessage) (*tool.ToolResult, error) {
	var in struct {
		ProjectID string `json:"projectId"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return tool.NewErrorResult("bad args"), nil
	}
	items := []map[string]string{{"status": "closed"}}
	if in.ProjectID == "P1" {
		items = []map[string]string{{"status": "open"}, {"status": "closed"}}
	}
	return tool.NewDataResult("found issues", map[string]any{"items": items})
}

type applyTagTool struct{ calls int }

func (t *applyTagTool) Info() tool.ToolInfo {
	ps := tool.NewParameterSchema()
	ps.Properties["projectId"] = tool.Property{Type: "string"}
	ps.Properties["tag"] = tool.Property{Type: "string"}
	ps.Required = []string{"projectId", "tag"}
	return tool.ToolInfo{Name: "applyTag", Parameters: ps, RequiresApproval: true}
}

func (t *applyTagTool) Execute(_ context.Context, _ json.RawMessage) (*tool.ToolResult, error) {
	t.calls++
	return tool.NewTextResult("tagged"), nil
}

func setupPair(t *testing.T, apply *applyTagTool, opts ...Option) (*CodeMode, *tool.Registry, *runCodeTool) {
	t.Helper()
	source := tool.NewRegistry()
	model := tool.NewRegistry()
	if err := source.Register(&listIssuesTool{}); err != nil {
		t.Fatalf("register listIssues: %v", err)
	}
	if err := source.Register(apply); err != nil {
		t.Fatalf("register applyTag: %v", err)
	}
	m, err := Connect(context.Background(), source, model, Config{}, opts...)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(m.Close)
	current, ok := model.Get(m.name)
	if !ok {
		t.Fatalf("run_code not registered")
	}
	wrapper, ok := current.(*runCodeTool)
	if !ok {
		t.Fatalf("model registry entry is not the run_code wrapper")
	}
	return m, model, wrapper
}

func runScript(t *testing.T, wrapper *runCodeTool, code string) *tool.ToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	args, _ := json.Marshal(map[string]string{"code": code, "catalog_version": wrapper.gen.version})
	res, err := wrapper.Execute(ctx, args)
	if err != nil {
		t.Fatalf("execute returned hard error: %v", err)
	}
	return res
}

func TestEndToEndScriptFlow(t *testing.T) {
	apply := &applyTagTool{}
	var approvals []string
	var mu = make(chan struct{}, 1)
	m, model, wrapper := setupPair(t, apply, WithApproval(func(info tool.ToolInfo, _ json.RawMessage) bool {
		mu <- struct{}{}
		approvals = append(approvals, info.Name)
		<-mu
		return true
	}))
	if n := len(model.List()); n != 1 {
		t.Fatalf("model registry must expose only run_code, got %d tools", n)
	}
	// The catalog the model actually sees: purpose lines for described
	// tools, the quoted-name fallback for undescribed ones, within budget.
	desc := wrapper.gen.description
	if !strings.Contains(desc, "// lists issues for a project") {
		t.Fatalf("run_code description missing listIssues purpose: %q", desc)
	}
	if !strings.Contains(desc, `tools["listIssues"](`) {
		t.Fatalf("run_code description missing listIssues signature: %q", desc)
	}
	if !strings.Contains(desc, "// \"applyTag\"") {
		t.Fatalf("run_code description missing applyTag name fallback: %q", desc)
	}
	if n := len([]rune(desc)); n > 4096 {
		t.Fatalf("run_code description over default budget: %d runes", n)
	}
	res := runScript(t, wrapper, `const r1 = await tools["listIssues"]({projectId: "P1"});
const open = r1.value.items.filter(i => i.status === "open").length;
if (open > 0) { await tools["applyTag"]({projectId: "P1", tag: "needs-triage"}); }
return [{projectId: "P1", open}];`)
	if res.IsError() {
		t.Fatalf("expected success, got error result: %s", res.Content)
	}
	if !strings.Contains(res.Content, `"open":1`) {
		t.Fatalf("content missing summary: %s", res.Content)
	}
	if res.Data != nil {
		t.Fatalf("outer Data must stay nil (D11.2), got %s", res.Data)
	}
	if len(res.Images) != 0 {
		t.Fatalf("no images expected")
	}
	if apply.calls != 1 {
		t.Fatalf("applyTag executed %d times, want 1", apply.calls)
	}
	if len(approvals) != 1 || approvals[0] != "applyTag" {
		t.Fatalf("nested approvals = %v, want [applyTag]", approvals)
	}
	_ = m
}

func TestEndToEndDenialCatch(t *testing.T) {
	apply := &applyTagTool{}
	m, _, wrapper := setupPair(t, apply, WithApproval(func(tool.ToolInfo, json.RawMessage) bool { return false }))
	res := runScript(t, wrapper, `try {
  await tools["applyTag"]({projectId: "P1", tag: "x"});
  return "unexpected success";
} catch (e) {
  if (e.kind !== "denied") { return "wrong kind: " + e.kind; }
  return "caught " + e.kind;
}`)
	if res.IsError() {
		t.Fatalf("denial must be catchable, got error: %s", res.Content)
	}
	if !strings.Contains(res.Content, "caught denied") {
		t.Fatalf("unexpected content: %s", res.Content)
	}
	if apply.calls != 0 {
		t.Fatalf("denied tool must not execute, calls=%d", apply.calls)
	}
	_ = m
}

func TestStaleCatalogVersionRejected(t *testing.T) {
	apply := &applyTagTool{}
	m, _, wrapper := setupPair(t, apply)
	args, _ := json.Marshal(map[string]string{"code": "return 1;", "catalog_version": "gen-999"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := wrapper.Execute(ctx, args)
	if err != nil {
		t.Fatalf("hard error: %v", err)
	}
	if !res.IsError() {
		t.Fatalf("stale version must be rejected")
	}
	if strings.Contains(res.Content, "tools[") || strings.Contains(res.Content, "gen-2") {
		t.Fatalf("stale rejection must not carry another generation's declarations: %s", res.Content)
	}
	// refresh publishes a new generation; the old wrapper keeps its own version
	if err := m.Refresh(); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	res2, _ := wrapper.Execute(ctx, args)
	if !res2.IsError() {
		t.Fatalf("old wrapper must still reject the stale version after refresh")
	}
}

func TestScriptErrorSoft(t *testing.T) {
	apply := &applyTagTool{}
	m, _, wrapper := setupPair(t, apply)
	res := runScript(t, wrapper, `throw new Error("boom")`)
	if !res.IsError() {
		t.Fatalf("script error must be a soft error result")
	}
	if !strings.Contains(res.Content, "boom") {
		t.Fatalf("error message missing: %s", res.Content)
	}
	_ = m
}

func TestEncodingFailure(t *testing.T) {
	apply := &applyTagTool{}
	m, _, wrapper := setupPair(t, apply)
	res := runScript(t, wrapper, `return {fn: function() {}}`)
	if !res.IsError() {
		t.Fatalf("function in result must fail encoding")
	}
	if !strings.Contains(res.Content, "function") {
		t.Fatalf("unexpected message: %s", res.Content)
	}
	_ = m
}

func TestUnawaitedCalls(t *testing.T) {
	apply := &applyTagTool{}
	m, _, wrapper := setupPair(t, apply, WithApproval(func(tool.ToolInfo, json.RawMessage) bool { return true }))
	res := runScript(t, wrapper, `tools["listIssues"]({projectId: "P1"}); return "done"`)
	if !res.IsError() {
		t.Fatalf("unawaited admitted call must terminate the run with an error result")
	}
	_ = m
}

func TestOuterDataAndOutputHelper(t *testing.T) {
	apply := &applyTagTool{}
	m, _, wrapper := setupPair(t, apply)
	res := runScript(t, wrapper, `return output({a: 1});`)
	if res.IsError() {
		t.Fatalf("output helper failed: %s", res.Content)
	}
	if !strings.Contains(res.Content, `"a":1`) {
		t.Fatalf("content: %s", res.Content)
	}
	_ = m
}

func TestWallClockTimeout(t *testing.T) {
	apply := &applyTagTool{}
	source := tool.NewRegistry()
	model := tool.NewRegistry()
	if err := source.Register(&listIssuesTool{}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := source.Register(apply); err != nil {
		t.Fatalf("register: %v", err)
	}
	m, err := Connect(context.Background(), source, model, Config{WallClock: 200 * time.Millisecond, VMExitTimeout: 300 * time.Millisecond, HostDrainTimeout: 300 * time.Millisecond},
		WithApproval(func(tool.ToolInfo, json.RawMessage) bool { return true }))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(m.Close)
	current, _ := model.Get(m.name)
	wrapper := current.(*runCodeTool)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	args, _ := json.Marshal(map[string]string{"code": `await new Promise(() => {}); return 1;`, "catalog_version": wrapper.gen.version})
	start := time.Now()
	res, err := wrapper.Execute(ctx, args)
	if err != nil {
		t.Fatalf("hard error: %v", err)
	}
	if !res.IsError() || !strings.Contains(res.Content, "timeout") {
		t.Fatalf("expected timeout soft error, got: %s", res.Content)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("timeout response took too long: %v", elapsed)
	}
}

func TestMaxCallsTerminal(t *testing.T) {
	apply := &applyTagTool{}
	source := tool.NewRegistry()
	model := tool.NewRegistry()
	if err := source.Register(&listIssuesTool{}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := source.Register(apply); err != nil {
		t.Fatalf("register: %v", err)
	}
	m, err := Connect(context.Background(), source, model, Config{MaxCalls: 4},
		WithApproval(func(tool.ToolInfo, json.RawMessage) bool { return true }))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(m.Close)
	current, _ := model.Get(m.name)
	wrapper := current.(*runCodeTool)
	res := runScript(t, wrapper, `for (let i = 0; i < 20; i++) { await tools["listIssues"]({projectId: "P1"}); } return "ok"`)
	if !res.IsError() || !strings.Contains(res.Content, "call_limit") {
		t.Fatalf("expected call_limit soft error, got: %s", res.Content)
	}
}

func TestRefreshGenerations(t *testing.T) {
	apply := &applyTagTool{}
	m, model, wrapper := setupPair(t, apply)
	v1 := wrapper.gen.version
	if err := m.Refresh(); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	current, _ := model.Get(m.name)
	wrapper2 := current.(*runCodeTool)
	if wrapper2.gen.version == v1 {
		t.Fatalf("refresh must publish a new generation")
	}
	if v1 != wrapper.gen.version {
		t.Fatalf("old wrapper must keep its own generation")
	}
	// script via old wrapper still works with the old catalog
	res := runScript(t, wrapper, `const r = await tools["listIssues"]({projectId: "P1"}); return r.value.items.length;`)
	if res.IsError() {
		t.Fatalf("old generation execution failed: %s", res.Content)
	}
	// a tool added after g1 is not even bound in g1's tools object; the
	// call must fail inside the script and the tool must never execute
	genericCalls := 0
	_ = genericCalls
	res2 := runScript(t, wrapper, `try { await tools["newTool"]({}); return "bad"; } catch (e) { return "caught " + (e.kind || e.name); }`)
	if !strings.Contains(res2.Content, "caught") {
		t.Fatalf("g1 must not reach g2-only tools: %s", res2.Content)
	}
	if strings.Contains(res2.Content, "ok") {
		t.Fatalf("newTool executed under g1: %s", res2.Content)
	}
}

func source2Register(t *testing.T, m *CodeMode, name string) *tool.Registry {
	t.Helper()
	ps := tool.NewParameterSchema()
	if err := m.source.Register(&genericTool{name: name, params: ps}); err != nil {
		t.Fatalf("register %s: %v", name, err)
	}
	return m.source
}

type genericTool struct {
	name   string
	params tool.ParameterSchema
}

func (t *genericTool) Info() tool.ToolInfo { return tool.ToolInfo{Name: t.name, Parameters: t.params} }

func (t *genericTool) Execute(_ context.Context, _ json.RawMessage) (*tool.ToolResult, error) {
	return tool.NewTextResult("ok"), nil
}

// cjkTool carries a mutable description with an integer property, so every
// generation built from it includes one schema note. The name exercises a
// non-ASCII tool name end to end.
type cjkTool struct {
	desc  string
	calls int
}

func (t *cjkTool) Info() tool.ToolInfo {
	ps := tool.NewParameterSchema()
	ps.Properties["q"] = tool.Property{Type: "integer"}
	ps.Required = []string{"q"}
	// The string-typed index signature conflicts with the number-typed q,
	// so every generation built from this tool carries one schema note and
	// one schema diagnostic.
	ps.AdditionalPropertiesSchema = &tool.Property{Type: "string"}
	return tool.ToolInfo{Name: "查数据", Description: t.desc, Parameters: ps}
}

func (t *cjkTool) Execute(_ context.Context, _ json.RawMessage) (*tool.ToolResult, error) {
	t.calls++
	return tool.NewTextResult("ok"), nil
}

func connectCjk(t *testing.T, budget int) (*CodeMode, *runCodeTool, error) {
	t.Helper()
	source := tool.NewRegistry()
	model := tool.NewRegistry()
	if err := source.Register(&cjkTool{desc: "查询数据库并返回结果，包含😀表情与中文说明。"}); err != nil {
		t.Fatalf("register cjk tool: %v", err)
	}
	m, err := Connect(context.Background(), source, model, Config{DescriptionBudget: budget})
	if err != nil {
		return nil, nil, err
	}
	t.Cleanup(m.Close)
	current, ok := model.Get(m.Name())
	if !ok {
		t.Fatalf("run_code not registered")
	}
	return m, current.(*runCodeTool), nil
}

func TestDescriptionBudgetBoundary(t *testing.T) {
	// Learn the exact assembled rune count with a budget that cannot fail.
	_, big, err := connectCjk(t, 1<<20)
	if err != nil {
		t.Fatalf("connect with a large budget: %v", err)
	}
	desc := big.gen.description
	// The assembled string must actually carry the fields under test: the
	// purpose line, the signature (the index signature makes the declared
	// type carry the diagnostic-producing construct), the integer schema
	// note, the diagnostic count summary and fragments of the fixed
	// preamble. Both degradation channels and the fixed text land inside
	// the budget that the boundary below exercises.
	if len(big.gen.docs.Diagnostics) == 0 {
		t.Fatalf("reference pool must produce schema diagnostics, got %v", big.gen.docs.Diagnostics)
	}
	for _, want := range []string{
		"// 查询数据库并返回结果，包含😀表情与中文说明。",
		`tools["查数据"](args: { "q": number; [k: string]: string; }): Promise<ToolValue>`,
		"Declaration notes:",
		"integer",
		"1 schema constructs are degraded",
		"Executes a JavaScript (ECMAScript subset; no Node APIs) script against the business tools",
		"Declarations follow.",
	} {
		if !strings.Contains(desc, want) {
			t.Fatalf("assembled description missing %q: %q", want, desc)
		}
	}
	r := len([]rune(desc))
	if r >= 4096 {
		t.Fatalf("reference pool must fit the default budget, got %d runes", r)
	}
	// A budget exactly equal to the assembled size succeeds (the check is
	// strictly greater-than); one rune under fails hard.
	_, eq, err := connectCjk(t, r)
	if err != nil {
		t.Fatalf("budget equal to the assembled size must succeed: %v", err)
	}
	if len([]rune(eq.gen.description)) != r {
		t.Fatalf("assembled description must be identical across fresh connects")
	}
	_, _, err = connectCjk(t, r-1)
	if err == nil {
		t.Fatalf("budget one rune under the assembled size must fail")
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("needs %d runes, over the %d-rune budget", r, r-1)) ||
		!strings.Contains(err.Error(), "WithToolFilter") {
		t.Fatalf("budget error must name size, budget and host levers: %v", err)
	}
}

func TestConnectBudgetOverflowAndLevers(t *testing.T) {
	long := strings.Repeat("用途", 5000) // 10000 runes
	source := tool.NewRegistry()
	model := tool.NewRegistry()
	if err := source.Register(&cjkTool{desc: long}); err != nil {
		t.Fatalf("register: %v", err)
	}
	// Reference connect with a large budget: both connects are fresh gen-1
	// over the same pool, so the assembled strings are identical and the
	// reported total can be pinned exactly. The total exceeds the raw
	// description text because the fixed preamble and notes also count.
	refModel := tool.NewRegistry()
	mRef, err := Connect(context.Background(), source, refModel, Config{DescriptionBudget: 20000})
	if err != nil {
		t.Fatalf("reference connect: %v", err)
	}
	t.Cleanup(mRef.Close)
	cur, _ := refModel.Get(mRef.Name())
	wrapper2 := cur.(*runCodeTool)
	if !strings.Contains(wrapper2.gen.description, "// "+long+"\n") {
		t.Fatalf("description must carry the full purpose line, got %d runes", len([]rune(wrapper2.gen.description)))
	}
	total := len([]rune(wrapper2.gen.description))
	if total <= 10000 {
		t.Fatalf("assembled description must exceed the raw description text, got %d runes", total)
	}

	m, err := Connect(context.Background(), source, model, Config{})
	if err == nil {
		m.Close()
		t.Fatalf("default budget must reject a 10000-rune description")
	}
	msg := err.Error()
	for _, want := range []string{fmt.Sprintf("needs %d runes", total), "over the 4096-rune budget", "WithToolFilter", "DescriptionBudget"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error must mention %q: %v", want, err)
		}
	}
	if n := len(model.List()); n != 0 {
		t.Fatalf("failed connect must register nothing, got %d entries", n)
	}

	// WithToolFilter keeps the short tool only: catalog and allow-set both
	// exclude the long one.
	source3 := tool.NewRegistry()
	model3 := tool.NewRegistry()
	longTool := &cjkTool{desc: long}
	if err := source3.Register(longTool); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := source3.Register(&listIssuesTool{}); err != nil {
		t.Fatalf("register short: %v", err)
	}
	m3, err := Connect(context.Background(), source3, model3, Config{}, WithToolFilter("listIssues"))
	if err != nil {
		t.Fatalf("filtered connect must succeed: %v", err)
	}
	t.Cleanup(m3.Close)
	current3, _ := model3.Get(m3.Name())
	wrapper3 := current3.(*runCodeTool)
	if strings.Contains(wrapper3.gen.description, "查数据") {
		t.Fatalf("filtered catalog must exclude the long tool")
	}
	if !strings.Contains(wrapper3.gen.description, "// lists issues for a project") {
		t.Fatalf("filtered catalog must keep the short tool's purpose")
	}
	res := runScript(t, wrapper3, `return (await tools["listIssues"]({projectId: "P1"})).value.items.length;`)
	if res.IsError() {
		t.Fatalf("filtered allow-set must still call the short tool: %s", res.Content)
	}
	// The catalog counts exactly one exposed tool, and the filtered-out
	// tool is unreachable from the script: its name resolves to no function
	// and the tool never executes.
	if !strings.Contains(wrapper3.gen.description, "Tools exposed: 1.") {
		t.Fatalf("filtered catalog must expose exactly one tool: %q", wrapper3.gen.description)
	}
	res2 := runScript(t, wrapper3, `try { return await tools["查数据"]({q: 1}); } catch (e) { return "caught"; }`)
	if res2.IsError() || !strings.Contains(res2.Content, "caught") {
		t.Fatalf("filtered-out tool must be unreachable: %s", res2.Content)
	}
	if longTool.calls != 0 {
		t.Fatalf("filtered-out tool must never execute, got %d calls", longTool.calls)
	}
}

func TestRefreshBudgetOverflowKeepsOldGeneration(t *testing.T) {
	source := tool.NewRegistry()
	model := tool.NewRegistry()
	if err := source.Register(&cjkTool{desc: "短用途"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	m, err := Connect(context.Background(), source, model, Config{})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(m.Close)
	current, _ := model.Get(m.Name())
	wrapper := current.(*runCodeTool)
	before, vBefore := wrapper.gen.description, wrapper.gen.version

	// Same name and schema, now a description that cannot fit: refresh
	// must fail before publication and keep the old generation.
	if err := source.Replace(&cjkTool{desc: strings.Repeat("长", 5000)}); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if err := m.Refresh(); err == nil {
		t.Fatalf("refresh must fail over budget")
	} else if !strings.Contains(err.Error(), "over the 4096-rune budget") {
		t.Fatalf("refresh error must name the budget: %v", err)
	}
	current2, _ := model.Get(m.Name())
	if wrapper2, ok := current2.(*runCodeTool); !ok || wrapper2 != wrapper {
		t.Fatalf("failed refresh must keep the published wrapper")
	}
	if wrapper.gen.version != vBefore || wrapper.gen.description != before {
		t.Fatalf("old wrapper must keep its published generation")
	}
	res := runScript(t, wrapper, `return (await tools["查数据"]({q: 1})).value;`)
	if res.IsError() {
		t.Fatalf("old wrapper must still run after a failed refresh: %s", res.Content)
	}
}

func TestRefreshDescriptionOnlyUpdate(t *testing.T) {
	source := tool.NewRegistry()
	model := tool.NewRegistry()
	if err := source.Register(&cjkTool{desc: "第一版用途"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	m, err := Connect(context.Background(), source, model, Config{})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(m.Close)
	current, _ := model.Get(m.Name())
	wrapper := current.(*runCodeTool)
	oldDesc, oldVer := wrapper.gen.description, wrapper.gen.version

	// Same name, same schema, new description only. The old wrapper calls
	// the live tool without catalog_stale: the fingerprint covers only the
	// parameter schema (a schema change, by contrast, rejects calls as
	// catalog_stale — covered in bridge_test.go).
	if err := source.Replace(&cjkTool{desc: "第二版用途"}); err != nil {
		t.Fatalf("replace: %v", err)
	}
	res := runScript(t, wrapper, `return (await tools["查数据"]({q: 1})).value;`)
	if res.IsError() {
		t.Fatalf("description-only change must not reject old-wrapper calls: %s", res.Content)
	}
	if !strings.Contains(res.Content, "ok") {
		t.Fatalf("call must succeed: %s", res.Content)
	}
	if err := m.Refresh(); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	current2, _ := model.Get(m.Name())
	wrapper2 := current2.(*runCodeTool)
	if wrapper2 == wrapper {
		t.Fatalf("refresh must publish a new wrapper")
	}
	if !strings.Contains(wrapper2.gen.description, "// 第二版用途") {
		t.Fatalf("new generation must carry the new purpose: %q", wrapper2.gen.description)
	}
	if wrapper2.gen.version == wrapper.gen.version {
		t.Fatalf("refresh must publish a new version")
	}
	if wrapper.gen.description != oldDesc || wrapper.gen.version != oldVer {
		t.Fatalf("old wrapper must keep its catalog snapshot verbatim after a successful refresh")
	}
}

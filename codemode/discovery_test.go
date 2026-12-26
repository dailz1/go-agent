package codemode

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/dailz1/go-agent/tool"
)

func discoveryFixture(t *testing.T, src *tool.Registry, cfg Config, opts ...Option) *CodeMode {
	t.Helper()
	m, err := Connect(t.Context(), src, tool.NewRegistry(), cfg, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}

func TestDiscoveryShapes(t *testing.T) {
	src := tool.NewRegistry()
	for i := range 210 {
		src.MustRegister(&refreshTestTool{name: fmt.Sprintf("t%03d", i), description: "shared keyword"})
	}
	src.MustRegister(&refreshTestTool{name: "listTools", description: " \t" + strings.Repeat("中文", 70), result: "business"})
	src.MustRegister(&refreshTestTool{name: "whitespace", description: strings.Repeat(" ", 4097)})
	src.MustRegister(&refreshTestTool{name: "�", description: "a\xff\xfez"})
	m := discoveryFixture(t, src, Config{MaxCalls: 1})
	res := runScript(t, m.owned, `
		const assert = x => { if (!x) throw new Error("bad shape"); };
		const rejects = (f, kind) => {
			try { f(); } catch (e) {
				assert(e.kind === kind && Object.keys(e).join() === "kind,message" && !("result" in e));
				return;
			}
			throw new Error("expected exception");
		};
		for (const key of ["kind","message","name","description","descriptionPreview","declaration","notes","items","nextOffset"]) {
			Object.defineProperty(Object.prototype, key, {set() {throw new Error("setter "+key);}});
		}
		Object.defineProperty(Array.prototype, "0", {set() {throw new Error("index setter");}});
		let page = listTools(undefined, undefined);
		assert(Array.isArray(page.items) && page.items.length === 16 && page.nextOffset === 16);
		assert(page.items[0].name === "listTools" && [...page.items[0].descriptionPreview].length === 120);
		assert(page.items[0].descriptionPreview.endsWith("…"));
		page.items[0].name = "changed";
		assert(listTools().items[0].name === "listTools");
		page = listTools(211, 32);
		assert(page.items.length === 2 && page.items[0].descriptionPreview === "…" && page.nextOffset === null);
		assert(listTools(Number.MAX_SAFE_INTEGER).items.length === 0);
		const d = describeTool("�");
		assert(d.description === "a��z" && Array.isArray(d.notes) && d.notes.length === 0);
		d.description = "changed";
		assert(describeTool("�").description === "a��z");
		rejects(() => describeTool("\uD800"), "not_found");
		rejects(() => describeTool(""), "not_found");
		for (const x of [-1,"1",null,NaN,Infinity,1.5,Number.MAX_SAFE_INTEGER+1])
			rejects(() => listTools(x), "args_invalid");
		for (const x of [0,33,null,"1"])
			rejects(() => listTools(0,x), "args_invalid");
		rejects(() => listTools(0,1,2), "args_invalid");
		rejects(() => describeTool("listTools", undefined), "args_invalid");
		const proxy = new Proxy({}, {get(){throw "trap";}, getOwnPropertyDescriptor(){throw "trap";}});
		const revoked = Proxy.revocable({},{}); revoked.revoke();
		const getter = {get valueOf(){throw "getter";}};
		for (const x of [proxy,revoked.proxy,getter,new String("keyword"),null])
			rejects(() => searchTools(x), "args_invalid");
		for (const x of [proxy,revoked.proxy,getter,new Number(1),"1",null,0,-1,1.5,Infinity,Number.MAX_SAFE_INTEGER+1])
			rejects(() => searchTools("keyword", x), "args_invalid");
		for (const q of ["", "中", "the and", "甲".repeat(257)])
			rejects(() => searchTools(q), "args_invalid");
		rejects(() => searchTools("keyword",1,0), "args_invalid");
		assert(searchTools("keyword").length === 5 && searchTools("keyword",undefined).length === 5);
		assert(searchTools("keyword",100).length === 100 && searchTools("keyword",Number.MAX_SAFE_INTEGER).length === 100);
		const matches = searchTools("keyword",1);
		assert(matches.length === 1 && matches[0].name === "t000" && Object.keys(matches[0]).join() === "name,description");
		assert(searchTools("unsatisfiable").length === 0);
		return (await tools.listTools({})).value;
	`)
	if res.IsError() || res.Content != "business" {
		t.Fatalf("discovery script: %s", res.Content)
	}
	res = runScript(t, m.owned, `describeTool("does-not-exist");`)
	if !res.IsError() || res.Content != "code execution failed: [object Object]" {
		t.Fatalf("uncaught discovery error = %s", res.Content)
	}
	empty := discoveryFixture(t, tool.NewRegistry(), Config{})
	res = runScript(t, empty.owned, `return [listTools(), searchTools("keyword")];`)
	if res.IsError() || res.Content != `[{"items":[],"nextOffset":null},[]]` {
		t.Fatalf("empty discovery = %s", res.Content)
	}
}

func TestDiscoveryFilterAndOmission(t *testing.T) {
	src := tool.NewRegistry()
	long := strings.Repeat("needle ", 1300)
	in := &refreshTestTool{name: "allowed", description: long, result: "allowed", approval: true}
	out := &refreshTestTool{name: "filtered", description: long}
	src.MustRegister(in)
	src.MustRegister(out)
	var approvals atomic.Int32
	events := make(map[string][]CallEvent)
	trace := newHostTrace()
	m, err := connectWithRuntime(t.Context(), src, tool.NewRegistry(), Config{DescriptionBudget: 3000, MaxCalls: 1},
		hostRuntime{Clock: systemClock{}, Events: trace},
		WithToolFilter("allowed"),
		WithApproval(func(info tool.ToolInfo, _ json.RawMessage) bool {
			approvals.Add(1)
			return info.Name == "allowed"
		}),
		WithCallObserver(func(e CallEvent) {
			events[e.ExecID] = append(events[e.ExecID], e)
		}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	if !strings.Contains(m.ToolInfo().Description, "Tools exposed: 1 (0 listed, 1 omitted)") {
		t.Fatal("expected exactly one exposed, omitted tool")
	}
	res := runScript(t, m.owned, `
		const reason = name => { try { describeTool(name); } catch(e) { return [e.kind,e.message].join(); } };
		return [listTools().items.map(t=>t.name),searchTools("needle").map(t=>t.name),
			describeTool("allowed").description.length,reason("filtered") === reason("missing"),typeof tools.filtered];
	`)
	if res.IsError() || res.Content != `[["allowed"],["allowed"],9100,true,"undefined"]` || approvals.Load() != 0 || in.calls.Load() != 0 {
		t.Fatalf("unexpected discovery effects: %s, approvals=%d", res.Content, approvals.Load())
	}
	discoveryID := trace.until(t, "wall_timer_created", "", 1)
	res = runScript(t, m.owned, `searchTools("needle"); listTools(); describeTool("allowed"); return (await tools.allowed({})).value;`)
	businessID := trace.until(t, "wall_timer_created", "", 2)
	m.lifeWG.Wait()
	m.Close()
	if res.IsError() || res.Content != "allowed" || approvals.Load() != 1 || in.calls.Load() != 1 || out.calls.Load() != 0 {
		t.Fatalf("business call after discovery: %s, approvals=%d in=%d out=%d", res.Content, approvals.Load(), in.calls.Load(), out.calls.Load())
	}
	if discoveryID == businessID || len(events) != 2 {
		t.Fatalf("unexpected execution events: %+v", events)
	}
	for id, want := range map[string][]CallState{
		discoveryID: {CallResponseReturned},
		businessID:  {CallQueued, CallApproving, CallStarted, CallFinished, CallResponseReturned},
	} {
		var got []CallState
		for _, event := range events[id] {
			got = append(got, event.State)
			if event.State == CallResponseReturned {
				if event.CallID != 0 || event.Tool != "" {
					t.Fatalf("response event identifies a business call: %+v", event)
				}
			} else if event.CallID != 1 || event.Tool != "allowed" {
				t.Fatalf("unexpected business event: %+v", event)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s events = %v, want %v", id, got, want)
		}
	}
}

func diagnosticDiscoveryTool(name string, diagnostic bool) *backgroundHost {
	params := tool.NewParameterSchema()
	if diagnostic {
		params.AdditionalPropertiesSchema = &tool.Property{Type: "string"}
	}
	return &backgroundHost{info: tool.ToolInfo{Name: name, Description: "needle " + strings.Repeat("长", 2300), Parameters: params}}
}

func TestRefreshDiagnosticHeadOverflowKeepsOldGeneration(t *testing.T) {
	src := tool.NewRegistry()
	for i := range 10 {
		src.MustRegister(diagnosticDiscoveryTool(fmt.Sprintf("t%02d", i), i < 9))
	}
	opts := []Option{WithBackground(t.Context())}
	ref := discoveryFixture(t, src, Config{DescriptionBudget: 3200}, opts...)
	if ref.owned.gen.docs.Declarations != "" || len(ref.owned.gen.docs.Diagnostics) != 9 {
		t.Fatal("reference fixture must omit all declarations and have 9 diagnostics")
	}
	head := utf8.RuneCountInString(ref.ToolInfo().Description) + ref.waitDescriptionRunes()
	m := discoveryFixture(t, src, Config{DescriptionBudget: head}, opts...)
	old, wait := m.owned, m.bg.wait
	if err := src.Replace(diagnosticDiscoveryTool("t09", true)); err != nil {
		t.Fatal(err)
	}
	err := m.Refresh()
	var budget *descriptionBudgetError
	if !errors.As(err, &budget) || !budget.headOnly || budget.needed != int64(head+1) || budget.limit != int64(head) {
		t.Fatalf("9 to 10 diagnostics should need one more rune: %v", err)
	}
	gotRun, _ := m.exposed.Get(m.Name())
	gotWait, _ := m.exposed.Get(wait.name)
	if gotRun != old || gotWait != wait || m.CatalogVersion() != "gen-1" ||
		len(m.owned.gen.discovery[9].Notes) != 0 {
		t.Fatal("failed refresh changed the published catalog")
	}
}

package codemode

import (
	"reflect"
	"runtime"
	"testing"

	"github.com/dop251/goja"
)

func TestDiscoveryQueryRopeAllocation(t *testing.T) {
	rt := goja.New()
	vm := &gojaVM{rt: rt, req: RunRequest{Control: nopControl{}}}
	vm.installDiscovery(rt.GlobalObject(), nil, func(string, int) ([]DiscoveryMatch, *Failure, bool) {
		t.Fatal("oversized query reached rank")
		return nil, nil, false
	})
	// Compile once and build a fresh ~10 MiB rope for every measurement:
	// Goja caches the flattened value, so reusing a rope would hide the bug.
	makeRope, err := goja.Compile("make-rope", `
		(() => {
			let s = "abcdefghijklmnopqrst";
			for (let i = 0; i < 19; i++) s = s + s;
			return s;
		})()
	`, false)
	if err != nil {
		t.Fatal(err)
	}
	reject, err := goja.Compile("reject-rope", `try { searchTools(query); } catch (e) { e.kind; }`, false)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		query, err := rt.RunProgram(makeRope)
		if err != nil {
			t.Fatal(err)
		}
		if typ := reflect.TypeOf(query); typ.Kind() != reflect.Pointer || typ.Elem().Name() != "concatString" {
			t.Fatalf("fixture must produce Goja's concatenated representation, got %T", query)
		}
		if n := query.(goja.String).Length(); n != 20<<19 {
			t.Fatalf("rope length = %d", n)
		}
		if err := rt.Set("query", query); err != nil {
			t.Fatal(err)
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		result, err := rt.RunProgram(reject)
		runtime.ReadMemStats(&after)
		if err != nil || result.String() != "args_invalid" {
			t.Fatalf("oversized rope: %v, %v", result, err)
		}
		// Leave room for VM scaffolding and unrelated runtime allocations,
		// while still detecting even one full copy of the rope.
		if delta := after.TotalAlloc - before.TotalAlloc; delta > 1<<20 {
			t.Fatalf("rejecting the rope allocated %d bytes (want at most 1 MiB)", delta)
		}
	}
}

// TestDiscoveryQueryShortRopeRejected closes the review's depth hole: a
// short query whose rope carries tens of thousands of empty operands used to
// pass the length precheck and then flatten on read. Ropes are now refused
// by type before any read, so the cost no longer depends on how many
// concatenations built them.
func TestDiscoveryQueryShortRopeRejected(t *testing.T) {
	rt := goja.New()
	vm := &gojaVM{rt: rt, req: RunRequest{Control: nopControl{}}}
	ranked := 0
	vm.installDiscovery(rt.GlobalObject(), nil, func(string, int) ([]DiscoveryMatch, *Failure, bool) {
		ranked++
		return nil, nil, false
	})
	build, err := goja.Compile("short-rope", `
		(() => {
			let text = "search for tools that read files in a dir";
			for (let i = 0; i < 65536; i++) text = text + "";
			return text;
		})()
	`, false)
	if err != nil {
		t.Fatal(err)
	}
	search, err := goja.Compile("search-short-rope", `try { searchTools(query); "ranked"; } catch (e) { e.kind; }`, false)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		query, err := rt.RunProgram(build)
		if err != nil {
			t.Fatal(err)
		}
		if s, ok := query.(goja.String); !ok || !isConcatString(s) || s.Length() != 41 {
			t.Fatalf("fixture must be a 41-unit rope, got %T", query)
		}
		if err := rt.Set("query", query); err != nil {
			t.Fatal(err)
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		result, err := rt.RunProgram(search)
		runtime.ReadMemStats(&after)
		if err != nil || result.String() != "args_invalid" {
			t.Fatalf("short rope: %v, %v", result, err)
		}
		if delta := after.TotalAlloc - before.TotalAlloc; delta > 1<<20 {
			t.Fatalf("refusing the rope allocated %d bytes (want at most 1 MiB)", delta)
		}
	}
	if ranked != 0 {
		t.Fatalf("rank reached %d times for refused ropes", ranked)
	}
	ranked = 0
	got, err := rt.RunString(`(() => { searchTools("search for tools that read files in a dir"); return "flat"; })()`)
	if err != nil || got.String() != "flat" || ranked != 1 {
		t.Fatalf("flat literal query: %v, %v, rank calls=%d", got, err, ranked)
	}
}

// TestDiscoveryDescribeRopeRejected mirrors the query rule for describeTool:
// a rope carrying a real tool name is refused by type before the name is
// read for the lookup.
func TestDiscoveryDescribeRopeRejected(t *testing.T) {
	const name = "mcp__filesystem_server__workspace__read_text_file"
	rt := goja.New()
	vm := &gojaVM{rt: rt, req: RunRequest{Control: nopControl{}}}
	vm.installDiscovery(rt.GlobalObject(), []DiscoveryTool{{Name: name, Description: "first tool"}}, nil)
	if got, err := rt.RunString(`describeTool("mcp__filesystem_server__workspace__read_text_file").description`); err != nil || got.String() != "first tool" {
		t.Fatalf("flat name: %v, %v", got, err)
	}
	rope, err := rt.RunString(`
		(() => {
			let name = "mcp__filesystem_server__workspace__read_text_file";
			for (let i = 0; i < 65536; i++) name = name + "";
			return name;
		})()
	`)
	if err != nil {
		t.Fatal(err)
	}
	if s, ok := rope.(goja.String); !ok || !isConcatString(s) || s.Length() != len(name) {
		t.Fatalf("fixture must be a %d-unit rope, got %T", len(name), rope)
	}
	if err := rt.Set("rope", rope); err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, err := rt.RunString(`try { describeTool(rope); "described"; } catch (e) { e.kind; }`)
	runtime.ReadMemStats(&after)
	if err != nil || got.String() != "args_invalid" {
		t.Fatalf("rope name: %v, %v", got, err)
	}
	if delta := after.TotalAlloc - before.TotalAlloc; delta > 1<<20 {
		t.Fatalf("refusing the rope name allocated %d bytes (want at most 1 MiB)", delta)
	}
}

func TestDiscoveryQueryAstralBoundary(t *testing.T) {
	rt := goja.New()
	vm := &gojaVM{rt: rt, req: RunRequest{Control: nopControl{}}}
	var ranked string
	vm.installDiscovery(rt.GlobalObject(), nil, func(query string, _ int) ([]DiscoveryMatch, *Failure, bool) {
		ranked = query
		return nil, nil, false
	})
	// repeat() yields a flat string, so both calls exercise the streaming
	// rune cap rather than the rope refusal.
	s, err := rt.RunString(`"𐐀".repeat(256)`)
	if err != nil || !isFlatString(s) {
		t.Fatalf("fixture must be flat, got %T (%v)", s, err)
	}
	if err := rt.Set("s", s); err != nil {
		t.Fatal(err)
	}
	got, err := rt.RunString(`
		if (searchTools(s).length !== 0) throw Error("expected empty rank");
		try { searchTools("𐐀".repeat(257)); } catch (e) { e.kind + ":" + e.message; }
	`)
	if want := "args_invalid:searchTools query exceeds 256 runes"; err != nil || got.String() != want {
		t.Fatalf("astral boundary: %v, %q (want %q)", err, got, want)
	}
	if len([]rune(ranked)) != 256 || len(ranked) != 1024 {
		t.Fatalf("ranked query has %d runes and %d bytes", len([]rune(ranked)), len(ranked))
	}
}

func TestDiscoveryQueryLoneSurrogateRejected(t *testing.T) {
	for _, expr := range []string{
		`"\uDC00read files"`,
		`("read files \uD800in the workspace").repeat(5)`,
		`("read files \uD800in the workspace").repeat(50)`,
	} {
		rt := goja.New()
		vm := &gojaVM{rt: rt, req: RunRequest{Control: nopControl{}}}
		ranked := 0
		vm.installDiscovery(rt.GlobalObject(), nil, func(string, int) ([]DiscoveryMatch, *Failure, bool) {
			ranked++
			return nil, nil, false
		})
		query := flatFixture(t, rt, expr)
		if err := rt.Set("q", query); err != nil {
			t.Fatal(err)
		}
		got, err := rt.RunString(`(() => { try { searchTools(q); return "ranked"; } catch (e) { return e.kind + ":" + e.message; } })()`)
		if err != nil {
			t.Fatalf("%s: %v", expr, err)
		}
		if want := "args_invalid:searchTools query contains an unpaired surrogate"; got.String() != want {
			t.Fatalf("%s: got %q, want %q", expr, got.String(), want)
		}
		if ranked != 0 {
			t.Fatalf("%s: rank reached %d times", expr, ranked)
		}
	}
}

func TestDiscoveryQueryLoneSurrogatePriority(t *testing.T) {
	rt := goja.New()
	vm := &gojaVM{rt: rt, req: RunRequest{Control: nopControl{}}}
	var ranked string
	calls := 0
	vm.installDiscovery(rt.GlobalObject(), nil, func(q string, _ int) ([]DiscoveryMatch, *Failure, bool) {
		ranked, calls = q, calls+1
		return nil, nil, false
	})
	search := func(q goja.Value) string {
		t.Helper()
		if err := rt.Set("q", q); err != nil {
			t.Fatal(err)
		}
		got, err := rt.RunString(`(() => { try { searchTools(q); return "ranked"; } catch (e) { return e.message; } })()`)
		if err != nil {
			t.Fatalf("searchTools: %v", err)
		}
		return got.String()
	}
	cases := []struct{ expr, want string }{
		{`["x".repeat(256), "\uDC00"].join("")`, "searchTools query contains an unpaired surrogate"},
		{`["x".repeat(257), "\uDC00"].join("")`, "searchTools query exceeds 256 runes"},
	}
	for _, c := range cases {
		if got := search(flatFixture(t, rt, c.expr)); got != c.want {
			t.Fatalf("%s: got %q, want %q", c.expr, got, c.want)
		}
	}
	rope, err := rt.RunString(`(() => { let q = "read files in the workspace and list the names\uD800"; return q + " and more"; })()`)
	if err != nil || !isConcatString(rope.(goja.String)) {
		t.Fatalf("fixture must be a rope, got %T (%v)", rope, err)
	}
	if err := rt.Set("r", rope); err != nil {
		t.Fatal(err)
	}
	got, err := rt.RunString(`(() => { try { searchTools(r); return "ranked"; } catch (e) { return e.message; } })()`)
	if err != nil || got.String() != "searchTools requires a plain string query; concatenated strings are rejected, write the query as one string literal" {
		t.Fatalf("rope: %v, %q", err, got)
	}
	if calls != 0 {
		t.Fatalf("rank reached %d times for refused queries", calls)
	}
	if got := search(flatFixture(t, rt, `"read \uFFFD files"`)); got != "ranked" || ranked != "read \uFFFD files" || calls != 1 {
		t.Fatalf("literal U+FFFD query: %q ranked %q calls %d", got, ranked, calls)
	}
}

func isFlatString(v goja.Value) bool {
	s, ok := v.(goja.String)
	return ok && !isConcatString(s)
}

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
		try { searchTools("𐐀".repeat(257)); } catch (e) { e.kind; }
	`)
	if err != nil || got.String() != "args_invalid" {
		t.Fatalf("astral boundary: %v, %v", got, err)
	}
	if len([]rune(ranked)) != 256 || len(ranked) != 1024 {
		t.Fatalf("ranked query has %d runes and %d bytes", len([]rune(ranked)), len(ranked))
	}
}

func isFlatString(v goja.Value) bool {
	s, ok := v.(goja.String)
	return ok && !isConcatString(s)
}

package codemode

import (
	"strconv"
	"testing"

	"github.com/dop251/goja"
)

// BenchmarkDiscoveryShortQueryDepth isolates extraction from concatenation.
// Each measurement uses a fresh query because the pinned Goja caches a
// flattened string after its first read. Ropes are refused by type before any
// read, so the per-call cost must stay flat across depths.
func BenchmarkDiscoveryShortQueryDepth(b *testing.B) {
	const want = "abcdefghijklmnopqrstuvwxyz0123456789"
	for _, depth := range []int{0, 256, 65536} {
		b.Run("empty_parts="+strconv.Itoa(depth), func(b *testing.B) {
			rt := goja.New()
			vm := &gojaVM{rt: rt, req: RunRequest{Control: nopControl{}}}
			calls := 0
			vm.installDiscovery(rt.GlobalObject(), nil, func(query string, _ int) ([]DiscoveryMatch, *Failure, bool) {
				if query != want {
					b.Fatalf("rank received %q, want %q", query, want)
				}
				calls++
				return nil, nil, false
			})
			// Read the query from the runtime without calling any other
			// string operations that could flatten it before searchTools.
			build, err := goja.Compile("short-rope", `
				(() => {
					let text = "abcdefghijklmnopqrstuvwxyz0123456789";
					let empty = "";
					for (let i = 0; i < `+strconv.Itoa(depth)+`; i++) text = text + empty;
					query = text;
				})()
			`, false)
			if err != nil {
				b.Fatal(err)
			}
			if err := rt.Set("query", goja.Undefined()); err != nil {
				b.Fatal(err)
			}
			search, err := goja.Compile("search-short-rope", `try { searchTools(query).length; "ranked"; } catch (e) { e.kind; }`, false)
			if err != nil {
				b.Fatal(err)
			}
			wantResult, wantCalls := "ranked", 1
			if depth > 0 {
				wantResult, wantCalls = "args_invalid", 0
			}
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				if _, err := rt.RunProgram(build); err != nil {
					b.Fatal(err)
				}
				calls = 0
				b.StartTimer()
				got, err := rt.RunProgram(search)
				b.StopTimer()
				if err != nil || got.String() != wantResult || calls != wantCalls {
					b.Fatalf("depth %d: search returned %v, err=%v, rank calls=%d; want %s, nil, %d", depth, got, err, calls, wantResult, wantCalls)
				}
				b.StartTimer()
			}
		})
	}
}

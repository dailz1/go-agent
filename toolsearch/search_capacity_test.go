package toolsearch

import (
	"testing"

	"github.com/dailz1/go-agent/tool"
)

func TestSearchCapacityTracksOnlySuccessfulDetracking(t *testing.T) {
	for _, vanished := range []bool{false, true} {
		for _, takeover := range []bool{false, true} {
			label := "source present"
			if vanished {
				label = "source vanished"
			}
			if takeover {
				label += "/takeover"
			} else {
				label += "/empty"
			}
			t.Run(label, func(t *testing.T) {
				s, exposed, st := connectTest(t, WithMaxLoaded(1), WithLogger(nil))
				loadNames(t, s, st, "alpha")
				old := s.owned["alpha"]
				if vanished {
					s.source.Unregister("alpha")
				}
				host := newStub("alpha", "host")
				if takeover {
					mustReplace(t, exposed, host)
				} else {
					exposed.Unregister("alpha")
				}
				s.source.MustRegister(newStub("beta", "beta"))
				batches := spyApply(t)
				result := callSearch(t, st, `{"query":"beta"}`)
				if result.IsError() == vanished {
					t.Fatalf("source vanished=%v search=%s", vanished, result.Content)
				}
				if !vanished {
					if s.owned["alpha"] != old || len(*batches) != 0 {
						t.Fatal("non-candidate whose source remains was de-tracked")
					}
					return
				}
				if len(*batches) != 1 || len((*batches)[0].removed) != 0 ||
					!equalStrings((*batches)[0].added, []string{"beta"}) ||
					!equalStrings(sortedOwnedNames(s.owned), []string{"beta"}) {
					t.Fatalf("batches=%+v owned=%v", *batches, sortedOwnedNames(s.owned))
				}
				current, exists := exposed.Get("alpha")
				if (takeover && current != tool.Tool(host)) || (!takeover && exists) {
					t.Fatal("host slot changed while reclaiming capacity")
				}
			})
		}
	}
}

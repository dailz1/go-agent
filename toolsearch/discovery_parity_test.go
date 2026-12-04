package toolsearch

import (
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/dailz1/go-agent/tool"
)

func TestDirectDiscoveryRanking(t *testing.T) {
	var fixture struct {
		Tools   []tool.ToolInfo
		Queries []struct {
			Query string
			Limit int
			Want  []string
		}
	}
	raw, err := os.ReadFile("../codemode/testdata/discovery_rank.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	for _, q := range fixture.Queries {
		t.Run(q.Query+"/"+strconv.Itoa(q.Limit), func(t *testing.T) {
			s, _, st := connectTest(t)
			for _, info := range fixture.Tools {
				if info.Name != "secret" {
					s.source.MustRegister(&stubTool{info: info})
				}
			}
			raw, err := json.Marshal(searchArgs{Query: q.Query, Limit: &q.Limit})
			if err != nil {
				t.Fatal(err)
			}
			result := callSearch(t, st, string(raw))
			out := decodeOutput(t, result)
			var got []string
			for _, m := range out.Matches {
				got = append(got, m.Name)
			}
			if !slices.Equal(got, q.Want) {
				t.Fatalf("got %v, want %v: %s", got, q.Want, result.Content)
			}
		})
	}
}

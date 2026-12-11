package fileversion

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func diffLines(ss ...string) [][]byte {
	out := make([][]byte, len(ss))
	for i, s := range ss {
		out[i] = []byte(s)
	}
	return out
}

func mkOp(kind diffOpKind, x1, x2, y1, y2 int) diffOp {
	return diffOp{Kind: kind, X1: x1, X2: x2, Y1: y1, Y2: y2}
}

func formatOps(ops []diffOp) string {
	var b strings.Builder
	for _, op := range ops {
		k := "?"
		switch op.Kind {
		case diffEqual:
			k = "="
		case diffDelete:
			k = "-"
		case diffInsert:
			k = "+"
		}
		fmt.Fprintf(&b, "%s x[%d,%d) y[%d,%d) ", k, op.X1, op.X2, op.Y1, op.Y2)
	}
	return b.String()
}

func checkOps(t *testing.T, name string, got, want []diffOp) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %d ops (%s), want %d (%s)", name, len(got), formatOps(got), len(want), formatOps(want))
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("%s: op %d = %s, want %s (full: got %s, want %s)", name, i, formatOps(got[i:i+1]), formatOps(want[i:i+1]), formatOps(got), formatOps(want))
		}
	}
}

func TestDiffText_HandCases(t *testing.T) {
	tests := []struct {
		name      string
		x, y      []string
		wantOps   []diffOp
		wantStats diffStats
	}{
		{
			name:      "identical",
			x:         []string{"hello\n", "world\n"},
			y:         []string{"hello\n", "world\n"},
			wantOps:   []diffOp{mkOp(diffEqual, 0, 2, 0, 2)},
			wantStats: diffStats{OldLines: 2, NewLines: 2},
		},
		{
			name:      "identical repeated lines extend from sentinel",
			x:         []string{"a\n", "a\n"},
			y:         []string{"a\n", "a\n"},
			wantOps:   []diffOp{mkOp(diffEqual, 0, 2, 0, 2)},
			wantStats: diffStats{OldLines: 2, NewLines: 2},
		},
		{
			name:      "no common lines",
			x:         []string{"a\n", "b\n"},
			y:         []string{"c\n", "d\n"},
			wantOps:   []diffOp{mkOp(diffDelete, 0, 2, 0, 0), mkOp(diffInsert, 2, 2, 0, 2)},
			wantStats: diffStats{Added: 2, Deleted: 2, OldLines: 2, NewLines: 2},
		},
		{
			name:      "no unique lines whole replace",
			x:         []string{"a\n", "b\n", "a\n", "b\n"},
			y:         []string{"b\n", "a\n", "b\n", "a\n"},
			wantOps:   []diffOp{mkOp(diffDelete, 0, 4, 0, 0), mkOp(diffInsert, 4, 4, 0, 4)},
			wantStats: diffStats{Added: 4, Deleted: 4, OldLines: 4, NewLines: 4},
		},
		{
			// Szymanski anchors: b (unique both) at (1,0) and c (unique
			// both) at (2,3); the doubled "a" lines must not anchor, so
			// one leading and one trailing "a" delete.
			name:      "repeated lines anchor only uniques",
			x:         []string{"a\n", "b\n", "c\n", "a\n"},
			y:         []string{"b\n", "e\n", "a\n", "c\n"},
			wantOps:   []diffOp{mkOp(diffDelete, 0, 1, 0, 0), mkOp(diffEqual, 1, 2, 0, 1), mkOp(diffInsert, 2, 2, 1, 3), mkOp(diffEqual, 2, 3, 3, 4), mkOp(diffDelete, 3, 4, 4, 4)},
			wantStats: diffStats{Added: 2, Deleted: 2, OldLines: 4, NewLines: 4},
		},
		{
			// b anchors at (1,1); the trailing sentinel extends backward
			// over the equal final line c, so only the middle "a" deletes.
			name:      "repeated lines extend back at EOF",
			x:         []string{"a\n", "b\n", "a\n", "c\n"},
			y:         []string{"c\n", "b\n", "c\n"},
			wantOps:   []diffOp{mkOp(diffDelete, 0, 1, 0, 0), mkOp(diffInsert, 1, 1, 0, 1), mkOp(diffEqual, 1, 2, 1, 2), mkOp(diffDelete, 2, 3, 2, 2), mkOp(diffEqual, 3, 4, 2, 3)},
			wantStats: diffStats{Added: 1, Deleted: 2, OldLines: 4, NewLines: 3},
		},
		{
			name:      "empty to new",
			x:         nil,
			y:         []string{"x\n", "y\n"},
			wantOps:   []diffOp{mkOp(diffInsert, 0, 0, 0, 2)},
			wantStats: diffStats{Added: 2, NewLines: 2},
		},
		{
			name:      "old to empty",
			x:         []string{"x\n", "y\n"},
			y:         nil,
			wantOps:   []diffOp{mkOp(diffDelete, 0, 2, 0, 0)},
			wantStats: diffStats{Deleted: 2, OldLines: 2},
		},
		{
			// "b" and "b\n" are different lines, so only the first line
			// matches; the missing final newline is a full-line change.
			name:      "final newline differs",
			x:         []string{"a\n", "b"},
			y:         []string{"a\n", "b\n"},
			wantOps:   []diffOp{mkOp(diffEqual, 0, 1, 0, 1), mkOp(diffDelete, 1, 2, 1, 1), mkOp(diffInsert, 2, 2, 1, 2)},
			wantStats: diffStats{Added: 1, Deleted: 1, OldLines: 2, NewLines: 2},
		},
		{
			// anchors (1,0) and (2,1) extend forward over q r; s inserts.
			name:      "anchor run then EOF insert",
			x:         []string{"p\n", "q\n", "r\n"},
			y:         []string{"q\n", "r\n", "s\n"},
			wantOps:   []diffOp{mkOp(diffDelete, 0, 1, 0, 0), mkOp(diffEqual, 1, 3, 0, 2), mkOp(diffInsert, 3, 3, 2, 3)},
			wantStats: diffStats{Added: 1, Deleted: 1, OldLines: 3, NewLines: 3},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops, stats := textDiff(diffLines(tt.x...), diffLines(tt.y...))
			checkOps(t, "ops", ops, tt.wantOps)
			if stats != tt.wantStats {
				t.Fatalf("stats = %+v, want %+v", stats, tt.wantStats)
			}
		})
	}
}

func TestDiffText_CrossingAnchors(t *testing.T) {
	x := diffLines("p\n", "q\n", "r\n", "z\n")
	y := diffLines("r\n", "p\n", "q\n", "w\n")

	// p, q and r are unique on both sides, but r's y position (0) is
	// earlier than the y positions its x position would have to pair
	// with. The LIS keeps p (0,1) and q (1,2) and drops the crossing
	// partner r (2,0); taking every match would pair all three and
	// produce a different script.
	wantAnchors := []anchor{{x: 0, y: 0}, {x: 0, y: 1}, {x: 1, y: 2}, {x: 4, y: 4}}
	gotAnchors := anchors(x, y)
	if !slices.Equal(gotAnchors, wantAnchors) {
		t.Fatalf("anchors = %v, want %v", gotAnchors, wantAnchors)
	}

	ops, stats := textDiff(x, y)
	wantOps := []diffOp{
		mkOp(diffInsert, 0, 0, 0, 1),
		mkOp(diffEqual, 0, 2, 1, 3),
		mkOp(diffDelete, 2, 4, 3, 3),
		mkOp(diffInsert, 4, 4, 3, 4),
	}
	checkOps(t, "ops", ops, wantOps)
	wantStats := diffStats{Added: 2, Deleted: 2, OldLines: 4, NewLines: 4}
	if stats != wantStats {
		t.Fatalf("stats = %+v, want %+v", stats, wantStats)
	}
}

func TestDiffText_CountsExact(t *testing.T) {
	tests := []struct {
		name      string
		x, y      []string
		wantStats diffStats
	}{
		{"identical", []string{"h\n", "w\n"}, []string{"h\n", "w\n"}, diffStats{OldLines: 2, NewLines: 2}},
		{"disjoint", []string{"a\n", "b\n"}, []string{"c\n", "d\n"}, diffStats{Added: 2, Deleted: 2, OldLines: 2, NewLines: 2}},
		{"repeats anchor uniques", []string{"a\n", "b\n", "c\n", "a\n"}, []string{"b\n", "e\n", "a\n", "c\n"}, diffStats{Added: 2, Deleted: 2, OldLines: 4, NewLines: 4}},
		{"extend back at EOF", []string{"a\n", "b\n", "a\n", "c\n"}, []string{"c\n", "b\n", "c\n"}, diffStats{Added: 1, Deleted: 2, OldLines: 4, NewLines: 3}},
		{"crossing anchors", []string{"p\n", "q\n", "r\n", "z\n"}, []string{"r\n", "p\n", "q\n", "w\n"}, diffStats{Added: 2, Deleted: 2, OldLines: 4, NewLines: 4}},
		{"two interleaved edits", []string{"a\n", "b\n", "c\n", "d\n", "e\n"}, []string{"a\n", "x\n", "c\n", "e\n"}, diffStats{Added: 1, Deleted: 2, OldLines: 5, NewLines: 4}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, stats := textDiff(diffLines(tt.x...), diffLines(tt.y...))
			if stats != tt.wantStats {
				t.Fatalf("stats = %+v, want %+v", stats, tt.wantStats)
			}
		})
	}
}

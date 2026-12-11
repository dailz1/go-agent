package fileversion

import (
	"bytes"
	"math/rand"
	"slices"
	"testing"
)

func applyDiffOps(old, newLines [][]byte, ops []diffOp) [][]byte {
	var out [][]byte
	cx := 0
	for _, op := range ops {
		switch op.Kind {
		case diffEqual:
			out = append(out, old[op.X1:op.X2]...)
			cx = op.X2
		case diffDelete:
			cx = op.X2
		case diffInsert:
			out = append(out, newLines[op.Y1:op.Y2]...)
		}
	}
	return append(out, old[cx:]...)
}

func TestDiffText_ApplyingScriptReproducesNew(t *testing.T) {
	const cases = 300
	rng := rand.New(rand.NewSource(41))
	alphabet := []string{"a\n", "b\n", "c\n", "d\n", "e\n", "f\n"}
	pick := func() []byte { return []byte(alphabet[rng.Intn(len(alphabet))]) }

	for i := 0; i < cases; i++ {
		oldLines := make([][]byte, rng.Intn(13))
		for j := range oldLines {
			oldLines[j] = pick()
		}
		newLines := slices.Clone(oldLines)
		for edits := rng.Intn(7); edits > 0; edits-- {
			switch rng.Intn(3) {
			case 0: // insert a run of fresh lines
				ins := make([][]byte, 1+rng.Intn(3))
				for j := range ins {
					ins[j] = pick()
				}
				newLines = slices.Insert(newLines, rng.Intn(len(newLines)+1), ins...)
			case 1: // delete a run
				if len(newLines) == 0 {
					continue
				}
				at := rng.Intn(len(newLines))
				end := min(at+1+rng.Intn(3), len(newLines))
				newLines = slices.Delete(newLines, at, end)
			case 2: // replace one line
				if len(newLines) == 0 {
					continue
				}
				newLines[rng.Intn(len(newLines))] = pick()
			}
		}

		ops, stats := textDiff(oldLines, newLines)

		// The op stream must consume old and new contiguously and the
		// counts must agree with the ranges the ops carry.
		cx, cy, added, deleted := 0, 0, 0, 0
		for _, op := range ops {
			if op.X1 > op.X2 || op.Y1 > op.Y2 {
				t.Fatalf("case %d: op %v has a reversed range", i, op)
			}
			switch op.Kind {
			case diffEqual:
				if op.X1 != cx || op.Y1 != cy {
					t.Fatalf("case %d: equal op %v starts at x=%d y=%d, stream at x=%d y=%d", i, op, op.X1, op.Y1, cx, cy)
				}
				cx, cy = op.X2, op.Y2
			case diffDelete:
				if op.X1 != cx || op.Y1 != cy || op.Y2 != cy {
					t.Fatalf("case %d: delete op %v not contiguous at x=%d y=%d", i, op, cx, cy)
				}
				cx = op.X2
				deleted += op.X2 - op.X1
			case diffInsert:
				if op.X1 != cx || op.X2 != cx || op.Y1 != cy {
					t.Fatalf("case %d: insert op %v not contiguous at x=%d y=%d", i, op, cx, cy)
				}
				cy = op.Y2
				added += op.Y2 - op.Y1
			}
		}
		if cx != len(oldLines) || cy != len(newLines) {
			t.Fatalf("case %d: stream ends at x=%d y=%d, want x=%d y=%d", i, cx, cy, len(oldLines), len(newLines))
		}
		want := diffStats{Added: added, Deleted: deleted, OldLines: len(oldLines), NewLines: len(newLines)}
		if stats != want {
			t.Fatalf("case %d: stats %+v disagree with ops (%+v)", i, stats, want)
		}

		got := applyDiffOps(oldLines, newLines, ops)
		if len(got) != len(newLines) {
			t.Fatalf("case %d: applied script has %d lines, want %d (old %q new %q ops %s)", i, len(got), len(newLines), oldLines, newLines, formatOps(ops))
		}
		for j := range got {
			if !bytes.Equal(got[j], newLines[j]) {
				t.Fatalf("case %d: applied script line %d = %q, want %q (old %q new %q ops %s)", i, j, got[j], newLines[j], oldLines, newLines, formatOps(ops))
			}
		}
	}
	t.Logf("applied %d randomized diff scripts back onto their old lines, all reproduced the new lines", cases)
}

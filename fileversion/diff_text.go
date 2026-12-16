package fileversion

import (
	"bytes"
	"sort"
)

// MaxDiffBytes is the per-side byte cap for the text diff: a side larger
// than this is reported as truncated instead of diffed.
const MaxDiffBytes = 4 << 20

// MaxDiffLines is the per-side line cap for the text diff: a side with
// more lines than this is reported as truncated instead of diffed.
const MaxDiffLines = 200000

// binaryProbeLen bounds the NUL scan that decides whether content is
// binary.
const binaryProbeLen = 8000

// splitLines splits b into lines at LF, keeping each LF as part of its
// line. A final segment without LF is still a line; empty input yields no
// lines.
func splitLines(b []byte) [][]byte {
	var lines [][]byte
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			lines = append(lines, b)
			break
		}
		lines = append(lines, b[:i+1])
		b = b[i+1:]
	}
	return lines
}

// isBinary reports whether b looks binary: any NUL byte in the first 8000
// bytes (the git xdiff rule) makes it binary.
func isBinary(b []byte) bool {
	if len(b) > binaryProbeLen {
		b = b[:binaryProbeLen]
	}
	return bytes.IndexByte(b, 0) >= 0
}

// anchor is one matched line pair: position x in the old lines and y in
// the new lines. anchors brackets the real matches with the boundary
// sentinels {0,0} and {len(x),len(y)} so the diff loop handles leading
// and trailing runs uniformly.
type anchor struct {
	x, y int
}

// anchors picks the anchor matches between x and y with Szymanski's
// Algorithm A (Princeton TR #170, 1975): lines appearing exactly once on
// each side are numbered by their y position, and the longest strictly
// increasing run of those numbers along x — a patience pass with
// sort.Search, O(n log n) — becomes the matched pairs in x order.
func anchors(x, y [][]byte) []anchor {
	cx := make(map[string]int, len(x))
	for _, l := range x {
		cx[string(l)]++
	}
	cy := make(map[string]int, len(y))
	for _, l := range y {
		cy[string(l)]++
	}

	// rank numbers the once-on-each-side lines by y position; yOf[r] is
	// the y index that carries rank r.
	rank := make(map[string]int)
	yOf := make([]int, 0, 16)
	for j, l := range y {
		s := string(l)
		if cy[s] == 1 && cx[s] == 1 {
			rank[s] = len(yOf)
			yOf = append(yOf, j)
		}
	}

	type candidate struct {
		r int
		p anchor
	}
	var seq []candidate
	for i, l := range x {
		s := string(l)
		if cx[s] != 1 || cy[s] != 1 {
			continue
		}
		r := rank[s]
		seq = append(seq, candidate{r, anchor{x: i, y: yOf[r]}})
	}

	// Longest strictly increasing subsequence of the ranks: tails[p] is
	// the seq index of the smallest tail of an increasing run of length
	// p+1, and prev links each candidate to its run predecessor.
	tails := make([]int, 0, len(seq))
	prev := make([]int, len(seq))
	for k, c := range seq {
		prev[k] = -1
		p := sort.Search(len(tails), func(q int) bool { return seq[tails[q]].r >= c.r })
		if p > 0 {
			prev[k] = tails[p-1]
		}
		if p == len(tails) {
			tails = append(tails, k)
		} else {
			tails[p] = k
		}
	}

	pairs := make([]anchor, 0, len(tails)+2)
	pairs = append(pairs, anchor{0, 0})
	if len(tails) > 0 {
		chain := make([]anchor, 0, len(tails))
		for k := tails[len(tails)-1]; k >= 0; k = prev[k] {
			chain = append(chain, seq[k].p)
		}
		for i := len(chain) - 1; i >= 0; i-- {
			pairs = append(pairs, chain[i])
		}
	}
	return append(pairs, anchor{len(x), len(y)})
}

// diffOpKind classifies one run of lines in a text diff.
type diffOpKind uint8

const (
	// diffEqual marks a run present on both sides, x[i1:i2) == y[j1:j2).
	diffEqual diffOpKind = iota

	// diffDelete marks old lines x[i1:i2) absent from the new text.
	diffDelete

	// diffInsert marks new lines y[j1:j2) absent from the old text.
	diffInsert
)

// diffOp is one contiguous run of a text diff: lines [X1,X2) of the old
// text against lines [Y1,Y2) of the new text. Delete ops carry an empty y
// range, insert ops an empty x range, and equal ops two ranges of equal
// length. Ops appear in text order and their x ranges, like their y
// ranges, tile each side without gaps or overlap.
type diffOp struct {
	Kind   diffOpKind
	X1, X2 int
	Y1, Y2 int
}

// diffStats summarizes one text diff.
type diffStats struct {
	Added    int
	Deleted  int
	OldLines int
	NewLines int
}

// textDiff computes the anchored line diff between x (old) and y (new),
// both already split into lines with their line endings kept. Between the
// anchor matches each match extends to adjacent equal lines; the gaps
// become delete and insert runs and the matched spans become equal runs.
// The EOF sentinel cannot be skipped and always leaves the cursors at
// their side ends, so its gap emission is the single path that reports
// everything after the last real match. The result applies to x to
// reproduce y exactly.
func textDiff(x, y [][]byte) ([]diffOp, diffStats) {
	stats := diffStats{OldLines: len(x), NewLines: len(y)}
	ops := make([]diffOp, 0, 8)
	px, py := 0, 0
	for _, m := range anchors(x, y) {
		if m.x < px || m.y < py {
			continue // covered by an earlier match's extension
		}
		// Start with an empty run at the match and grow it both ways
		// through verified equal lines; sentinels therefore contribute
		// only what the extensions actually verify.
		x1, y1, x2, y2 := m.x, m.y, m.x, m.y
		for x1 > px && y1 > py && bytes.Equal(x[x1-1], y[y1-1]) {
			x1--
			y1--
		}
		for x2 < len(x) && y2 < len(y) && bytes.Equal(x[x2], y[y2]) {
			x2++
			y2++
		}
		if x1 > px {
			ops = append(ops, diffOp{diffDelete, px, x1, py, py})
			stats.Deleted += x1 - px
		}
		if y1 > py {
			ops = append(ops, diffOp{diffInsert, x1, x1, py, y1})
			stats.Added += y1 - py
		}
		if x2 > x1 {
			ops = append(ops, diffOp{diffEqual, x1, x2, y1, y2})
		}
		px, py = x2, y2
	}
	return ops, stats
}

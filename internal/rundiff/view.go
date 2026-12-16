package rundiff

import (
	"unicode/utf16"
	"unicode/utf8"
)

// ContextLines is how many unchanged lines surround a change, and a
// placed comment, on the page: Git's own default.
const ContextLines = 3

// Full lays out every line of a file as rows: the patch's hunks with the
// unchanged lines between and around them filled in from the file's two
// sides. oldLines and newLines are the blobs' lines. It returns nil when
// the lines do not agree with the hunks, so a caller falls back to them.
func Full(f *File, oldLines, newLines []string) []Row {
	var rows []Row
	o, n := 1, 1
	fill := func(toOld int) bool {
		for ; o < toOld; o, n = o+1, n+1 {
			if n > len(newLines) || o > len(oldLines) {
				return false
			}
			rows = append(rows, Row{Kind: Context, Old: o, New: n, Text: newLines[n-1]})
		}
		return true
	}
	for _, h := range f.Hunks {
		startOld := h.OldStart
		if h.OldCount == 0 {
			startOld++
		}
		startNew := h.NewStart
		if h.NewCount == 0 {
			startNew++
		}
		if startOld-o != startNew-n || !fill(startOld) {
			return nil
		}
		rows = append(rows, h.Rows...)
		o, n = startOld+h.OldCount, startNew+h.NewCount
	}
	if len(oldLines)-o != len(newLines)-n || !fill(len(oldLines)+1) {
		return nil
	}
	return rows
}

// Select groups the rows to show into hunks: every changed row with
// ContextLines rows around it, and every row keep asks for. Rows that are
// not shown become the gaps between hunks. A hunk takes the function
// context of the patch hunk it starts at, when it starts at one.
func Select(rows []Row, patch []Hunk, keep func(Row) bool) []Hunk {
	show := make([]bool, len(rows))
	for i, r := range rows {
		if r.Kind != Context {
			for j := max(0, i-ContextLines); j <= min(len(rows)-1, i+ContextLines); j++ {
				show[j] = true
			}
		}
		if keep != nil && keep(r) {
			show[i] = true
		}
	}
	contexts := map[[2]int]string{}
	for _, h := range patch {
		if len(h.Rows) > 0 {
			r := h.Rows[0]
			contexts[[2]int{r.Old, r.New}] = h.Context
		}
	}
	var out []Hunk
	for i := 0; i < len(rows); {
		if !show[i] {
			i++
			continue
		}
		var h Hunk
		h.Context = contexts[[2]int{rows[i].Old, rows[i].New}]
		for ; i < len(rows) && show[i]; i++ {
			h.Rows = append(h.Rows, rows[i])
		}
		h.OldStart, h.OldCount = span(h.Rows, func(r Row) int { return r.Old })
		h.NewStart, h.NewCount = span(h.Rows, func(r Row) int { return r.New })
		out = append(out, h)
	}
	return out
}

// span is a hunk side's start and count, Git's way: an empty side starts
// at the line before.
func span(rows []Row, line func(Row) int) (start, count int) {
	for _, r := range rows {
		if l := line(r); l > 0 {
			if count == 0 {
				start = l
			}
			count++
		}
	}
	if count == 0 {
		for _, r := range rows {
			// The line before the first row of the other side's run.
			if r.Old > 0 {
				return r.Old - 1, 0
			}
			if r.New > 0 {
				return r.New - 1, 0
			}
		}
	}
	return start, count
}

// Pair is one line of the side-by-side view: the index of its base-side
// row and of its run-side row, -1 for an empty cell. An unchanged row is
// both.
type Pair struct{ Left, Right int }

// Pairs lays a hunk's rows out side by side. Each run of removed rows is
// paired in order with the run of added rows that follows it; a row with
// no partner faces an empty cell; an unchanged row shows on both sides.
func Pairs(rows []Row) []Pair {
	var out []Pair
	for i := 0; i < len(rows); {
		switch rows[i].Kind {
		case Context:
			out = append(out, Pair{i, i})
			i++
			continue
		}
		var dels, adds []int
		for ; i < len(rows) && rows[i].Kind == Removed; i++ {
			dels = append(dels, i)
		}
		for ; i < len(rows) && rows[i].Kind == Added; i++ {
			adds = append(adds, i)
		}
		for k := 0; k < max(len(dels), len(adds)); k++ {
			p := Pair{-1, -1}
			if k < len(dels) {
				p.Left = dels[k]
			}
			if k < len(adds) {
				p.Right = adds[k]
			}
			out = append(out, p)
		}
	}
	return out
}

// Span is a marked stretch of a row's text in UTF-16 code units, the
// offsets a browser's text nodes count in. It never splits a character.
type Span struct{ From, To int }

// Marks finds what changed between a paired removed and added line: the
// text between their common prefix and suffix, on each. A pair sharing
// less than a third of its text gets none, since marking nearly the whole
// line says nothing the row's colour does not.
func Marks(old, new string) (Span, Span, bool) {
	a, b := []rune(old), []rune(new)
	p := 0
	for p < len(a) && p < len(b) && a[p] == b[p] {
		p++
	}
	s := 0
	for s < len(a)-p && s < len(b)-p && a[len(a)-1-s] == b[len(b)-1-s] {
		s++
	}
	if p+s == len(a) && p+s == len(b) {
		return Span{}, Span{}, false
	}
	if 3*(p+s) < max(len(a), len(b)) {
		return Span{}, Span{}, false
	}
	return Span{units(a[:p]), units(a[:len(a)-s])}, Span{units(b[:p]), units(b[:len(b)-s])}, true
}

// units counts runes as UTF-16 code units.
func units(rs []rune) int {
	n := 0
	for _, r := range rs {
		if !utf8.ValidRune(r) {
			n++
			continue
		}
		n += len(utf16.Encode([]rune{r}))
	}
	return n
}

// RowMarks finds the marks for every paired removed and added row of a
// hunk, keyed by row index.
func RowMarks(rows []Row) map[int]Span {
	out := map[int]Span{}
	for _, p := range Pairs(rows) {
		if p.Left < 0 || p.Right < 0 || p.Left == p.Right {
			continue
		}
		if a, b, ok := Marks(rows[p.Left].Text, rows[p.Right].Text); ok {
			out[p.Left], out[p.Right] = a, b
		}
	}
	return out
}

// Excerpt is the rows the page shows around lines start..end of f on
// side: the side's lines from ContextLines before start to ContextLines
// after end, with the other side's rows that fall among them. Past maxRows
// rows or maxBytes bytes of text it keeps the commented rows from start
// down, then the context nearest them, and always start's own row. oldLines and newLines are the file's two
// sides. Nil when the lines do not agree with the hunks or the side has
// no such lines.
func Excerpt(f *File, oldLines, newLines []string, side string, start, end, maxRows, maxBytes int) *Hunk {
	rows := Full(f, oldLines, newLines)
	return limitExcerpt(rows, side, start, end, maxRows, maxBytes)
}

// BaseExcerpt combines a bounded set of consecutive base lines with
// the patch rows in that span. Outside patch hunks the base text is
// also the run's text, at its offset after preceding changes.
func BaseExcerpt(f *File, old []Row, start, end, maxRows, maxBytes int) *Hunk {
	if f == nil || !f.Lines() || len(old) == 0 {
		return limitExcerpt(old, Base, start, end, maxRows, maxBytes)
	}
	var rows []Row
	i, delta := 0, 0
	fill := func(until int) {
		for i < len(old) && old[i].Old < until {
			row := old[i]
			row.New = row.Old + delta
			rows = append(rows, row)
			i++
		}
	}
	for _, h := range f.Hunks {
		oldStart := h.OldStart
		if h.OldCount == 0 {
			oldStart++
		}
		fill(oldStart)
		for _, row := range h.Rows {
			if i == len(old) {
				break
			}
			if row.Old == old[i].Old {
				rows = append(rows, row)
				i++
			} else if row.Old == 0 && len(rows) > 0 {
				rows = append(rows, row)
			}
		}
		delta += h.NewCount - h.OldCount
	}
	for ; i < len(old); i++ {
		row := old[i]
		row.New = row.Old + delta
		rows = append(rows, row)
	}
	return limitExcerpt(rows, Base, start, end, maxRows, maxBytes)
}

func limitExcerpt(rows []Row, side string, start, end, maxRows, maxBytes int) *Hunk {
	line := func(r Row) int {
		if side == Base {
			return r.Old
		}
		return r.New
	}
	first, lo, hi := -1, -1, -1
	for i, r := range rows {
		l := line(r)
		if l == start && first < 0 {
			first = i
		}
		if l >= start-ContextLines && (l <= end || l-end <= ContextLines) && l > 0 {
			if lo < 0 {
				lo = i
			}
			hi = i
		}
	}
	if first < 0 {
		return nil
	}
	a, b := first, first
	size := len(rows[first].Text)
	fits := func(i int) bool { return b-a+2 <= maxRows && size+len(rows[i].Text) <= maxBytes }
	// The commented lines first, then context either side in turn.
	for b < hi && line(rows[b+1]) <= end && fits(b+1) {
		b++
		size += len(rows[b].Text)
	}
	for {
		grew := false
		if b < hi && fits(b+1) {
			b++
			size += len(rows[b].Text)
			grew = true
		}
		if a > lo && fits(a-1) {
			a--
			size += len(rows[a].Text)
			grew = true
		}
		if !grew {
			break
		}
	}
	h := &Hunk{Rows: append([]Row(nil), rows[a:b+1]...)}
	h.OldStart, h.OldCount = span(h.Rows, func(r Row) int { return r.Old })
	h.NewStart, h.NewCount = span(h.Rows, func(r Row) int { return r.New })
	return h
}

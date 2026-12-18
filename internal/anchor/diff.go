package anchor

import (
	"bytes"
	"unicode/utf8"
)

// Hunk is a changed region mapping [OldStart,OldEnd) in the old source to
// [NewStart,NewEnd) in the new source. A pure insertion has OldStart==OldEnd;
// a pure deletion has NewStart==NewEnd.
type Hunk struct {
	OldStart int `json:"oldStart"`
	OldEnd   int `json:"oldEnd"`
	NewStart int `json:"newStart"`
	NewEnd   int `json:"newEnd"`
}

type lineSpan struct {
	start, end int
	text       string
}

type diffOpKind int

const (
	opEqual diffOpKind = iota
	opDelete
	opInsert
)

type diffOp[T comparable] struct {
	kind diffOpKind
	val  T
}

// myers computes a shortest edit script from a to b.
func myers[T comparable](a, b []T) []diffOp[T] {
	n, m := len(a), len(b)
	maxD := n + m
	offset := maxD
	v := make([]int, 2*maxD+1)
	trace := make([][]int, 0, maxD+1)
	foundD := -1
	for d := 0; d <= maxD; d++ {
		snap := make([]int, len(v))
		copy(snap, v)
		trace = append(trace, snap)
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[k-1+offset] < v[k+1+offset]) {
				x = v[k+1+offset]
			} else {
				x = v[k-1+offset] + 1
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
			}
			v[k+offset] = x
			if x >= n && y >= m {
				foundD = d
				break
			}
		}
		if foundD >= 0 {
			break
		}
	}
	// Backtrack.
	var rev []diffOp[T]
	x, y := n, m
	for d := foundD; d > 0; d-- {
		vp := trace[d]
		k := x - y
		var prevK int
		if k == -d || (k != d && vp[k-1+offset] < vp[k+1+offset]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := vp[prevK+offset]
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			x--
			y--
			rev = append(rev, diffOp[T]{kind: opEqual, val: a[x]})
		}
		if x == prevX {
			y--
			rev = append(rev, diffOp[T]{kind: opInsert, val: b[y]})
		} else {
			x--
			rev = append(rev, diffOp[T]{kind: opDelete, val: a[x]})
		}
	}
	for x > 0 && y > 0 {
		x--
		y--
		rev = append(rev, diffOp[T]{kind: opEqual, val: a[x]})
	}
	for x > 0 {
		x--
		rev = append(rev, diffOp[T]{kind: opDelete, val: a[x]})
	}
	for y > 0 {
		y--
		rev = append(rev, diffOp[T]{kind: opInsert, val: b[y]})
	}
	// reverse
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	// Coalesce adjacent equal-value equal runs? not necessary.
	return rev
}

func splitLines(b []byte) []lineSpan {
	if len(b) == 0 {
		return nil
	}
	var out []lineSpan
	start := 0
	for i := 0; i < len(b); i++ {
		if b[i] == '\n' {
			out = append(out, lineSpan{start: start, end: i + 1, text: string(b[start : i+1])})
			start = i + 1
		}
	}
	if start < len(b) {
		out = append(out, lineSpan{start: start, end: len(b), text: string(b[start:])})
	}
	return out
}

// Diff computes byte hunks between oldSrc and newSrc. It diffs lines with
// Myers, and refines changed regions at rune granularity so small edits inside
// a line stay precise.
func Diff(oldSrc, newSrc []byte) []Hunk {
	if bytes.Equal(oldSrc, newSrc) {
		return nil
	}
	// Fast path for pure prefix/suffix change.
	if len(oldSrc) == 0 {
		return []Hunk{{OldStart: 0, OldEnd: 0, NewStart: 0, NewEnd: len(newSrc)}}
	}
	if len(newSrc) == 0 {
		return []Hunk{{OldStart: 0, OldEnd: len(oldSrc), NewStart: 0, NewEnd: 0}}
	}

	oldLines := splitLines(oldSrc)
	newLines := splitLines(newSrc)
	oldTexts := make([]string, len(oldLines))
	newTexts := make([]string, len(newLines))
	for i, l := range oldLines {
		oldTexts[i] = l.text
	}
	for i, l := range newLines {
		newTexts[i] = l.text
	}
	// Guard against pathological diff sizes.
	if len(oldLines)+len(newLines) > 20000 {
		return simpleReplace(oldSrc, newSrc)
	}
	ops := myers(oldTexts, newTexts)

	var hunks []Hunk
	oi, ni := 0, 0
	// Pending changed region in byte offsets.
	changeOldStart, changeOldEnd := -1, -1
	changeNewStart, changeNewEnd := -1, -1
	flush := func() {
		if changeOldStart < 0 {
			return
		}
		if changeOldEnd == changeOldStart && changeNewEnd == changeNewStart {
			changeOldStart = -1
			return
		}
		if changeOldEnd > changeOldStart && changeNewEnd > changeNewStart &&
			bytes.Equal(oldSrc[changeOldStart:changeOldEnd], newSrc[changeNewStart:changeNewEnd]) {
			changeOldStart = -1
			return
		}
		hunks = append(hunks, refineHunk(oldSrc[changeOldStart:changeOldEnd], newSrc[changeNewStart:changeNewEnd], changeOldStart, changeNewStart)...)
		changeOldStart = -1
	}
	for _, op := range ops {
		switch op.kind {
		case opEqual:
			flush()
			if oi < len(oldLines) {
				oi++
			}
			if ni < len(newLines) {
				ni++
			}
		case opDelete:
			if changeOldStart < 0 {
				changeOldStart = oldLines[oi].start
				changeNewStart = newLinesStart(newLines, ni)
			}
			changeOldEnd = oldLines[oi].end
			if changeNewEnd < changeNewStart {
				changeNewEnd = changeNewStart
			}
			oi++
		case opInsert:
			if changeOldStart < 0 {
				changeOldStart = oldLinesStart(oldLines, oi)
				changeNewStart = newLines[ni].start
			}
			if changeOldEnd < changeOldStart {
				changeOldEnd = changeOldStart
			}
			changeNewEnd = newLines[ni].end
			ni++
		}
	}
	flush()
	return coalesceHunks(hunks)
}

func oldLinesStart(lines []lineSpan, i int) int {
	if i < len(lines) {
		return lines[i].start
	}
	if len(lines) == 0 {
		return 0
	}
	return lines[len(lines)-1].end
}

func newLinesStart(lines []lineSpan, i int) int {
	if i < len(lines) {
		return lines[i].start
	}
	if len(lines) == 0 {
		return 0
	}
	return lines[len(lines)-1].end
}

func simpleReplace(oldSrc, newSrc []byte) []Hunk {
	// Keep common prefix and suffix bytes.
	pre := 0
	for pre < len(oldSrc) && pre < len(newSrc) && oldSrc[pre] == newSrc[pre] {
		pre++
	}
	// Do not split UTF-8 runes.
	for pre > 0 && !utf8.RuneStart(oldSrc[pre]) {
		pre--
	}
	suf := 0
	for suf < len(oldSrc)-pre && suf < len(newSrc)-pre &&
		oldSrc[len(oldSrc)-1-suf] == newSrc[len(newSrc)-1-suf] {
		suf++
	}
	for suf > 0 && (len(newSrc)-suf >= len(newSrc) || !utf8.RuneStart(newSrc[len(newSrc)-suf])) {
		suf--
	}
	os := pre
	oe := len(oldSrc) - suf
	ns := pre
	ne := len(newSrc) - suf
	if os == oe && ns == ne {
		return nil
	}
	return []Hunk{{OldStart: os, OldEnd: oe, NewStart: ns, NewEnd: ne}}
}

func refineHunk(oldChunk, newChunk []byte, oldBase, newBase int) []Hunk {
	if len(oldChunk) == 0 && len(newChunk) == 0 {
		return nil
	}
	if len(oldChunk) == 0 {
		return []Hunk{{OldStart: oldBase, OldEnd: oldBase, NewStart: newBase, NewEnd: newBase + len(newChunk)}}
	}
	if len(newChunk) == 0 {
		return []Hunk{{OldStart: oldBase, OldEnd: oldBase + len(oldChunk), NewStart: newBase, NewEnd: newBase}}
	}
	oldRunes, oldOff := decodeRunes(oldChunk)
	newRunes, newOff := decodeRunes(newChunk)
	if len(oldRunes)+len(newRunes) > 20000 {
		return []Hunk{{OldStart: oldBase, OldEnd: oldBase + len(oldChunk), NewStart: newBase, NewEnd: newBase + len(newChunk)}}
	}
	// Trim common rune prefix/suffix.
	pre := 0
	for pre < len(oldRunes) && pre < len(newRunes) && oldRunes[pre] == newRunes[pre] {
		pre++
	}
	suf := 0
	for suf < len(oldRunes)-pre && suf < len(newRunes)-pre &&
		oldRunes[len(oldRunes)-1-suf] == newRunes[len(newRunes)-1-suf] {
		suf++
	}
	oldMid := oldRunes[pre : len(oldRunes)-suf]
	newMid := newRunes[pre : len(newRunes)-suf]
	oldByteBase := oldBase + oldOff[pre]
	newByteBase := newBase + newOff[pre]
	if len(oldMid) == 0 && len(newMid) == 0 {
		return nil
	}
	if len(oldMid) == 0 {
		return []Hunk{{OldStart: oldByteBase, OldEnd: oldByteBase, NewStart: newByteBase, NewEnd: newBase + newOff[len(newRunes)-suf]}}
	}
	if len(newMid) == 0 {
		return []Hunk{{OldStart: oldByteBase, OldEnd: oldBase + oldOff[len(oldRunes)-suf], NewStart: newByteBase, NewEnd: newByteBase}}
	}
	ops := myers(oldMid, newMid)
	var hunks []Hunk
	oi, ni := 0, 0
	hStartOld, hStartNew := -1, -1
	hEndOld, hEndNew := 0, 0
	oldByteAt := func(idx int) int {
		if idx >= len(oldMid) {
			return oldBase + oldOff[len(oldRunes)-suf]
		}
		return oldBase + oldOff[pre+idx]
	}
	newByteAt := func(idx int) int {
		if idx >= len(newMid) {
			return newBase + newOff[len(newRunes)-suf]
		}
		return newBase + newOff[pre+idx]
	}
	flush := func() {
		if hStartOld < 0 {
			return
		}
		if hEndOld != hStartOld || hEndNew != hStartNew {
			hunks = append(hunks, Hunk{OldStart: hStartOld, OldEnd: hEndOld, NewStart: hStartNew, NewEnd: hEndNew})
		}
		hStartOld = -1
	}
	for _, op := range ops {
		switch op.kind {
		case opEqual:
			flush()
			oldByteAt(oi)
			oi++
			ni++
		case opDelete:
			if hStartOld < 0 {
				hStartOld = oldByteAt(oi)
				hStartNew = newByteAt(ni)
				hEndOld = hStartOld
				hEndNew = hStartNew
			}
			oi++
			hEndOld = oldByteAt(oi)
		case opInsert:
			if hStartOld < 0 {
				hStartOld = oldByteAt(oi)
				hStartNew = newByteAt(ni)
				hEndOld = hStartOld
				hEndNew = hStartNew
			}
			ni++
			hEndNew = newByteAt(ni)
		}
	}
	flush()
	return hunks
}

func decodeRunes(b []byte) ([]rune, []int) {
	var runes []rune
	var offs []int
	for i := 0; i < len(b); {
		r, size := utf8.DecodeRune(b[i:])
		runes = append(runes, r)
		offs = append(offs, i)
		i += size
	}
	offs = append(offs, len(b))
	return runes, offs
}

func coalesceHunks(h []Hunk) []Hunk {
	if len(h) < 2 {
		return h
	}
	out := []Hunk{h[0]}
	for _, x := range h[1:] {
		p := &out[len(out)-1]
		if x.OldStart <= p.OldEnd && x.NewStart <= p.NewEnd {
			if x.OldEnd > p.OldEnd {
				p.OldEnd = x.OldEnd
			}
			if x.NewEnd > p.NewEnd {
				p.NewEnd = x.NewEnd
			}
			continue
		}
		out = append(out, x)
	}
	return out
}

// MapRangeThroughHunks maps [start,end) in the old source through hunks. It
// reports whether the old range overlapped changed text and whether a non-empty
// mapped range remains. If the range was completely deleted, ok is false.
func MapRangeThroughHunks(start, end int, hunks []Hunk) (newStart, newEnd int, overlapped bool, ok bool) {
	if start < 0 {
		start = 0
	}
	if end < start {
		end = start
	}
	for _, h := range hunks {
		if h.OldStart < h.OldEnd {
			if h.OldStart < end && h.OldEnd > start {
				overlapped = true
			}
		} else if h.OldStart == h.OldEnd {
			if h.OldStart > start && h.OldStart < end {
				overlapped = true
			}
		}
	}
	ns := mapStartOld(start, hunks)
	ne := mapEndOld(end, hunks)
	if ne < ns {
		ne = ns
	}
	if ns == ne {
		return ns, ne, overlapped, false
	}
	return ns, ne, overlapped, true
}

// mapStartOld maps an old range start. Insertions exactly at the position are
// included (the start moves to after the insertion).
func mapStartOld(p int, hunks []Hunk) int {
	for _, h := range hunks {
		if h.OldStart == h.OldEnd {
			if h.OldStart <= p {
				if h.OldStart == p {
					return h.NewEnd
				}
				continue
			}
		}
		if h.OldStart <= p && p < h.OldEnd {
			return h.NewStart
		}
		if h.OldEnd <= p {
			if p == h.OldEnd {
				// continue scanning: there may be another hunk starting here
				// (e.g. insertion) or we can compute shifted position.
			}
		}
	}
	// Position sits in unchanged text: find the last hunk ending at or before p.
	// Insertions at p were handled above for the start boundary.
	last := -1
	lastInsertionAtP := false
	for i, h := range hunks {
		if h.OldStart == h.OldEnd && h.OldStart == p {
			lastInsertionAtP = true
			_ = lastInsertionAtP
			// Start boundary includes the insertion: use this hunk's NewEnd.
			return h.NewEnd
		}
		if h.OldEnd <= p {
			last = i
		}
		if h.OldStart > p {
			break
		}
	}
	if last >= 0 {
		h := hunks[last]
		return h.NewEnd + (p - h.OldEnd)
	}
	return p
}

// mapEndOld maps an old range end. Insertions exactly at the end position stay
// outside the range (the end stays before the insertion).
func mapEndOld(p int, hunks []Hunk) int {
	for _, h := range hunks {
		if h.OldStart < h.OldEnd {
			if h.OldStart < p && p < h.OldEnd {
				return h.NewEnd
			}
			if h.OldEnd == p {
				return h.NewEnd
			}
		}
	}
	last := -1
	for i, h := range hunks {
		if h.OldEnd <= p {
			if h.OldStart == h.OldEnd && h.OldStart == p {
				// Insertion at the end boundary is excluded.
				continue
			}
			last = i
		}
		if h.OldStart > p {
			break
		}
	}
	if last >= 0 {
		h := hunks[last]
		return h.NewEnd + (p - h.OldEnd)
	}
	return p
}

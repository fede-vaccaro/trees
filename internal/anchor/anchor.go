// Package anchor creates and re-resolves comment anchors against changing
// Markdown sources.
package anchor

import (
	"bytes"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"mdreview/internal/doc"
)

const contextBytes = 64

// Anchor stores everything needed to find the same passage again.
type Anchor struct {
	Start       int      `json:"start"`
	End         int      `json:"end"`
	Quote       string   `json:"quote"`
	Prefix      string   `json:"prefix"`
	Suffix      string   `json:"suffix"`
	HeadingPath []string `json:"headingPath,omitempty"`
	BlockIndex  int      `json:"blockIndex"`
	Revision    string   `json:"revision"`
	Unanchored  bool     `json:"unanchored,omitempty"`
}

var ErrEmptySelection = errors.New("empty selection")

// Create builds an anchor for a source byte range. Selections crossing block
// boundaries are normalised to the containing blocks.
func Create(source []byte, start, end int, revision string) (Anchor, error) {
	if start < 0 {
		start = 0
	}
	if end > len(source) {
		end = len(source)
	}
	if start >= end {
		return Anchor{}, ErrEmptySelection
	}
	sm := doc.Analyze(source)
	start, end = normalizeToBlocks(source, start, end, sm)
	if start >= end {
		return Anchor{}, ErrEmptySelection
	}
	a := Anchor{Start: start, End: end, Quote: string(source[start:end]), Revision: revision}
	a.Prefix, a.Suffix = contextAround(source, start, end)
	if b := blockAt(sm.Blocks, start); b != nil {
		a.HeadingPath = append([]string(nil), b.HeadingPath...)
		a.BlockIndex = b.Index
	}
	return a, nil
}

// ReanchorSelection replaces an anchor using a new source selection.
func ReanchorSelection(source []byte, start, end int, revision string) (Anchor, error) {
	return Create(source, start, end, revision)
}

func normalizeToBlocks(source []byte, start, end int, sm *doc.SourceMap) (int, int) {
	if len(sm.Blocks) == 0 {
		return start, end
	}
	bs := blockContaining(sm.Blocks, start, false)
	be := blockContaining(sm.Blocks, end, true)
	if bs == nil || be == nil {
		return start, end
	}
	if bs.ID == be.ID {
		// Snap to the block if the selection sits on whitespace just outside.
		if start < bs.SrcStart {
			start = bs.SrcStart
		}
		if end > bs.SrcEnd {
			end = bs.SrcEnd
		}
		return start, end
	}
	if bs.SrcStart < end && start < be.SrcEnd {
		start = bs.SrcStart
		end = be.SrcEnd
	}
	return start, end
}

func blockContaining(blocks []doc.Block, pos int, preferEnd bool) *doc.Block {
	for i := range blocks {
		b := &blocks[i]
		if preferEnd {
			if b.SrcStart < pos && pos <= b.SrcEnd {
				return b
			}
		} else if b.SrcStart <= pos && pos < b.SrcEnd {
			return b
		}
	}
	// Find nearest block.
	var best *doc.Block
	bestDist := int(^uint(0) >> 1)
	for i := range blocks {
		b := &blocks[i]
		d := 0
		if pos < b.SrcStart {
			d = b.SrcStart - pos
		} else if pos > b.SrcEnd {
			d = pos - b.SrcEnd
		}
		if d < bestDist {
			bestDist = d
			best = b
		}
	}
	return best
}

func blockAt(blocks []doc.Block, pos int) *doc.Block {
	for i := range blocks {
		b := &blocks[i]
		if b.SrcStart <= pos && pos < b.SrcEnd {
			return b
		}
	}
	if len(blocks) == 0 {
		return nil
	}
	// Prefer the last block starting at or before pos.
	var best *doc.Block
	for i := range blocks {
		b := &blocks[i]
		if b.SrcStart <= pos {
			best = b
		}
	}
	if best != nil {
		return best
	}
	return &blocks[0]
}

func contextAround(source []byte, start, end int) (string, string) {
	ps := start - contextBytes
	if ps < 0 {
		ps = 0
	}
	for ps < start && !utf8.RuneStart(source[ps]) {
		ps++
	}
	pe := end + contextBytes
	if pe > len(source) {
		pe = len(source)
	}
	for pe > end && pe < len(source) && !utf8.RuneStart(source[pe]) {
		pe--
	}
	return string(source[ps:start]), string(source[end:pe])
}

func makeResolved(a Anchor, source []byte, start, end int, revision string, blocks []doc.Block) Anchor {
	na := Anchor{
		Start:    start,
		End:      end,
		Quote:    string(source[start:end]),
		Revision: revision,
	}
	na.Prefix, na.Suffix = contextAround(source, start, end)
	if b := blockAt(blocks, start); b != nil {
		na.HeadingPath = append([]string(nil), b.HeadingPath...)
		na.BlockIndex = b.Index
	} else {
		na.HeadingPath = append([]string(nil), a.HeadingPath...)
		na.BlockIndex = a.BlockIndex
	}
	return na
}

// ResolveEditThrough resolves the anchor of the thread whose run produced the
// new revision. It uses the diff hunks first: an overlapping range follows the
// changed range; an unchanged range moves with the edit.
func ResolveEditThrough(a Anchor, source []byte, revision string, hunks []Hunk) (Anchor, bool) {
	sm := doc.Analyze(source)
	if hunks != nil {
		ns, ne, _, ok := MapRangeThroughHunks(a.Start, a.End, hunks)
		if ok && ns >= 0 && ne <= len(source) && ne > ns {
			// Even an overlapping range follows the resulting text. For
			// unchanged text, the quote will still equal the old quote.
			return makeResolved(a, source, ns, ne, revision, sm.Blocks), true
		}
		// A completely deleted range is unanchored rather than silently
		// attaching elsewhere.
		if !ok {
			na := a
			na.Unanchored = true
			return na, false
		}
	}
	// No hunks means unchanged content; try normal resolution.
	return Resolve(a, source, revision)
}

// Resolve locates the anchor in source using the anchor rules: same-revision
// range, exact quote (section then document), whitespace-normalised/fuzzy
// match, otherwise unanchored.
func Resolve(a Anchor, source []byte, revision string) (Anchor, bool) {
	sm := doc.Analyze(source)
	// Trust the byte range only when resolving against the same revision.
	if a.Revision == revision && !a.Unanchored && a.Start >= 0 && a.End <= len(source) && a.End > a.Start &&
		string(source[a.Start:a.End]) == a.Quote {
		return makeResolved(a, source, a.Start, a.End, revision, sm.Blocks), true
	}
	if a.Quote == "" {
		na := a
		na.Unanchored = true
		return na, false
	}
	secStart, secEnd, hasSection := sectionForPath(sm.Outline, source, a.HeadingPath)

	// 1. Exact quote, section first then whole document.
	if hasSection {
		if start, ok := pickExact(a, source, a.Quote, secStart, secEnd, sm.Blocks); ok {
			return makeResolved(a, source, start, start+len(a.Quote), revision, sm.Blocks), true
		}
	}
	if start, ok := pickExact(a, source, a.Quote, 0, len(source), sm.Blocks); ok {
		return makeResolved(a, source, start, start+len(a.Quote), revision, sm.Blocks), true
	}

	// 2. Normalised or fuzzy match, section first then whole document.
	if hasSection {
		if start, end, ok := fuzzyResolve(a, source, revision, secStart, secEnd, sm.Blocks); ok {
			return makeResolved(a, source, start, end, revision, sm.Blocks), true
		}
	}
	if start, end, ok := fuzzyResolve(a, source, revision, 0, len(source), sm.Blocks); ok {
		return makeResolved(a, source, start, end, revision, sm.Blocks), true
	}

	na := a
	na.Unanchored = true
	return na, false
}

func sectionForPath(outline []doc.OutlineEntry, source []byte, path []string) (int, int, bool) {
	if len(path) == 0 || len(outline) == 0 {
		return 0, 0, false
	}
	type frame struct {
		level int
		text  string
	}
	var stack []frame
	matchIdx := -1
	matchLevel := 0
	for i, h := range outline {
		for len(stack) > 0 && stack[len(stack)-1].level >= h.Level {
			stack = stack[:len(stack)-1]
		}
		stack = append(stack, frame{level: h.Level, text: h.Text})
		if len(stack) == len(path) {
			ok := true
			for j := range path {
				if stack[j].text != path[j] {
					ok = false
					break
				}
			}
			if ok {
				matchIdx = i
				matchLevel = h.Level
				break
			}
		}
	}
	if matchIdx < 0 {
		return 0, 0, false
	}
	start := outline[matchIdx].SrcStart
	// Section includes the heading itself through just before the next heading
	// at the same or a higher level.
	end := len(source)
	for i := matchIdx + 1; i < len(outline); i++ {
		if outline[i].Level <= matchLevel {
			end = outline[i].SrcStart
			break
		}
	}
	return start, end, true
}

func exactMatches(source []byte, quote string, limitStart, limitEnd int) []int {
	if limitStart < 0 {
		limitStart = 0
	}
	if limitEnd > len(source) {
		limitEnd = len(source)
	}
	if limitStart >= limitEnd || len(quote) == 0 || len(quote) > limitEnd-limitStart {
		return nil
	}
	region := source[limitStart:limitEnd]
	q := []byte(quote)
	var out []int
	for i := 0; i+len(q) <= len(region); {
		p := bytes.Index(region[i:], q)
		if p < 0 {
			break
		}
		out = append(out, limitStart+i+p)
		i += p + 1 // allow overlapping occurrences
	}
	return out
}

func pickExact(a Anchor, source []byte, quote string, limitStart, limitEnd int, blocks []doc.Block) (int, bool) {
	matches := exactMatches(source, quote, limitStart, limitEnd)
	if len(matches) == 0 {
		return 0, false
	}
	if len(matches) == 1 {
		return matches[0], true
	}
	type scored struct {
		pos int
		ctx int
	}
	var best, second *scored
	for _, m := range matches {
		sc := scored{pos: m, ctx: contextMatchScore(a, source, m, m+len(quote))}
		if best == nil || sc.ctx > best.ctx {
			if best != nil {
				second = best
			}
			cp := sc
			best = &cp
		} else if second == nil || sc.ctx > second.ctx {
			cp := sc
			second = &cp
		}
	}
	if best == nil {
		return 0, false
	}
	if second == nil {
		return best.pos, true
	}
	if best.ctx > second.ctx && best.ctx > 0 {
		return best.pos, true
	}
	// Ambiguous: never attach silently.
	return 0, false
}

func contextMatchScore(a Anchor, source []byte, start, end int) int {
	pre := a.Prefix
	suf := a.Suffix
	score := 0
	// Longest common suffix of prefix and source before start.
	maxPre := len(pre)
	if start < maxPre {
		maxPre = start
	}
	for n := maxPre; n > 0; n-- {
		if string(source[start-n:start]) == pre[len(pre)-n:] {
			score += n
			break
		}
	}
	maxSuf := len(suf)
	if len(source)-end < maxSuf {
		maxSuf = len(source) - end
	}
	for n := maxSuf; n > 0; n-- {
		if string(source[end:end+n]) == suf[:n] {
			score += n
			break
		}
	}
	return score
}

// --- Normalisation and fuzzy matching ---

type normText struct {
	s   []byte
	pos []int // source byte offset for each normalized byte
}

func normalize(src []byte) normText {
	var ns []byte
	var pos []int
	i := 0
	for i < len(src) {
		r, size := utf8.DecodeRune(src[i:])
		if unicode.IsSpace(r) {
			j := i
			for j < len(src) {
				r2, s2 := utf8.DecodeRune(src[j:])
				if !unicode.IsSpace(r2) {
					break
				}
				j += s2
			}
			ns = append(ns, ' ')
			pos = append(pos, i)
			i = j
			continue
		}
		for k := 0; k < size; k++ {
			ns = append(ns, src[i+k])
			pos = append(pos, i+k)
		}
		i += size
	}
	// Trim leading/trailing spaces.
	start := 0
	for start < len(ns) && ns[start] == ' ' {
		start++
	}
	end := len(ns)
	for end > start && ns[end-1] == ' ' {
		end--
	}
	return normText{s: ns[start:end], pos: pos[start:end]}
}

type normToken struct {
	start, end int // byte offsets in normText.s
	lower      string
}

func tokenizeNorm(s []byte) []normToken {
	var toks []normToken
	i := 0
	for i < len(s) {
		for i < len(s) && s[i] == ' ' {
			i++
		}
		if i >= len(s) {
			break
		}
		j := i
		for j < len(s) && s[j] != ' ' {
			j++
		}
		toks = append(toks, normToken{start: i, end: j, lower: strings.ToLower(string(s[i:j]))})
		i = j
	}
	return toks
}

func normalizeString(s string) string {
	return string(normalize([]byte(s)).s)
}

type fuzzyCandidate struct {
	start, end int // source bytes
	textSim    float64
	ctxSim     float64
	score      float64
}

func fuzzyResolve(a Anchor, source []byte, revision string, limitStart, limitEnd int, blocks []doc.Block) (int, int, bool) {
	nt := normalize(source)
	if len(nt.s) == 0 {
		return 0, 0, false
	}
	tokens := tokenizeNorm(nt.s)
	if len(tokens) < 1 {
		return 0, 0, false
	}
	// Restrict token indices to the source window.
	var filtered []normToken
	for _, t := range tokens {
		origStart := nt.pos[t.start]
		if origStart >= limitStart && origStart < limitEnd {
			filtered = append(filtered, t)
		}
	}
	tokens = filtered
	if len(tokens) == 0 {
		return 0, 0, false
	}
	qNorm := normalize([]byte(a.Quote)).s
	if len(qNorm) == 0 {
		return 0, 0, false
	}
	qToks := tokenizeNorm(qNorm)
	if len(qToks) == 0 {
		return 0, 0, false
	}
	qStr := string(qNorm)
	qRunelen := utf8.RuneCount(qNorm)
	m := len(qToks)

	// Choose seed tokens: rare quote words plus tokens near the old block.
	freq := map[string]int{}
	for _, t := range tokens {
		freq[t.lower]++
	}
	seedWords := map[string]bool{}
	type wf struct {
		w string
		n int
	}
	var present []wf
	for _, qt := range qToks {
		if freq[qt.lower] > 0 {
			present = append(present, wf{qt.lower, freq[qt.lower]})
		}
	}
	if len(present) > 0 {
		// Pick up to three rare words (stable order by frequency then word).
		for i := 0; i < len(present); i++ {
			for j := i + 1; j < len(present); j++ {
				if present[j].n < present[i].n || (present[j].n == present[i].n && present[j].w < present[i].w) {
					present[i], present[j] = present[j], present[i]
				}
			}
		}
		for i := 0; i < len(present) && i < 3; i++ {
			seedWords[present[i].w] = true
		}
	}
	minCount := m - 2
	if minCount < 1 {
		minCount = 1
	}
	maxCount := m + 3
	if m > 6 {
		maxCount = m + m/3
	}
	seedIdx := map[int]bool{}
	// Any window containing a rare quote word may start up to maxCount-1 tokens
	// before that word.
	for i, t := range tokens {
		if seedWords[t.lower] {
			from := i - maxCount + 1
			if from < 0 {
				from = 0
			}
			for k := from; k <= i; k++ {
				seedIdx[k] = true
			}
		}
	}
	// Include tokens from the expected block position.
	if len(blocks) > 0 && a.BlockIndex >= 0 {
		for i, t := range tokens {
			orig := nt.pos[t.start]
			if b := blockAt(blocks, orig); b != nil {
				if b.Index == a.BlockIndex {
					seedIdx[i] = true
				}
			}
		}
	}
	if len(seedIdx) > 800 {
		// Keep the earliest 800 deterministic seeds to bound work on huge docs.
		n := 0
		for i := range seedIdx {
			if n >= 800 {
				delete(seedIdx, i)
			}
			n++
		}
	}
	oldPre := normalizeString(a.Prefix)
	oldSuf := normalizeString(a.Suffix)
	if len(oldPre) > contextBytes {
		oldPre = oldPre[len(oldPre)-contextBytes:]
	}
	if len(oldSuf) > contextBytes {
		oldSuf = oldSuf[:contextBytes]
	}
	ctxDenom := len(oldPre) + len(oldSuf)
	if ctxDenom == 0 {
		ctxDenom = 1
	}
	const maxCandidates = 400
	var cands []fuzzyCandidate
	for i := range tokens {
		if !seedIdx[i] {
			continue
		}
		maxJ := i + maxCount - 1
		if maxJ >= len(tokens) {
			maxJ = len(tokens) - 1
		}
		for j := i + minCount - 1; j <= maxJ; j++ {
			if j < i {
				continue
			}
			if j-i+1 < minCount {
				continue
			}
			cs := tokens[i].start
			ce := tokens[j].end
			cand := nt.s[cs:ce]
			clen := utf8.RuneCount(cand)
			if float64(clen) < 0.5*float64(qRunelen) || float64(clen) > 2.0*float64(qRunelen) {
				continue
			}
			textSim := runeSimilarity(qStr, string(cand))
			if textSim < 0.55 {
				continue
			}
			// Context similarity in normalized space, using normalized source
			// around the candidate.
			preMatch := 0
			if len(oldPre) > 0 {
				// Match suffix of oldPre against normalized source before cs.
				before := bytes.TrimRight(nt.s[maxInt(0, cs-len(oldPre)):cs], " ")
				max := len(oldPre)
				if len(before) < max {
					max = len(before)
				}
				for n := max; n > 0; n-- {
					if string(before[len(before)-n:]) == oldPre[len(oldPre)-n:] {
						preMatch = n
						break
					}
				}
			}
			sufMatch := 0
			if len(oldSuf) > 0 {
				after := bytes.TrimLeft(nt.s[ce:minInt(len(nt.s), ce+len(oldSuf))], " ")
				max := len(oldSuf)
				if len(after) < max {
					max = len(after)
				}
				for n := max; n > 0; n-- {
					if string(after[:n]) == oldSuf[:n] {
						sufMatch = n
						break
					}
				}
			}
			ctxSim := float64(preMatch+sufMatch) / float64(ctxDenom)
			score := 0.8*textSim + 0.2*ctxSim
			if score < 0.68 {
				continue
			}
			srcStart := nt.pos[cs]
			srcEnd := nt.pos[ce-1] + 1
			cands = append(cands, fuzzyCandidate{start: srcStart, end: srcEnd, textSim: textSim, ctxSim: ctxSim, score: score})
			if len(cands) >= maxCandidates {
				break
			}
		}
		if len(cands) >= maxCandidates {
			break
		}
	}
	if len(cands) == 0 {
		return 0, 0, false
	}
	// Pick best; merge overlapping candidates by keeping the best.
	best := cands[0]
	for _, c := range cands[1:] {
		if c.score > best.score || (c.score == best.score && c.textSim > best.textSim) {
			best = c
		}
	}
	if best.textSim < 0.65 || best.score < 0.70 {
		return 0, 0, false
	}
	// Runner-up must be disjoint; overlapping windows are the same passage.
	runner := -1.0
	for _, c := range cands {
		if rangesOverlap(c.start, c.end, best.start, best.end) {
			continue
		}
		if c.score > runner {
			runner = c.score
		}
	}
	if runner >= 0 && best.score-runner < 0.08 {
		return 0, 0, false
	}
	return best.start, best.end, true
}

func rangesOverlap(aS, aE, bS, bE int) bool {
	return aS < bE && bS < aE
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func runeSimilarity(a, b string) float64 {
	ra := []rune(a)
	rb := []rune(b)
	if len(ra) == 0 && len(rb) == 0 {
		return 1
	}
	if len(ra) == 0 || len(rb) == 0 {
		return 0
	}
	// Quick length-ratio bound.
	maxLen := len(ra)
	if len(rb) > maxLen {
		maxLen = len(rb)
	}
	if float64(absInt(len(ra)-len(rb)))/float64(maxLen) > 0.45 {
		return 0
	}
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := 0; j <= len(rb); j++ {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := cur[j-1] + 1
			sub := prev[j-1] + cost
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			cur[j] = m
		}
		prev, cur = cur, prev
	}
	dist := prev[len(rb)]
	return 1 - float64(dist)/float64(maxLen)
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

package doc

import (
	"strconv"
	"unicode/utf8"

	"github.com/yuin/goldmark/util"
)

// Run maps a UTF-8 byte interval of a leaf's rendered text to a UTF-8 byte
// interval in the Markdown source. Normal text has equal lengths; escapes,
// entities and generated substitutions may differ. Runs are ordered by RStart.
type Run struct {
	RStart int `json:"rStart"`
	REnd   int `json:"rEnd"`
	SStart int `json:"sStart"`
	SEnd   int `json:"sEnd"`
}

// Leaf is one selectable run of rendered text.
type Leaf struct {
	ID       string `json:"id"`
	Block    string `json:"block"`
	SrcStart int    `json:"srcStart"`
	SrcEnd   int    `json:"srcEnd"`
	Text     string `json:"text"`
	Runs     []Run  `json:"runs"`
}

// Block is one selectable structural block.
type Block struct {
	ID          string   `json:"id"`
	Kind        string   `json:"kind"`
	SrcStart    int      `json:"srcStart"`
	SrcEnd      int      `json:"srcEnd"`
	HeadingPath []string `json:"headingPath"`
	Contexts    []string `json:"contexts,omitempty"`
	Index       int      `json:"index"`
}

// OutlineEntry is a heading in document order.
type OutlineEntry struct {
	Level    int    `json:"level"`
	Text     string `json:"text"`
	ID       string `json:"id"`
	SrcStart int    `json:"srcStart"`
	SrcEnd   int    `json:"srcEnd"`
}

// SourceMap is the positional map of a rendered document.
type SourceMap struct {
	Leaves  []Leaf         `json:"leaves"`
	Blocks  []Block        `json:"blocks"`
	Outline []OutlineEntry `json:"outline"`
}

type textResult struct {
	plain    []byte
	runs     []Run
	srcStart int
	srcEnd   int
}

func appendRun(runs []Run, r Run) []Run {
	if len(runs) > 0 {
		p := &runs[len(runs)-1]
		// Merge contiguous direct 1:1 runs.
		if p.REnd == r.RStart && p.SEnd == r.SStart &&
			p.REnd-p.RStart == p.SEnd-p.SStart &&
			r.REnd-r.RStart == r.SEnd-r.SStart {
			p.REnd = r.REnd
			p.SEnd = r.SEnd
			return runs
		}
	}
	return append(runs, r)
}

// transformText mirrors Goldmark's default HTML writer: it resolves backslash
// escapes and HTML entities, producing the plain text that ends up in the DOM
// together with source runs for every rendered piece.
func transformText(src []byte, base int) textResult {
	var tr textResult
	if len(src) == 0 {
		return tr
	}
	addNormal := func(b []byte, sStart int) {
		if len(b) == 0 {
			return
		}
		rStart := len(tr.plain)
		tr.plain = append(tr.plain, b...)
		tr.runs = appendRun(tr.runs, Run{RStart: rStart, REnd: len(tr.plain), SStart: sStart, SEnd: sStart + len(b)})
	}
	addSpecial := func(rendered []byte, sStart, sEnd int) {
		if len(rendered) == 0 {
			return
		}
		// Split multi-rune entities so each rune maps to its own source piece.
		if utf8.RuneCount(rendered) > 1 {
			// Map each rune to sStart..sEnd (proportional is unavailable; all
			// runes share the entity span, boundaries only matter at ends).
			rStart := len(tr.plain)
			tr.plain = append(tr.plain, rendered...)
			tr.runs = appendRun(tr.runs, Run{RStart: rStart, REnd: len(tr.plain), SStart: sStart, SEnd: sEnd})
			return
		}
		rStart := len(tr.plain)
		tr.plain = append(tr.plain, rendered...)
		tr.runs = appendRun(tr.runs, Run{RStart: rStart, REnd: len(tr.plain), SStart: sStart, SEnd: sEnd})
	}

	limit := len(src)
	n := 0
	escaped := false
	for i := 0; i < limit; i++ {
		c := src[i]
		if escaped {
			if util.IsPunct(c) {
				addNormal(src[n:i-1], base+n)
				addSpecial(src[i:i+1], base+i-1, base+i+1)
				n = i + 1
				escaped = false
				continue
			}
			escaped = false
		}
		if c == 0 {
			addNormal(src[n:i], base+n)
			addSpecial([]byte("\uFFFD"), base+i, base+i+1)
			n = i + 1
			continue
		}
		if c == '&' {
			pos := i
			next := i + 1
			handled := false
			if next < limit && src[next] == '#' {
				nnext := next + 1
				if nnext < limit {
					nc := src[nnext]
					if nc == 'x' || nc == 'X' {
						start := nnext + 1
						ii, ok := util.ReadWhile(src, [2]int{start, limit}, util.IsHexDecimal)
						if ok && ii < limit && src[ii] == ';' && ii-start < 7 {
							v, _ := strconv.ParseUint(util.BytesToReadOnlyString(src[start:ii]), 16, 32)
							addNormal(src[n:pos], base+n)
							r := util.ToValidRune(rune(v))
							addSpecial(utf8.AppendRune(nil, r), base+pos, base+ii+1)
							i = ii
							n = ii + 1
							handled = true
						}
					} else if nc >= '0' && nc <= '9' {
						start := nnext
						ii, ok := util.ReadWhile(src, [2]int{start, limit}, util.IsNumeric)
						if ok && ii < limit && ii-start < 8 && src[ii] == ';' {
							v, _ := strconv.ParseUint(util.BytesToReadOnlyString(src[start:ii]), 10, 32)
							addNormal(src[n:pos], base+n)
							r := util.ToValidRune(rune(v))
							addSpecial(utf8.AppendRune(nil, r), base+pos, base+ii+1)
							i = ii
							n = ii + 1
							handled = true
						}
					}
				}
			} else if next < limit {
				start := next
				ii, ok := util.ReadWhile(src, [2]int{start, limit}, util.IsAlphaNumeric)
				if ok && ii < limit && src[ii] == ';' {
					name := util.BytesToReadOnlyString(src[start:ii])
					if ent, ok := util.LookUpHTML5EntityByName(name); ok {
						addNormal(src[n:pos], base+n)
						addSpecial(ent.Characters, base+pos, base+ii+1)
						i = ii
						n = ii + 1
						handled = true
					}
				}
			}
			if handled {
				continue
			}
			i = next - 1
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		escaped = false
	}
	addNormal(src[n:], base+n)
	if len(tr.runs) > 0 {
		tr.srcStart = tr.runs[0].SStart
		tr.srcEnd = tr.runs[len(tr.runs)-1].SEnd
	} else {
		tr.srcStart = base
		tr.srcEnd = base + len(src)
	}
	return tr
}

// directText builds a textResult for content that is rendered verbatim
// (code, raw HTML rendered as text) without escape/entity resolution.
func directText(src []byte, base int) textResult {
	tr := textResult{plain: append([]byte(nil), src...), srcStart: base, srcEnd: base + len(src)}
	if len(src) > 0 {
		tr.runs = []Run{{RStart: 0, REnd: len(src), SStart: base, SEnd: base + len(src)}}
	}
	return tr
}

// directTextWithReplacement builds a mapped result where rendered text equals
// source bytes except that each '\n' can map to a longer source sequence (e.g.
// code span newline folded to a space). It is used for code spans.
func directCodeSpanText(src []byte, base int) textResult {
	var tr textResult
	for i, b := range src {
		if b == '\n' {
			rStart := len(tr.plain)
			tr.plain = append(tr.plain, ' ')
			tr.runs = appendRun(tr.runs, Run{RStart: rStart, REnd: rStart + 1, SStart: base + i, SEnd: base + i + 1})
			continue
		}
		rStart := len(tr.plain)
		tr.plain = append(tr.plain, b)
		tr.runs = appendRun(tr.runs, Run{RStart: rStart, REnd: rStart + 1, SStart: base + i, SEnd: base + i + 1})
	}
	tr.srcStart = base
	tr.srcEnd = base + len(src)
	return tr
}

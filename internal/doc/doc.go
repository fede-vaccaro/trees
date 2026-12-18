// Package doc renders Markdown to sanitized HTML and produces a source map
// tying rendered text leaves and blocks to UTF-8 byte ranges in the source.
package doc

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
)

// Options controls rendering details that depend on the serving context.
type Options struct {
	// AssetURL, when set, rewrites local link and image destinations. It
	// receives the raw destination from the Markdown source.
	AssetURL func(raw string) string
}

// Result is the output of rendering one Markdown document.
type Result struct {
	HTML string
	Map  SourceMap
}

// Markdown returns a configured Goldmark instance using our node renderer if
// st is non-nil. Parser extensions are always present.
func newMarkdown(st *renderState) goldmark.Markdown {
	opts := []goldmark.Option{
		goldmark.WithExtensions(extension.GFM, extension.Footnote, extension.DefinitionList),
	}
	if st != nil {
		opts = append(opts, goldmark.WithRendererOptions(
			rendererWithNodeRenderer(st),
		))
	}
	return goldmark.New(opts...)
}

// Analyze parses source and returns blocks and outline without rendering.
func Analyze(source []byte) *SourceMap {
	st := newRenderState(source, Options{})
	md := newMarkdown(nil)
	root := md.Parser().Parse(text.NewReader(source))
	st.computeAutoLinks(root)
	st.analyze(root)
	sm := st.sm
	return &sm
}

func newRenderState(source []byte, opts Options) *renderState {
	return &renderState{
		source:      source,
		opts:        opts,
		nodeBlock:   map[ast.Node]int{},
		leafBlock:   map[ast.Node]int{},
		headingInfo: map[*ast.Heading]headingData{},
		autoLinks:   map[*ast.AutoLink]autoLinkData{},
	}
}

type headingData struct {
	ID   string
	Text string
}

type autoLinkData struct {
	Start int
	End   int
	Label []byte
}

type renderState struct {
	source      []byte
	opts        Options
	sm          SourceMap
	nodeBlock   map[ast.Node]int
	leafBlock   map[ast.Node]int
	headingInfo map[*ast.Heading]headingData
	autoLinks   map[*ast.AutoLink]autoLinkData
	usedSlugs   map[string]int
}

type headingFrame struct {
	level int
	text  string
	id    string
}

type walkCtx struct {
	headings []headingFrame
}

func headingPath(ctx *walkCtx) []string {
	if len(ctx.headings) == 0 {
		return nil
	}
	// Nearest ancestor first is rarely useful; keep document order.
	out := make([]string, len(ctx.headings))
	for i, h := range ctx.headings {
		out[i] = h.text
	}
	return out
}

func (st *renderState) analyze(root ast.Node) {
	if st.usedSlugs == nil {
		st.usedSlugs = map[string]int{}
	}
	st.walkBlocks(root, &walkCtx{}, -1)
}

func (st *renderState) walkBlocks(n ast.Node, ctx *walkCtx, curBlock int) {
	// Headings update the active heading stack before their own block is made.
	if h, ok := n.(*ast.Heading); ok {
		for len(ctx.headings) > 0 && ctx.headings[len(ctx.headings)-1].level >= h.Level {
			ctx.headings = ctx.headings[:len(ctx.headings)-1]
		}
		title := plainText(h, st.source)
		id := st.slug(title)
		ctx.headings = append(ctx.headings, headingFrame{level: h.Level, text: title, id: id})
		start, end := linesRange(h)
		st.headingInfo[h] = headingData{ID: id, Text: title}
		st.sm.Outline = append(st.sm.Outline, OutlineEntry{Level: h.Level, Text: title, ID: id, SrcStart: start, SrcEnd: end})
	}

	blockNodes := selectableBlockNode(n)
	if blockNodes {
		kind, start, end := st.blockKindAndRange(n, ctx)
		if end > start {
			idx := len(st.sm.Blocks)
			st.sm.Blocks = append(st.sm.Blocks, Block{
				ID:          fmt.Sprintf("b%d", idx),
				Kind:        kind,
				SrcStart:    start,
				SrcEnd:      end,
				HeadingPath: headingPath(ctx),
				Contexts:    blockContexts(n),
				Index:       idx,
			})
			if h, ok := n.(*ast.Heading); ok {
				_ = h
			}
			st.nodeBlock[n] = idx
			curBlock = idx
		}
	}

	switch n.Kind() {
	case ast.KindImage:
		return // alt text is not a selectable text leaf
	case ast.KindCodeSpan:
		if curBlock >= 0 {
			st.leafBlock[n] = curBlock
		}
		return
	case ast.KindFencedCodeBlock, ast.KindCodeBlock:
		return
	case extast.KindFootnoteLink, extast.KindFootnoteBacklink, extast.KindTaskCheckBox:
		return
	case ast.KindLinkReferenceDefinition:
		return
	}

	if n.Kind() == ast.KindText {
		if curBlock >= 0 {
			st.leafBlock[n] = curBlock
		}
	}
	if n.Kind() == ast.KindRawHTML && curBlock >= 0 {
		st.leafBlock[n] = curBlock
	}
	if a, ok := n.(*ast.AutoLink); ok {
		if curBlock >= 0 {
			st.leafBlock[a] = curBlock
		}
		return
	}

	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		st.walkBlocks(c, ctx, curBlock)
	}
	// Keep heading frames active for siblings; block-local curBlock naturally
	// returns to the caller's value.
}

func selectableBlockNode(n ast.Node) bool {
	switch n.Kind() {
	case ast.KindHeading, ast.KindParagraph, ast.KindTextBlock,
		ast.KindFencedCodeBlock, ast.KindCodeBlock, ast.KindHTMLBlock,
		extast.KindTableCell, extast.KindDefinitionTerm:
		return true
	}
	return false
}

func (st *renderState) blockKindAndRange(n ast.Node, ctx *walkCtx) (string, int, int) {
	kind := "paragraph"
	switch n.Kind() {
	case ast.KindHeading:
		kind = "heading"
	case ast.KindParagraph:
		kind = "paragraph"
	case ast.KindTextBlock:
		if n.Parent() != nil && n.Parent().Kind() == ast.KindListItem {
			kind = "list_item"
		} else if n.Parent() != nil && n.Parent().Kind() == extast.KindDefinitionDescription {
			kind = "definition"
		}
	case extast.KindTableCell:
		kind = "table_cell"
	case extast.KindDefinitionTerm:
		kind = "definition_term"
	case ast.KindFencedCodeBlock, ast.KindCodeBlock:
		kind = "code_block"
	case ast.KindHTMLBlock:
		kind = "html"
	}
	if n.Kind() == extast.KindTableCell || n.Kind() == extast.KindDefinitionTerm {
		s, e := contentRange(n, st.source, st.autoLinks)
		return kind, s, e
	}
	if hasLines(n) {
		s, e := linesRange(n)
		if e > s {
			return kind, s, e
		}
	}
	s, e := contentRange(n, st.source, st.autoLinks)
	return kind, s, e
}

func hasLines(n ast.Node) bool {
	if n.Type() != ast.TypeBlock {
		return false
	}
	return n.Lines().Len() > 0
}

func linesRange(n ast.Node) (int, int) {
	lines := n.Lines()
	if lines.Len() == 0 {
		return 0, 0
	}
	return lines.At(0).Start, lines.At(lines.Len() - 1).Stop
}

func blockContexts(n ast.Node) []string {
	var ctx []string
	for p := n.Parent(); p != nil; p = p.Parent() {
		switch p.Kind() {
		case ast.KindBlockquote:
			ctx = appendUnique(ctx, "blockquote")
		case ast.KindListItem, ast.KindList:
			ctx = appendUnique(ctx, "list_item")
		case extast.KindFootnote:
			ctx = appendUnique(ctx, "footnote")
		case extast.KindDefinitionDescription, extast.KindDefinitionList:
			ctx = appendUnique(ctx, "definition")
		case extast.KindTable:
			ctx = appendUnique(ctx, "table")
		case extast.KindTableHeader:
			ctx = appendUnique(ctx, "table_header")
		}
	}
	return ctx
}

func appendUnique(s []string, v string) []string {
	for _, x := range s {
		if x == v {
			return s
		}
	}
	return append(s, v)
}

func contentRange(n ast.Node, source []byte, autoLinks map[*ast.AutoLink]autoLinkData) (int, int) {
	start, end := -1, -1
	consider := func(s, e int) {
		if e <= s {
			return
		}
		if start < 0 || s < start {
			start = s
		}
		if e > end {
			end = e
		}
	}
	var walk func(ast.Node)
	walk = func(node ast.Node) {
		switch x := node.(type) {
		case *ast.Image:
			return
		case *ast.Text:
			consider(x.Segment.Start, x.Segment.Stop)
			return
		case *ast.CodeSpan:
			for c := x.FirstChild(); c != nil; c = c.NextSibling() {
				if t, ok := c.(*ast.Text); ok {
					consider(t.Segment.Start, t.Segment.Stop)
				}
			}
			return
		case *ast.RawHTML:
			for i := 0; i < x.Segments.Len(); i++ {
				seg := x.Segments.At(i)
				consider(seg.Start, seg.Stop)
			}
			return
		case *ast.AutoLink:
			if d, ok := autoLinks[x]; ok {
				consider(d.Start, d.End)
			}
			return
		}
		if node.Kind() == extast.KindFootnoteLink || node.Kind() == extast.KindFootnoteBacklink || node.Kind() == extast.KindTaskCheckBox {
			return
		}
		for c := node.FirstChild(); c != nil; c = c.NextSibling() {
			walk(c)
		}
	}
	walk(n)
	return start, end
}

func plainText(n ast.Node, source []byte) string {
	var b strings.Builder
	var walk func(ast.Node)
	walk = func(node ast.Node) {
		switch x := node.(type) {
		case *ast.Image:
			return
		case *ast.Text:
			tr := transformText(x.Segment.Value(source), x.Segment.Start)
			b.Write(tr.plain)
			if x.SoftLineBreak() || x.HardLineBreak() {
				b.WriteByte(' ')
			}
			return
		case *ast.CodeSpan:
			for c := x.FirstChild(); c != nil; c = c.NextSibling() {
				if t, ok := c.(*ast.Text); ok {
					v := t.Segment.Value(source)
					if len(v) > 0 && v[len(v)-1] == '\n' {
						b.Write(v[:len(v)-1])
						b.WriteByte(' ')
					} else {
						b.Write(v)
					}
				}
			}
			return
		case *ast.AutoLink:
			b.Write(x.Label(source))
			return
		case *ast.RawHTML:
			for i := 0; i < x.Segments.Len(); i++ {
				seg := x.Segments.At(i)
				b.Write(seg.Value(source))
			}
			return
		}
		if node.Kind() == extast.KindFootnoteLink || node.Kind() == extast.KindFootnoteBacklink || node.Kind() == extast.KindTaskCheckBox {
			return
		}
		for c := node.FirstChild(); c != nil; c = c.NextSibling() {
			walk(c)
		}
	}
	walk(n)
	return strings.Join(strings.Fields(b.String()), " ")
}

var nonSlug = regexp.MustCompile(`[^\pL\pN\s_-]+`)

func (st *renderState) slug(title string) string {
	s := strings.ToLower(strings.TrimSpace(title))
	s = nonSlug.ReplaceAllString(s, "")
	s = strings.Join(strings.Fields(s), "-")
	if s == "" {
		s = "section"
	}
	if n, ok := st.usedSlugs[s]; ok {
		st.usedSlugs[s] = n + 1
		return fmt.Sprintf("%s-%d", s, n)
	}
	st.usedSlugs[s] = 1
	return s
}

// computeAutoLinks finds source ranges for AutoLink nodes (raw <url> and
// Linkify URLs) which carry no segment of their own in Goldmark's AST.
func (st *renderState) computeAutoLinks(root ast.Node) {
	var walkInlineContainer func(n ast.Node)
	var walkInline func(n ast.Node, cursor *int, limit int)
	walkInline = func(n ast.Node, cursor *int, limit int) {
		switch x := n.(type) {
		case *ast.Image:
			for c := x.FirstChild(); c != nil; c = c.NextSibling() {
				if t, ok := c.(*ast.Text); ok && t.Segment.Stop > *cursor {
					*cursor = t.Segment.Stop
				}
			}
			return
		case *ast.Text:
			if x.Segment.Stop > *cursor {
				*cursor = x.Segment.Stop
			}
			return
		case *ast.CodeSpan:
			for c := x.FirstChild(); c != nil; c = c.NextSibling() {
				if t, ok := c.(*ast.Text); ok && t.Segment.Stop > *cursor {
					*cursor = t.Segment.Stop
				}
			}
			return
		case *ast.RawHTML:
			for i := 0; i < x.Segments.Len(); i++ {
				seg := x.Segments.At(i)
				if seg.Stop > *cursor {
					*cursor = seg.Stop
				}
			}
			return
		case *ast.AutoLink:
			label := x.Label(st.source)
			from := *cursor
			if from < 0 {
				from = 0
			}
			if from > limit {
				from = limit
			}
			idx := -1
			if len(label) > 0 && from <= len(st.source) {
				region := st.source[from:minInt(limit, len(st.source))]
				if p := indexBytes(region, label); p >= 0 {
					idx = from + p
				} else if p := indexBytes(st.source, label); p >= 0 {
					idx = p
				}
			}
			if idx < 0 {
				idx = from
			}
			end := idx + len(label)
			if end > len(st.source) {
				end = len(st.source)
			}
			st.autoLinks[x] = autoLinkData{Start: idx, End: end, Label: label}
			*cursor = end
			return
		}
		for c := n.FirstChild(); c != nil; c = c.NextSibling() {
			walkInline(c, cursor, limit)
		}
	}
	walkInlineContainer = func(n ast.Node) {
		if n.Type() == ast.TypeBlock {
			start, end := linesRange(n)
			if end <= start {
				if n.Kind() == extast.KindTableCell || n.Kind() == extast.KindDefinitionTerm {
					start, end = contentRangeNoAuto(n, st.source)
				}
			}
			if end > start {
				cursor := start
				for c := n.FirstChild(); c != nil; c = c.NextSibling() {
					if c.Type() == ast.TypeBlock {
						continue
					}
					walkInline(c, &cursor, end)
				}
			}
		}
		for c := n.FirstChild(); c != nil; c = c.NextSibling() {
			walkInlineContainer(c)
		}
	}
	walkInlineContainer(root)
}

func contentRangeNoAuto(n ast.Node, source []byte) (int, int) {
	// Temporarily compute without AutoLink map (used before map exists).
	return contentRange(n, source, map[*ast.AutoLink]autoLinkData{})
}

func indexBytes(hay, needle []byte) int {
	if len(needle) == 0 {
		return 0
	}
	for i := 0; i+len(needle) <= len(hay); i++ {
		ok := true
		for j := range needle {
			if hay[i+j] != needle[j] {
				ok = false
				break
			}
		}
		if ok {
			return i
		}
	}
	return -1
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

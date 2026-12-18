package doc

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

func rendererWithNodeRenderer(st *renderState) renderer.Option {
	return renderer.WithNodeRenderers(util.Prioritized(st, -100))
}

// Render parses and renders source to sanitized HTML with a source map.
func Render(source []byte, opts Options) (*Result, error) {
	st := newRenderState(source, opts)
	md := newMarkdown(st)
	root := md.Parser().Parse(text.NewReader(source))
	st.computeAutoLinks(root)
	st.analyze(root)
	var buf bytes.Buffer
	if err := md.Renderer().Render(&buf, source, root); err != nil {
		return nil, err
	}
	html := sanitizeHTML(buf.String())
	if opts.AssetURL != nil {
		html = rewriteAssets(html, opts.AssetURL)
	}
	return &Result{HTML: html, Map: st.sm}, nil
}

// RenderMarkup renders a Markdown fragment (an agent reply or a comment) to
// sanitized HTML without source-map spans. Soft line breaks become <br> so
// short multi-line messages keep their line structure.
func RenderMarkup(source []byte, opts Options) (string, error) {
	md := goldmark.New(
		goldmark.WithExtensions(extension.GFM, extension.Footnote, extension.DefinitionList),
		goldmark.WithRendererOptions(html.WithHardWraps()),
	)
	var buf bytes.Buffer
	if err := md.Convert(source, &buf); err != nil {
		return "", err
	}
	out := sanitizeHTML(buf.String())
	if opts.AssetURL != nil {
		out = rewriteAssets(out, opts.AssetURL)
	}
	return out, nil
}

func (st *renderState) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(ast.KindText, st.renderText)
	reg.Register(ast.KindCodeSpan, st.renderCodeSpan)
	reg.Register(ast.KindFencedCodeBlock, st.renderFencedCodeBlock)
	reg.Register(ast.KindCodeBlock, st.renderCodeBlock)
	reg.Register(ast.KindHeading, st.renderHeading)
	reg.Register(ast.KindRawHTML, st.renderRawHTML)
	reg.Register(ast.KindHTMLBlock, st.renderHTMLBlock)
	reg.Register(ast.KindAutoLink, st.renderAutoLink)
}

func (st *renderState) addLeaf(blockIdx int, tr textResult, extraClass string) string {
	id := fmt.Sprintf("l%d", len(st.sm.Leaves))
	blockID := ""
	if blockIdx >= 0 && blockIdx < len(st.sm.Blocks) {
		blockID = st.sm.Blocks[blockIdx].ID
	}
	leaf := Leaf{
		ID:       id,
		Block:    blockID,
		SrcStart: tr.srcStart,
		SrcEnd:   tr.srcEnd,
		Text:     string(tr.plain),
		Runs:     tr.runs,
	}
	st.sm.Leaves = append(st.sm.Leaves, leaf)
	return id
}

func writeLeafSpan(w util.BufWriter, id, extraClass string, plain []byte) {
	_, _ = w.WriteString(`<span class="md-leaf`)
	if extraClass != "" {
		_, _ = w.WriteString(" ")
		_, _ = w.WriteString(extraClass)
	}
	_, _ = w.WriteString(`" data-leaf="`)
	_, _ = w.WriteString(id)
	_, _ = w.WriteString(`">`)
	_, _ = w.Write(util.EscapeHTML(plain))
	_, _ = w.WriteString(`</span>`)
}

func (st *renderState) renderText(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkContinue, nil
	}
	n := node.(*ast.Text)
	blockIdx, ok := st.leafBlock[node]
	if !ok {
		// Render defensively without a map entry if analysis skipped it.
		val := n.Segment.Value(source)
		if n.IsRaw() {
			_, _ = w.Write(util.EscapeHTML(val))
		} else {
			_, _ = w.Write(util.EscapeHTML(transformText(val, n.Segment.Start).plain))
		}
		if n.HardLineBreak() {
			_, _ = w.WriteString("<br>\n")
		} else if n.SoftLineBreak() {
			_ = w.WriteByte('\n')
		}
		return ast.WalkContinue, nil
	}
	var tr textResult
	if n.IsRaw() {
		tr = directText(n.Segment.Value(source), n.Segment.Start)
	} else {
		tr = transformText(n.Segment.Value(source), n.Segment.Start)
	}
	// Include the newline of a soft break inside the leaf so selections that
	// span lines map cleanly to source bytes.
	if n.SoftLineBreak() && !n.HardLineBreak() {
		stop := n.Segment.Stop
		if stop < len(source) {
			nl := 0
			if source[stop] == '\n' {
				nl = 1
			} else if source[stop] == '\r' && stop+1 < len(source) && source[stop+1] == '\n' {
				nl = 2
			}
			if nl > 0 {
				rStart := len(tr.plain)
				tr.plain = append(tr.plain, '\n')
				tr.runs = appendRun(tr.runs, Run{RStart: rStart, REnd: rStart + 1, SStart: stop, SEnd: stop + nl})
				tr.srcEnd = stop + nl
			}
		}
	}
	if len(tr.plain) > 0 {
		id := st.addLeaf(blockIdx, tr, "")
		writeLeafSpan(w, id, "", tr.plain)
	}
	if n.HardLineBreak() {
		_, _ = w.WriteString("<br>\n")
	}
	return ast.WalkContinue, nil
}

func (st *renderState) renderCodeSpan(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkContinue, nil
	}
	n := node.(*ast.CodeSpan)
	blockIdx := st.leafBlock[node]
	var rendered []byte
	var srcPos []int
	var firstPos, lastPos = -1, -1
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		t, ok := c.(*ast.Text)
		if !ok {
			continue
		}
		val := t.Segment.Value(source)
		if firstPos < 0 {
			firstPos = t.Segment.Start
		}
		for i, b := range val {
			if i == len(val)-1 && b == '\n' {
				b = ' '
			}
			rendered = append(rendered, b)
			srcPos = append(srcPos, t.Segment.Start+i)
		}
		lastPos = t.Segment.Stop
	}
	_, _ = w.WriteString("<code>")
	if len(rendered) > 0 {
		tr := mappedText(rendered, srcPos, firstPos, lastPos)
		id := st.addLeaf(blockIdx, tr, "")
		writeLeafSpan(w, id, "", tr.plain)
	}
	_, _ = w.WriteString("</code>")
	return ast.WalkSkipChildren, nil
}

func mappedText(rendered []byte, srcPos []int, srcStart, srcEnd int) textResult {
	tr := textResult{plain: append([]byte(nil), rendered...), srcStart: srcStart, srcEnd: srcEnd}
	for i := 0; i < len(rendered); i++ {
		s := srcPos[i]
		tr.runs = appendRun(tr.runs, Run{RStart: i, REnd: i + 1, SStart: s, SEnd: s + 1})
	}
	if len(tr.runs) > 0 {
		tr.srcStart = tr.runs[0].SStart
		tr.srcEnd = tr.runs[len(tr.runs)-1].SEnd
	}
	return tr
}

func codeLines(n ast.Node, source []byte) ([]byte, []int, int, int) {
	lines := n.Lines()
	var out []byte
	var srcPos []int
	start, end := -1, -1
	for i := 0; i < lines.Len(); i++ {
		seg := lines.At(i)
		if start < 0 {
			start = seg.Start
		}
		val := seg.Value(source)
		for j, b := range val {
			out = append(out, b)
			srcPos = append(srcPos, seg.Start+j)
		}
		end = seg.Stop
	}
	return out, srcPos, start, end
}

func (st *renderState) renderFencedCodeBlock(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkContinue, nil
	}
	n := node.(*ast.FencedCodeBlock)
	blockIdx := st.nodeBlock[node]
	code, srcPos, start, end := codeLines(n, source)
	lang := ""
	if l := n.Language(source); l != nil {
		lang = string(l)
	}
	_, _ = w.WriteString("<pre><code")
	if lang != "" {
		_, _ = w.WriteString(` class="language-`)
		_, _ = w.Write(util.EscapeHTML([]byte(lang)))
		_, _ = w.WriteString(`"`)
	}
	_, _ = w.WriteString(">")
	st.writeHighlightedCode(w, code, srcPos, start, end, blockIdx, lang)
	_, _ = w.WriteString("</code></pre>\n")
	return ast.WalkSkipChildren, nil
}

func (st *renderState) renderCodeBlock(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkContinue, nil
	}
	blockIdx := st.nodeBlock[node]
	code, srcPos, start, end := codeLines(node, source)
	if len(code) > 0 && srcPos[0] != start {
		start = srcPos[0]
	}
	_, _ = w.WriteString("<pre><code>")
	st.writeHighlightedCode(w, code, srcPos, start, end, blockIdx, "")
	_, _ = w.WriteString("</code></pre>\n")
	return ast.WalkSkipChildren, nil
}

func (st *renderState) writeHighlightedCode(w util.BufWriter, code []byte, srcPos []int, start, end, blockIdx int, lang string) {
	if len(code) == 0 {
		return
	}
	if lang != "" {
		if lexer := lexers.Get(lang); lexer != nil {
			tokens, err := chroma.Tokenise(chroma.Coalesce(lexer), nil, string(code))
			if err == nil && tokensConcatEqual(tokens, code) {
				pos := 0
				for _, tok := range tokens {
					if tok.Value == "" {
						continue
					}
					val := []byte(tok.Value)
					tokenPos := srcPos[pos : pos+len(val)]
					pos += len(val)
					srcStart, srcEnd := tokenPos[0], tokenPos[len(tokenPos)-1]+1
					tr := mappedText(val, tokenPos, srcStart, srcEnd)
					id := st.addLeaf(blockIdx, tr, "")
					_, _ = w.WriteString(`<span class="`)
					_, _ = w.WriteString(tokenClass(tok.Type))
					_, _ = w.WriteString(`">`)
					writeLeafSpan(w, id, "", val)
					_, _ = w.WriteString(`</span>`)
				}
				return
			}
		}
	}
	tr := mappedText(code, srcPos, start, end)
	id := st.addLeaf(blockIdx, tr, "")
	writeLeafSpan(w, id, "", code)
}

func tokensConcatEqual(tokens []chroma.Token, code []byte) bool {
	n := 0
	for _, t := range tokens {
		n += len(t.Value)
	}
	if n != len(code) {
		return false
	}
	var b strings.Builder
	b.Grow(len(code))
	for _, t := range tokens {
		b.WriteString(t.Value)
	}
	return b.String() == string(code)
}

func tokenClass(t chroma.TokenType) string {
	switch {
	case t.InCategory(chroma.Comment):
		return "tok-comment"
	case t.InCategory(chroma.Keyword):
		return "tok-keyword"
	case t.InCategory(chroma.LiteralString):
		return "tok-string"
	case t.InCategory(chroma.LiteralNumber):
		return "tok-number"
	case t.InCategory(chroma.Name):
		return "tok-name"
	case t.InCategory(chroma.Operator):
		return "tok-operator"
	case t.InCategory(chroma.Punctuation):
		return "tok-punctuation"
	default:
		return "tok-text"
	}
}

func (st *renderState) renderHeading(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	n := node.(*ast.Heading)
	if entering {
		id := ""
		if h, ok := st.headingInfo[n]; ok {
			id = h.ID
		}
		_, _ = w.WriteString("<h")
		_ = w.WriteByte("0123456"[n.Level])
		if id != "" {
			_, _ = w.WriteString(` id="`)
			_, _ = w.Write(util.EscapeHTML([]byte(id)))
			_ = w.WriteByte('"')
		}
		_ = w.WriteByte('>')
	} else {
		_, _ = w.WriteString("</h")
		_ = w.WriteByte("0123456"[n.Level])
		_, _ = w.WriteString(">\n")
	}
	return ast.WalkContinue, nil
}

func (st *renderState) renderRawHTML(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkSkipChildren, nil
	}
	n := node.(*ast.RawHTML)
	blockIdx := st.leafBlock[node]
	var literal []byte
	var srcPos []int
	start, end := -1, -1
	for i := 0; i < n.Segments.Len(); i++ {
		seg := n.Segments.At(i)
		if start < 0 {
			start = seg.Start
		}
		val := seg.Value(source)
		for j, b := range val {
			literal = append(literal, b)
			srcPos = append(srcPos, seg.Start+j)
		}
		end = seg.Stop
	}
	if len(literal) > 0 {
		tr := mappedText(literal, srcPos, start, end)
		id := st.addLeaf(blockIdx, tr, "md-raw-html")
		writeLeafSpan(w, id, "md-raw-html", literal)
	}
	return ast.WalkSkipChildren, nil
}

func (st *renderState) renderHTMLBlock(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkContinue, nil
	}
	blockIdx := st.nodeBlock[node]
	lines := node.Lines()
	var literal []byte
	var srcPos []int
	start, end := -1, -1
	for i := 0; i < lines.Len(); i++ {
		seg := lines.At(i)
		if start < 0 {
			start = seg.Start
		}
		val := seg.Value(source)
		for j, b := range val {
			literal = append(literal, b)
			srcPos = append(srcPos, seg.Start+j)
		}
		end = seg.Stop
	}
	_, _ = w.WriteString(`<div class="md-raw-html">`)
	if len(literal) > 0 {
		tr := mappedText(literal, srcPos, start, end)
		id := st.addLeaf(blockIdx, tr, "md-raw-html")
		writeLeafSpan(w, id, "md-raw-html", literal)
	}
	_, _ = w.WriteString("</div>\n")
	return ast.WalkSkipChildren, nil
}

func (st *renderState) renderAutoLink(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkContinue, nil
	}
	n := node.(*ast.AutoLink)
	blockIdx, ok := st.leafBlock[node]
	if !ok {
		return ast.WalkContinue, nil
	}
	data := st.autoLinks[n]
	label := n.Label(source)
	url := n.URL(source)
	if n.AutoLinkType == ast.AutoLinkEmail && !bytes.HasPrefix(bytes.ToLower(url), []byte("mailto:")) {
		url = append([]byte("mailto:"), url...)
	}
	_, _ = w.WriteString(`<a href="`)
	_, _ = w.Write(util.EscapeHTML(util.URLEscape(url, false)))
	_, _ = w.WriteString(`">`)
	if len(label) > 0 {
		start := data.Start
		end := data.End
		if end-start != len(label) {
			// Fall back to mapping the label to the recorded range.
			start = data.Start
			end = data.Start + len(label)
		}
		srcPos := make([]int, len(label))
		for i := range label {
			srcPos[i] = minInt(start+i, len(source)-1)
		}
		tr := mappedText(label, srcPos, start, end)
		id := st.addLeaf(blockIdx, tr, "")
		writeLeafSpan(w, id, "", label)
	}
	_, _ = w.WriteString(`</a>`)
	return ast.WalkSkipChildren, nil
}

var _ = extast.KindTableCell

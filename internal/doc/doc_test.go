package doc

import (
	"strings"
	"testing"
	"time"
)

const gfmFixture = `# Title

Hello **bold** and *em* and ` + "`code`" + ` here.
Link [text](sub/file.md "t") and ![alt](img.png).

- item one
- item two
  - nested **two**

1. ordered

> quote line
> second

| A | B |
|---|:--:|
| cell **1** | cell 2 |

` + "```go" + `
fmt.Println("hi")
` + "```" + `

    indented code

Term
: Definition text

Footnote[^1]

[^1]: footnote body
`

func TestRenderGFMAndSourceMap(t *testing.T) {
	src := []byte(gfmFixture)
	res, err := Render(src, Options{})
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	html := res.HTML
	for _, want := range []string{
		`<h1 id="title">`,
		`<table>`,
		`<th style="text-align: center">`,
		`class="language-go"`,
		`class="tok-name"`,
		"<blockquote>",
		"<ul>",
		"<ol>",
		"<dl>",
		`href="sub/file.md"`,
		`src="img.png"`,
		`class="footnotes"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("rendered HTML missing %q\n%s", want, html)
		}
	}

	// Every leaf's runs must stay inside its source range, and every leaf must
	// carry a valid block.
	leafByID := map[string]Leaf{}
	for _, lf := range res.Map.Leaves {
		leafByID[lf.ID] = lf
		if lf.SrcStart < 0 || lf.SrcEnd > len(src) || lf.SrcStart > lf.SrcEnd {
			t.Errorf("leaf %s has invalid source range %d..%d", lf.ID, lf.SrcStart, lf.SrcEnd)
		}
		if lf.Block == "" {
			t.Errorf("leaf %s has no block", lf.ID)
		}
		if len(lf.Runs) == 0 && lf.Text != "" {
			t.Errorf("leaf %s has text but no runs", lf.ID)
		}
		for _, r := range lf.Runs {
			if r.RStart < 0 || r.REnd > len(lf.Text) || r.SStart < lf.SrcStart || r.SEnd > lf.SrcEnd {
				t.Errorf("leaf %s run out of range: %+v (leaf %d..%d text %q)", lf.ID, r, lf.SrcStart, lf.SrcEnd, lf.Text)
			}
		}
	}

	// Exact source spans for each selectable block kind.
	findLeaf := func(text string) Leaf {
		t.Helper()
		for _, lf := range res.Map.Leaves {
			if lf.Text == text {
				return lf
			}
		}
		t.Fatalf("no leaf with text %q", text)
		return Leaf{}
	}
	check := func(text, source string, blockKind string) {
		t.Helper()
		lf := findLeaf(text)
		if got := string(src[lf.SrcStart:lf.SrcEnd]); got != source {
			t.Errorf("leaf %q maps to source %q, want %q", text, got, source)
		}
		var blk *Block
		for i := range res.Map.Blocks {
			if res.Map.Blocks[i].ID == lf.Block {
				blk = &res.Map.Blocks[i]
			}
		}
		if blk == nil {
			t.Fatalf("leaf %q block %q missing", text, lf.Block)
		}
		if blk.Kind != blockKind {
			t.Errorf("leaf %q block kind = %q, want %q", text, blk.Kind, blockKind)
		}
	}
	check("Title", "Title", "heading")
	check("bold", "bold", "paragraph")
	check("code", "code", "paragraph")
	check("item", "item", "list_item")
	check("quote", "quote", "paragraph")
	check("1", "1", "table_cell")
	check("cell", "cell", "table_cell")
	check(" 2", " 2", "table_cell")
	check("Definition", "Definition", "definition")
	check("footnote", "footnote", "paragraph")

	// Blockquote context is recorded on its paragraph block.
	for _, b := range res.Map.Blocks {
		if b.Kind == "paragraph" && b.SrcStart == 157 || b.HeadingPath != nil && len(b.HeadingPath) > 0 && b.HeadingPath[0] == "Title" {
			// just exercise; real context check below
		}
		if b.Kind == "paragraph" && string(src[b.SrcStart:b.SrcEnd]) == "quote line\n> second" {
			found := false
			for _, c := range b.Contexts {
				if c == "blockquote" {
					found = true
				}
			}
			if !found {
				t.Errorf("blockquote paragraph lacks blockquote context: %v", b.Contexts)
			}
		}
	}

	// Code block leaves map back to source bytes (including highlighting tokens).
	var codeConcat, srcConcat string
	for _, lf := range res.Map.Leaves {
		var blk *Block
		for i := range res.Map.Blocks {
			if res.Map.Blocks[i].ID == lf.Block {
				blk = &res.Map.Blocks[i]
			}
		}
		if blk != nil && blk.Kind == "code_block" && blk.SrcStart == 230 {
			codeConcat += lf.Text
			srcConcat += string(src[lf.SrcStart:lf.SrcEnd])
		}
	}
	if codeConcat != "fmt.Println(\"hi\")\n" || srcConcat != codeConcat {
		t.Errorf("code block leaves concat %q / source %q", codeConcat, srcConcat)
	}

	// Map an offset inside a leaf to a source byte (the same arithmetic the
	// client performs with runs).
	mapOffset := func(lf Leaf, renderedByteOffset int) int {
		for _, r := range lf.Runs {
			if renderedByteOffset >= r.RStart && renderedByteOffset <= r.REnd {
				if r.REnd == r.RStart {
					return r.SStart
				}
				if renderedByteOffset == r.REnd {
					return r.SEnd
				}
				return r.SStart + (renderedByteOffset-r.RStart)*(r.SEnd-r.SStart)/(r.REnd-r.RStart)
			}
		}
		return -1
	}
	bold := findLeaf("bold")
	if got := mapOffset(bold, 2); got != 19 {
		t.Errorf("offset in bold maps to %d, want 19", got)
	}
	cell := findLeaf(" 2")
	if got := mapOffset(cell, 1); got != 219 {
		t.Errorf("offset in cell maps to %d, want 219", got)
	}

	if len(res.Map.Outline) == 0 || res.Map.Outline[0].ID != "title" || res.Map.Outline[0].Text != "Title" {
		t.Errorf("outline = %+v", res.Map.Outline)
	}
}

func TestEscapesEntitiesAndSoftBreaks(t *testing.T) {
	src := []byte("A \\*star\\* and &amp; and line one\nline two.\n")
	res, err := Render(src, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.HTML, "A ") || strings.Contains(res.HTML, "\\*") {
		t.Errorf("unexpected escaped output: %s", res.HTML)
	}
	var all strings.Builder
	for _, lf := range res.Map.Leaves {
		all.WriteString(lf.Text)
		for _, r := range lf.Runs {
			if r.SStart < 0 || r.SEnd > len(src) {
				t.Errorf("run outside source: %+v", r)
			}
		}
	}
	if got := all.String(); got != "A *star* and & and line one\nline two." {
		t.Errorf("leaf text = %q", got)
	}
	// Selecting the escaped star maps to the source including the backslash.
	first := res.Map.Leaves[0]
	// Find run covering the rendered '*' (byte offset 2 in "A *star*...").
	starSrc := -1
	for _, r := range first.Runs {
		if r.RStart <= 2 && r.REnd >= 3 {
			starSrc = r.SStart
		}
	}
	if starSrc != 2 {
		t.Errorf("star source offset = %d, want 2 (backslash)", starSrc)
	}
}

func TestRawHTMLSanitized(t *testing.T) {
	src := []byte("<script>alert(1)</script>\n\nInline <b onclick=\"x\">raw</b> and [bad](javascript:alert(1)) and [ok](https://example.com).\n")
	res, err := Render(src, Options{})
	if err != nil {
		t.Fatal(err)
	}
	html := res.HTML
	if strings.Contains(html, "<script") && !strings.Contains(html, "&lt;script") {
		t.Errorf("raw script injected: %s", html)
	}
	if strings.Contains(html, "<script>") || strings.Contains(html, "<b onclick") {
		t.Errorf("raw HTML injected as authored: %s", html)
	}
	if strings.Contains(html, "javascript:") {
		t.Errorf("javascript URL survived: %s", html)
	}
	if !strings.Contains(html, "https://example.com") {
		t.Errorf("safe link lost: %s", html)
	}
	// Raw HTML is rendered as selectable text with source positions.
	foundRaw := false
	for _, lf := range res.Map.Leaves {
		if strings.Contains(lf.Text, "<script>alert(1)</script>") {
			foundRaw = true
			if string(src[lf.SrcStart:lf.SrcEnd]) != lf.Text {
				t.Errorf("raw HTML leaf range = %q", string(src[lf.SrcStart:lf.SrcEnd]))
			}
		}
	}
	if !foundRaw {
		t.Errorf("raw HTML not mapped as text leaves: %+v", res.Map.Leaves)
	}
}

func TestAssetRewriting(t *testing.T) {
	src := []byte("[local](notes/a.md) ![img](img/a.png) [ext](https://example.com) [anchor](#top)\n")
	res, err := Render(src, Options{AssetURL: func(raw string) string {
		return "/asset?path=" + raw
	}})
	if err != nil {
		t.Fatal(err)
	}
	html := res.HTML
	for _, want := range []string{`/asset?path=notes/a.md`, `/asset?path=img/a.png`, `https://example.com`, `#top`} {
		if !strings.Contains(html, want) {
			t.Errorf("asset HTML missing %q: %s", want, html)
		}
	}
}

func TestLargeDocumentRendering(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 2500; i++ {
		if i%25 == 0 {
			b.WriteString("## Section ")
			b.WriteString(strings.Repeat("x", 3))
			b.WriteString("\n\n")
		}
		b.WriteString("Paragraph number ")
		b.WriteString(strings.Repeat("word ", 20))
		b.WriteString("**bold** and `code`.\n\n")
	}
	src := []byte(b.String())
	start := time.Now()
	res, err := Render(src, Options{})
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	if len(res.Map.Leaves) < 2500 || len(res.Map.Blocks) < 2500 || len(res.Map.Outline) < 100 {
		t.Fatalf("large map counts leaves=%d blocks=%d outline=%d", len(res.Map.Leaves), len(res.Map.Blocks), len(res.Map.Outline))
	}
	if elapsed > 15*time.Second {
		t.Errorf("rendering %d bytes took %v", len(src), elapsed)
	}
	t.Logf("rendered %d bytes, %d leaves in %v", len(src), len(res.Map.Leaves), elapsed)
}

func TestGoldenHTML(t *testing.T) {
	src := []byte("# Hi\n\nA **b** [l](x.md) and `c`.\n\n| H |\n|---|\n| cell |\n")
	res, err := Render(src, Options{})
	if err != nil {
		t.Fatal(err)
	}
	want := `<h1 id="hi"><span class="md-leaf" data-leaf="l0">Hi</span></h1>
<p><span class="md-leaf" data-leaf="l1">A </span><strong><span class="md-leaf" data-leaf="l2">b</span></strong><span class="md-leaf" data-leaf="l3"> </span><a href="x.md"><span class="md-leaf" data-leaf="l4">l</span></a><span class="md-leaf" data-leaf="l5"> and </span><code><span class="md-leaf" data-leaf="l6">c</span></code><span class="md-leaf" data-leaf="l7">.</span></p>
<table>
<thead>
<tr>
<th><span class="md-leaf" data-leaf="l8">H</span></th>
</tr>
</thead>
<tbody>
<tr>
<td><span class="md-leaf" data-leaf="l9">cell</span></td>
</tr>
</tbody>
</table>
`
	if res.HTML != want {
		t.Errorf("golden HTML mismatch:\n--- got ---\n%s\n--- want ---\n%s", res.HTML, want)
	}
}

func TestRenderMarkup(t *testing.T) {
	out, err := RenderMarkup([]byte("**bold** and `code`\nsecond line\n\n- item\n\n<script>alert(1)</script>"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"<strong>bold</strong>", "<code>code</code>", "<br", "<li>item</li>"} {
		if !strings.Contains(out, want) {
			t.Errorf("RenderMarkup missing %q in %s", want, out)
		}
	}
	if strings.Contains(out, "<script>") {
		t.Errorf("RenderMarkup kept script: %s", out)
	}
}

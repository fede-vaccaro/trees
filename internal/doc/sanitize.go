package doc

import (
	"bytes"
	"strings"

	"github.com/microcosm-cc/bluemonday"
	"golang.org/x/net/html"
)

var policy = buildPolicy()

func buildPolicy() *bluemonday.Policy {
	p := bluemonday.NewPolicy()
	p.AllowElements(
		"p", "br", "hr", "blockquote", "pre", "code", "em", "strong", "del",
		"ul", "ol", "li", "table", "thead", "tbody", "tr", "th", "td",
		"dl", "dt", "dd", "h1", "h2", "h3", "h4", "h5", "h6",
		"a", "img", "sup", "span", "div", "input",
	)
	p.AllowAttrs("id", "class", "title").OnElements("h1", "h2", "h3", "h4", "h5", "h6")
	p.AllowAttrs("class").OnElements("span", "code", "pre", "div", "a", "sup", "li", "ol", "ul")
	p.AllowAttrs("id").OnElements("li", "a", "sup", "div", "span", "dt", "dd")
	p.AllowAttrs("href", "title").OnElements("a")
	p.AllowAttrs("src", "alt", "title").OnElements("img")
	p.AllowAttrs("data-leaf").OnElements("span")
	p.AllowAttrs("align").OnElements("td", "th")
	p.AllowStyles("text-align").MatchingEnum("left", "right", "center").OnElements("td", "th")
	p.AllowAttrs("type", "checked", "disabled").OnElements("input")
	p.AllowAttrs("role").OnElements("div", "ol", "ul", "li", "a", "sup", "section", "nav")
	p.AllowRelativeURLs(true)
	p.AllowURLSchemes("http", "https", "mailto", "tel")
	return p
}

func sanitizeHTML(s string) string {
	return policy.Sanitize(s)
}

// rewriteAssets parses the rendered HTML fragment and rewrites local href/src
// attributes through fn. External URLs and in-document anchors are untouched.
func rewriteAssets(s string, fn func(string) string) string {
	root, err := html.Parse(strings.NewReader("<!doctype html><html><body>" + s + "</body></html>"))
	if err != nil {
		return s
	}
	body := findBody(root)
	if body == nil {
		return s
	}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			for i := range n.Attr {
				a := &n.Attr[i]
				if a.Namespace != "" {
					continue
				}
				if (n.Data == "a" && a.Key == "href") || (n.Data == "img" && a.Key == "src") {
					if isLocalDestination(a.Val) {
						a.Val = fn(a.Val)
					}
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(body)
	var buf bytes.Buffer
	for c := body.FirstChild; c != nil; c = c.NextSibling {
		if err := html.Render(&buf, c); err != nil {
			return s
		}
	}
	return buf.String()
}

func findBody(n *html.Node) *html.Node {
	if n.Type == html.ElementNode && n.Data == "body" {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if b := findBody(c); b != nil {
			return b
		}
	}
	return nil
}

func isLocalDestination(v string) bool {
	v = strings.TrimSpace(v)
	if v == "" || strings.HasPrefix(v, "#") || strings.HasPrefix(v, "//") {
		return false
	}
	lower := strings.ToLower(v)
	for _, scheme := range []string{"http:", "https:", "mailto:", "tel:", "data:", "blob:"} {
		if strings.HasPrefix(lower, scheme) {
			return false
		}
	}
	return true
}

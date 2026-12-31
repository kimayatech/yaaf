package webfetch

import (
	"fmt"
	"net/url"
	"strings"
	"unicode"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// htmlText returns a page as Markdown, roughly: headings, lists, links, tables and code. If
// the page says what its main part is, it returns only that.
func htmlText(page string, base *url.URL) (title, text string, err error) {
	doc, err := html.Parse(strings.NewReader(page))
	if err != nil {
		return "", "", fmt.Errorf("read its HTML: %w", err)
	}
	var main []*html.Node
	for n := range doc.Descendants() {
		if n.Type != html.ElementNode {
			continue
		}
		switch n.DataAtom {
		case atom.Title:
			if title == "" && n.Namespace == "" && n.FirstChild != nil {
				title = strings.Join(strings.Fields(n.FirstChild.Data), " ")
			}
		case atom.Base:
			if u, err := base.Parse(attr(n, "href")); err == nil && attr(n, "href") != "" {
				base = u
			}
		}
		if n.DataAtom == atom.Main || attr(n, "role") == "main" {
			main = append(main, n)
		}
	}
	w := &writer{base: base}
	if len(main) == 1 {
		w.children(main[0])
	}
	if strings.TrimSpace(w.b.String()) == "" {
		w = &writer{base: base}
		w.children(doc)
	}
	return title, strings.TrimSpace(w.b.String()), nil
}

func attr(n *html.Node, name string) string {
	for _, a := range n.Attr {
		if a.Key == name {
			return a.Val
		}
	}
	return ""
}

func hasAttr(n *html.Node, name string) bool {
	for _, a := range n.Attr {
		if a.Key == name {
			return true
		}
	}
	return false
}

type writer struct {
	b    strings.Builder
	base *url.URL
	// lines and space are what has to stand before the next text.
	lines int
	space bool
	pre   bool
	depth int // of lists
}

// put writes text as it is.
func (w *writer) put(s string) {
	if s == "" {
		return
	}
	if w.lines > 0 && w.b.Len() > 0 {
		w.b.WriteString(strings.Repeat("\n", w.lines))
	} else if w.space && w.b.Len() > 0 {
		w.b.WriteByte(' ')
	}
	w.lines, w.space = 0, false
	w.b.WriteString(s)
}

// words writes text with single spaces, as a browser shows it.
func (w *writer) words(s string) {
	if w.pre {
		w.put(s)
		return
	}
	fields := strings.Fields(s)
	if len(fields) == 0 {
		w.space = w.space || s != ""
		return
	}
	first, last := rune(s[0]), rune(s[len(s)-1])
	w.space = w.space || unicode.IsSpace(first)
	w.put(strings.Join(fields, " "))
	w.space = unicode.IsSpace(last)
}

// block has the next text begin after n line breaks.
func (w *writer) block(n int) { w.lines, w.space = max(w.lines, n), false }

func (w *writer) children(n *html.Node) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		w.node(c)
	}
}

// part returns what the children of a node write by themselves.
func (w *writer) part(n *html.Node) string {
	in := &writer{base: w.base, pre: w.pre, depth: w.depth}
	in.children(n)
	return in.b.String()
}

func (w *writer) node(n *html.Node) {
	if n.Type == html.TextNode {
		w.words(n.Data)
		return
	}
	if n.Type != html.ElementNode || hasAttr(n, "hidden") {
		return
	}
	switch n.DataAtom {
	case atom.Script, atom.Style, atom.Noscript, atom.Template, atom.Svg, atom.Head, atom.Iframe, atom.Object, atom.Select, atom.Button, atom.Textarea, atom.Math:
	case atom.Br:
		if w.pre {
			w.put("\n")
		} else {
			w.block(1)
		}
	case atom.Hr:
		w.block(2)
		w.put("---")
		w.block(2)
	case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
		w.block(2)
		if text := strings.Join(strings.Fields(w.part(n)), " "); text != "" {
			w.put(strings.Repeat("#", int(n.Data[1]-'0')) + " " + text)
		}
		w.block(2)
	case atom.Ul, atom.Ol, atom.Menu:
		gap := 2
		if w.depth > 0 {
			gap = 1
		}
		w.block(gap)
		w.depth++
		number := 0
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.DataAtom != atom.Li {
				w.node(c)
				continue
			}
			number++
			mark := "- "
			if n.DataAtom == atom.Ol {
				mark = fmt.Sprintf("%d. ", number)
			}
			if text := strings.TrimSpace(w.part(c)); text != "" {
				w.block(1)
				w.put(strings.ReplaceAll(strings.ReplaceAll(mark+text, "\n", "\n  "), "\n  \n", "\n\n"))
			}
			w.block(1)
		}
		w.depth--
		w.block(gap)
	case atom.Pre:
		w.block(2)
		in := &writer{base: w.base, pre: true}
		in.children(n)
		w.put("```\n" + strings.Trim(in.b.String(), "\n") + "\n```")
		w.block(2)
	case atom.Code, atom.Kbd, atom.Samp:
		if w.pre {
			w.children(n)
		} else if text := strings.TrimSpace(w.part(n)); text != "" {
			w.put("`" + text + "`")
		}
	case atom.A:
		text := strings.TrimSpace(w.part(n))
		to, err := w.base.Parse(strings.TrimSpace(attr(n, "href")))
		href := attr(n, "href")
		if text == "" {
			return
		}
		if w.pre || err != nil || href == "" || href[0] == '#' || (to.Scheme != "http" && to.Scheme != "https") {
			w.children(n)
			return
		}
		w.put("[" + text + "](" + to.String() + ")")
	case atom.Img:
		if alt := strings.Join(strings.Fields(attr(n, "alt")), " "); alt != "" {
			w.put("[Image: " + alt + "]")
		}
	case atom.Tr:
		w.block(1)
		var cells []string
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.DataAtom == atom.Td || c.DataAtom == atom.Th {
				cells = append(cells, strings.Join(strings.Fields(w.part(c)), " "))
			}
		}
		if strings.Join(cells, "") != "" {
			w.put("| " + strings.Join(cells, " | ") + " |")
		}
		w.block(1)
	case atom.P, atom.Div, atom.Section, atom.Article, atom.Header, atom.Footer, atom.Nav, atom.Aside, atom.Main, atom.Table, atom.Blockquote,
		atom.Form, atom.Fieldset, atom.Figure, atom.Dl, atom.Details, atom.Address:
		w.block(2)
		w.children(n)
		w.block(2)
	case atom.Dt, atom.Dd, atom.Figcaption, atom.Summary, atom.Caption, atom.Legend, atom.Option:
		w.block(1)
		w.children(n)
		w.block(1)
	default:
		w.children(n)
	}
}

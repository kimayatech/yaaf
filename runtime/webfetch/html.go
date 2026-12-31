package webfetch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

const (
	// maxWritten is how much text a page may have. A small one can ask for far more than it
	// has itself, such as the full address of each short link.
	maxWritten = 16 << 20
	// maxCopied is how much of that may move from inner lists, tables and links to outer ones.
	maxCopied  = 64 << 20
	maxAddress = 2000 // of a link
)

// maxReading is how long the conversion of a page may take. It is over in a moment unless
// the page is made to take long.
var maxReading = 5 * time.Second

var errSlow = errors.New("the page takes too long to convert to text")

// untilDone ends the parser, which reads small pieces, once ctx is done.
type untilDone struct {
	ctx context.Context
	r   io.Reader
}

func (u untilDone) Read(b []byte) (int, error) {
	if err := u.ctx.Err(); err != nil {
		return 0, err
	}
	return u.r.Read(b[:min(len(b), 4<<10)])
}

// htmlText returns a page as Markdown, roughly: headings, lists, links, tables and code. If
// the page says what its main part is, it returns only that. cut says that there was more.
func htmlText(ctx context.Context, page string, base *url.URL) (title, text string, cut bool, err error) {
	ctx, cancel := context.WithTimeoutCause(ctx, maxReading, errSlow)
	defer cancel()
	doc, err := html.Parse(untilDone{ctx, strings.NewReader(page)})
	if ctx.Err() != nil {
		return "", "", false, context.Cause(ctx)
	}
	if err != nil {
		return "", "", false, fmt.Errorf("read its HTML: %w", err)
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
				if all := []rune(title); len(all) > 200 {
					title = string(all[:200]) + "…"
				}
			}
		case atom.Base:
			if u, err := base.Parse(attr(n, "href")); err == nil && attr(n, "href") != "" && len(u.String()) <= maxAddress {
				base = u
			}
		}
		if n.DataAtom == atom.Main || attr(n, "role") == "main" {
			main = append(main, n)
		}
	}
	w := &writer{base: base, work: &work{ctx: ctx, left: maxWritten, copies: maxCopied}}
	if len(main) == 1 {
		w.children(main[0])
	}
	if strings.TrimSpace(w.b.String()) == "" {
		w = &writer{base: base, work: w.work}
		w.children(doc)
	}
	if ctx.Err() != nil {
		return "", "", false, context.Cause(ctx)
	}
	return title, strings.TrimSpace(w.b.String()), w.left <= 0 || w.copies <= 0, nil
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

// work ends the writers of a page that takes too long or writes too much.
type work struct {
	ctx    context.Context
	left   int
	copies int
	nodes  int
}

func (w *work) over() bool {
	if w.nodes++; w.nodes%1000 == 0 && w.ctx.Err() != nil {
		w.left = 0
	}
	return w.left <= 0
}

type writer struct {
	*work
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
	if s == "" || w.left <= 0 {
		return
	}
	w.left -= len(s) + 1
	w.write(s)
}

// lift writes what an inner writer made. That was counted there already, so it stays when
// the page has used up its text by now.
func (w *writer) lift(s string) {
	if w.copies -= len(s); w.copies > 0 {
		w.write(s)
	}
}

func (w *writer) write(s string) {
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
	first, _ := utf8.DecodeRuneInString(s)
	last, _ := utf8.DecodeLastRuneInString(s)
	w.space = w.space || unicode.IsSpace(first)
	w.put(strings.Join(fields, " "))
	w.space = unicode.IsSpace(last)
}

// block has the next text begin after n line breaks.
func (w *writer) block(n int) { w.lines, w.space = max(w.lines, n), false }

func (w *writer) children(n *html.Node) {
	for c := n.FirstChild; c != nil && !w.over(); c = c.NextSibling {
		w.node(c)
	}
}

// part returns what the children of a node write by themselves.
func (w *writer) part(n *html.Node) string {
	in := &writer{work: w.work, base: w.base, pre: w.pre, depth: w.depth}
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
			w.lift(strings.Repeat("#", int(n.Data[1]-'0')) + " " + text)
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
				w.lift(strings.ReplaceAll(strings.ReplaceAll(mark+text, "\n", "\n  "), "\n  \n", "\n\n"))
			}
			w.block(1)
		}
		w.depth--
		w.block(gap)
	case atom.Pre:
		w.block(2)
		in := &writer{work: w.work, base: w.base, pre: true}
		in.children(n)
		w.lift("```\n" + strings.Trim(in.b.String(), "\n") + "\n```")
		w.block(2)
	case atom.Code, atom.Kbd, atom.Samp:
		if w.pre {
			w.children(n)
		} else if text := strings.TrimSpace(w.part(n)); text != "" {
			w.lift("`" + text + "`")
		}
	case atom.A:
		// Either way the children are written once. Links can be nested.
		href := strings.TrimSpace(attr(n, "href"))
		to, err := w.base.Parse(href)
		if w.pre || err != nil || href == "" || href[0] == '#' || (to.Scheme != "http" && to.Scheme != "https") || len(to.String()) > maxAddress {
			w.children(n)
			return
		}
		if text := strings.TrimSpace(w.part(n)); text != "" {
			if w.left -= len(to.String()); w.left > 0 {
				text = "[" + text + "](" + to.String() + ")"
			}
			w.lift(text)
		}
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
			w.lift("| " + strings.Join(cells, " | ") + " |")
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

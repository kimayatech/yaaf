package webfetch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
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

// HTMLText converts a page that came from elsewhere, as Fetch does.
func HTMLText(ctx context.Context, page []byte, contentType string, base *url.URL) (title, text string, cut bool, err error) {
	return read(ctx, contentType, page, base)
}

// htmlText returns a page as Markdown, roughly: headings, lists, links, tables and code. If
// the page says what its main part is, it returns only that. cut says that there was more.
//
// It goes through the tags as they come. A parser that builds the tree as browsers do makes
// far more of some small pages than a server should have in memory.
func htmlText(ctx context.Context, page string, base *url.URL) (title, text string, cut bool, err error) {
	ctx, cancel := context.WithTimeoutCause(ctx, maxReading, errSlow)
	defer cancel()
	r := &reader{base: base, count: map[atom.Atom]int{}, w: &writer{work: &work{left: maxWritten, copies: maxCopied}}}
	z := html.NewTokenizer(strings.NewReader(page))
	for n := 0; r.w.left > 0; n++ {
		if n%256 == 0 && ctx.Err() != nil {
			return "", "", false, context.Cause(ctx)
		}
		kind := z.Next()
		if kind == html.ErrorToken {
			if err := z.Err(); err != io.EOF {
				return "", "", false, fmt.Errorf("read its HTML: %w", err)
			}
			break
		}
		r.token(kind, z)
	}
	r.closeTo(0)
	text = strings.TrimSpace(r.w.b.String())
	if main := strings.TrimSpace(r.main); r.mains == 1 && main != "" {
		text = main
	}
	return r.title, text, r.w.left <= 0 || r.w.copies <= 0, nil
}

// work is what the writers of a page may still write.
type work struct {
	left   int
	copies int
}

type writer struct {
	*work
	b strings.Builder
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

// maxOpen is how many elements can be open at the same time. Deeper ones are read as if their
// tags weren't there.
const maxOpen = 512

// element is an open element that does something when it ends.
type element struct {
	tag  atom.Atom
	name string // if tag is 0
	// outer is the writer that gets what this element's own one has written, if it has one.
	outer  *writer
	hidden bool
	main   bool
	href   string
	number int      // of the last item in a list
	cells  []string // of a row
}

type reader struct {
	base   *url.URL
	based  bool
	w      *writer
	open   []element
	hidden int // how many of open are hidden
	// count is how many of open there are by tag, so that a stray end tag needs no search.
	count map[atom.Atom]int
	// drop has the next text left out, that of a script for example.
	drop    bool
	inTitle bool
	title   string
	mains   int
	main    string
}

func (r *reader) token(kind html.TokenType, z *html.Tokenizer) {
	drop, inTitle := r.drop, r.inTitle
	r.drop, r.inTitle = false, false
	switch kind {
	case html.TextToken:
		if inTitle {
			if r.title == "" && r.hidden == 0 {
				r.title = strings.Join(strings.Fields(string(z.Text())), " ")
				if all := []rune(r.title); len(all) > 200 {
					r.title = string(all[:200]) + "…"
				}
			}
		} else if !drop && r.hidden == 0 {
			r.w.words(string(z.Text()))
		}
	case html.StartTagToken, html.SelfClosingTagToken:
		name, more := z.TagName()
		tag := atom.Lookup(name)
		e := element{tag: tag}
		if tag == 0 {
			e.name = string(name)
		}
		attrs := map[string]string{}
		for more {
			var key, val []byte
			key, val, more = z.TagAttr()
			switch k := string(key); k {
			case "href", "hidden", "role", "alt":
				if _, twice := attrs[k]; !twice {
					attrs[k] = string(val)
				}
			}
		}
		if kind == html.SelfClosingTagToken && r.count[atom.Svg]+r.count[atom.Math] > 0 {
			z.NextIsNotRawText() // unlike in HTML, <style/> is complete there
			return
		}
		r.start(e, attrs, kind == html.SelfClosingTagToken)
	case html.EndTagToken:
		name, _ := z.TagName()
		tag := atom.Lookup(name)
		if tag == 0 {
			r.end(0, string(name))
		} else {
			r.end(tag, "")
		}
	}
}

func isHeading(t atom.Atom) bool {
	switch t {
	case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
		return true
	}
	return false
}

// last finds the innermost open element that is wants, within the innermost one of stops.
func (r *reader) last(is func(element) bool, stops ...atom.Atom) int {
	for i := len(r.open) - 1; i >= 0; i-- {
		if is(r.open[i]) {
			return i
		}
		if slices.Contains(stops, r.open[i].tag) {
			break
		}
	}
	return -1
}

func anyOf(tags ...atom.Atom) func(element) bool {
	return func(e element) bool { return e.tag != 0 && slices.Contains(tags, e.tag) }
}

// close ends the innermost such element, if one is open, with all in it.
func (r *reader) close(is func(element) bool, stops ...atom.Atom) {
	if i := r.last(is, stops...); i >= 0 {
		r.closeTo(i)
	}
}

func (r *reader) push(e element, own bool) {
	if len(r.open) >= maxOpen && (!e.hidden || r.hidden > 0) {
		return
	}
	if own {
		e.outer = r.w
		r.w = &writer{work: r.w.work, pre: r.w.pre || e.tag == atom.Pre, depth: r.w.depth}
	}
	if e.hidden {
		r.hidden++
	}
	r.count[e.tag]++
	r.open = append(r.open, e)
}

func (r *reader) start(e element, attrs map[string]string, closed bool) {
	switch e.tag { // those that never have an end tag, or only text that isn't shown
	case atom.Title:
		r.inTitle = true
		return
	case atom.Script, atom.Style, atom.Noscript, atom.Iframe, atom.Textarea, atom.Noembed, atom.Noframes:
		r.drop = true
		return
	case atom.Base:
		if u, err := r.base.Parse(attrs["href"]); err == nil && !r.based && attrs["href"] != "" && len(u.String()) <= maxAddress {
			r.base, r.based = u, true
		}
		return
	}

	// A drawing or formula without its end tag ends where the page goes on.
	if isBlock(e.tag) && r.count[atom.Svg]+r.count[atom.Math] > 0 {
		r.close(anyOf(atom.Svg, atom.Math), atom.Foreignobject, atom.Desc, atom.AnnotationXml)
	}
	// Some elements end where the next one begins.
	top := atom.Atom(0)
	if len(r.open) > 0 {
		top = r.open[len(r.open)-1].tag
	}
	switch e.tag {
	case atom.Li:
		r.close(anyOf(atom.Li), atom.Ul, atom.Ol, atom.Menu, atom.Table)
	case atom.Tr:
		r.close(anyOf(atom.Tr), atom.Table)
	case atom.Td, atom.Th:
		r.close(anyOf(atom.Td, atom.Th), atom.Table)
	case atom.Dt, atom.Dd:
		r.close(anyOf(atom.Dt, atom.Dd), atom.Dl, atom.Table)
	case atom.A:
		r.close(anyOf(atom.A), atom.Td, atom.Th, atom.Table)
	default:
		if top == atom.P && isBlock(e.tag) || isHeading(top) && isHeading(e.tag) {
			r.closeTo(len(r.open) - 1)
		}
	}

	_, e.hidden = attrs["hidden"]
	switch e.tag {
	case atom.Template, atom.Svg, atom.Math, atom.Object, atom.Select, atom.Button:
		e.hidden = true
	case atom.Area, atom.Col, atom.Embed, atom.Input, atom.Link, atom.Meta, atom.Param, atom.Source, atom.Track, atom.Wbr:
		return
	}
	if e.hidden || r.hidden > 0 {
		switch e.tag {
		case atom.Br, atom.Hr, atom.Img:
			return
		}
		if !closed || (r.hidden == 0 && e.tag != atom.Svg && e.tag != atom.Math) {
			r.push(e, false)
		}
		return
	}

	w := r.w
	if e.main = e.tag == atom.Main || attrs["role"] == "main"; e.main {
		w.block(2)
		r.mains++
		r.push(e, true)
		return
	}
	switch e.tag {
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
	case atom.Img:
		if alt := strings.Join(strings.Fields(attrs["alt"]), " "); alt != "" {
			w.put("[Image: " + alt + "]")
		}
	case atom.Ul, atom.Ol, atom.Menu:
		w.block(listGap(w))
		w.depth++
		r.push(e, false)
	case atom.A:
		href := strings.TrimSpace(attrs["href"])
		to, err := r.base.Parse(href)
		if w.pre || err != nil || href == "" || href[0] == '#' || (to.Scheme != "http" && to.Scheme != "https") {
			return
		}
		if e.href = to.String(); len(e.href) <= maxAddress {
			r.push(e, true)
		}
	case atom.Code, atom.Kbd, atom.Samp:
		if !w.pre {
			r.push(e, true)
		}
	case atom.Li, atom.Td, atom.Th:
		r.push(e, true)
	case atom.Tr:
		w.block(1)
		r.push(e, false)
	case atom.Option:
		w.block(1)
	default:
		if n := gap(e.tag); n > 0 {
			w.block(n)
			r.push(e, isHeading(e.tag) || e.tag == atom.Pre)
		}
	}
}

func listGap(w *writer) int {
	if w.depth > 0 {
		return 1
	}
	return 2
}

// gap is how many line breaks an element has around it.
func gap(t atom.Atom) int {
	switch t {
	case atom.P, atom.Div, atom.Section, atom.Article, atom.Header, atom.Footer, atom.Nav, atom.Aside, atom.Table, atom.Blockquote, atom.Pre,
		atom.Form, atom.Fieldset, atom.Figure, atom.Dl, atom.Details, atom.Address, atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
		return 2
	case atom.Dt, atom.Dd, atom.Figcaption, atom.Summary, atom.Caption, atom.Legend:
		return 1
	}
	return 0
}

func isBlock(t atom.Atom) bool {
	return gap(t) == 2 || t == atom.Ul || t == atom.Ol || t == atom.Menu || t == atom.Main || t == atom.Hr
}

func (r *reader) end(tag atom.Atom, name string) {
	if r.count[tag] == 0 && !isHeading(tag) {
		return
	}
	same := func(e element) bool {
		return e.tag == tag && e.name == name || isHeading(e.tag) && isHeading(tag)
	}
	switch tag {
	case atom.Table:
		r.close(same)
	case atom.Tr, atom.Td, atom.Th:
		r.close(same, atom.Table)
	case atom.Li:
		r.close(same, atom.Ul, atom.Ol, atom.Menu, atom.Table)
	default:
		r.close(same, atom.Td, atom.Th, atom.Caption, atom.Table)
	}
}

// closeTo ends the open elements from the innermost one to that at i.
func (r *reader) closeTo(i int) {
	for len(r.open) > i {
		e := r.open[len(r.open)-1]
		r.open = r.open[:len(r.open)-1]
		r.count[e.tag]--
		if e.hidden {
			r.hidden--
		}
		if e.hidden || r.hidden > 0 {
			continue // it has written nothing
		}
		text := ""
		if e.outer != nil {
			text = r.w.b.String()
			r.w = e.outer
		}
		r.finish(e, text)
	}
}

// finish writes what comes at the end of an element. text is what its own writer has.
func (r *reader) finish(e element, text string) {
	w := r.w
	if e.main {
		r.main = text
		w.lift(strings.TrimSpace(text))
		w.block(2)
		return
	}
	line := func() string { return strings.Join(strings.Fields(text), " ") }
	switch e.tag {
	case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
		if text := line(); text != "" {
			w.lift(strings.Repeat("#", int(e.tag.String()[1]-'0')) + " " + text)
		}
		w.block(2)
	case atom.Ul, atom.Ol, atom.Menu:
		w.depth--
		w.block(listGap(w))
	case atom.Li:
		mark := "- "
		if i := r.last(anyOf(atom.Ul, atom.Ol, atom.Menu), atom.Table); i >= 0 && r.open[i].tag == atom.Ol {
			r.open[i].number++
			mark = fmt.Sprintf("%d. ", r.open[i].number)
		}
		if text := strings.TrimSpace(text); text != "" {
			w.block(1)
			w.lift(strings.ReplaceAll(strings.ReplaceAll(mark+text, "\n", "\n  "), "\n  \n", "\n\n"))
		}
		w.block(1)
	case atom.Pre:
		w.lift("```\n" + strings.Trim(text, "\n") + "\n```")
		w.block(2)
	case atom.Code, atom.Kbd, atom.Samp:
		if text := strings.TrimSpace(text); text != "" {
			w.lift("`" + text + "`")
		}
	case atom.A:
		if text := strings.TrimSpace(text); text != "" {
			if w.left -= len(e.href); w.left > 0 {
				text = "[" + text + "](" + e.href + ")"
			}
			w.lift(text)
		}
	case atom.Td, atom.Th:
		if i := r.last(anyOf(atom.Tr), atom.Table); i >= 0 {
			if w.copies -= len(text); w.copies > 0 {
				r.open[i].cells = append(r.open[i].cells, line())
			}
		} else {
			w.lift(line())
		}
	case atom.Tr:
		if strings.Join(e.cells, "") != "" {
			w.lift("| " + strings.Join(e.cells, " | ") + " |")
		}
		w.block(1)
	default:
		w.block(gap(e.tag))
	}
}

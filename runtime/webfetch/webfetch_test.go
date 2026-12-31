package webfetch

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestHTMLText(t *testing.T) {
	base, _ := url.Parse("https://example.com/docs/start")
	title, text, _, err := htmlText(t.Context(), `<!doctype html><html><head><title> Get
 started </title><style>p{color:red}</style></head><body>
<nav><a href="/">Home</a></nav>
<main><h1>Get <em>started</em></h1><script>alert(1)</script>
<p>Install   it with <code>npm i</code>, or read <a href="../faq#top">the FAQ</a>.
See <a href="#here">below</a>.<br>Done<b>!</b></p>
<ul><li>One</li><li><p>Two</p><ol><li>a</li><li>b</li></ol></li></ul>
<pre><code>if x:
    <span>run</span>()
</code></pre>
<table><tr><th>Name</th><th>Size</th></tr><tr><td>A
 B</td><td>1</td></tr></table>
<p hidden>secret</p><img src="x.png" alt="A chart"><noscript>no</noscript></main><footer>Imprint</footer></body></html>`, base)
	if err != nil {
		t.Fatal(err)
	}
	want := "# Get started\n\nInstall it with `npm i`, or read [the FAQ](https://example.com/faq#top). See below.\nDone!\n\n" +
		"- One\n- Two\n\n  1. a\n  2. b\n\n```\nif x:\n    run()\n```\n\n| Name | Size |\n| A B | 1 |\n\n[Image: A chart]"
	if title != "Get started" || text != want {
		t.Errorf("%q\n got %q\nwant %q", title, text, want)
	}
	if _, text, _, _ := htmlText(t.Context(), "<p>a<p>b <i>c</i>d", base); text != "a\n\nb cd" {
		t.Errorf("without main: %q", text)
	}
	if _, text, _, _ := htmlText(t.Context(), "<nav>menu</nav><div role=main>text</div>", base); text != "text" {
		t.Errorf("a main part by its role: %q", text)
	}
	if _, _, _, err := htmlText(t.Context(), strings.Repeat("<div>", 100_000), base); err == nil {
		t.Log("deeply nested HTML is read") // it must only not take the process down
	}
}

func TestHTMLTextKeepsCharactersApart(t *testing.T) {
	base, _ := url.Parse("https://example.com/")
	for page, want := range map[string]string{
		"<p>voilà<b>!</b>":       "voilà!",
		"<p><b>Å</b>rhus":        "Århus",
		"<p>foo<b>&nbsp;bar</b>": "foo bar",
	} {
		if _, text, _, _ := htmlText(t.Context(), page, base); text != want {
			t.Errorf("%s: %q, want %q", page, text, want)
		}
	}
}

// Small pages that ask for a lot of work or text.
func TestHTMLTextOfHostilePages(t *testing.T) {
	base, _ := url.Parse("https://example.com/")
	start := time.Now()
	for name, page := range map[string]string{
		"nested links":       strings.Repeat("<a>x<marquee>", 200),
		"nested good links":  strings.Repeat("<a href=/x>x<marquee>", 200),
		"a long base":        `<base href="https://example.com/` + strings.Repeat("a", 40_000) + `/">` + strings.Repeat("<a href=b>c</a>", 2_666),
		"a long link":        `<a href="/` + strings.Repeat("a", 40_000) + `">c</a>`,
		"nested lists":       strings.Repeat("<ul><li>x", 150),
		"nested table cells": strings.Repeat("<table><tr><td>x", 100),
		"a long title":       "<title>" + strings.Repeat("a", 40_000) + "</title><p>x",
	} {
		title, text, _, err := htmlText(t.Context(), page, base)
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if len(text) > maxCopied || len(title) > 1000 || (strings.Contains(name, "a long") && len(text) > 100_000) {
			t.Errorf("%s: %d bytes, title %d", name, len(text), len(title))
		}
	}
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("took %s", took)
	}

	// Long paragraphs that repeat with every level of a list.
	many := strings.Repeat("<ul><li>", 100) + strings.Repeat("word ", 200_000)
	if _, text, cut, err := htmlText(t.Context(), many, base); err != nil || !cut || len(text) > maxCopied {
		t.Errorf("%d bytes, cut %v, %v", len(text), cut, err)
	}
	// Outer levels keep the text of inner ones.
	long := strings.Repeat("<table><tr><td>", 4) + strings.Repeat("word ", 900_000)
	if _, text, cut, err := htmlText(t.Context(), long, base); err != nil || cut || len(text) < 4_400_000 {
		t.Errorf("a long page in tables: %d bytes, cut %v, %v", len(text), cut, err)
	}
	if _, text, cut, err := htmlText(t.Context(), "<ul><li>"+strings.Repeat("<a href=x>"+strings.Repeat("a", 100)+"</a>", 40_000), &url.URL{Scheme: "https", Host: "example.com", Path: "/" + strings.Repeat("b", 1500) + "/"}); err != nil || !cut || len(text) < 4_000_000 {
		t.Errorf("many long addresses: %d bytes, cut %v, %v", len(text), cut, err)
	}
	defer func(d time.Duration) { maxReading = d }(maxReading)
	maxReading = 0
	if _, _, _, err := htmlText(t.Context(), "<p>x", base); !errors.Is(err, errSlow) {
		t.Errorf("a slow page: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, _, err := htmlText(ctx, strings.Repeat("<p>x", 10_000), base); !errors.Is(err, context.Canceled) {
		t.Errorf("a run that ended: %v", err)
	}
}

// Pages that cost a parser with a tree quadratic time or gigabytes.
func TestHTMLTextIsLinear(t *testing.T) {
	defer func(d time.Duration) { maxReading = d }(maxReading)
	maxReading = time.Minute // the race detector is slow
	base, _ := url.Parse("https://example.com/")
	var open, attrs strings.Builder
	for i := range 400 {
		fmt.Fprintf(&open, "<b a%d>", i)
	}
	for i := range 300_000 {
		fmt.Fprintf(&attrs, " a%d", i)
	}
	fill := func(s string) string { return strings.Repeat(s, maxBody/4/len(s)) }
	for name, page := range map[string]string{
		"stray end tags":       strings.Repeat("x", 1<<20) + strings.Repeat("x</q>", 200_000),
		"open formatting tags": "<p>" + open.String() + fill("<p>x"),
		"many attributes":      "<body" + attrs.String() + ">" + strings.Repeat("<body z>", 300_000),
		"open blocks":          fill("<div>"),
		"open links":           fill("<a href=x>"),
		"open lists":           fill("<ul><li>x"),
		"open tables":          fill("<table><tr><td>x"),
		"end tags of nothing":  strings.Repeat("<div>", 600) + fill("</i>"),
		"hidden ones":          fill("<svg>"),
		"an open comment":      "x<!--" + fill("--!"),
		"an open title":        "x<title>" + fill("</titl"),
		"an open script":       "x<script>" + fill("<!--<script"),
		"characters by name":   fill("&amp;"),
		"rows without cells":   "<table>" + fill("<tr>x"),
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		_, _, _, err := htmlText(t.Context(), page, base)
		took := time.Since(start)
		runtime.ReadMemStats(&after)
		if all := (after.TotalAlloc - before.TotalAlloc) >> 20; err != nil || all > 400 {
			t.Errorf("%s: %s, %d MB in total, %v", name, took, all, err)
		}
		t.Logf("%s: %s, %d MB", name, took, (after.TotalAlloc-before.TotalAlloc)>>20)
	}
}

// What browsers do with tags that are missing or in the wrong place.
func TestHTMLTextOfUntidyPages(t *testing.T) {
	base, _ := url.Parse("https://example.com/")
	for page, want := range map[string]string{
		"<ul><li>a<li>b<ul><li>c</ul><li>d</ul>e":                                    "- a\n- b\n  - c\n- d\n\ne",
		"<table><tr><td>a<td>b<tr><td>c<table><tr><td>in</table><td>d</table>e":      "| a | b |\n| c | in | | d |\n\ne",
		"<a href=/x>one<a href=/y>two</a>":                                           "[one](https://example.com/x)[two](https://example.com/y)",
		"<h1>A<h2>B</h2>c":                                                           "# A\n\n## B\n\nc",
		"<p>a<p hidden>b<p>c":                                                        "a\n\nc",
		"<div hidden><div>x</div>y</div>z":                                           "z",
		"<b><p>x</b>y</p>z":                                                          "xy\n\nz",
		"<table><tr><td><p>a</div></table></table>b":                                 "| a |\n\nb",
		"<svg><title>icon</title><path/></svg><svg/>a<title>T</title>":               "a",
		"a<svg><defs><style/></defs><title/><path/></svg><p>b":                       "a\n\nb",
		"<h1>a</h1><svg><path></path><p>b</p>c":                                      "# a\n\nb\n\nc",
		"<svg><foreignObject><p>x</p></foreignObject></svg>a":                        "a",
		"<math><script/><mi>x</mi></math>a":                                          "a",
		"<div>a<button>b</button><my-tag>c</my-tag><my-tag hidden>d</my-tag>e</div>": "ace",
		"<select><option>a</select>b<textarea>c</textarea><script>d</script>":        "b",
		"<dl><dt>a<dd>b<dt>c</dl>d":                                                  "a\nb\nc\n\nd",
		"<main>a</main><main>b</main>":                                               "a\n\nb",
		"<main hidden>a</main>b<main>c</main>":                                       "c",
		"<ol><li>a<pre>x\n  y</pre></ol><ol><li>b</ol>":                              "1. a\n\n  ```\n  x\n    y\n  ```\n\n1. b",
		"</p></div></table>a</body></html>b":                                         "ab",
	} {
		if _, text, _, err := htmlText(t.Context(), page, base); text != want || err != nil {
			t.Errorf("%s\n got %q\nwant %q %v", page, text, want, err)
		}
	}
}

func TestFetch(t *testing.T) {
	mux := http.NewServeMux()
	page := func(path, contentType, body string) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			w.Header()["Content-Type"] = []string{contentType}
			fmt.Fprint(w, body)
		})
	}
	page("/json", "application/json", `{"a": 1}`)
	page("/latin", "text/html; charset=iso-8859-1", "<p>caf\xe9")
	page("/meta", "text/html", `<meta charset="iso-8859-1"><p>caf`+"\xe9")
	page("/pdf", "application/pdf", "%PDF")
	page("/long", "text/plain", strings.Repeat("ä", MaxText)+"the end")
	page("/huge", "text/plain", strings.Repeat("a", maxBody+10))
	mux.HandleFunc("/gzip", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Encoding", "gzip")
		z := gzip.NewWriter(w)
		fmt.Fprint(z, strings.Repeat("a", maxBody+10))
		z.Close()
	})
	mux.HandleFunc("/br", func(w http.ResponseWriter, r *http.Request) { w.Header().Set("Content-Encoding", "br") })
	mux.HandleFunc("/gone-br", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "br")
		w.WriteHeader(http.StatusNotFound)
	})
	page("/empty", "text/html", "<script>x()</script>")
	mux.HandleFunc("/gone", func(w http.ResponseWriter, r *http.Request) { http.Error(w, "moved to /new", http.StatusNotFound) })
	mux.HandleFunc("/to", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Query().Get("u"), http.StatusFound)
	})
	mux.HandleFunc("/headers", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "referer %q, agent %q", r.Referer(), r.UserAgent())
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	for _, c := range []struct {
		url    string
		offset float64
		failed bool
		want   string
	}{
		{"/json", 0, false, "Address: " + srv.URL + "/json\n\n{\"a\": 1}"},
		{"/latin", 0, false, "café"},
		{"/meta", 0, false, "café"},
		{"/gone-br", 0, true, "the server answered 404"},
		{"/pdf", 0, true, "it is a file of the type application/pdf"},
		{"/long", 0, false, fmt.Sprintf("with offset %d.)", MaxText)},
		{"/long", MaxText, false, "\n\nthe end"},
		{"/long", 1e300, true, "only 40007 characters"},
		{"/long", -5, false, "ää"},
		{"/huge", maxBody - 5, false, "aaaaa\n\n(The page goes on"},
		{"/gzip", maxBody - 5, false, "aaaaa\n\n(The page goes on"},
		{"/br", 0, true, `compressed as "br"`},
		{"/empty", 0, false, "The page has no text"},
		{"/gone", 0, true, "404 Not Found\n\nmoved to /new"},
		{"/to?u=/headers", 0, false, "Address: " + srv.URL + `/headers` + "\n\n" + `referer "", agent "yaaf-web-fetch/1"`},
		{"/to?u=file:///etc/passwd", 0, true, "has to start with https://"},
		{"/to?u=http://a:b@example.com/", 0, true, "can't have a user name"},
		{"/to?u=/to?u=%2Fjson", 0, false, `{"a": 1}`},
		{"/loop", 0, true, "404"},
		{"file:///etc/passwd", 0, true, "has to start with https://"},
		{"example.com", 0, true, "has to start with https://"},
		{"https://me:pw@example.com", 0, true, "can't have a user name"},
	} {
		address := c.url
		if strings.HasPrefix(address, "/") {
			address = srv.URL + address
		}
		text, failed := Fetch(t.Context(), http.DefaultTransport, map[string]any{"url": address, "offset": c.offset})
		if failed != c.failed || !strings.Contains(text, c.want) {
			t.Errorf("%s: %v %.300q, want %q", c.url, failed, text, c.want)
		}
	}
	if text, failed := Fetch(t.Context(), http.DefaultTransport, map[string]any{"url": 3}); !failed {
		t.Error(text)
	}
}

package filetext

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	pdferrors "github.com/klippa-app/go-pdfium/errors"
	"github.com/klippa-app/go-pdfium/requests"
	"github.com/klippa-app/go-pdfium/webassembly"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
)

const pdfPages = 256 << 20 / 65536 // of memory that PDFium can have

// readPDF uses PDFium, compiled to WebAssembly: a file that breaks it can't reach this process.
// Each page gets a heading, so that an agent can say where it found something.
func readPDF(ctx context.Context, cache string, most int, body []byte) (title, text string, err error) {
	config := wazero.NewRuntimeConfig().WithMemoryLimitPages(pdfPages).WithCloseOnContextDone(true).
		WithCoreFeatures(api.CoreFeaturesV2 | experimental.CoreFeaturesExceptionHandling)
	made, err := wazero.NewCompilationCacheWithDir(cache)
	if err != nil {
		return "", "", err
	}
	defer made.Close(ctx)
	config = config.WithCompilationCache(made)
	pool, err := webassembly.Init(webassembly.Config{Context: ctx, MaxIdle: 1, MaxTotal: 1, RuntimeConfig: config})
	if err != nil {
		return "", "", err
	}
	defer pool.Close()
	pdf, err := pool.GetInstance(time.Minute)
	if err != nil {
		return "", "", err
	}
	defer pdf.Close()

	doc, err := pdf.OpenDocument(&requests.OpenDocument{File: &body})
	switch {
	case errors.Is(err, pdferrors.ErrPassword):
		return "", "", Problem("the PDF needs a password")
	case err != nil:
		return "", "", damaged
	}
	count, err := pdf.FPDF_GetPageCount(&requests.FPDF_GetPageCount{Document: doc.Document})
	if err != nil {
		return "", "", damaged
	}
	if meta, err := pdf.FPDF_GetMetaText(&requests.FPDF_GetMetaText{Document: doc.Document, Tag: "Title"}); err == nil {
		title = strings.TrimPrefix(meta.Value, "Microsoft Word - ")
	}
	var out strings.Builder
	unread := 0
	for i := range count.PageCount {
		page, err := pdf.GetPageText(&requests.GetPageText{Page: requests.Page{ByIndex: &requests.PageByIndex{Document: doc.Document, Index: i}}})
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		if err != nil {
			unread++
			continue
		}
		if said := pageText(page.Text); said != "" {
			fmt.Fprintf(&out, "## Page %d\n\n%s\n\n", i+1, said)
		}
		if out.Len() > most {
			return "", "", tooLong
		}
	}
	switch {
	case out.Len() > 0:
		return title, out.String(), nil
	case unread > 0:
		return "", "", damaged
	}
	return "", "", Problem("the PDF has no text. It may be a scan, which yaaf can't read")
}

// pageText tidies the lines of a page. PDFium marks a word that a line break divides with
// U+FFFE.
func pageText(s string) string {
	s = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\ufffe\n", "", "\ufffe", "", "\x00", "").Replace(s)
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "#") { // not a heading of ours
			l = `\` + l
		}
		lines[i] = l
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

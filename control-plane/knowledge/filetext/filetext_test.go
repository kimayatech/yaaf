package filetext

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	Main()
	os.Exit(m.Run())
}

// aPDF has one page for each text, and no table of its objects: PDFium finds them anyway.
func aPDF(title string, pages ...string) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%%PDF-1.4\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n3 0 obj<</Type/Font/Subtype/Type1/BaseFont/Helvetica>>endobj\n4 0 obj<</Title(%s)>>endobj\n", title)
	kids := ""
	for i, text := range pages {
		draw := "BT /F1 12 Tf 72 720 Td 14 TL"
		for line := range strings.SplitSeq(text, "\n") {
			draw += " (" + line + ") Tj T*"
		}
		draw += " ET"
		fmt.Fprintf(&b, "%d 0 obj<</Type/Page/Parent 2 0 R/MediaBox[0 0 612 792]/Resources<</Font<</F1 3 0 R>>>>/Contents %d 0 R>>endobj\n", 10+2*i, 11+2*i)
		fmt.Fprintf(&b, "%d 0 obj<</Length %d>>stream\n%s\nendstream endobj\n", 11+2*i, len(draw), draw)
		kids += fmt.Sprintf("%d 0 R ", 10+2*i)
	}
	fmt.Fprintf(&b, "2 0 obj<</Type/Pages/Count %d/Kids[%s]>>endobj\ntrailer<</Root 1 0 R/Info 4 0 R>>\n%%%%EOF\n", len(pages), kids)
	return b.Bytes()
}

func aZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for name, text := range files {
		w, err := z.Create(name)
		if err == nil {
			_, err = w.Write([]byte(text))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

const styles = `<w:styles><w:style w:styleId="Title"><w:name w:val="Title"/></w:style><w:style w:styleId="berschrift2"><w:name w:val="heading 2"/></w:style></w:styles>`

func aWordFile(t *testing.T, body string) []byte {
	return aZip(t, map[string]string{
		"_rels/.rels":        `<Relationships><Relationship Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document2.xml"/></Relationships>`,
		"word/document2.xml": `<?xml version="1.0" encoding="UTF-8"?><w:document><w:body>` + body + `</w:body></w:document>`,
		"word/styles.xml":    styles,
		"word/footnotes.xml": `<w:footnotes><w:footnote><w:p><w:r><w:t>Since 2024.</w:t></w:r></w:p></w:footnote></w:footnotes>`,
		"docProps/core.xml":  `<cp:coreProperties><dc:creator>Ann</dc:creator><dc:title>Returns &amp; refunds</dc:title></cp:coreProperties>`,
	})
}

// readers read files in this process, and in one of their own as a server does.
func readers(t *testing.T) map[string]*Reader {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	own := &Reader{Program: exe, MaxText: 10_000}
	t.Cleanup(own.Close)
	here := &Reader{MaxText: 10_000}
	t.Cleanup(here.Close)
	return map[string]*Reader{"here": here, "in a process": own}
}

func TestPDF(t *testing.T) {
	for name, r := range readers(t) {
		t.Run(name, func(t *testing.T) {
			title, text, err := r.Read(t.Context(), PDF, aPDF("Microsoft Word - Returns", "Lamps can go back\nwithin 40 days.", "", "# Shoes"))
			if err != nil || title != "Returns" || text != "## Page 1\n\nLamps can go back\nwithin 40 days.\n\n## Page 3\n\n\\# Shoes\n\n" {
				t.Errorf("%q %q %v", title, text, err)
			}
			for want, body := range map[string][]byte{
				"no text":       aPDF("", ""),
				"damaged":       []byte("%PDF-1.4\nnothing"),
				"too much text": aPDF("", strings.Repeat(strings.Repeat("word ", 15)+"\n", 40), strings.Repeat(strings.Repeat("word ", 15)+"\n", 40), strings.Repeat(strings.Repeat("word ", 15)+"\n", 40), strings.Repeat(strings.Repeat("word ", 15)+"\n", 40)),
			} {
				var p Problem
				if _, _, err := r.Read(t.Context(), PDF, body); !errors.As(err, &p) || !strings.Contains(err.Error(), want) {
					t.Errorf("%s: %v", want, err)
				}
			}
		})
	}
}

func TestWord(t *testing.T) {
	file := aWordFile(t, `
		<w:p><w:pPr><w:pStyle w:val="Title"/></w:pPr><w:r><w:t>Returns</w:t></w:r></w:p>
		<w:p><w:pPr><w:tabs><w:tab w:val="left" w:pos="720"/></w:tabs></w:pPr><w:r><w:t xml:space="preserve">Lamps can go </w:t></w:r><w:r><w:t>back</w:t><w:tab/><w:t>within 40</w:t><w:noBreakHyphen/><w:t>50 days.</w:t></w:r>
			<w:del><w:r><w:delText>30</w:delText><w:t>gone</w:t></w:r></w:del></w:p>
		<w:p/>
		<w:p><w:pPr><w:pStyle w:val="berschrift2"/></w:pPr><w:r><w:t>Shoes</w:t></w:r></w:p>
		<w:p><w:pPr><w:numPr><w:numId w:val="1"/></w:numPr></w:pPr><w:r><w:t>Unworn</w:t></w:r></w:p>
		<w:p><w:pPr><w:numPr><w:numId w:val="1"/></w:numPr></w:pPr><w:r><w:t>In the box</w:t></w:r></w:p>
		<w:tbl><w:tr><w:tc><w:p><w:r><w:t>Country</w:t></w:r></w:p></w:tc><w:tc><w:p><w:r><w:t>Days</w:t></w:r></w:p></w:tc></w:tr>
			<w:tr><w:tc><w:p><w:r><w:t>Peru</w:t></w:r></w:p></w:tc><w:tc><w:tbl><w:tr><w:tc><w:p><w:r><w:t>60</w:t></w:r></w:p></w:tc></w:tr></w:tbl><w:p/></w:tc></w:tr></w:tbl>
		<w:p><w:r><mc:AlternateContent><mc:Choice><w:txbxContent><w:p><w:r><w:t>In a box</w:t></w:r></w:p></w:txbxContent></mc:Choice><mc:Fallback><w:p><w:r><w:t>In a box</w:t></w:r></w:p></mc:Fallback></mc:AlternateContent></w:r><w:r><w:t>Outside</w:t></w:r></w:p>`)
	want := "# Returns\n\nLamps can go back within 40-50 days.\n\n## Shoes\n\n- Unworn\n- In the box\n\n| Country | Days |\n| Peru | 60 |\n\nIn a box\n\nOutside\n\nSince 2024."
	for name, r := range readers(t) {
		t.Run(name, func(t *testing.T) {
			title, text, err := r.Read(t.Context(), Word, file)
			for strings.Contains(text, "\n\n\n") {
				text = strings.ReplaceAll(text, "\n\n\n", "\n\n")
			}
			if err != nil || title != "Returns & refunds" || strings.TrimSpace(text) != want {
				t.Errorf("%q %v\n%s", title, err, text)
			}
			for want, body := range map[string][]byte{
				"damaged":       []byte("PK\x03\x04 nothing"),
				"isn't what":    aZip(t, map[string]string{"xl/workbook.xml": "<a/>"}),
				"no text":       aZip(t, map[string]string{"word/document.xml": "<w:document/>"}),
				"password":      []byte("\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1"),
				"too much text": aWordFile(t, "<w:p><w:r><w:t>"+strings.Repeat("word ", 3000)+"</w:t></w:r></w:p>"),
				"has too much":  aWordFile(t, "<w:p><w:r><w:t>"+strings.Repeat("x", 20_000)),
				"too large":     aWordFile(t, strings.Repeat(" ", maxUnpacked)),
			} {
				var p Problem
				if _, _, err := r.Read(t.Context(), Word, body); !errors.As(err, &p) || !strings.Contains(err.Error(), want) {
					t.Errorf("%s: %v", want, err)
				}
			}
		})
	}
}

// The reader is gone, for example because it had no memory left.
func TestNoAnswer(t *testing.T) {
	r := &Reader{Program: "false"}
	defer r.Close()
	if _, _, err := r.Read(t.Context(), Word, nil); err != TooSlow {
		t.Errorf("%v", err)
	}
}

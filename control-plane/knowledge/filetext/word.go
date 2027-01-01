package filetext

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"path"
	"strconv"
	"strings"
)

const maxUnpacked = 100 << 20 // of one part of a Word file

// readWord reads a .docx file, which is a zip archive of XML files. Headings, lists and tables
// become Markdown. Deleted text is left out, and changes that nobody accepted yet count.
func readWord(most int, body []byte) (title, text string, err error) {
	z, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		if bytes.HasPrefix(body, []byte("\xd0\xcf\x11\xe0")) { // an old .doc, or a new file with a password
			return "", "", Problem("the file has a password, or is an old Word file. Save it as .docx without a password")
		}
		return "", "", damaged
	}
	main := "word/document.xml"
	_ = eachElement(z, "_rels/.rels", func(e xml.StartElement) {
		if e.Name.Local == "Relationship" && strings.HasSuffix(attr(e, "Type"), "/officeDocument") {
			main = strings.TrimPrefix(path.Clean("/"+attr(e, "Target")), "/")
		}
	})
	d := &wordReader{most: most, levels: map[string]int{}}
	style := ""
	_ = eachElement(z, path.Join(path.Dir(main), "styles.xml"), func(e xml.StartElement) {
		switch e.Name.Local {
		case "style":
			style = attr(e, "styleId")
		case "name":
			name := strings.ToLower(attr(e, "val"))
			if name == "title" {
				d.levels[style] = 1
			} else if n, ok := strings.CutPrefix(name, "heading "); ok {
				d.levels[style], _ = strconv.Atoi(n)
			}
		case "outlineLvl":
			if n, err := strconv.Atoi(attr(e, "val")); err == nil && n < 9 && d.levels[style] == 0 {
				d.levels[style] = n + 1
			}
		}
	})
	if err := d.read(z, main); errors.Is(err, errNoPart) {
		return "", "", damaged
	} else if err != nil {
		return "", "", err
	}
	for _, notes := range []string{"footnotes.xml", "endnotes.xml"} {
		if err := d.read(z, path.Join(path.Dir(main), notes)); err != nil && !errors.Is(err, errNoPart) {
			return "", "", err
		}
	}
	if strings.TrimSpace(d.out.String()) == "" {
		return "", "", Problem("the file has no text")
	}
	inTitle := false
	_ = walk(z, "docProps/core.xml", func(t xml.Token) error {
		switch t := t.(type) {
		case xml.StartElement:
			inTitle = t.Name.Local == "title"
		case xml.EndElement:
			inTitle = false
		case xml.CharData:
			if inTitle {
				title += string(t)
			}
		}
		return nil
	})
	return title, d.out.String(), nil
}

var errNoPart = errors.New("no such part")

// walk goes through one XML file of the archive.
func walk(z *zip.Reader, name string, each func(xml.Token) error) error {
	f, err := z.Open(name)
	if err != nil {
		return errNoPart
	}
	defer f.Close()
	limited := &io.LimitedReader{R: f, N: maxUnpacked}
	in := xml.NewDecoder(limited)
	for {
		t, err := in.RawToken()
		if err == io.EOF {
			return nil
		} else if limited.N <= 0 {
			return TooSlow
		} else if err != nil {
			return damaged
		}
		if err := each(t); err != nil {
			return err
		}
	}
}

func eachElement(z *zip.Reader, name string, each func(xml.StartElement)) error {
	return walk(z, name, func(t xml.Token) error {
		if e, ok := t.(xml.StartElement); ok {
			each(e)
		}
		return nil
	})
}

func attr(e xml.StartElement, name string) string {
	for _, a := range e.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

type wordReader struct {
	most   int
	levels map[string]int // of headings, by style
	out    strings.Builder

	paragraphs []*paragraph // the open ones: a text box in one has its own
	cells      []string     // of the open table row
	tables     int          // how many tables are open
	skip       int          // how many elements are open whose text doesn't count
	inText     bool
	open       int // bytes of the open paragraphs and row
}

type paragraph struct {
	text  strings.Builder
	level int
	list  bool
}

func (d *wordReader) read(z *zip.Reader, name string) error {
	err := walk(z, name, func(t xml.Token) error {
		switch t := t.(type) {
		case xml.StartElement:
			d.start(t)
		case xml.EndElement:
			d.end(t.Name.Local)
		case xml.CharData:
			if d.inText && d.skip == 0 {
				d.write(string(t))
			}
		}
		if d.out.Len()+d.open > d.most {
			return tooLong
		}
		return nil
	})
	return err
}

// skipped are elements whose text a reader of the document doesn't see, or sees elsewhere.
func skipped(name string) bool { return name == "del" || name == "moveFrom" || name == "Fallback" }

func (d *wordReader) start(e xml.StartElement) {
	switch name := e.Name.Local; {
	case skipped(name):
		d.skip++
	case d.skip > 0:
	case name == "p":
		d.paragraphs = append(d.paragraphs, &paragraph{})
	case name == "t":
		d.inText = true
	case name == "tab", name == "br", name == "cr":
		if name == "tab" && attr(e, "pos") != "" { // a place for tabs, not a tab
			return
		}
		d.write(" ")
	case name == "noBreakHyphen":
		d.write("-")
	case name == "tbl":
		if d.tables++; d.tables == 1 {
			d.out.WriteString("\n")
		}
	case name == "tr" && d.tables == 1: // a table in a cell becomes part of the cell
		d.cells = nil
	case name == "tc" && d.tables == 1:
		d.cells = append(d.cells, "")
	case len(d.paragraphs) == 0:
	case name == "pStyle":
		d.paragraphs[len(d.paragraphs)-1].level = d.levels[attr(e, "val")]
	case name == "outlineLvl":
		if n, err := strconv.Atoi(attr(e, "val")); err == nil && n < 9 {
			d.paragraphs[len(d.paragraphs)-1].level = n + 1
		}
	case name == "numId":
		d.paragraphs[len(d.paragraphs)-1].list = attr(e, "val") != "0"
	}
}

func (d *wordReader) end(name string) {
	switch {
	case skipped(name):
		d.skip = max(0, d.skip-1)
	case d.skip > 0:
	case name == "t":
		d.inText = false
	case name == "p" && len(d.paragraphs) > 0:
		p := d.paragraphs[len(d.paragraphs)-1]
		text := strings.Join(strings.Fields(p.text.String()), " ")
		d.paragraphs = d.paragraphs[:len(d.paragraphs)-1]
		switch {
		case text == "":
		case d.tables > 0 && len(d.cells) > 0:
			d.cells[len(d.cells)-1] = strings.TrimSpace(d.cells[len(d.cells)-1] + " " + text)
		case p.level > 0:
			d.out.WriteString(strings.Repeat("#", min(p.level, 6)) + " " + text + "\n\n")
		case p.list:
			d.out.WriteString("- " + text + "\n")
		default:
			d.out.WriteString("\n" + text + "\n\n")
		}
		if len(d.paragraphs) == 0 && len(d.cells) == 0 {
			d.open = 0
		}
	case name == "tr" && d.tables == 1:
		if strings.Join(d.cells, "") != "" {
			d.out.WriteString("| " + strings.Join(d.cells, " | ") + " |\n")
		}
		d.cells, d.open = nil, 0
	case name == "tbl":
		if d.tables = max(0, d.tables-1); d.tables == 0 {
			d.out.WriteString("\n")
		}
	}
}

func (d *wordReader) write(s string) {
	if len(d.paragraphs) > 0 {
		d.paragraphs[len(d.paragraphs)-1].text.WriteString(s)
		d.open += len(s)
	}
}

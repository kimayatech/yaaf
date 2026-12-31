package knowledge

import (
	"strings"
	"unicode/utf8"
)

const (
	passageSize = 1500 // bytes, about
	passageMost = 2000
)

type passage struct {
	heading string
	text    string
}

// heading reads a line such as "## Refunds". level is 0 for other lines.
func heading(line string) (level int, title string) {
	rest := strings.TrimLeft(line, "#")
	level = len(line) - len(rest)
	if level == 0 || level > 6 || rest == "" || rest[0] != ' ' {
		return 0, ""
	}
	return level, strings.TrimSpace(strings.TrimRight(strings.TrimSpace(rest), "#"))
}

// passages cuts a text at its headings and between paragraphs. Each passage knows the
// headings above it.
func passages(title, text string) (out []passage) {
	var above [7]string
	var b strings.Builder
	flush := func() {
		if t := strings.TrimSpace(b.String()); t != "" {
			at := []string{title}
			for _, h := range above[1:] {
				if h != "" && h != title {
					at = append(at, h)
				}
			}
			out = append(out, passage{heading: strings.Join(at, " > "), text: t})
		}
		b.Reset()
	}
	fence := ""
	for line := range strings.Lines(text) {
		trimmed := strings.TrimSpace(line)
		if fence != "" {
			if strings.HasPrefix(trimmed, fence) {
				fence = ""
			}
		} else if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			fence = trimmed[:3]
		} else if level, h := heading(line); level > 0 {
			flush()
			above[level] = oneLine(h, 200)
			clear(above[level+1:])
			continue
		}
		if b.Len() > 0 && b.Len()+len(line) > passageMost || (trimmed == "" && fence == "" && b.Len() >= passageSize) {
			flush()
		}
		for len(line) > passageMost { // a text without lines
			cut := cutAt(line, passageSize)
			b.WriteString(line[:cut])
			flush()
			line = line[cut:]
		}
		b.WriteString(line)
	}
	flush()
	if len(out) == 0 { // it has only headings
		text = strings.TrimSpace(text)
		if len(text) > passageMost {
			text = text[:cutAt(text, passageSize)]
		}
		out = []passage{{heading: title, text: text}}
	}
	return out
}

// cutAt finds the end of a sentence or a word before most, or else of a character.
func cutAt(s string, most int) int {
	for _, end := range []string{". ", " "} {
		if i := strings.LastIndex(s[:most], end); i > most/2 {
			return i + len(end)
		}
	}
	for !utf8.RuneStart(s[most]) {
		most--
	}
	return most
}

package knowledge

import (
	"path"
	"slices"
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

// hasHeadings says whether a line with a # in front is a heading in a document of this name. In
// files such as YAML, it is a comment.
func hasHeadings(name string) bool {
	return strings.Contains(name, "://") || !slices.Contains(plainFiles, strings.ToLower(path.Ext(name)))
}

var plainFiles = []string{".txt", ".csv", ".tsv", ".json", ".yaml", ".yml", ".toml", ".ini", ".cfg", ".conf", ".env", ".properties", ".log",
	".xml", ".sql", ".sh", ".bash", ".zsh", ".ps1", ".py", ".rb", ".pl", ".r", ".tf", ".ex", ".exs", ".nix", ".mk", ".rst", ".adoc"}

const maxHeading = 200 // characters. A longer one is text

// passages cuts a document at its headings and between paragraphs. Each passage knows the
// headings above it.
func passages(d Document) (out []passage) {
	title, text, headed := d.Title, d.Text, hasHeadings(d.Name)
	var above [7]string
	var b strings.Builder
	last := 0 // the level of the last heading, until a passage has it
	add := func(t string) {
		at := []string{title}
		for _, h := range above[1:] {
			if h != "" && h != title {
				at = append(at, h)
			}
		}
		out = append(out, passage{heading: strings.Join(at, " > "), text: t})
		last = 0
	}
	flush := func() {
		if t := strings.TrimSpace(b.String()); t != "" {
			add(t)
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
		} else if level, h := heading(line); headed && level > 0 && utf8.RuneCountInString(h) <= maxHeading {
			flush()
			if last >= level && above[last] != "" { // nothing else would have it
				add(above[last])
			}
			above[level], last = oneLine(h, maxHeading), level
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
	if last > 0 && above[last] != "" {
		add(above[last])
	}
	if len(out) == 0 { // such as a heading without a name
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

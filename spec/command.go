package spec

import (
	"path"
	"regexp"
	"strings"
)

// Rules for single commands of the shell. They guard against mistakes and don't contain an
// agent: a command can always be written so that nothing here recognizes it, for example in a
// script. See the guide on tool rules.

// shellCommand is one command out of a line.
type shellCommand struct {
	// forms are ways to read it, as words with a space in between: as it was written, then
	// without what only wraps it ("sudo", "/usr/bin/"), if that differs.
	forms []string
	// plain is false if it does more than its words say, because it writes to a file or sets
	// variables. Only the words as written can allow a command, and only of a plain one.
	plain bool
}

// matches reports whether a rule's command fits. "git push" also fits with arguments.
func (c shellCommand) matches(rule ToolPolicyRule) bool {
	pattern := strings.Join(strings.Fields(rule.Command), " ")
	fits := func(form string) bool {
		return wildcardMatch(pattern, form) || wildcardMatch(pattern+" *", form)
	}
	switch strings.ToLower(strings.TrimSpace(rule.Action)) {
	case PolicyActionBlock, PolicyActionApprove:
		for _, form := range c.forms {
			if fits(form) {
				return true
			}
		}
		return false
	}
	return c.plain && fits(c.forms[0])
}

// maxNesting is how deep commands in commands are read.
const maxNesting = 8

// shellCommands finds the commands in a line of shell: those joined by &&, ||, ;, | or & and
// line breaks, those in $( ), backquotes, ( ) and { }, and those that sh -c, eval, xargs and
// find -exec run.
func shellCommands(line string) []shellCommand {
	// Enough to read everything on each level twice. Only a line made to be slow needs more.
	p := &shellParser{left: 10_000 + 4*maxNesting*len(line)}
	p.read(line, 0)
	if joined := continued.ReplaceAllString(line, "$1"); joined != line {
		// Once more without the line breaks that a shell takes out before it reads on.
		p.unsure = true
		p.read(joined, 0)
	}
	if strings.ContainsFunc(line, func(r rune) bool { return r < ' ' && r != '\n' && r != '\t' || r == 0x7f }) {
		p.unsure = true
	}
	if p.left < 0 {
		p.unsure = true
		p.found = append(p.found, shellCommand{forms: []string{line}})
	}
	if p.unsure {
		for i := range p.found {
			p.found[i].plain = false
		}
	}
	return p.found
}

// descriptor is an open file after >&, by its number.
var descriptor = regexp.MustCompile(`^([0-9]+-?|-)(?:$|[ \t\n;&|)])`)

// continued is a line break after a backslash that isn't itself escaped.
var continued = regexp.MustCompile(`((?:^|[^\\])(?:\\\\)*)\\\n`)

type shellParser struct {
	found []shellCommand
	// unsure is set by what a shell may read in another way than this does. A command could
	// hide there, so nothing in the line counts as plain.
	unsure bool
	// left is how many more bytes are read before the parser gives up.
	left int
}

// simpleVariable is a use of a variable that only stands for its value or its length. Others
// have a text of their own, whose quotes follow rules of their own, or run what is in the
// value: ${x@P}, ${!x}.
var simpleVariable = regexp.MustCompile(`^\$\{(#?[A-Za-z_][A-Za-z0-9_]*|[0-9]+|[@*#?!$-])\}`)

// check looks at the start of a text that isn't in single quotes.
func (p *shellParser) check(text string) {
	if strings.HasPrefix(text, "${") && !simpleVariable.MatchString(text) || strings.HasPrefix(text, "$[") {
		p.unsure = true
	}
}

// tooDeep notes a text that is nested too deep to read on, or that the parser gives up on.
func (p *shellParser) tooDeep(text string, depth int) bool {
	if p.left < 0 {
		return true
	}
	p.left -= len(text)
	if depth > maxNesting {
		p.unsure = true
		p.found = append(p.found, shellCommand{forms: []string{text}})
		return true
	}
	return p.left < 0
}

// read adds the commands of a text.
func (p *shellParser) read(text string, depth int) {
	if p.tooDeep(text, depth) {
		return
	}
	var words []string
	var quoted []bool // for each word, whether part of it was, so that it is no keyword
	var word strings.Builder
	inWord, plain := false, true
	type heredoc struct {
		end    string
		tabs   bool // <<- lets the end be indented
		quoted bool // nothing in it is run
	}
	var heredocs []heredoc
	shell := false // whether a command of this line is a shell, which can run its heredoc
	target := ""   // what the next word is for: "file", "heredoc" or "heredoc-"
	wordQuoted := false
	dollar := false // whether a $ stands right before, which changes what a quote means

	endWord := func() {
		if !inWord {
			return
		}
		w := word.String()
		word.Reset()
		inWord = false
		switch target {
		case "file":
			if w != "/dev/null" && w != "/dev/stderr" && w != "/dev/stdout" {
				plain = false
			}
		case "heredoc", "heredoc-":
			heredocs = append(heredocs, heredoc{end: w, tabs: target == "heredoc-", quoted: wordQuoted})
		case "input":
		default:
			words, quoted = append(words, w), append(quoted, wordQuoted)
		}
		target, wordQuoted = "", false
	}
	endCommand := func() {
		endWord()
		if target != "" {
			plain = false // a redirect without a name
		}
		words = p.command(words, quoted)
		if len(words) > 0 {
			shell = shell || isShell(words[0])
		}
		if len(words) > 0 {
			p.add(words, plain, depth)
		} else if !plain {
			// The redirect of a group or a loop, or one alone.
			p.found = append(p.found, shellCommand{forms: []string{""}})
		}
		words, quoted, plain, target = nil, nil, true, ""
	}

	// redirect ends what stands before one. That isn't a word if it names what is redirected.
	redirect := func() {
		if w := word.String(); target == "" && !wordQuoted {
			if isNumber(w) {
				word.Reset()
				inWord = false
			}
			// {name}> sets a variable.
			p.unsure = p.unsure || strings.HasPrefix(w, "{") && strings.HasSuffix(w, "}")
		}
		endWord()
	}

	for i := 0; i < len(text) && p.left >= 0; i++ {
		c := text[i]
		rest := text[i:]
		p.check(rest)
		afterDollar := dollar
		if !strings.HasPrefix(rest, "\\\n") {
			dollar = c == '$' && !afterDollar // $$ is a variable
		}
		switch {
		case c == '\'' && afterDollar:
			// $'...', which has escapes.
			p.unsure = true
			inWord, wordQuoted = true, true
			for i++; i < len(text) && text[i] != '\''; i++ {
				if text[i] == '\\' && i+1 < len(text) {
					i++
				}
				word.WriteByte(text[i])
			}
		case c == '\\':
			if i+1 == len(text) {
				p.unsure = true
			} else {
				i++
				if text[i] != '\n' {
					word.WriteByte(text[i])
					inWord, wordQuoted = true, true
				}
			}
		case c == '\'':
			inWord, wordQuoted = true, true
			end := strings.IndexByte(rest[1:], '\'')
			if end < 0 {
				word.WriteString(rest[1:])
				i, p.unsure = len(text), true
				break
			}
			word.WriteString(rest[1 : 1+end])
			i += end + 1
		case c == '"':
			inWord, wordQuoted = true, true
			n, body := p.quoted(rest[1:], depth)
			word.WriteString(body)
			i += n + 1
			if i >= len(text) {
				p.unsure = true
			}
		case c == '`' || strings.HasPrefix(rest, "$("):
			n := p.substitution(rest, depth)
			word.WriteString(rest[:min(n, len(rest))])
			inWord = true
			i += n - 1
		case strings.HasPrefix(rest, "<(") || strings.HasPrefix(rest, ">("):
			n := p.closing(rest[1:]) + 1
			p.read(strings.TrimSuffix(rest[2:min(n, len(rest))], ")"), depth+1)
			word.WriteString(rest[:min(n, len(rest))])
			inWord = true
			i += n - 1
		case c == '#' && !inWord:
			if end := strings.IndexByte(rest, '\n'); end >= 0 {
				i += end - 1
			} else {
				i = len(text)
			}
		case c == '<':
			redirect()
			switch {
			case strings.HasPrefix(rest, "<<<"):
				target, i = "input", i+2
			case strings.HasPrefix(rest, "<<-"):
				p.unsure = true
				target, i = "heredoc-", i+2
			case strings.HasPrefix(rest, "<<"):
				p.unsure = true
				target, i = "heredoc", i+1
			case strings.HasPrefix(rest, "<&"):
				target, i = "input", i+1
			case strings.HasPrefix(rest, "<>"):
				target, i = "file", i+1
			default:
				target = "input"
			}
		case c == '>' || strings.HasPrefix(rest, "&>"):
			redirect()
			if c == '&' {
				i++
			}
			target = "file"
			if after := text[i+1:]; strings.HasPrefix(after, ">") || strings.HasPrefix(after, "|") {
				i++
			} else if strings.HasPrefix(after, "&") {
				i++
				if to := descriptor.FindStringSubmatch(after[1:]); to != nil {
					i += len(to[1]) // >&2, which is no file
					target = ""
				}
			}
		case c == ' ' || c == '\t':
			endWord()
		case c == '\n':
			endCommand()
			for _, h := range heredocs {
				body, n := heredocBody(text[i+1:], h.end, h.tabs)
				i += n
				if !h.quoted {
					p.quoted(strings.ReplaceAll(body, `"`, `\"`), depth)
				}
				if shell {
					p.read(body, depth+1)
				}
			}
			heredocs, shell = nil, false
		case c == '(' && strings.HasPrefix(strings.TrimLeft(rest[1:], "\\\n"), "("):
			// Arithmetic, or a group in a group.
			p.unsure = true
			endCommand()
			n := p.closing(rest)
			p.read(strings.TrimSuffix(rest[1:n], ")"), depth+1)
			i += n - 1
		case c == ';' || c == '&' || c == '|' || c == '(' || c == ')':
			endCommand()
		default:
			word.WriteByte(c)
			inWord = true
		}
	}
	endCommand()
}

// quoted reads a text in double quotes up to its end, and the substitutions in it. It returns
// the length and the text.
func (p *shellParser) quoted(text string, depth int) (int, string) {
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		p.check(text[i:])
		switch c := text[i]; {
		case c == '"':
			return i, b.String()
		case c == '\\' && i+1 < len(text):
			i++
			if !strings.ContainsRune("\"\\$`\n", rune(text[i])) {
				b.WriteByte('\\')
			}
			if text[i] != '\n' {
				b.WriteByte(text[i])
			}
		case c == '`' || strings.HasPrefix(text[i:], "$("):
			n := p.substitution(text[i:], depth)
			b.WriteString(text[i:min(i+n, len(text))])
			i += n - 1
		default:
			b.WriteByte(c)
		}
	}
	return len(text), b.String()
}

// substitution reads the commands in $( ) or backquotes, with which text starts. It returns
// the length.
func (p *shellParser) substitution(text string, depth int) int {
	if text[0] == '`' {
		p.unsure = true
		for i := 1; i < len(text); i++ {
			if text[i] == '\\' {
				i++
			} else if text[i] == '`' {
				p.read(strings.NewReplacer("\\`", "`", `\\`, `\`, `\$`, `$`).Replace(text[1:i]), depth+1)
				return i + 1
			}
		}
		p.read(text[1:], depth+1)
		return len(text)
	}
	n := p.closing(text[1:]) + 1
	p.read(strings.TrimSuffix(text[2:min(n, len(text))], ")"), depth+1)
	return n
}

// closing returns the length of what is in parentheses, with which text starts.
func (p *shellParser) closing(text string) (n int) {
	defer func() {
		// These can have a parenthesis or a quote that isn't one. The parts are read all the
		// same, for the rules that stop a command.
		for _, s := range []string{"#", "<<", "$'", "`", "case", "((", "\\\n"} {
			p.unsure = p.unsure || strings.Contains(text[:n], s)
		}
	}()
	open := 0
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '\\':
			i++
		case '\'':
			end := strings.IndexByte(text[i+1:], '\'')
			if end < 0 {
				return len(text)
			}
			i += end + 1
		case '"':
			for i++; i < len(text) && text[i] != '"'; i++ {
				if text[i] == '\\' {
					i++
				} else if strings.HasPrefix(text[i:], "$(") {
					i += p.closing(text[i+1:])
				}
			}
		case '(':
			open++
		case ')':
			if open--; open == 0 {
				return i + 1
			}
		}
	}
	p.unsure = true
	return len(text)
}

// heredocBody returns the lines up to the one that is end, and the length with that one.
func heredocBody(text, end string, tabs bool) (string, int) {
	for from := 0; from < len(text); {
		n := strings.IndexByte(text[from:], '\n')
		if n < 0 {
			n = len(text) - from
		}
		line := text[from : from+n]
		if tabs {
			line = strings.TrimLeft(line, "\t")
		}
		if line == end {
			return text[:from], min(from+n+1, len(text))
		}
		from += n + 1
	}
	return text, len(text)
}

// keywords come before a command and aren't one.
var keywords = map[string]bool{
	"if": true, "then": true, "elif": true, "else": true, "while": true, "until": true,
	"do": true, "!": true, "{": true, "coproc": true,
}

// notCommands start or end something that runs nothing itself.
var notCommands = map[string]bool{
	"for": true, "select": true, "case": true, "fi": true, "done": true, "esac": true, "}": true,
}

// command returns the command in words, after "if", "{" and the like. It is empty if they are
// none.
func (p *shellParser) command(words []string, quoted []bool) []string {
	for len(words) > 0 && !quoted[0] {
		n := 1
		switch w := words[0]; {
		case notCommands[w]:
			// The first two set a variable, which changes what the commands do.
			p.unsure = p.unsure || w == "for" || w == "select" || w == "case"
			return nil
		case w == "coproc":
			p.unsure = true
			if len(words) > 2 && keywords[words[2]] && !quoted[2] {
				n = 2 // and its name
			}
		case w == "function":
			p.unsure = true
			n = min(2, len(words)) // and its name
		case !keywords[w]:
			return words
		}
		words, quoted = words[n:], quoted[n:]
	}
	return words
}

// wrappers run the command that follows, after options. With the options that take a value.
var wrappers = map[string]string{
	"sudo":    "-u -g -h -p -C -D -R -T -U -r -t --user --group --host --prompt --close-from --chdir --chroot --command-timeout --other-user --role --type",
	"doas":    "-u -C",
	"env":     "-u -C --unset --chdir",
	"command": "", "builtin": "", "exec": "-a", "nohup": "", "setsid": "", "busybox": "", "chroot": "",
	"nice":    "-n --adjustment",
	"ionice":  "-c -n -p --class --classdata --pid",
	"timeout": "-k -s --kill-after --signal",
	"time":    "-f -o --format --output",
	"stdbuf":  "-i -o -e --input --output --error",
	"xargs":   "-a -d -E -I -L -n -P -s --arg-file --delimiter --max-args --max-procs --max-chars --process-slot-var",
	"watch":   "-n --interval",
}

func isShell(word string) bool {
	switch path.Base(word) {
	case "sh", "bash", "dash", "zsh", "ksh", "ash":
		return true
	}
	return false
}

func isNumber(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }

func isAssignment(word string) bool {
	name, _, ok := strings.Cut(word, "=")
	return ok && name != "" && strings.Trim(name, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_+") == ""
}

// add notes the command that words are, and the commands that it runs.
func (p *shellParser) add(words []string, plain bool, depth int) {
	c := shellCommand{forms: []string{strings.Join(words, " ")}, plain: plain && !isAssignment(words[0]) && !strings.ContainsAny(words[0], " \t\n$`")}
	also := func(words []string) {
		if form := strings.Join(words, " "); form != "" && form != c.forms[len(c.forms)-1] {
			c.forms = append(c.forms, form)
		}
	}
	inner := words
wrapped:
	for range maxNesting {
		for len(inner) > 0 && isAssignment(inner[0]) {
			inner = inner[1:]
		}
		if len(inner) == 0 {
			break
		}
		name := path.Base(inner[0])
		inner = append([]string{name}, inner[1:]...)
		also(inner)
		options, wraps := wrappers[name]
		if !wraps {
			break
		}
		if name == "env" {
			for i, w := range inner {
				if w == "-S" || w == "--split-string" {
					p.read(strings.Join(inner[i+1:], " "), depth+1)
					break wrapped
				} else if s, ok := strings.CutPrefix(w, "--split-string="); ok {
					p.read(strings.Join(append([]string{s}, inner[i+1:]...), " "), depth+1)
					break wrapped
				}
			}
		}
		inner = afterOptions(inner[1:], options)
		for len(inner) > 0 && (keywords[inner[0]] || notCommands[inner[0]]) {
			p.unsure = true // "time" can stand before a group or a loop
			inner = inner[1:]
		}
		if name == "timeout" || name == "chroot" {
			inner = inner[min(1, len(inner)):] // how long, or where
		}
	}
	if len(inner) > 0 {
		switch name := inner[0]; {
		case name == "git":
			// Options for all of Git stand before what it does: git -C dir push.
			also(append([]string{"git"}, afterOptions(inner[1:], "-C -c --git-dir --work-tree --namespace --exec-path --config-env")...))
		case name == "eval":
			p.read(strings.Join(inner[1:], " "), depth+1)
		case isShell(name):
			for i, w := range inner {
				if strings.HasPrefix(w, "-") && !strings.HasPrefix(w, "--") && strings.Contains(w, "c") {
					if script := afterOptions(inner[i+1:], "-o +o -O +O"); len(script) > 0 {
						p.read(script[0], depth+1)
					}
					break
				}
			}
		case name == "trap":
			if script := afterOptions(inner[1:], ""); len(script) > 0 {
				p.read(script[0], depth+1)
			}
		case name == "find":
			for i := 1; i < len(inner); i++ {
				switch inner[i] {
				case "-exec", "-execdir", "-ok", "-okdir":
					start := i + 1
					for i = start; i < len(inner) && inner[i] != ";" && (inner[i] != "+" || inner[i-1] != "{}"); i++ {
					}
					if run := inner[start:i]; len(run) > 0 && !p.tooDeep(strings.Join(run, " "), depth+1) {
						p.add(run, false, depth+1)
					}
				}
			}
		}
	}
	p.found = append(p.found, c)
}

// afterOptions leaves out the options at the start. Those in withValue take the next word too.
func afterOptions(words []string, withValue string) []string {
	for len(words) > 0 && strings.HasPrefix(words[0], "-") {
		option := words[0]
		words = words[1:]
		if option == "--" {
			break
		}
		for _, o := range strings.Fields(withValue) {
			if o == option && len(words) > 0 {
				words = words[1:]
			}
		}
	}
	return words
}

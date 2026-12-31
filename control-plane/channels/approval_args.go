package channels

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
)

// maxShownArgs is how much of a call's arguments a message shows. Slack takes 3000 bytes in a
// block.
const maxShownArgs = 2000

// approvalArgs is what a person has to see before they approve a tool call: the command, or
// the arguments as JSON. cut says that some of it is missing. escape is how the channel wants
// text, which counts for the length.
func approvalArgs(toolName string, args map[string]any, escape func(string) string) (text string, cut bool) {
	if len(args) == 0 {
		return "", false
	}
	switch command, _ := args["command"].(string); {
	case command != "" && (toolName == "Bash" || toolName == "workspace_bash" || toolName == "workspace:bash"):
		text = command
	default:
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(args)
		text = strings.TrimSpace(b.String())
	}
	var b strings.Builder
	for _, r := range text {
		s := string(r)
		if r != '\n' && r != '\t' && !unicode.IsGraphic(r) {
			s = fmt.Sprintf("\\u{%x}", r) // it could hide something, or show it in another order
		}
		if s = escape(s); b.Len()+len(s) > maxShownArgs {
			return b.String(), true
		}
		b.WriteString(s)
	}
	return b.String(), false
}

const argsCut = "The rest is cut off. Open the run in Studio to see all of it before you approve."

// slackArgs shows a call's arguments in a Slack message, on lines of their own.
func slackArgs(toolName string, args map[string]any) string {
	text, cut := approvalArgs(toolName, args, func(s string) string {
		if s == "`" {
			return "\u200b`\u200b" // three in a row would end the block, and what follows look like yaaf's own words
		}
		return slackText(s)
	})
	if text == "" {
		return ""
	}
	text = "\n```" + text + "```"
	if cut {
		text += "\n:warning: " + argsCut
	}
	return text
}

// teamsArgs shows them in an adaptive card, as text that isn't read as Markdown.
func teamsArgs(toolName string, args map[string]any) (blocks []map[string]any) {
	text, cut := approvalArgs(toolName, args, func(s string) string { return s })
	if text != "" {
		blocks = append(blocks, map[string]any{"type": "RichTextBlock", "inlines": []map[string]any{{"type": "TextRun", "text": text, "fontType": "Monospace"}}})
	}
	if cut {
		blocks = append(blocks, map[string]any{"type": "TextBlock", "text": argsCut, "wrap": true, "color": "Attention"})
	}
	return blocks
}

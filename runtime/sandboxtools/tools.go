// Package sandboxtools has the shell and file tools of the harnesses that bring none of
// their own. They work beside the worker, on the thread's workspace, and the worker finds
// them next to the agent's other tools. See Relay.
package sandboxtools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
)

// Names of the tools that a Box has.
const (
	Bash   = "workspace_bash"
	Read   = "workspace_read_file"
	Write  = "workspace_write_file"
	Edit   = "workspace_edit_file"
	List   = "workspace_list_files"
	Search = "workspace_search_files"
)

// Tool is a tool as MCP describes it.
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// Box has the tools of one run.
type Box struct {
	dir   string
	env   []string
	wrote func(name string, size int)

	mu     sync.Mutex // one command at a time, because each one can change cwd
	cwd    string
	groups groups
}

// New returns the tools for the workspace dir. Commands get env and nothing else. wrote, if
// set, is called after the agent wrote a file.
func New(dir string, env []string, wrote func(name string, size int)) *Box {
	return &Box{dir: dir, cwd: dir, env: env, wrote: wrote}
}

// Close ends the programs that commands left running.
func (b *Box) Close() { b.groups.kill() }

func object(required []string, properties map[string]any) map[string]any {
	return map[string]any{"type": "object", "properties": properties, "required": required}
}

func text(about string) map[string]any { return map[string]any{"type": "string", "description": about} }

func number(about string) map[string]any {
	return map[string]any{"type": "integer", "description": about}
}

var inWorkspace = "Path relative to the workspace"

// Tools describes the tools to the model.
func (b *Box) Tools() []Tool {
	return []Tool{
		{Bash, fmt.Sprintf("Run a shell command in your sandbox and get its output. It starts in the workspace, and a later command starts in the folder where the last one ended. Variables don't carry over. Nobody can answer a prompt, so pass options such as --yes. Output over %d characters is cut in the middle. End a command with & to leave a server running, with its output sent to a file.", maxOutput),
			object([]string{"command"}, map[string]any{
				"command":    text("The command, for bash"),
				"timeoutSec": number(fmt.Sprintf("Seconds after which the command is stopped: %d if not set, %d at most", int(defaultTimeout.Seconds()), int(maxTimeout.Seconds()))),
			})},
		{Read, "Read a text file from the workspace. A long file comes in parts: use offset to go on.",
			object([]string{"path"}, map[string]any{
				"path":   text(inWorkspace),
				"offset": number("First line to read, from 1"),
				"limit":  number("How many lines to read"),
			})},
		{Write, "Write a text file into the workspace. It replaces a file that is there.",
			object([]string{"path", "content"}, map[string]any{
				"path": text(inWorkspace), "content": text("The whole file"),
			})},
		{Edit, "Replace text in a file of the workspace. oldText must match exactly, with its spaces and line breaks, and be there once unless replaceAll is set.",
			object([]string{"path", "oldText", "newText"}, map[string]any{
				"path": text(inWorkspace), "oldText": text("The text to replace"), "newText": text("What to put there"),
				"replaceAll": map[string]any{"type": "boolean", "description": "Replace every place where oldText is"},
			})},
		{List, "List the files in the workspace. It names .git and node_modules without what is in them.",
			object([]string{}, map[string]any{
				"path": text("Folder to list, if not the whole workspace"),
				"glob": text("Only files that match, such as *.go or src/**/*.ts"),
			})},
		{Search, "Search the files of the workspace, line by line. It leaves out .git, node_modules and binary files.",
			object([]string{"pattern"}, map[string]any{
				"pattern":    text("A regular expression (RE2)"),
				"path":       text("File or folder to search, if not the whole workspace"),
				"glob":       text("Only files that match, such as *.go or src/**/*.ts"),
				"ignoreCase": map[string]any{"type": "boolean"},
			})},
	}
}

// Has reports whether name is one of the tools.
func Has(name string) bool {
	switch name {
	case Bash, Read, Write, Edit, List, Search:
		return true
	}
	return false
}

// Call runs a tool. failed says that the text is about an error, or that the command ended
// with one.
func (b *Box) Call(ctx context.Context, name string, args map[string]any) (result string, failed bool) {
	var err error
	if name == Bash {
		result, failed, err = b.bash(ctx, args)
	} else {
		result, err = b.file(ctx, name, args)
	}
	if err != nil {
		return err.Error(), true
	}
	return strings.ToValidUTF8(result, "\uFFFD"), failed
}

func (b *Box) file(ctx context.Context, name string, args map[string]any) (string, error) {
	root, err := os.OpenRoot(b.dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	f := files{root: root, dir: b.dir}
	switch name {
	case Read:
		return f.read(args)
	case Write:
		text, n, err := f.write(args)
		if err == nil && b.wrote != nil {
			path, _ := args["path"].(string)
			b.wrote(path, n)
		}
		return text, err
	case Edit:
		return f.edit(args)
	case List:
		return f.list(ctx, args)
	case Search:
		return f.search(ctx, args)
	}
	return "", errors.New("unknown tool: " + name)
}

// str returns a string argument.
func str(args map[string]any, name string, required bool) (string, error) {
	v, ok := args[name]
	if !ok || v == nil {
		if required {
			return "", fmt.Errorf("%s is missing", name)
		}
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string", name)
	}
	return s, nil
}

// num returns a number argument, or def.
func num(args map[string]any, name string, def int) (int, error) {
	switch v := args[name].(type) {
	case nil:
		return def, nil
	case float64:
		if v >= 1 && v < 1<<31 {
			return int(v), nil
		}
		return 0, fmt.Errorf("%s must be 1 or more", name)
	}
	return 0, fmt.Errorf("%s must be a number", name)
}

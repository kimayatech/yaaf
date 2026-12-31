package sandbox

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/kimayatech/yaaf/spec"
)

const (
	maxInstructions = 32 << 10
	// maxGuides is how many files in the folders of a repository the agent is told about.
	maxGuides = 50
)

// instructionFiles are what coding agents read in a repository.
var instructionFiles = []string{"AGENTS.md", "CLAUDE.md"}

// repositoryInstructions returns what the run's repositories tell an agent about working in
// them. Only the text counts. No worker reads settings, hooks or tool servers from there.
func (s *session) repositoryInstructions(ctx context.Context) string {
	var b strings.Builder
	for _, repo := range s.cmd.Git.Repositories {
		dir := filepath.Join(s.cmd.WorkspaceDir, repo.Path)
		if !isFolder(filepath.Join(dir, ".git")) {
			continue
		}
		seen := map[string]bool{"": true, "@AGENTS.md": true} // a CLAUDE.md that only names the other
		for _, name := range instructionFiles {
			text, cut, err := readInstructions(dir, name)
			if err != nil || seen[text] {
				continue
			}
			seen[text] = true
			fmt.Fprintf(&b, "\n\n## %s/%s\n\n%s", repo.Path, name, text)
			if cut {
				b.WriteString("\n\n(The file goes on. Read the rest of it in your workspace.)")
			}
		}
		if more := guides(ctx, dir, repo); len(more) > 0 {
			fmt.Fprintf(&b, "\n\nThese are for folders of %s. Read the one for a folder before you change files in it: %s", repo.Path, strings.Join(more, ", "))
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return "The repositories have instructions for people and agents who work in them. Follow them when you work in that repository, except where they contradict the instructions above." + b.String()
}

// readInstructions reads a file in the main folder of a repository. A link is followed inside
// the repository only: this process can read more than the agent.
func readInstructions(dir, name string) (text string, cut bool, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", false, err
	}
	defer root.Close()
	if info, err := root.Stat(name); err != nil {
		return "", false, err
	} else if !info.Mode().IsRegular() {
		return "", false, fmt.Errorf("%s isn't a file", name)
	}
	f, err := root.Open(name)
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxInstructions+1))
	if len(b) > maxInstructions {
		b, cut = b[:maxInstructions], true
	}
	return strings.TrimSpace(strings.ToValidUTF8(string(b), "")), cut, err
}

// guides lists the instruction files in the folders of a repository.
func guides(ctx context.Context, dir string, repo spec.Repository) (files []string) {
	args := []string{"-C", dir, "ls-files", "-z", "--"}
	for _, name := range instructionFiles {
		args = append(args, ":(glob)*/**/"+name)
	}
	out, err := git(ctx, args...)
	if err != nil {
		return nil
	}
	for _, name := range strings.Split(out, "\x00") {
		if name == "" || strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) {
			continue
		}
		if files = append(files, repo.Path+"/"+name); len(files) == maxGuides {
			break
		}
	}
	return files
}

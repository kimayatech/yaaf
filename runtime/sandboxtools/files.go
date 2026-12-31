package sandboxtools

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

const (
	// maxRead is how much of a file one call returns, in bytes. Antigravity cuts
	// what is longer than about 50 KB.
	maxRead = 48_000
	// maxEdited is the size up to which a file is read whole.
	maxEdited = 32 << 20
	// maxListed is how many files or matches one call returns, and maxLine how much of a line.
	maxListed = 1000
	maxFound  = 200
	maxLine   = 400
)

// files works on the files below dir. root refuses links that lead out of it.
type files struct {
	root *os.Root
	dir  string
}

// path returns the argument relative to the workspace. Models also pass the full path that
// they saw in the shell.
func (f files) path(args map[string]any, name string, required bool) (string, error) {
	p, err := str(args, name, required)
	if err != nil {
		return "", err
	}
	if p == "" {
		if required {
			return "", fmt.Errorf("%s is empty", name)
		}
		return ".", nil
	}
	rel := filepath.Clean(p)
	if filepath.IsAbs(p) {
		if rel, err = filepath.Rel(f.dir, p); err != nil {
			rel = ".."
		}
	}
	if !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%s is outside the workspace", p)
	}
	return rel, nil
}

// open opens a regular file. It doesn't wait for the other end of a named pipe.
func (f files) open(name string, flag int) (*os.File, fs.FileInfo, error) {
	file, err := f.root.OpenFile(name, flag|syscall.O_NONBLOCK, 0o644)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err == nil && info.IsDir() {
		err = fmt.Errorf("%s is a folder", name)
	} else if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a file", name)
	}
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	return file, info, nil
}

func (f files) read(args map[string]any) (string, error) {
	name, err := f.path(args, "path", true)
	if err != nil {
		return "", err
	}
	first, err := num(args, "offset", 1)
	if err != nil {
		return "", err
	}
	limit, err := num(args, "limit", 1<<30)
	if err != nil {
		return "", err
	}
	file, info, err := f.open(name, os.O_RDONLY)
	if err != nil {
		return "", err
	}
	defer file.Close()
	r := bufio.NewReaderSize(file, 64<<10)
	if head, _ := r.Peek(8 << 10); bytes.IndexByte(head, 0) >= 0 {
		return "", fmt.Errorf("%s is a binary file of %d bytes", name, info.Size())
	}
	var out strings.Builder
	line, lines := 1, 0
	for {
		part, more, err := cutLine(r, maxRead)
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		if line >= first {
			if lines == limit || (lines > 0 && out.Len()+len(part) > maxRead) {
				fmt.Fprintf(&out, "[lines %d to %d are shown. Go on with offset %d]", first, line-1, line)
				return out.String(), nil
			}
			out.Write(part)
			if more {
				fmt.Fprintf(&out, "\n[line %d is longer: only its first %d characters are shown]\n", line, len(part))
			}
			lines++
		}
		line++
	}
	switch {
	case lines == 0 && line == 1:
		return "[the file is empty]", nil
	case lines == 0:
		return "", fmt.Errorf("%s has only %d lines", name, line-1)
	}
	return out.String(), nil
}

// cutLine reads a line with its end. more says that it is longer than limit: the rest is
// read and left out.
func cutLine(r *bufio.Reader, limit int) (line []byte, more bool, err error) {
	for {
		part, err := r.ReadSlice('\n')
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			if errors.Is(err, io.EOF) && len(line)+len(part) > 0 {
				err = nil
			}
			return add(line, part, limit, &more), more, err
		}
		line = add(line, part, limit, &more)
		if err == nil {
			return line, more, nil
		}
	}
}

func add(line, part []byte, limit int, more *bool) []byte {
	if room := limit - len(line); len(part) > room {
		*more, part = true, part[:room]
	}
	return append(line, part...)
}

func (f files) write(args map[string]any) (string, int, error) {
	name, err := f.path(args, "path", true)
	if err != nil {
		return "", 0, err
	}
	content, err := str(args, "content", true)
	if err != nil {
		return "", 0, err
	}
	if err := f.save(name, []byte(content)); err != nil {
		return "", 0, err
	}
	return fmt.Sprintf("Wrote %d bytes to %s", len(content), filepath.ToSlash(name)), len(content), nil
}

// save keeps the file's mode, and its link if it is one.
func (f files) save(name string, content []byte) error {
	if dir := filepath.Dir(name); dir != "." {
		if err := f.root.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	file, _, err := f.open(name, os.O_WRONLY|os.O_CREATE)
	if err != nil {
		return err
	}
	err = file.Truncate(0)
	if err == nil {
		_, err = file.Write(content)
	}
	return errors.Join(err, file.Close())
}

func (f files) edit(args map[string]any) (string, error) {
	name, err := f.path(args, "path", true)
	if err != nil {
		return "", err
	}
	from, err := str(args, "oldText", true)
	if err != nil {
		return "", err
	}
	to, err := str(args, "newText", true)
	if err != nil {
		return "", err
	}
	all, _ := args["replaceAll"].(bool)
	switch from {
	case "":
		return "", errors.New("oldText is empty. Use " + Write + " to write a new file")
	case to:
		return "", errors.New("oldText and newText are the same")
	}
	file, info, err := f.open(name, os.O_RDONLY)
	if err != nil {
		return "", err
	}
	defer file.Close()
	if info.Size() > maxEdited {
		return "", fmt.Errorf("%s is too large to edit, with %d MB. Use %s", name, info.Size()>>20, Bash)
	}
	content, err := io.ReadAll(file)
	if err != nil {
		return "", err
	}
	n := bytes.Count(content, []byte(from))
	switch {
	case n == 0:
		return "", fmt.Errorf("oldText isn't in %s. Read the file, and copy the text exactly", name)
	case n > 1 && !all:
		return "", fmt.Errorf("oldText is %d times in %s. Add the lines around it, or set replaceAll", n, name)
	}
	if err := f.save(name, bytes.ReplaceAll(content, []byte(from), []byte(to))); err != nil {
		return "", err
	}
	if n == 1 {
		return "Replaced it in " + filepath.ToSlash(name), nil
	}
	return fmt.Sprintf("Replaced it %d times in %s", n, filepath.ToSlash(name)), nil
}

// skipped reports whether list and search leave out what is in a folder.
func skipped(name string) bool { return name == ".git" || name == "node_modules" || name == ".yaaf" }

var errEnough = errors.New("enough")

// walk calls see for each file below the path argument that matches the glob argument.
func (f files) walk(ctx context.Context, args map[string]any, see func(name string, d fs.DirEntry) error) error {
	start, err := f.path(args, "path", false)
	if err != nil {
		return err
	}
	glob, err := str(args, "glob", false)
	if err != nil {
		return err
	}
	if _, err := path.Match(glob, ""); err != nil {
		return fmt.Errorf("glob: %w", err)
	}
	err = fs.WalkDir(f.root.FS(), filepath.ToSlash(start), func(name string, d fs.DirEntry, err error) error {
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case err != nil && name == filepath.ToSlash(start):
			return err
		case err != nil:
			return nil // not readable, or just deleted
		case d.IsDir() && skipped(d.Name()) && name != filepath.ToSlash(start):
			if glob == "" && d.Name() != ".yaaf" {
				if err := see(name+"/", d); err != nil {
					return err
				}
			}
			return fs.SkipDir
		case d.IsDir(), glob != "" && !matches(glob, name):
			return nil
		}
		return see(name, d)
	})
	if errors.Is(err, errEnough) {
		return nil
	}
	return err
}

// matches reports whether a file matches a glob: its name if the glob has no slash, and
// otherwise its path, where ** stands for any number of folders.
func matches(glob, name string) bool {
	if !strings.Contains(glob, "/") {
		ok, _ := path.Match(glob, path.Base(name))
		return ok
	}
	return matchParts(strings.Split(strings.TrimPrefix(glob, "./"), "/"), strings.Split(name, "/"))
}

func matchParts(glob, name []string) bool {
	for ; len(glob) > 0; glob, name = glob[1:], name[1:] {
		if glob[0] == "**" {
			for len(glob) > 1 && glob[1] == "**" {
				glob = glob[1:]
			}
			if len(glob) == 1 {
				return true
			}
			for i := range name {
				if matchParts(glob[1:], name[i:]) {
					return true
				}
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		if ok, _ := path.Match(glob[0], name[0]); !ok {
			return false
		}
	}
	return len(name) == 0
}

func (f files) list(ctx context.Context, args map[string]any) (string, error) {
	var out strings.Builder
	n := 0
	err := f.walk(ctx, args, func(name string, _ fs.DirEntry) error {
		if n == maxListed {
			fmt.Fprintf(&out, "[there are more than %d files. List a folder, or use a glob]\n", maxListed)
			return errEnough
		}
		n++
		out.WriteString(name + "\n")
		return nil
	})
	if err == nil && n == 0 {
		return "[no files]", nil
	}
	return out.String(), err
}

func (f files) search(ctx context.Context, args map[string]any) (string, error) {
	pattern, err := str(args, "pattern", true)
	if err != nil {
		return "", err
	}
	if ignore, _ := args["ignoreCase"].(bool); ignore {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	n := 0
	err = f.walk(ctx, args, func(name string, d fs.DirEntry) error {
		if d.IsDir() || !d.Type().IsRegular() {
			return nil // the file that a link leads to is searched itself
		}
		file, _, err := f.open(name, os.O_RDONLY)
		if err != nil {
			return nil
		}
		defer file.Close()
		r := bufio.NewReaderSize(file, 64<<10)
		if head, _ := r.Peek(8 << 10); bytes.IndexByte(head, 0) >= 0 {
			return nil
		}
		for i := 1; ; i++ {
			line, _, err := cutLine(r, 1<<20)
			if err != nil {
				return nil
			}
			if i%1000 == 0 && ctx.Err() != nil {
				return ctx.Err()
			}
			line = bytes.TrimRight(line, "\r\n")
			if !re.Match(line) {
				continue
			}
			if n == maxFound {
				fmt.Fprintf(&out, "[there are more than %d matches. Search a folder, or use a narrower pattern]\n", maxFound)
				return errEnough
			}
			n++
			if len(line) > maxLine {
				line = append(line[:maxLine:maxLine], "..."...)
			}
			fmt.Fprintf(&out, "%s:%d: %s\n", name, i, line)
		}
	})
	if err == nil && n == 0 {
		return "[no matches]", nil
	}
	return out.String(), err
}

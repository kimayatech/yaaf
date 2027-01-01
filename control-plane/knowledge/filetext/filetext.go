// Package filetext gets the text out of PDF and Word files.
//
// Such files come from strangers and can be made to use a lot of memory or time. So a server
// reads each one in a process of its own, which has limits and nothing worth stealing.
package filetext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	command   = "read-file" // the argument that has the server's program read one file
	timeLimit = patience * time.Minute
	maxMemory = 768 << 20
	atOnce    = 1

	withLimit = "run-with-limit" // the argument that has it run another program
)

// Kinds of files.
const (
	PDF  = "pdf"
	Word = "word"
)

// Kind says which reader a file needs, or "" if it is none of this package's.
func Kind(name string, body []byte) string {
	switch ext := strings.ToLower(path.Ext(name)); {
	case ext == ".pdf" || bytes.HasPrefix(body, []byte("%PDF-")):
		return PDF
	case ext == ".docx" || ext == ".docm":
		return Word
	}
	return ""
}

// Problem is an error that is about the file, for the person who added it.
type Problem string

func (p Problem) Error() string { return string(p) }

const (
	damaged = Problem("the file is damaged, or isn't what its name says")
	tooLong = Problem("the file has too much text")
	// TooSlow may be about the server instead, when that is short of time or memory.
	TooSlow = Problem("the file is too large or too complicated to read")
)

type answer struct {
	Title   string `json:"title,omitempty"`
	Text    string `json:"text,omitempty"`
	Problem string `json:"problem,omitempty"`
}

// Reader reads files. Without Program it does so in this process, for tests.
type Reader struct {
	Program string // which calls Main
	MaxText int    // in bytes

	once  sync.Once
	slots chan struct{}
	cache string
}

// Read returns the text of a file, and its title if it has one.
func (r *Reader) Read(ctx context.Context, kind string, body []byte) (title, text string, err error) {
	r.once.Do(func() { r.slots = make(chan struct{}, atOnce) })
	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	case <-ctx.Done():
		return "", "", ctx.Err()
	}
	limited, cancel := context.WithTimeoutCause(ctx, timeLimit, TooSlow)
	defer cancel()
	cache, err := r.cacheDir()
	if err != nil {
		return "", "", err
	}
	var a answer
	if r.Program == "" {
		a, err = read(limited, kind, cache, r.MaxText, body)
	} else {
		a, err = r.start(limited, kind, cache, body)
	}
	if ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	if limited.Err() != nil {
		return "", "", TooSlow
	}
	if err != nil {
		return "", "", err
	}
	if a.Problem != "" {
		return "", "", Problem(a.Problem)
	}
	return strings.TrimSpace(a.Title), a.Text, nil
}

// start reads a file in a process of its own.
func (r *Reader) start(ctx context.Context, kind, cache string, body []byte) (answer, error) {
	cmd := exec.CommandContext(ctx, r.Program, command, kind, cache, fmt.Sprint(r.MaxText))
	cmd.Dir = os.TempDir()
	cmd.Env = []string{"GOMEMLIMIT=500MiB", "GOMAXPROCS=2"}
	cmd.Stdin = bytes.NewReader(body)
	cmd.WaitDelay = 5 * time.Second
	out, said := &capped{most: 6*r.MaxText + 4096}, &capped{most: 4096}
	cmd.Stdout, cmd.Stderr = out, said
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) { // it ran out of memory, or found a bug of ours
			first, _, _ := strings.Cut(said.String(), "\n")
			fmt.Fprintf(os.Stderr, "knowledge: a %s file ended its reader: %v: %.300s\n", kind, err, first)
			return answer{}, TooSlow
		}
		return answer{}, err
	}
	var a answer
	if err := json.Unmarshal(out.Bytes(), &a); err != nil {
		return answer{}, fmt.Errorf("the reader of files said something else: %w", err)
	}
	return a, nil
}

// cacheDir is where the PDF reader's machine code is kept between files. Making it takes
// seconds.
func (r *Reader) cacheDir() (string, error) {
	mu.Lock()
	defer mu.Unlock()
	if r.cache != "" {
		if _, err := os.Stat(r.cache); err == nil {
			return r.cache, nil
		}
	}
	dir, err := os.MkdirTemp("", "yaaf-files-*")
	r.cache = dir
	return dir, err
}

var mu sync.Mutex

// Close deletes what the reader keeps.
func (r *Reader) Close() {
	mu.Lock()
	defer mu.Unlock()
	if r.cache != "" {
		_ = os.RemoveAll(r.cache)
		r.cache = ""
	}
}

// Main reads one file from the input if the program was started for that, and ends the
// process. Programs that set Reader.Program or use WithLimit call it before anything else.
func Main() {
	if len(os.Args) > 3 && os.Args[1] == withLimit {
		memory, err := strconv.ParseUint(os.Args[2], 10, 63)
		if err == nil {
			err = limitProcess(memory)
		}
		if err == nil {
			err = syscall.Exec(os.Args[3], os.Args[3:], os.Environ())
		}
		fmt.Fprintln(os.Stderr, "limit the memory:", err)
		os.Exit(1)
	}
	if len(os.Args) != 5 || os.Args[1] != command {
		return
	}
	if err := limitProcess(maxMemory); err != nil {
		fmt.Fprintln(os.Stderr, "limit the memory:", err)
		os.Exit(1)
	}
	var most int
	_, _ = fmt.Sscan(os.Args[4], &most)
	body, err := io.ReadAll(os.Stdin)
	if err == nil {
		var a answer
		if a, err = read(context.Background(), os.Args[2], os.Args[3], most, body); err == nil {
			err = json.NewEncoder(os.Stdout).Encode(a)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func read(ctx context.Context, kind, cache string, most int, body []byte) (a answer, err error) {
	switch kind {
	case PDF:
		a.Title, a.Text, err = readPDF(ctx, cache, most, body)
	case Word:
		a.Title, a.Text, err = readWord(most, body)
	default:
		return a, fmt.Errorf("no reader for %q", kind)
	}
	var p Problem
	if errors.As(err, &p) {
		return answer{Problem: string(p)}, nil
	}
	return a, err
}

// capped keeps the start of what is written to it.
type capped struct {
	bytes.Buffer
	most int
}

func (c *capped) Write(p []byte) (int, error) {
	c.Buffer.Write(p[:min(len(p), max(0, c.most-c.Len()))])
	return len(p), nil
}

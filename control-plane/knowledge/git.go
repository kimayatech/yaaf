package knowledge

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kimayatech/yaaf/runtime/gitproxy"
	"github.com/kimayatech/yaaf/spec"
)

// maxFetched is how much of a repository is downloaded at a time. In some deployments the
// folder for temporary files is memory.
const maxFetched = 100 << 20

// ErrSameCommit says that a repository is still at the commit that was read last.
var ErrSameCommit = errors.New("nothing has changed")

// GitReader reads files of repositories with the git command.
type GitReader struct {
	Proxy  *gitproxy.Proxy
	Broker gitproxy.Broker
}

// Commit is what Read found.
type Commit struct {
	ID     string
	Branch string // the one read, also if the origin names none
}

// Read calls each with the files that the origin takes. It downloads the newest commit only,
// and of that only those files if the Git host can do so. It returns ErrSameCommit if that is
// still the one in last.
func (g GitReader) Read(ctx context.Context, o GitOrigin, last string, each func(at Commit, file string, body []byte) error) (Commit, error) {
	exe, err := exec.LookPath("git")
	if err != nil {
		return Commit{}, errors.New("this server has no git command. Install Git on it to read repositories")
	}
	if err := g.Proxy.Check([]spec.Repository{{URL: o.URL}}); err != nil {
		return Commit{}, err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	dir, err := os.MkdirTemp("", "yaaf-knowledge-")
	if err != nil {
		return Commit{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	// Git talks to a proxy on this machine, which has the credential and checks addresses.
	token, end := g.Proxy.Register(gitproxy.Run{ID: "knowledge", Repositories: []spec.Repository{{URL: o.URL}}, Broker: g.Broker})
	defer end()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return Commit{}, err
	}
	var fetched atomic.Int64
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.Proxy.ServeHTTP(&counted{ResponseWriter: w, n: &fetched, full: func() {
			cancel(fmt.Errorf("these files are more than %d MB. Choose a smaller folder", maxFetched>>20))
		}}, r)
	})}
	go func() { _ = srv.Serve(l) }()
	defer srv.Close()

	host, repo, err := spec.ParseRepositoryURL(o.URL)
	if err != nil {
		return Commit{}, err
	}
	c := &gitCommand{exe: exe, dir: filepath.Join(dir, "repo.git"), env: []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=http",
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Bearer " + token,
		"GIT_CONFIG_KEY_1=http.followRedirects", "GIT_CONFIG_VALUE_1=false",
	}}
	origin := "http://" + l.Addr().String() + gitproxy.Path + host + "/" + repo
	run := func(in io.Reader, args ...string) (string, error) {
		out, err := c.run(ctx, in, args...)
		if cause := context.Cause(ctx); err != nil && cause != nil {
			err = cause
		} else if err != nil { // what git says names the proxy
			err = errors.New(strings.ReplaceAll(err.Error(), origin, strings.TrimSuffix(o.URL, "/")))
		}
		return out, err
	}
	if _, err := run(nil, "init", "--quiet", "--bare", c.dir); err != nil {
		return Commit{}, err
	}
	for _, set := range [][2]string{
		{"remote.origin.url", origin},
		// Files that aren't there are fetched on purpose only.
		{"remote.origin.promisor", "true"}, {"remote.origin.partialclonefilter", "blob:none"},
		{"extensions.partialClone", "origin"}, {"core.repositoryFormatVersion", "1"},
		{"gc.auto", "0"}, {"maintenance.auto", "false"},
	} {
		if _, err := run(nil, "config", set[0], set[1]); err != nil {
			return Commit{}, err
		}
	}

	at := Commit{Branch: o.Branch}
	refs, err := run(nil, "ls-remote", "--symref", "origin", "HEAD", "refs/heads/"+o.Branch)
	if err != nil {
		return at, err
	}
	for line := range strings.Lines(refs) {
		what, ref, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "\t")
		if branch, ok := strings.CutPrefix(what, "ref: refs/heads/"); ok && ref == "HEAD" && o.Branch == "" {
			at.Branch = branch
		} else if (ref == "HEAD" && o.Branch == "") || (o.Branch != "" && ref == "refs/heads/"+o.Branch) {
			at.ID = what
		}
	}
	switch {
	case at.ID == "" && o.Branch != "":
		return at, fmt.Errorf("the repository has no branch %s", o.Branch)
	case at.ID == "":
		return at, errors.New("the repository is empty")
	case at.ID == last:
		return at, ErrSameCommit
	}
	from := "HEAD"
	if at.Branch != "" {
		from = "refs/heads/" + at.Branch
	}
	if _, err := run(nil, "fetch", "--quiet", "--depth=1", "--no-tags", "--filter=blob:none", "origin", "+"+from+":refs/yaaf/new"); err != nil {
		return at, err
	}
	id, err := run(nil, "rev-parse", "refs/yaaf/new") // it can have moved on since
	if err != nil {
		return at, err
	}
	at.ID = strings.TrimSpace(id)

	tree, err := run(nil, "ls-tree", "-r", "-z", "--full-tree", at.ID)
	if err != nil {
		return at, err
	}
	var files, blobs []string
	for entry := range strings.SplitSeq(tree, "\x00") {
		about, file, _ := strings.Cut(entry, "\t")
		f := strings.Fields(about) // mode, type, id
		if len(f) == 3 && f[1] == "blob" && f[0] != "120000" && o.Takes(file) {
			files, blobs = append(files, file), append(blobs, f[2])
		}
	}
	if len(files) > MaxGitFiles {
		return at, fmt.Errorf("the source has %d files, and can have at most %d. Choose a smaller folder or fewer kinds of files", len(files), MaxGitFiles)
	}
	if len(files) == 0 {
		return at, nil
	}

	// A host without partial clones has sent everything already.
	all, err := run(nil, "rev-list", "--objects", "--missing=print", "--no-object-names", at.ID)
	if err != nil {
		return at, err
	}
	missing := map[string]bool{}
	for line := range strings.Lines(all) {
		if id, ok := strings.CutPrefix(strings.TrimSpace(line), "?"); ok {
			missing[id] = true
		}
	}
	var want strings.Builder
	for _, b := range blobs {
		if missing[b] {
			want.WriteString(b + "\n")
			delete(missing, b)
		}
	}
	if want.Len() > 0 {
		if _, err := run(strings.NewReader(want.String()), "-c", "fetch.negotiationAlgorithm=noop", "fetch", "--quiet", "--no-tags",
			"--no-write-fetch-head", "--recurse-submodules=no", "--filter=blob:none", "--stdin", "origin"); err != nil {
			return at, err
		}
	}
	err = c.files(ctx, files, blobs, func(file string, body []byte) error { return each(at, file, body) })
	if cause := context.Cause(ctx); err != nil && cause != nil {
		err = cause
	}
	return at, err
}

// counted stops a download that is too large.
type counted struct {
	http.ResponseWriter
	n    *atomic.Int64
	full func()
}

func (c *counted) Write(p []byte) (int, error) {
	if c.n.Add(int64(len(p))) > maxFetched {
		c.full()
		return 0, errors.New("too much")
	}
	return c.ResponseWriter.Write(p)
}

func (c *counted) Unwrap() http.ResponseWriter { return c.ResponseWriter }

type gitCommand struct {
	exe, dir string
	env      []string
}

func (c *gitCommand) command(ctx context.Context, in io.Reader, args ...string) (*exec.Cmd, *bytes.Buffer) {
	if args[0] != "init" {
		args = append([]string{"--git-dir=" + c.dir}, args...)
	}
	cmd := exec.CommandContext(ctx, c.exe, args...)
	said := &bytes.Buffer{}
	cmd.Dir, cmd.Env, cmd.Stdin, cmd.Stderr, cmd.WaitDelay = filepath.Dir(c.dir), c.env, in, said, 5*time.Second
	return cmd, said
}

func (c *gitCommand) run(ctx context.Context, in io.Reader, args ...string) (string, error) {
	cmd, said := c.command(ctx, in, args...)
	out, err := cmd.Output()
	if err != nil {
		return "", gitError(err, said.String())
	}
	return string(out), nil
}

// gitError is the most useful line of what Git said: the one from the proxy, or the last.
func gitError(err error, said string) error {
	line := ""
	for l := range strings.Lines(said) {
		l = strings.TrimSpace(l)
		if text, ok := strings.CutPrefix(l, "remote: yaaf: "); ok {
			return errors.New(text)
		}
		if l != "" {
			line = strings.TrimPrefix(strings.TrimPrefix(l, "fatal: "), "error: ")
		}
	}
	if line == "" {
		return err
	}
	return fmt.Errorf("git: %.300s", line)
}

// files reads blobs that are there.
func (c *gitCommand) files(ctx context.Context, files, blobs []string, each func(string, []byte) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd, said := c.command(ctx, strings.NewReader(strings.Join(blobs, "\n")+"\n"), "cat-file", "--batch")
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	out := bufio.NewReader(pipe)
	read := func(file string) ([]byte, error) {
		head, err := out.ReadString('\n')
		if err != nil {
			return nil, err
		}
		f := strings.Fields(head) // id, type, size
		if len(f) != 3 {
			return nil, fmt.Errorf("could not read %s", file)
		}
		size, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil {
			return nil, err
		}
		keep := min(size, MaxFile+1) // each refuses what is longer
		body := make([]byte, keep)
		if _, err := io.ReadFull(out, body); err != nil {
			return nil, err
		}
		_, err = io.CopyN(io.Discard, out, size-keep+1) // and the line end
		return body, err
	}
	for _, file := range files {
		body, err := read(file)
		if err != nil {
			cancel()
			return gitError(errors.Join(err, cmd.Wait()), said.String())
		}
		if err := each(file, body); err != nil {
			cancel()
			_ = cmd.Wait()
			return err
		}
	}
	if err := cmd.Wait(); err != nil {
		return gitError(err, said.String())
	}
	return nil
}

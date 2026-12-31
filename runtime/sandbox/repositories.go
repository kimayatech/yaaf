package sandbox

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

const (
	cloneTries = 3
	// checkoutPrefix names folders of a checkout in progress, in the workspace.
	checkoutPrefix = ".yaaf-checkout-"
	// linksFile is in a repository's .git folder and lists the repository's symbolic links.
	// yaaf doesn't copy links between a sandbox and the agent plane, and Git would take them
	// for deleted.
	linksFile = "yaaf-links"
	maxLinks  = 100_000
)

// checkOutRepositories puts the run's repositories in the workspace where they aren't there
// yet, and has Git reach them through yaaf's proxy.
func (s *session) checkOutRepositories(ctx context.Context) error {
	setup := s.cmd.Git
	if err := checkGit(ctx); err != nil {
		return err
	}
	for name, value := range gitEnv(setup, os.Getenv("GIT_CONFIG_COUNT")) {
		_ = os.Setenv(name, value)
	}
	left, _ := filepath.Glob(filepath.Join(s.cmd.WorkspaceDir, checkoutPrefix+"*"))
	for _, dir := range left {
		_ = os.RemoveAll(dir)
	}
	for _, repo := range setup.Repositories {
		dir := filepath.Join(s.cmd.WorkspaceDir, repo.Path)
		if !hasFiles(dir) {
			if err := s.clone(ctx, repo, dir); err != nil {
				return fmt.Errorf("could not check out %s: %w", repo.URL, err)
			}
			continue
		}
		if !isFolder(filepath.Join(dir, ".git")) {
			s.warnGit(fmt.Sprintf("%s wasn't checked out, because the thread has a folder %s with other files.", repo.URL, repo.Path))
			continue
		}
		unlock(filepath.Join(dir, ".git"))
		restoreLinks(dir)
		s.repairHead(ctx, dir, repo.Path)
	}
	return nil
}

// saveLinks remembers the links of the run's repositories, before its files are saved.
func (s *session) saveLinks() {
	if s.cmd.Git == nil {
		return
	}
	for _, repo := range s.cmd.Git.Repositories {
		dir := filepath.Join(s.cmd.WorkspaceDir, repo.Path)
		if err := saveLinks(dir); err != nil {
			fmt.Fprintf(os.Stderr, "yaaf-sandbox: remember the links in %s: %v\n", dir, err)
		}
	}
}

func (s *session) warnGit(reason string) {
	s.emit(protocol.EventPolicyWarning, map[string]any{"toolName": "git", "action": spec.PolicyActionWarn, "reason": reason})
}

func git(ctx context.Context, args ...string) (string, error) {
	return run(exec.CommandContext(ctx, "git", args...))
}

// gitIn runs a command of yaaf's own in a repository that is there already. The agent can write
// its settings, which can name programs that Git starts. None of them may run here, where no
// tool rule applies: not a file system monitor, a hook, or a remote that has a missing commit.
// Filters would run in commands that look at the content of files, so none of those is used.
func gitIn(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-pager", "-C", dir, "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_ALLOW_PROTOCOL=none", "GIT_NO_LAZY_FETCH=1")
	return run(cmd)
}

func run(cmd *exec.Cmd) (string, error) {
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	return string(out), err
}

var gitVersion = regexp.MustCompile(`git version (\d+)\.(\d+)`)

func checkGit(ctx context.Context) error {
	out, err := git(ctx, "version")
	if errors.Is(err, exec.ErrNotFound) {
		return errors.New("the agent has repositories, and its sandbox's image has no git")
	}
	// Older ones can't be told of the proxy through the environment.
	if v := gitVersion.FindStringSubmatch(out); err == nil && v != nil {
		major, _ := strconv.Atoi(v[1])
		minor, _ := strconv.Atoi(v[2])
		if major < 2 || major == 2 && minor < 31 {
			return fmt.Errorf("the agent has repositories, which need git 2.31 or later. Its sandbox's image has %s.%s", v[1], v[2])
		}
	}
	return nil
}

var commitID = regexp.MustCompile(`^[0-9a-f]{40,64}$`)

// repairHead helps after a checkpoint that was taken during a commit, which can have the
// branch without the commit. If the sandbox was lost right then, this goes back to the last
// commit that is there. The files stay.
func (s *session) repairHead(ctx context.Context, dir, name string) {
	there := func(id string) bool {
		_, err := gitIn(ctx, dir, "cat-file", "-e", id+"^{commit}")
		return err == nil
	}
	if _, err := gitIn(ctx, dir, "rev-parse", "--verify", "--quiet", "HEAD"); err != nil || there("HEAD") || ctx.Err() != nil {
		return // without commits, it fails
	}
	history, _ := os.ReadFile(filepath.Join(dir, ".git", "logs", "HEAD")) // without it there is nothing to go back to
	lines := strings.Split(string(history), "\n")
	slices.Reverse(lines)
	good := ""
search:
	for _, line := range lines {
		ids := strings.SplitN(line, " ", 3) // before, after, the rest
		for i := min(len(ids), 2) - 1; i >= 0; i-- {
			if commitID.MatchString(ids[i]) && strings.Trim(ids[i], "0") != "" && there(ids[i]) {
				good = ids[i]
				break search
			}
		}
	}
	repaired := good != ""
	for _, args := range [][]string{{"update-ref", "HEAD", good}, {"read-tree", "HEAD"}} {
		if repaired {
			_, err := gitIn(ctx, dir, args...)
			repaired = err == nil
		}
	}
	if repaired {
		s.warnGit(fmt.Sprintf("The last commit in %s was lost with its sandbox. The repository is back at %s, and the files are as they were.", name, good[:7]))
	} else {
		s.warnGit(fmt.Sprintf("The last commit in %s was lost with its sandbox, and the repository can't be repaired. Clone it again.", name))
	}
}

func (s *session) clone(ctx context.Context, repo spec.Repository, dir string) error {
	began := time.Now()
	tmp, err := os.MkdirTemp(s.cmd.WorkspaceDir, checkoutPrefix)
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	to := filepath.Join(tmp, "r")
	args := []string{"clone", "--quiet"}
	if repo.Branch != "" {
		args = append(args, "--branch", repo.Branch)
	}
	if repo.Depth > 0 {
		args = append(args, "--depth", strconv.Itoa(repo.Depth))
	}
	args = append(args, "--", repo.URL, to)
	for n := 1; ; n++ {
		out, err := git(ctx, args...)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		text := gitError(out, err)
		if n == cloneTries || !worthAnotherTry(text) {
			return errors.New(text)
		}
		_ = os.RemoveAll(to)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(n) * 2 * time.Second):
		}
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	_ = os.Remove(dir) // empty, if it is there
	if err := os.Rename(to, dir); err != nil {
		return err
	}
	// Both fail in a repository without commits.
	one := func(args ...string) string {
		out, err := gitIn(ctx, dir, args...)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(out)
	}
	s.emit(protocol.EventRepositoryCheckedOut, map[string]any{
		"repository": repo.URL, "path": repo.Path,
		"branch": one("symbolic-ref", "--short", "--quiet", "HEAD"), "commit": one("rev-parse", "--verify", "--quiet", "HEAD"),
		"durationMs": time.Since(began).Milliseconds(),
	})
	return nil
}

var repositoryURL = regexp.MustCompile(`^(https?)://([^/]+)/(.+?)(?:\.git)?$`)

// gitEnv has the settings that send Git to the proxy for the run's repositories, whatever
// form of their address it is given. They are in the environment, so that nothing of them
// stays in the workspace. have is the number of settings that are there already.
func gitEnv(setup *protocol.GitSetup, have string) map[string]string {
	n, _ := strconv.Atoi(have)
	env := map[string]string{"GIT_TERMINAL_PROMPT": "0"}
	set := func(key, value string) {
		env[fmt.Sprintf("GIT_CONFIG_KEY_%d", n)], env[fmt.Sprintf("GIT_CONFIG_VALUE_%d", n)] = key, value
		n++
		env["GIT_CONFIG_COUNT"] = strconv.Itoa(n)
	}
	set("http."+setup.URL+".extraHeader", "Authorization: Bearer "+setup.Token)
	for _, repo := range setup.Repositories {
		m := repositoryURL.FindStringSubmatch(repo.URL)
		if m == nil {
			continue
		}
		scheme, host, name := m[1], m[2], m[3]
		key := "url." + setup.URL + host + "/" + name
		address := scheme + "://" + host + "/" + name
		set(key+".insteadOf", address)
		// Git compares only the begin of an address, and the longest match wins. So this leaves
		// shop-api and shop.github.io alone when the run has shop. It would take too many
		// settings to do so for every name, such as shop2.
		for _, other := range []string{"-", "_", ".", ".gith"} {
			set("url."+address+other+".insteadOf", address+other)
		}
		set(key+".git.insteadOf", address+".git")
		if !strings.Contains(host, ":") {
			set(key+".insteadOf", "git@"+host+":"+name)
			set(key+".insteadOf", "ssh://git@"+host+"/"+name)
		}
	}
	set("credential.helper", "")
	set("safe.directory", "*") // the files can belong to the agent plane's user
	set("user.name", cmp.Or(setup.Name, "yaaf agent"))
	set("user.email", cmp.Or(setup.Email, "agent@yaaf.invalid"))
	set("push.autoSetupRemote", "true")
	set("gc.autoDetach", "false") // it would go on after the turn
	return env
}

// gitError is what went wrong: yaaf's own words if the proxy refused, else the last lines of
// Git's.
func gitError(out string, err error) string {
	var lines, own []string
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(strings.TrimPrefix(line, "remote: "))
		if line == "" || strings.HasPrefix(line, "Cloning into") {
			continue
		}
		lines = append(lines, line)
		if strings.HasPrefix(line, "yaaf: ") {
			own = append(own, line)
		}
	}
	if own != nil {
		return strings.Join(own, "\n")
	}
	if lines == nil {
		return err.Error()
	}
	return strings.Join(lines[max(0, len(lines)-10):], "\n")
}

func worthAnotherTry(text string) bool {
	return !slices.ContainsFunc([]string{"yaaf: no access", "answered 4", "isn't one of this agent's", "to another host", "not found in upstream", "No space left"}, func(s string) bool {
		return strings.Contains(text, s)
	})
}

// hasFiles is also true for something that isn't a folder.
func hasFiles(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		_, err = os.Stat(dir)
		return err == nil
	}
	return len(entries) > 0
}

func isFolder(dir string) bool {
	info, err := os.Lstat(dir)
	return err == nil && info.IsDir()
}

// unlock removes what Git leaves when its sandbox is lost in a command. No other one runs now.
func unlock(gitDir string) {
	locks, _ := filepath.Glob(filepath.Join(gitDir, "*.lock"))
	_ = filepath.WalkDir(filepath.Join(gitDir, "refs"), func(path string, _ fs.DirEntry, _ error) error {
		if strings.HasSuffix(path, ".lock") {
			locks = append(locks, path)
		}
		return nil // packed-refs may be all there is
	})
	for _, path := range locks {
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
			_ = os.Remove(path)
		}
	}
}

func saveLinks(dir string) error {
	gitDir := filepath.Join(dir, ".git")
	if !isFolder(gitDir) {
		return nil
	}
	links := map[string]string{}
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // deleted meanwhile
		}
		if path == gitDir {
			return filepath.SkipDir
		}
		if d.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		if len(links) == maxLinks {
			return filepath.SkipAll
		}
		if to, err := os.Readlink(path); err == nil {
			name, _ := filepath.Rel(dir, path)
			links[name] = to
		}
		return nil
	})
	text, err := json.Marshal(links)
	if err != nil {
		return err
	}
	file := filepath.Join(gitDir, linksFile)
	old, err := os.ReadFile(file)
	if err != nil {
		old = []byte("{}")
	}
	if bytes.Equal(old, text) {
		return nil
	}
	return os.WriteFile(file, text, 0o644)
}

func restoreLinks(dir string) {
	text, err := os.ReadFile(filepath.Join(dir, ".git", linksFile))
	if err != nil {
		return // it has none
	}
	var links map[string]string
	if json.Unmarshal(text, &links) != nil {
		return
	}
	for name, to := range links {
		if !filepath.IsLocal(name) {
			continue
		}
		// Folders are copied, so a missing one was deleted.
		if at := filepath.Join(dir, name); !exists(at) {
			_ = os.Symlink(to, at)
		}
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

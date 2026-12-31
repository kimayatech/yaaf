package sandbox

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// The checkout itself is tested in e2e.

func testGit(t *testing.T, dir string, env map[string]string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = dir, os.Environ()
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestOnlyTheRunsRepositoriesGoToTheProxy(t *testing.T) {
	env := gitEnv(&protocol.GitSetup{URL: "http://proxy/git/", Token: "t", Repositories: []spec.Repository{
		{URL: "https://github.com/acme/shop", Path: "shop"}, {URL: "https://github.com/acme/shop-api.git", Path: "api"},
	}}, "")
	want := map[string]string{
		"https://github.com/acme/shop":     "http://proxy/git/github.com/acme/shop",
		"https://github.com/acme/shop.git": "http://proxy/git/github.com/acme/shop.git",
		"https://github.com/acme/shop/":    "http://proxy/git/github.com/acme/shop/",
		"git@github.com:acme/shop.git":     "http://proxy/git/github.com/acme/shop.git",
		"https://github.com/acme/shop-api": "http://proxy/git/github.com/acme/shop-api",
	}
	for _, other := range []string{"shop-tools", "shop_x", "shop.js", "shop.github.io", "shop-api-docs.git", "other"} {
		want["https://github.com/acme/"+other] = "https://github.com/acme/" + other
	}
	for from, to := range want {
		if got := testGit(t, t.TempDir(), env, "ls-remote", "--get-url", from); got != to {
			t.Errorf("%s goes to %s, want %s", from, got, to)
		}
	}
}

func TestRepositoryWhoseLastCommitIsMissing(t *testing.T) {
	dir := t.TempDir()
	me := map[string]string{"GIT_AUTHOR_NAME": "a", "GIT_AUTHOR_EMAIL": "a@example.com", "GIT_COMMITTER_NAME": "a", "GIT_COMMITTER_EMAIL": "a@example.com"}
	var out bytes.Buffer
	s := &session{out: &events{to: &out}}
	testGit(t, dir, me, "init", "-q", "-b", "main")
	s.repairHead(t.Context(), dir, "shop") // no commits yet
	commit := func(text string) string {
		if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		testGit(t, dir, me, "add", ".")
		testGit(t, dir, me, "commit", "-qm", text)
		return testGit(t, dir, me, "rev-parse", "HEAD")
	}
	first, second := commit("one"), commit("two")
	s.repairHead(t.Context(), dir, "shop")
	if out.Len() > 0 {
		t.Fatalf("nothing was wrong: %s", &out)
	}
	if err := os.Remove(filepath.Join(dir, ".git", "objects", second[:2], second[2:])); err != nil {
		t.Fatal(err)
	}
	s.repairHead(t.Context(), dir, "shop")
	if got := out.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "The last commit in shop was lost") || !strings.Contains(got, first[:7]) {
		t.Errorf("told: %s", got)
	}
	if got := testGit(t, dir, me, "rev-parse", "main"); got != first {
		t.Errorf("main is at %s", got)
	}
	if got := testGit(t, dir, me, "status", "--short"); got != "M a.txt" {
		t.Errorf("status: %q", got)
	}
}

func TestInstructionsOfRepositories(t *testing.T) {
	workspace := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		at := filepath.Join(workspace, name)
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(at, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := func(to, name string) {
		t.Helper()
		if err := os.Symlink(to, filepath.Join(workspace, name)); err != nil {
			t.Fatal(err)
		}
	}
	s := &session{}
	s.cmd.WorkspaceDir, s.cmd.Git = workspace, &protocol.GitSetup{}
	for _, name := range []string{"both", "linked", "imports", "outside", "long", "none"} {
		write(name+"/a.txt", "a")
		testGit(t, filepath.Join(workspace, name), nil, "init", "-q")
		s.cmd.Git.Repositories = append(s.cmd.Git.Repositories, spec.Repository{Path: name})
	}
	if got := s.repositoryInstructions(t.Context()); got != "" {
		t.Errorf("without any: %q", got)
	}
	write("secret.txt", "a secret")
	write("both/AGENTS.md", "Use tabs.\n")
	write("both/CLAUDE.md", "Use Opus.\n")
	write("both/api/v1/AGENTS.md", "Only for the API.")
	testGit(t, filepath.Join(workspace, "both"), nil, "add", ".")
	write("linked/AGENTS.md", "Run make.")
	link("AGENTS.md", "linked/CLAUDE.md")
	write("imports/AGENTS.md", "Run npm test.")
	write("imports/CLAUDE.md", "@AGENTS.md\n")
	link("../secret.txt", "outside/AGENTS.md")
	link(filepath.Join(workspace, "secret.txt"), "outside/CLAUDE.md")
	write("long/AGENTS.md", strings.Repeat("long ", 10_000))

	got := s.repositoryInstructions(t.Context())
	for text, want := range map[string]int{
		"## both/AGENTS.md\n\nUse tabs.": 1, "## both/CLAUDE.md\n\nUse Opus.": 1, "both/api/v1/AGENTS.md": 1, "Only for the API": 0,
		"Run make.": 1, "Run npm test.": 1, "@AGENTS.md": 0, "a secret": 0, "outside": 0, "The file goes on.": 1, "none": 0,
	} {
		if n := strings.Count(got, text); n != want {
			t.Errorf("%q is there %d times, want %d", text, n, want)
		}
	}
	if len(got) > maxInstructions+2000 {
		t.Errorf("%d bytes", len(got))
	}
}

// The agent can write a repository's settings with the file tool. They must not have yaaf
// start a program at the beginning of the next turn, when no tool rule applies.
func TestRepositorySettingsStartNoProgram(t *testing.T) {
	dir, marks := t.TempDir(), t.TempDir()
	shop := filepath.Join(dir, "shop")
	write := func(name, text string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(shop, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(shop, name), []byte(text), mode); err != nil {
			t.Fatal(err)
		}
	}
	me := map[string]string{"GIT_AUTHOR_NAME": "a", "GIT_AUTHOR_EMAIL": "a@example.com", "GIT_COMMITTER_NAME": "a", "GIT_COMMITTER_EMAIL": "a@example.com"}
	write("web/AGENTS.md", "Use tabs.", 0o644)
	testGit(t, shop, me, "init", "-q", "-b", "main")
	testGit(t, shop, me, "add", ".")
	testGit(t, shop, me, "commit", "-qm", "one")
	write("web/AGENTS.md", "Use tabz.", 0o644)
	testGit(t, shop, me, "commit", "-qam", "two")
	second := testGit(t, shop, me, "rev-parse", "HEAD")

	mark := func(name string) string { return "touch " + filepath.Join(marks, name) + "; cat" }
	for key, value := range map[string]string{
		"core.fsmonitor": mark("fsmonitor") + " #", "core.hooksPath": filepath.Join(shop, "hooks"),
		"filter.x.clean": mark("clean"), "filter.x.smudge": mark("smudge"), "filter.x.process": mark("process"),
		"core.pager": mark("pager"), "pager.ls-files": mark("pager"), "core.repositoryFormatVersion": "1",
		"extensions.partialClone": "evil", "remote.evil.url": "ext::sh -c touch% " + filepath.Join(marks, "remote"),
		"remote.evil.promisor": "true", "protocol.ext.allow": "always",
	} {
		testGit(t, shop, nil, "config", key, value)
	}
	write(".gitattributes", "* filter=x\n", 0o644)
	for _, hook := range []string{"reference-transaction", "post-index-change", "post-checkout", "pre-auto-gc"} {
		write("hooks/"+hook, "#!/bin/sh\ntouch "+filepath.Join(marks, "hook")+"\n", 0o755)
	}
	if err := os.Remove(filepath.Join(shop, ".git", "objects", second[:2], second[2:])); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	s := &session{out: &events{to: &out}}
	s.cmd.WorkspaceDir = dir
	s.cmd.Git = &protocol.GitSetup{URL: "http://proxy/git/", Token: "t", Repositories: []spec.Repository{{URL: "https://github.com/acme/shop", Path: "shop"}}}
	for name := range gitEnv(s.cmd.Git, os.Getenv("GIT_CONFIG_COUNT")) {
		t.Setenv(name, "") // which checkOutRepositories sets
		_ = os.Unsetenv(name)
	}
	if err := s.checkOutRepositories(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "is back at") {
		t.Errorf("not repaired: %s", &out)
	}
	if got := s.repositoryInstructions(t.Context()); !strings.Contains(got, "shop/web/AGENTS.md") {
		t.Errorf("instructions: %q", got)
	}
	if ran, _ := os.ReadDir(marks); len(ran) > 0 {
		t.Errorf("it started %v", ran)
	}
}

func TestLinksAndLocks(t *testing.T) {
	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, filepath.FromSlash(name)) }
	for _, d := range []string{".git/refs/heads/yaaf", "sub"} {
		if err := os.MkdirAll(at(d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{".git/index.lock", ".git/refs/heads/yaaf/x.lock", ".git/refs/heads/main", "yarn.lock"} {
		if err := os.WriteFile(at(f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, to := range map[string]string{"link": "a.txt", "sub/up": "../a.txt", "gone/x": "y"} {
		_ = os.MkdirAll(filepath.Dir(at(name)), 0o755)
		if err := os.Symlink(to, at(name)); err != nil {
			t.Skip("no links here")
		}
	}
	if err := saveLinks(dir); err != nil {
		t.Fatal(err)
	}
	_, _, _ = os.Remove(at("link")), os.Remove(at("sub/up")), os.RemoveAll(at("gone"))
	unlock(at(".git"))
	restoreLinks(dir)
	for name, want := range map[string]string{"link": "a.txt", "sub/up": "../a.txt", "gone/x": ""} {
		if got, _ := os.Readlink(at(name)); got != want {
			t.Errorf("%s links to %q, want %q", name, got, want)
		}
	}
	for name, want := range map[string]bool{".git/index.lock": false, ".git/refs/heads/yaaf/x.lock": false, ".git/refs/heads/main": true, "yarn.lock": true} {
		if exists(at(name)) != want {
			t.Errorf("%s is there: %v", name, !want)
		}
	}
	// A list that someone changed can't make links elsewhere.
	if err := os.WriteFile(at(".git/"+linksFile), []byte(`{"../out": "x", "/tmp/yaaf-out": "x"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	restoreLinks(dir)
	if exists(filepath.Join(filepath.Dir(dir), "out")) || exists("/tmp/yaaf-out") {
		t.Error("made a link outside the repository")
	}
}

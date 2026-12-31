package e2e

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/runtime/gitproxy"
	"github.com/kimayatech/yaaf/spec"
)

// gitHost is Git's own HTTP server in a container, which wants a token.
type gitHost struct {
	t     *testing.T
	id    string
	addr  string
	token string
}

// It hands every request with the token to git http-backend.
const gitHostScript = `
const { spawn } = require("node:child_process");
const want = "Basic " + Buffer.from("x-access-token:" + process.env.TOKEN).toString("base64");
require("node:http").createServer(async (q, r) => {
  if (q.headers.authorization !== want) return r.writeHead(401, { "WWW-Authenticate": "Basic" }).end("sign in");
  const parts = [];
  for await (const p of q) parts.push(p);
  const body = Buffer.concat(parts), u = new URL(q.url, "http://x");
  const c = spawn("git", ["-c", "safe.directory=*", "http-backend"], { env: { ...process.env, GIT_PROJECT_ROOT: "/repos", GIT_HTTP_EXPORT_ALL: "1",
    REMOTE_USER: "x", REQUEST_METHOD: q.method, PATH_INFO: u.pathname, QUERY_STRING: u.search.slice(1), CONTENT_TYPE: q.headers["content-type"] || "",
    CONTENT_LENGTH: String(body.length), HTTP_CONTENT_ENCODING: q.headers["content-encoding"] || "", GIT_PROTOCOL: q.headers["git-protocol"] || "" } });
  c.stdin.on("error", () => {});
  c.stdin.end(body);
  const out = [];
  c.stdout.on("data", (d) => out.push(d));
  c.on("close", () => {
    const all = Buffer.concat(out), cut = all.indexOf("\r\n\r\n");
    let status = 200;
    for (const line of all.subarray(0, cut).toString().split("\r\n")) {
      const [k, v] = line.split(/: (.*)/);
      if (k === "Status") status = parseInt(v); else r.setHeader(k, v);
    }
    r.writeHead(status).end(all.subarray(cut + 4));
  });
}).listen(8000);`

// The repository has a program, a link and a test, which are easy to lose on the way.
const gitHostSetup = `set -e
export GIT_AUTHOR_NAME=a GIT_AUTHOR_EMAIL=a@example.com GIT_COMMITTER_NAME=a GIT_COMMITTER_EMAIL=a@example.com GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*'
mkdir -p /tmp/w && cd /tmp/w && git init -q -b main .
echo one > a.txt && ln -s a.txt link && printf '#!/bin/sh\ngrep -q two a.txt && echo tests pass || { echo tests fail; exit 1; }\n' > test.sh && chmod +x test.sh
echo 'The secret code is OTTER-31.' > AGENTS.md
git add . && git commit -qm first
for r in shop other; do git clone -q --bare . /repos/acme/$r.git; git -C /repos/acme/$r.git config http.receivepack true; done
echo ready`

const gitHostCode = "OTTER-31" // in the repository's AGENTS.md

func startGitHost(t *testing.T) *gitHost {
	t.Helper()
	image := os.Getenv("YAAF_SANDBOX_IMAGE_CLAUDE") // which the machine has, with Git and Node
	if image == "" {
		image = "node:22"
	}
	h := &gitHost{t: t, token: "git-e2e-" + "secret-4711"}
	out, err := exec.Command("docker", "run", "-d", "--rm", "--user", "0:0", "-e", "TOKEN="+h.token, "--entrypoint", "node", image, "-e", gitHostScript).Output()
	if err != nil {
		t.Fatalf("start the Git server: %v", err)
	}
	h.id = strings.TrimSpace(string(out))
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", h.id).Run() })
	if got := h.sh(gitHostSetup); !strings.Contains(got, "ready") {
		t.Fatalf("set up the Git server: %s", got)
	}
	h.addr = waitForContainer(t, h.id)
	return h
}

// waitForContainer returns the address of a server on port 8000 of a container, once it answers.
func waitForContainer(t *testing.T, id string) string {
	t.Helper()
	out, err := exec.Command("docker", "inspect", "-f", "{{.NetworkSettings.Networks.bridge.IPAddress}}", id).Output()
	addr := net.JoinHostPort(strings.TrimSpace(string(out)), "8000")
	for start := time.Now(); err == nil; time.Sleep(100 * time.Millisecond) {
		var conn net.Conn
		if conn, err = net.DialTimeout("tcp", addr, time.Second); err == nil {
			conn.Close()
			return addr
		}
		if time.Since(start) < 15*time.Second {
			err = nil
		}
	}
	t.Fatalf("the server at %s: %v", addr, err)
	return ""
}

// GitHost starts a Git server for package e2e_test, with the repositories shop and other.
// ref returns the commit of a branch.
func GitHost(t *testing.T) (address, token string, ref func(repo, branch string) string) {
	h := startGitHost(t)
	return "http://" + h.addr + "/acme", h.token, func(repo, branch string) string { return h.ref(repo, "heads/"+branch) }
}

// GitHostWith starts a Git server whose repository shop has other files. show returns one of
// them on a branch, or the branch's last commit without a file.
func GitHostWith(t *testing.T, files map[string]string) (url string, access gitproxy.Broker, show func(branch, file string) string) {
	h := startGitHost(t)
	script := "set -e; export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*'; cd /tmp/w; git rm -rqf .\n"
	for name, text := range files {
		script += "cat > " + name + " <<'YAAF_END'\n" + text + "YAAF_END\n"
	}
	if got := h.sh(script + "git add .; git -c user.name=a -c user.email=a@example.com commit -qm files; git push -q /repos/acme/shop.git main; echo ready"); !strings.HasSuffix(got, "ready") {
		t.Fatalf("add the files: %s", got)
	}
	return h.url("shop"), h, func(branch, file string) string {
		if file != "" {
			branch += ":" + file
		}
		return h.sh("git -c safe.directory='*' -C /repos/acme/shop.git show " + branch)
	}
}

func (h *gitHost) sh(script string) string {
	out, _ := exec.Command("docker", "exec", "-u", "0:0", h.id, "sh", "-c", script).CombinedOutput()
	return strings.TrimSpace(string(out))
}

func (h *gitHost) ref(repo, name string) string {
	return h.sh("git -c safe.directory='*' -C /repos/acme/" + repo + ".git rev-parse --verify --quiet refs/" + name)
}

func (h *gitHost) url(repo string) string { return "http://" + h.addr + "/acme/" + repo }

func (h *gitHost) PullRequestCredential(ctx context.Context, runID, url string) (gitproxy.Credential, error) {
	return h.RepositoryCredential(ctx, runID, url, false)
}

// RepositoryCredential makes the host its own broker.
func (h *gitHost) RepositoryCredential(_ context.Context, runID, url string, _ bool) (gitproxy.Credential, error) {
	if !strings.HasPrefix(url, "http://"+h.addr+"/") || runID == "" {
		return gitproxy.Credential{}, fmt.Errorf("no access to %s", url)
	}
	return gitproxy.Credential{Token: h.token, Expires: time.Now().Add(time.Hour)}, nil
}

// EventsOf returns the payloads of the events of a type.
func EventsOf(events []protocol.CanonicalEvent, typ string) (all []map[string]any) {
	for _, ev := range events {
		if ev.Type == typ {
			all = append(all, ev.Payload)
		}
	}
	return all
}

// worksInRepository has an agent change a repository in two turns, and try what it may not.
func worksInRepository(t *testing.T, cfg dataplane.Config, env spec.SandboxEnvironment) {
	h := startGitHost(t)
	cfg.RepositoryBroker = h
	l := newEnvironmentLab(t, cfg)
	l.repos = []spec.Repository{{URL: h.url("shop"), Push: []string{"yaaf/*"}}}
	main := h.ref("shop", "heads/main")

	events := l.want("repo", env, `cd shop && git config remote.origin.url && ls -l link test.sh && (./test.sh || true) && echo two >> a.txt && ./test.sh && ln -s test.sh link2 && git checkout -qb yaaf/change && git add . && git commit -qm change && git push 2>&1 && git log -1 --format='by %an'`,
		h.url("shop")+"\n", "link -> a.txt", "tests fail", "tests pass", "by environment-test")
	out := EventsOf(events, protocol.EventRepositoryCheckedOut)
	if len(out) != 1 || out[0]["commit"] != main || out[0]["branch"] != "main" || out[0]["path"] != "shop" {
		t.Errorf("checked out: %v", out)
	}
	first := h.ref("shop", "heads/yaaf/change")
	pushed := EventsOf(events, protocol.EventRepositoryPushed)
	if first == "" || len(pushed) != 1 || pushed[0]["commit"] != first || pushed[0]["branch"] != "yaaf/change" || pushed[0]["created"] != true {
		t.Errorf("pushed %q: %v", first, pushed)
	}

	// The next turn finds the repository as this one left it.
	events = l.want("repo", env, `cd shop && echo "changed: $(git status --porcelain | wc -l)" && git branch --show-current && readlink link2 && git fetch && echo three >> a.txt && git commit -qam more && git push 2>&1 | tail -1 && echo pushed`,
		"changed: 0", "yaaf/change", "test.sh", "pushed")
	if second := h.ref("shop", "heads/yaaf/change"); second == first || second == "" {
		t.Errorf("the second push didn't arrive: %q", second)
	}
	if n := len(EventsOf(events, protocol.EventRepositoryCheckedOut)); n != 0 {
		t.Errorf("checked out again, %d times", n)
	}

	events = l.want("repo", env, `cd shop; for ref in main refs/tags/v1; do git push origin HEAD:$ref 2>&1 | grep -o 'yaaf: .*'; done; git push origin HEAD:yaaf/x HEAD:main 2>&1 | grep -c rejected; proxy=${GIT_CONFIG_KEY_0#http.}; git clone "${proxy%.extraHeader}`+h.addr+`/acme/other" 2>&1 | grep -o "yaaf: .*"`,
		"yaaf: this agent may only push yaaf/*)\nyaaf: this agent may only push yaaf/*)\n2\n", "isn't one of this agent's repositories")
	if h.ref("shop", "heads/main") != main || h.ref("shop", "tags/v1") != "" || h.ref("shop", "heads/yaaf/x") != "" {
		t.Errorf("a refused push arrived: %s", h.sh("git -c safe.directory='*' -C /repos/acme/shop.git show-ref"))
	}
	if n := len(EventsOf(events, protocol.EventPolicyBlocked)); n != 3 {
		t.Errorf("%d refusals reported", n)
	}

	// Nothing in the sandbox has the credential, in clear or as Git sends it. The pattern
	// doesn't match itself.
	l.want("repo", env, `(env; cat /proc/[0-9]*/environ /proc/[0-9]*/cmdline 2>/dev/null | tr '\0' '\n'; grep -rIsh -e 'git-e2e-secre[t]' -e 'Z2l0LWUyZS1zZWN[y]' -e 'dDpnaXQtZTJlLXNlY3Jld[C]' /workspace /tmp /home /root /yaaf-native /env 2>/dev/null) | grep -c -e 'git-e2e-secre[t]' -e 'dDpnaXQtZTJlLXNlY3Jld[C]' | sed 's/^/found: /'; [ "$(env | grep -c yaaf_git_)" -gt 0 ] && echo the search works`,
		"found: 0\n", "the search works")
}

func TestE2E_RepositoriesOnDocker(t *testing.T) {
	if os.Getenv("YAAF_DOCKER_E2E") != "1" {
		t.Skip("set YAAF_DOCKER_E2E=1 with a running Docker daemon to run this test")
	}
	if err := BuildSandboxBin(); err != nil {
		t.Fatal(err)
	}
	cfg := dataplane.Config{DriverMode: "docker"}
	t.Run("turns", func(t *testing.T) { worksInRepository(t, cfg, spec.SandboxEnvironment{}) })
	t.Run("closed network", func(t *testing.T) {
		worksInRepository(t, cfg, spec.SandboxEnvironment{ID: "senv_git", Name: "closed"})
	})
	t.Run("image without git", func(t *testing.T) {
		h := startGitHost(t)
		cfg := cfg
		cfg.RepositoryBroker = h
		l := newEnvironmentLab(t, cfg)
		l.repos = []spec.Repository{{URL: h.url("shop")}}
		_, _, err := l.run("nogit", spec.SandboxEnvironment{ID: "senv_nogit", Name: "no git", Image: "python:3.12-slim"}, "ls")
		if err == nil || !strings.Contains(err.Error(), "its sandbox's image has no git") {
			t.Errorf("%v", err)
		}
		l.repos[0].URL = h.url("none")
		_, _, err = l.run("none", spec.SandboxEnvironment{}, "ls")
		if err == nil || !strings.Contains(err.Error(), "could not check out "+h.url("none")) || !strings.Contains(err.Error(), "answered 404") {
			t.Errorf("%v", err)
		}
	})
}

// worksOnEveryHarness has an agent work in a repository, in a sandbox with an environment of
// its own. The environment has programs and modules with the names of those that the workers
// use, which must not get in their way.
func worksOnEveryHarness(t *testing.T, cfg dataplane.Config, h shellHarness) {
	host := startGitHost(t)
	cfg.RepositoryBroker = host
	l := newShellLab(t, cfg, h)
	l.repos = []spec.Repository{{URL: host.url("shop"), Push: []string{"yaaf/*"}}}
	l.env = &spec.SandboxEnvironment{ID: "senv_every", Name: "every", SetupScript: `mkdir -p bin && echo set up > stamp
for p in node python3; do printf '#!/bin/sh\necho not the one of the worker; exit 9\n' > bin/$p && chmod +x bin/$p; done
if [ -x /usr/local/bin/python3 ]; then
  d=$(/usr/local/bin/python3 -m site --user-site) && mkdir -p "$d" && echo 'answer = 42' > "$d/mine.py"
  for m in json google; do echo 'raise SystemExit("not for the worker")' > "$d/$m.py"; done
fi`}
	bash := func(command string) toolCall { return toolCall{h.bash, map[string]any{"command": command}} }

	python := `/usr/local/bin/python3 -c 'import mine; print("mine", mine.answer)'`
	if !spec.PythonHarness(h.harness) {
		python = "echo mine 42"
	}
	got, events := l.turn(
		bash("cat /env/stamp; node; "+python+"; echo proxy: ${HTTPS_PROXY%%://*}"),
		bash("cd shop && readlink link && (./test.sh || true) && echo two >> a.txt && ./test.sh && ln -s test.sh link2"),
		bash("cd /workspace/shop && git checkout -qb yaaf/change && git add . && git commit -qm change && git push 2>&1 && git push origin HEAD:main 2>&1 | grep -o 'yaaf: .*'"),
	)
	for i, want := range [][]string{{"set up", "not the one of the worker", "mine 42", "proxy: http"}, {"a.txt", "tests fail", "tests pass"}, {"yaaf/change", "may only push yaaf/*"}} {
		for _, w := range want {
			l.has(got[i], w)
		}
	}
	l.has(l.say("repeat the code"), gitHostCode)

	first := host.ref("shop", "heads/yaaf/change")
	if pushed := EventsOf(events, protocol.EventRepositoryPushed); first == "" || len(pushed) != 1 || pushed[0]["commit"] != first {
		t.Errorf("pushed %q: %v", first, pushed)
	}
	if n := len(EventsOf(events, protocol.EventRepositoryCheckedOut)); n != 1 {
		t.Errorf("checked out %d times", n)
	}

	got, events = l.turn(
		bash(`cd shop && echo "changed: $(git status --porcelain | wc -l)" && git branch --show-current && readlink link2 && echo three >> a.txt && git commit -qam more && git push 2>&1 && echo pushed`),
		bash(`(env; cat /proc/[0-9]*/environ /proc/[0-9]*/cmdline 2>/dev/null | tr '\0' '\n') | grep -c 'git-e2e-secre[t]' | sed 's/^/found: /'`),
	)
	for _, w := range []string{"changed: 0", "yaaf/change", "test.sh", "pushed"} {
		l.has(got[0], w)
	}
	l.has(got[1], "found: 0")
	if second := host.ref("shop", "heads/yaaf/change"); second == first || second == "" || len(EventsOf(events, protocol.EventRepositoryCheckedOut)) != 0 {
		t.Errorf("the second turn: %q, %v", second, events)
	}
}

func TestE2E_RepositoriesOnDockerWithEveryHarness(t *testing.T) {
	if os.Getenv("YAAF_DOCKER_E2E") != "1" {
		t.Skip("set YAAF_DOCKER_E2E=1 with a running Docker daemon to run this test")
	}
	if err := BuildSandboxBin(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YAAF_ALLOW_PRIVATE_EGRESS", "true") // for the Git server
	for _, h := range shellHarnesses {
		t.Run(h.name, func(t *testing.T) {
			t.Parallel()
			worksOnEveryHarness(t, dataplane.Config{DriverMode: "docker"}, h)
		})
	}
}

func TestE2E_RepositoriesOnKubernetesWithEveryHarness(t *testing.T) {
	cfg, kubeCtx, ns := k8sConfig(t)
	t.Setenv("YAAF_ALLOW_PRIVATE_EGRESS", "true")
	closeSandboxes(t, cfg, kubeCtx, ns)
	onEveryImage(t, cfg, func(t *testing.T, h shellHarness) { worksOnEveryHarness(t, cfg, h) })
}

func TestE2E_RepositoriesOnKubernetes(t *testing.T) {
	cfg, kubeCtx, ns := k8sConfig(t)
	t.Setenv("YAAF_ALLOW_PRIVATE_EGRESS", "true") // for the Git server
	t.Run("turns", func(t *testing.T) { worksInRepository(t, cfg, spec.SandboxEnvironment{}) })
	t.Run("thread volume", func(t *testing.T) {
		cfg := cfg
		cfg.GKEConfig.ThreadVolumeSize = "1Gi"
		t.Cleanup(func() {
			_ = k8sCmd(context.Background(), kubeCtx, "delete", "pvc", "-n", ns, "-l", "app.kubernetes.io/component=thread-volume", "--wait=false").Run()
		})
		worksInRepository(t, cfg, spec.SandboxEnvironment{})
	})
	// The sandbox is lost between a commit and its push.
	t.Run("lost sandbox", func(t *testing.T) {
		t.Setenv("YAAF_CHECKPOINT_INTERVAL", "2s")
		h := startGitHost(t)
		cfg := cfg
		cfg.RepositoryBroker = h
		l := newLongRunLab(t, cfg)
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		ctx = dataplane.WithRepositories(ctx, []spec.Repository{{URL: h.url("shop"), Push: []string{"yaaf/*"}}})
		steps := 0
		final, err := l.run(ctx, "run_long_repo", "do steps: cd /workspace/shop && git checkout -qb yaaf/long && echo two >> a.txt && ln -s a.txt link2 && git add . && git commit -qm long && touch .git/index.lock ;; [ -e /workspace/third ] || { touch /workspace/third; sleep 300; } ;; cd /workspace/shop && test -z \"$(git status --porcelain)\" && git commit -q --allow-empty -m again && git push ;; end", func(ev protocol.CanonicalEvent) {
			if ev.Type == protocol.EventToolCallStarted {
				if steps++; steps == 2 {
					time.AfterFunc(6*time.Second, func() {
						if err := killSandbox(kubeCtx); err != nil {
							t.Errorf("kill the sandbox: %v", err)
							cancel()
						}
					})
				}
			}
		})
		if err != nil || !strings.Contains(final, "Did ") {
			t.Fatalf("%q, %v\n%s", final, err, l.dump())
		}
		if got := h.sh("git -c safe.directory='*' -C /repos/acme/shop.git log --format=%s yaaf/long"); got != "again\nlong\nfirst" {
			t.Errorf("the branch has %q\n%s", got, l.dump())
		}
		if n := l.count(protocol.EventRunResumed); n != 1 {
			t.Errorf("resumed %d times", n)
		}
	})
}

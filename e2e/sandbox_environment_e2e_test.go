package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/e2e/simulators"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/runtime/drivers"
	"github.com/kimayatech/yaaf/spec"
)

// environmentLab runs turns of a Claude agent in sandboxes that have an environment.
type environmentLab struct {
	t     *testing.T
	dp    *dataplane.AgentPlane
	agent spec.AgentSpec
	// site is a web server on this machine, at its private address.
	site string
	// repos are the Git repositories of its runs.
	repos []spec.Repository
}

func newEnvironmentLab(t *testing.T, cfg dataplane.Config) *environmentLab {
	t.Helper()
	t.Setenv("YAAF_ALLOW_PRIVATE_EGRESS", "true") // for the site
	sims := simulators.Start()
	t.Cleanup(sims.Close)
	repo, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir, cfg.RepoRoot = tempDataDir(t), repo
	st, err := store.New(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AllowPrivateProviderOverrides = true
	cfg.ProviderEnv = map[string]string{"ANTHROPIC_BASE_URL": sims.AnthropicBaseURL(), "ANTHROPIC_API_KEY": "sk-ant-test", "YAAF_CLAUDE_MODE": "agent-sdk"}
	cfg.MemoryStore, cfg.AuthBroker, cfg.ApprovalBroker = st, vault.New("environment-e2e-vault-key", "http://127.0.0.1:8080"), broker.New()
	dp, err := dataplane.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dp.Close(context.Background()) })

	return &environmentLab{t: t, dp: dp, site: startSite(t), agent: spec.AgentSpec{
		Metadata:     spec.AgentMetadata{ID: "agt_env", Name: "environment-test"},
		Instructions: spec.InstructionsSpec{System: "You are a test agent."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
		Tools:        spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{Workspace: spec.WorkspacePolicy{Enabled: true, Bash: true}}},
		Policies:     spec.PoliciesSpec{DefaultAction: "allow"},
	}}
}

func (l *environmentLab) on(t *testing.T) *environmentLab {
	sub := *l
	sub.t = t
	return &sub
}

// startSite runs a web server in a container, because sandboxes can't reach this machine. It
// returns the server's private address and port.
func startSite(t *testing.T) string {
	t.Helper()
	image := os.Getenv("YAAF_SANDBOX_IMAGE_CLAUDE") // which the machine has, and which has Node
	if image == "" {
		image = "node:22-slim"
	}
	out, err := exec.Command("docker", "run", "-d", "--rm", "--entrypoint", "node", image, "-e",
		`require("node:http").createServer((q, r) => r.end("hello from the site")).listen(8000)`).Output()
	if err != nil {
		t.Fatalf("start the site: %v", err)
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", id).Run() })
	out, err = exec.Command("docker", "inspect", "-f", "{{.NetworkSettings.Networks.bridge.IPAddress}}", id).Output()
	site := net.JoinHostPort(strings.TrimSpace(string(out)), "8000")
	for start := time.Now(); err == nil; time.Sleep(100 * time.Millisecond) {
		var conn net.Conn
		if conn, err = net.DialTimeout("tcp", site, time.Second); err == nil {
			conn.Close()
			return site
		}
		if time.Since(start) < 15*time.Second {
			err = nil
		}
	}
	t.Fatalf("the site at %s: %v", site, err)
	return ""
}

func privateAddress(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && n.IP.IsPrivate() {
			return n.IP.String()
		}
	}
	t.Fatal("this machine has no private address")
	return ""
}

// run has the agent run one shell command, and returns what it printed.
func (l *environmentLab) run(thread string, env spec.SandboxEnvironment, command string) (string, []protocol.CanonicalEvent, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	var mu sync.Mutex
	var final string
	var failure error
	var events []protocol.CanonicalEvent
	start := time.Now()
	if env.Name != "" { // else the sandbox is the driver's own
		ctx = dataplane.WithSandboxEnvironment(ctx, &env)
	}
	err := l.dp.RunTurn(dataplane.WithRepositories(ctx, l.repos), "run_env_"+thread, "thr_env_"+thread, "usr_env", l.agent, "run command: "+command, nil, func(ev protocol.CanonicalEvent) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, ev)
		if ev.Type == protocol.EventRunCompleted {
			final, _ = ev.Payload["finalText"].(string)
		}
		if ev.Type == protocol.EventRunFailed {
			failure = fmt.Errorf("%v", ev.Payload["error"])
		}
	})
	err = errors.Join(err, failure)
	l.t.Logf("%s took %s: %q, %v", thread, time.Since(start).Round(time.Millisecond), final, err)
	return final, events, err
}

// want runs a command and checks what it printed.
func (l *environmentLab) want(thread string, env spec.SandboxEnvironment, command string, want ...string) []protocol.CanonicalEvent {
	l.t.Helper()
	final, events, err := l.run(thread, env, command)
	for _, w := range want {
		if err != nil || !strings.Contains(final, w) {
			b, _ := json.MarshalIndent(events, "", " ")
			l.t.Fatalf("%s: %v, answer %q, want it to contain %q\n%s", thread, err, final, w, b)
		}
	}
	return events
}

func setupStatuses(events []protocol.CanonicalEvent) string {
	var all []string
	for _, ev := range events {
		if ev.Type == protocol.EventEnvironmentSetup {
			all = append(all, ev.Payload["status"].(string))
		}
	}
	return strings.Join(all, " ")
}

func refusedHosts(events []protocol.CanonicalEvent) map[any]bool {
	hosts := map[any]bool{}
	for _, ev := range events {
		if ev.Type == protocol.EventPolicyBlocked {
			hosts[ev.Payload["host"]] = true
		}
	}
	return hosts
}

// fetchCommand asks for URLs with Node's fetch, through the proxy that the sandbox has set.
// It starts with direct connections to addresses, which must all fail.
func fetchCommand(direct []string, urls ...string) string {
	d, _ := json.Marshal(direct)
	u, _ := json.Marshal(urls)
	return `cat > /tmp/f.js <<'JS'
const net = require("node:net");
(async () => {
  for (const addr of ` + string(d) + `) {
    const at = addr.lastIndexOf(":");
    const how = await new Promise((done) => {
      const c = net.connect({ host: addr.slice(0, at), port: Number(addr.slice(at + 1)) }, () => done("OPEN"));
      c.on("error", () => done("closed"));
      setTimeout(() => done("closed"), 3000);
    });
    console.log("direct " + addr + " " + how);
  }
  for (const url of ` + string(u) + `) {
    try {
      const r = await fetch(url, { signal: AbortSignal.timeout(20000) });
      console.log(url + " " + r.status + " " + (await r.text()).slice(0, 200));
    } catch (e) {
      console.log(url + " failed: " + e.message + " " + (e.cause?.message ?? ""));
    }
  }
  process.exit(0);
})();
JS
node /tmp/f.js`
}

// checks is the same for each driver. custom is an image without Node.
func (l *environmentLab) checks(custom string) {
	t := l.t
	t.Helper()
	siteHost, _, _ := net.SplitHostPort(l.site)

	// Two threads at the same time need the setup, and it runs once.
	env := spec.SandboxEnvironment{
		ID: "env_1", Name: "tools", SetupScript: "mkdir -p bin\nprintf '#!/bin/sh\\necho tool works\\n' > bin/tool\nchmod +x bin/tool\nln -s tool bin/alias\ndate +%s%N > stamp\necho \"set up with token ${ANTHROPIC_API_KEY:-none}\"",
		Resources: spec.SandboxResources{CPU: 1, MemoryMB: 1024, DiskGB: 3},
		Network:   spec.SandboxNetwork{AllowedHosts: []string{l.site}},
	}
	t.Run("setup once", func(t *testing.T) {
		l := l.on(t)
		stamps, statuses := make([]string, 2), make([]string, 2)
		var both sync.WaitGroup
		for i := range stamps {
			both.Go(func() {
				var events []protocol.CanonicalEvent
				var err error
				stamps[i], events, err = l.run(fmt.Sprintf("once%d", i), env, "alias tool=false; /env/bin/alias && command tool && cat /env/stamp")
				if err != nil || strings.Count(stamps[i], "tool works") != 2 {
					t.Errorf("%q, %v", stamps[i], err)
				}
				statuses[i] = setupStatuses(events)
			})
		}
		both.Wait()
		if stamps[0] != stamps[1] || statuses[0]+statuses[1] != "started completed" {
			t.Errorf("it ran more than once: %q, %q", stamps, statuses)
		}
		// One agent can't change what the next one gets.
		_, _, _ = l.run("change", env, "echo changed > /env/bin/tool; rm -f /env/bin/tool; echo tried")
		l.want("unchanged", env, "tool", "tool works")
		env := env
		env.Revision++
		events := l.want("revision", env, "tool", "tool works")
		if s := setupStatuses(events); s != "started completed" {
			t.Errorf("a new revision: %q", s)
		}
	})
	t.Run("network", func(t *testing.T) {
		l := l.on(t)
		refused := "http://" + siteHost + ":8099/"
		final, events, err := l.run("network", env, fetchCommand(
			[]string{l.site, "1.1.1.1:443", "8.8.8.8:53", "169.254.169.254:80", "example.com:443"},
			"http://"+l.site+"/", refused, "http://169.254.169.254/latest/meta-data/", "https://example.com/"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(final, "OPEN") || strings.Count(final, "closed") != 5 {
			t.Errorf("direct connections: %s", final)
		}
		for _, want := range []string{"http://" + l.site + "/ 200 hello from the site", refused + " failed", "meta-data/ failed", "https://example.com/ failed"} {
			if !strings.Contains(final, want) {
				t.Errorf("no %q in %s", want, final)
			}
		}
		hosts := refusedHosts(events)
		if !hosts["169.254.169.254"] || !hosts["example.com"] || !hosts[siteHost+":8099"] {
			t.Errorf("reported hosts: %v", hosts)
		}
	})
	t.Run("open network", func(t *testing.T) {
		l := l.on(t)
		open := spec.SandboxEnvironment{Name: "open", Network: spec.SandboxNetwork{Access: spec.NetworkOpen}}
		urls, want := []string{"http://" + l.site + "/", "http://169.254.169.254/"}, []string{"direct " + l.site + " closed", l.site + "/ failed", "169.254.169.254/ failed"}
		if os.Getenv("YAAF_E2E_OFFLINE") != "1" {
			urls, want = append(urls, "https://registry.npmjs.org/"), append(want, "https://registry.npmjs.org/ 200")
		}
		l.want("open", open, fetchCommand([]string{l.site}, urls...), want...)
		// Private hosts must be named, and this machine can't be reached even then.
		here := net.JoinHostPort(privateAddress(t), "8099")
		open.Network.AllowedHosts = []string{l.site, here}
		events := l.want("named", open, fetchCommand([]string{}, "http://"+l.site+"/", "http://"+here+"/"), l.site+"/ 200 hello", here+"/ failed")
		if hosts := refusedHosts(events); len(hosts) != 1 || !hosts[here] {
			t.Errorf("reported hosts: %v", hosts)
		}
	})
	t.Run("image without Node", func(t *testing.T) {
		l := l.on(t)
		e := spec.SandboxEnvironment{Name: "python", Image: custom, SetupScript: `d=$(python3 -m site --user-site); mkdir -p "$d"; echo 'x = 41' > "$d/mine.py"`, Network: env.Network}
		l.want("python", e, `command -v node; python3 -c "import sys, mine; print('python', sys.version_info[1], mine.x + 1)"`, "python 12 42")
		// What the agent installs itself comes first.
		l.want("python1", e, `d=$(python3 -m site --user-site); mkdir -p "$d"; echo 'x = 1' > "$d/mine.py"; python3 -c "import mine; print('mine', mine.x)"`, "mine 1")
		// The proxy works for Python as well.
		l.want("python2", e, `python3 -c "import urllib.request as u; print(u.urlopen('http://`+l.site+`/').read())"`, "hello from the site")
		l.want("python3", e, `python3 -c "import urllib.request as u; u.urlopen('http://169.254.169.254/')" 2>&1 | tail -1`, "HTTP Error 403")
	})
	t.Run("failures", func(t *testing.T) {
		l := l.on(t)
		bad := env
		bad.SetupScript = "echo before it broke\nexit 7"
		_, events, err := l.run("broken", bad, "true")
		if err == nil || !strings.Contains(err.Error(), "before it broke") || !strings.Contains(err.Error(), `"tools" failed`) || setupStatuses(events) != "started failed" {
			t.Errorf("a script that fails: %v (%s)", err, setupStatuses(events))
		}
		bad.SetupScript = "no-such-tool --version"
		if _, _, err = l.run("notool", bad, "true"); err == nil || !strings.Contains(err.Error(), "no-such-tool") || strings.Contains(err.Error(), "glibc") {
			t.Errorf("a script that needs what the image doesn't have: %v", err)
		}
		start := time.Now()
		_, _, err = l.run("noimage", spec.SandboxEnvironment{Name: "x", Image: "registry.invalid/no/such:image"}, "true")
		if err == nil || !strings.Contains(err.Error(), "registry.invalid/no/such") || time.Since(start) > time.Minute {
			t.Errorf("an image that doesn't exist: %v after %s", err, time.Since(start))
		}
		_, _, err = l.run("alpine", spec.SandboxEnvironment{Name: "x", Image: "alpine:3"}, "true")
		if err == nil || !strings.Contains(err.Error(), "glibc") {
			t.Errorf("an image that yaaf can't run in: %v", err)
		}
	})
	t.Run("package registries", func(t *testing.T) {
		l := l.on(t)
		if os.Getenv("YAAF_E2E_OFFLINE") == "1" {
			t.Skip("YAAF_E2E_OFFLINE is set")
		}
		e := spec.SandboxEnvironment{Name: "packages", Packages: spec.SandboxPackages{NPM: []string{"cowsay@1.6.0"}}, Network: spec.SandboxNetwork{PackageRegistries: true}}
		events := l.want("npm", e, `cowsay moo && npm install --no-audit --no-fund is-odd@3.0.1 && node -e 'console.log("odd", require("is-odd")(3))' && npm install --global --no-audit --no-fund semver@7.7.3 && semver 1.2.3 -i minor`, "< moo >", "odd true", "1.3.0")
		if s := setupStatuses(events); s != "started completed" {
			t.Errorf("setup: %q", s)
		}
		e.Network.PackageRegistries = false
		e.Revision++
		_, events, err := l.run("noregistry", e, "true")
		blocked := false
		for _, ev := range events {
			blocked = blocked || (ev.Type == protocol.EventPolicyBlocked && ev.Payload["host"] == "registry.npmjs.org")
		}
		if err == nil || !blocked {
			t.Errorf("without the registry: %v, reported: %v", err, blocked)
		}
		p := spec.SandboxEnvironment{Name: "pip", Image: custom, Packages: spec.SandboxPackages{Pip: []string{"humanize==4.12.0"}}, Network: spec.SandboxNetwork{PackageRegistries: true}}
		l.want("pip", p, `python3 -c "import humanize; print(humanize.intcomma(1234567))"; pip install --quiet inflect==7.5.0 && python3 -c "import inflect, humanize; print(inflect.engine().number_to_words(42))"`, "1,234,567", "forty-two")
	})
	t.Run("long-running", func(t *testing.T) {
		l := l.on(t)
		l.agent.Runtime.LongRunning = true
		l.want("long", env, "tool", "tool works")
	})
}

func TestE2E_SandboxEnvironmentOnDocker(t *testing.T) {
	if os.Getenv("YAAF_DOCKER_E2E") != "1" {
		t.Skip("set YAAF_DOCKER_E2E=1 with a running Docker daemon to run this test")
	}
	l := newEnvironmentLab(t, dataplane.Config{DriverMode: "docker"})
	l.checks("python:3.12-slim")
	t.Run("a stopped setup leaves no files of root", func(t *testing.T) {
		if os.Getuid() != 0 {
			t.Skip("only root can make a folder for another user")
		}
		dir := t.TempDir()
		if err := os.Chown(dir, 12345, 12345); err != nil {
			t.Fatal(err)
		}
		d := &drivers.DockerDriver{}
		defer d.Close()
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		err := d.SetupEnvironment(ctx, protocol.StartRunCommand{
			RunID: "stopped", MCPProxyURL: l.dp.MCPProxyURL(), Agent: l.agent,
			Environment: &protocol.SandboxSetup{Image: "python:3.12-slim", Token: "none", Dir: dir, Script: "mkdir /env/d; echo x > /env/d/f; echo made; sleep 60"},
		}, func(line string) {
			if line == "made" {
				stop()
			}
		})
		fi, serr := os.Stat(filepath.Join(dir, "d", "f"))
		if !errors.Is(err, context.Canceled) || serr != nil || fi.Sys().(*syscall.Stat_t).Uid != 12345 {
			t.Errorf("%v, %v, %+v", err, serr, fi)
		}
	})
	if t.Failed() {
		return
	}
	_ = l.dp.Close(context.Background())
	if out, err := exec.Command("docker", "ps", "-aq", "--filter", "name=yaaf-(relay|turn|run|setup)-").Output(); err != nil || len(out) > 0 {
		t.Errorf("containers left: %s %v", out, err)
	}
}

const closedPolicy = "yaaf-sandbox-proxy-only"

// closeSandboxes applies the network policy for sandboxes with an environment, until the end
// of the test.
func closeSandboxes(t *testing.T, cfg dataplane.Config, kubeCtx, ns string) {
	t.Helper()
	policy := (&drivers.GKEgVisorDriver{Cfg: cfg.GKEConfig}).BuildClosedNetworkPolicy()
	// The agent plane of these tests is no pod, so the rule for it names its address.
	egress := policy["spec"].(map[string]any)["egress"].([]map[string]any)
	egress[0] = map[string]any{"to": []map[string]any{{"ipBlock": map[string]any{"cidr": cfg.GKEConfig.AdvertiseHost + "/32"}}}, "ports": egress[0]["ports"]}
	b, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	c := k8sCmd(context.Background(), kubeCtx, "apply", "-f", "-")
	c.Stdin = strings.NewReader(string(b))
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("apply the policy: %v\n%s", err, out)
	}
	t.Cleanup(func() {
		_ = k8sCmd(context.Background(), kubeCtx, "delete", "networkpolicy", closedPolicy, "-n", ns, "--ignore-not-found=true").Run()
	})
}

func TestE2E_SandboxEnvironmentOnKubernetes(t *testing.T) {
	cfg, kubeCtx, ns := k8sConfig(t)
	cfg.GKEConfig.WarmPoolSize = 1 // which these runs must not use
	_ = k8sCmd(context.Background(), kubeCtx, "delete", "networkpolicy", closedPolicy, "-n", ns, "--ignore-not-found=true").Run()

	l := newEnvironmentLab(t, cfg)
	t.Run("without the policy", func(t *testing.T) {
		_, _, err := l.on(t).run("nopolicy", spec.SandboxEnvironment{Name: "x"}, "echo ran")
		if err == nil || !strings.Contains(err.Error(), "NetworkPolicy") {
			t.Errorf("a cluster that doesn't close the sandbox: %v", err)
		}
	})
	closeSandboxes(t, cfg, kubeCtx, ns)
	l.checks("python:3.12-slim")
	t.Run("thread volume", func(t *testing.T) {
		_ = l.dp.Close(context.Background()) // which has the ports
		cfg := cfg
		cfg.GKEConfig.ThreadVolumeSize = "1Gi"
		l := newEnvironmentLab(t, cfg)
		volumes := func(args ...string) string {
			out, err := k8sCmd(context.Background(), kubeCtx, append([]string{"get", "pvc", "-n", ns, "-l", "app.kubernetes.io/component=thread-volume"}, args...)...).CombinedOutput()
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			return string(out)
		}
		env := spec.SandboxEnvironment{Name: "large", Image: "python:3.12-slim", SetupScript: "echo set up > file", Resources: spec.SandboxResources{DiskGB: 2}}
		l.want("volume", env, "python3 -m venv --without-pip .venv && cat /env/file && echo made", "set up", "made")
		if got := volumes("-o", "jsonpath={.items[*].spec.resources.requests.storage}"); got != "2Gi" {
			t.Errorf("the volumes are %q, want one of the environment's size", got)
		}
		l.want("volume", env, `.venv/bin/python -c 'print("still", "there")'`, "still there")
		if err := l.dp.DeleteFiles(context.Background(), "thr_env_volume"); err != nil {
			t.Error(err)
		}
	})
	if out, err := k8sCmd(context.Background(), kubeCtx, "get", "pods", "-n", ns, "-l", "yaaf.dev/network=proxy-only", "-o", "name").Output(); err != nil || len(out) > 0 {
		t.Errorf("pods left: %s %v", out, err)
	}
}

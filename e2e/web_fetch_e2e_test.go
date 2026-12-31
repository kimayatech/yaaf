package e2e

import (
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/spec"
)

// The pages of a web server on a machine of its own: one that links and redirects.
const webServer = `require("http").createServer((q, r) => {
  if (q.url === "/old") return r.writeHead(302, { location: "/guide" }).end();
  if (q.url === "/away") return r.writeHead(302, { location: "http://169.254.169.254/latest/" }).end();
  r.setHeader("content-type", "text/html; charset=utf-8");
  r.end("<title>The guide</title><nav>Menu</nav><main><h1>Guide</h1><p>Turn the <b>blue</b> key, then see <a href='/next'>the next page</a>.<script>no()</script></main>");
}).listen(8000)`

// The sandbox has no way to the server, and the agent reads its pages all the same, if the
// environment and the agent's own rules let it.
func TestE2E_ShellOnDockerWebFetch(t *testing.T) {
	if os.Getenv("YAAF_DOCKER_E2E") != "1" {
		t.Skip("set YAAF_DOCKER_E2E=1 with a running Docker daemon to run this test")
	}
	if err := BuildSandboxBin(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YAAF_ALLOW_PRIVATE_EGRESS", "true") // for the web server
	image := os.Getenv("YAAF_SANDBOX_IMAGE_CLAUDE")
	if image == "" {
		image = "node:22"
	}
	out, err := exec.Command("docker", "run", "-d", "--rm", "--entrypoint", "node", image, "-e", webServer).Output()
	if err != nil {
		t.Fatalf("start the web server: %v", err)
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", id).Run() })
	addr := waitForContainer(t, id)
	host, _, _ := net.SplitHostPort(addr)
	for _, h := range shellHarnesses {
		t.Run(h.name, func(t *testing.T) {
			t.Parallel()
			l := newShellLab(t, dataplane.Config{DriverMode: "docker"}, h)
			l.env = &spec.SandboxEnvironment{ID: "senv_web", Name: "web", Network: spec.SandboxNetwork{Access: spec.NetworkLimited, AllowedHosts: []string{addr}}}
			l.agent.Tools.BuiltIn.WebFetch.Enabled = true
			read := func(url string) toolCall { return toolCall{"web_fetch", map[string]any{"url": url}} }
			got, _ := l.turn(read("http://"+addr+"/old"), read("http://"+addr+"/away"), read("http://"+host+":9000/"), read("https://example.com/"))
			l.has(got[0], "Address: http://"+addr+"/guide\nTitle: The guide\n\n# Guide\n\nTurn the blue key, then see [the next page](http://"+addr+"/next).")
			for i, g := range got[1:] {
				if !strings.Contains(g, "isn't among the hosts that this agent may reach") {
					t.Errorf("call %d: %q", i+1, g)
				}
			}

			l.agent.Tools.BuiltIn.WebFetch.AllowedHosts = []string{"docs.example.com"}
			got, _ = l.turn(read("http://" + addr + "/guide"))
			l.has(got[0], "isn't among the hosts")
		})
	}
}

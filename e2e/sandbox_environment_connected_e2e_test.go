package e2e_test

import (
	"cmp"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/e2e"
	"github.com/kimayatech/yaaf/e2e/simulators"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

const environmentsPath = "/v1/sandbox-environments"

// connectedDocker starts a control plane, and an agent plane that dials out to it and runs
// turns in Docker containers.
func connectedDocker(t *testing.T, env ...string) *instance {
	t.Helper()
	if err := e2e.BuildSandboxBin(); err != nil {
		t.Fatal(err)
	}
	return connectedWith(t, "docker", nil, env...)
}

// connectedKubernetes is the same with a pod for each turn.
func connectedKubernetes(t *testing.T, env ...string) *instance {
	t.Helper()
	cfg, kubeCtx, ns := e2e.K8sConfig(t)
	home, _ := os.UserHomeDir()
	return connectedWith(t, "kubernetes", []string{
		"KUBECONFIG=" + cmp.Or(os.Getenv("KUBECONFIG"), filepath.Join(home, ".kube", "config")), "YAAF_KUBECTL_CONTEXT=" + kubeCtx, "YAAF_SANDBOX_NAMESPACE=" + ns,
		"YAAF_SANDBOX_RUNTIME_CLASS=" + cfg.GKEConfig.RuntimeClass, "YAAF_SANDBOX_IMAGE_PULL_POLICY=" + cfg.GKEConfig.ImagePullPolicy,
		"YAAF_PROXY_LISTEN_HOST=" + cfg.ProxyListenHost, "YAAF_PROXY_ADVERTISE_HOST=" + cfg.GKEConfig.AdvertiseHost,
		"YAAF_SANDBOX_IMAGE_CLAUDE=" + cfg.GKEConfig.HarnessImages[spec.HarnessClaudeAgentSDK],
	}, env...)
}

func connectedWith(t *testing.T, driver string, planeEnv []string, env ...string) *instance {
	t.Helper()
	sims := simulators.Start()
	t.Cleanup(sims.Close)
	addr := freeAddr(t)
	env = append(longEnv(sims), env...)
	in := startInstanceOn(t, buildBinary(t, "../control-plane/cmd/yaaf-controlplane"), addr, tempDataDir(t), sims, env...)
	p := newPlane(t, "http://"+addr, in.join("http://"+addr), sims)
	p.args = []string{"-driver", driver}
	p.env = append(append(p.env, env...), planeEnv...)
	p.start()
	in.waitCluster("online")
	return in
}

func (in *instance) agentIn(environment, model string, long bool) string {
	in.t.Helper()
	return in.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "sandboxed"},
		Instructions: spec.InstructionsSpec{System: "You are a careful engineer. Use the shell to do what you are asked, and report what happened."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: model, ClusterID: "vpc", SandboxEnvironment: environment, LongRunning: long},
		Tools:        spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{Workspace: spec.WorkspacePolicy{Enabled: true, Bash: true}}},
		Policies:     spec.PoliciesSpec{DefaultAction: "allow", Budgets: spec.BudgetPolicy{SandboxTimeoutSec: 600, MaxTurnsPerRun: 30}},
	}, http.StatusCreated)["id"].(string)
}

// turn sends a message and waits for the run to end.
func (in *instance) turn(agent, prompt string) (map[string]any, []protocol.CanonicalEvent) {
	in.t.Helper()
	_, run := in.startLong(agent, prompt)
	return in.ended(run)
}

// ended waits for a run to end.
func (in *instance) ended(run string) (map[string]any, []protocol.CanonicalEvent) {
	in.t.Helper()
	for deadline := time.Now().Add(12 * time.Minute); ; time.Sleep(200 * time.Millisecond) {
		rec := in.record(run)
		if rec["status"] != "running" {
			evs := in.runEvents(run)
			in.t.Logf("%s: %q %v", rec["status"], finalTextOf(evs), rec["error"])
			return rec, evs
		}
		if time.Now().After(deadline) {
			in.t.Fatalf("still running: %v", rec)
		}
	}
}

func (in *instance) request(method, path string, body any, want int) {
	in.t.Helper()
	if code, _, raw := doJSONWithHeaders(in.t, method, in.cpSrv.URL+path, nil, body); code != want {
		in.t.Fatalf("%s %s: got %d, want %d: %s", method, path, code, want, raw)
	}
}

func setupsOf(evs []protocol.CanonicalEvent) string {
	var all []string
	for _, ev := range evs {
		if ev.Type == protocol.EventEnvironmentSetup {
			all = append(all, ev.Payload["status"].(string))
		}
	}
	return strings.Join(all, " ")
}

func refusedHosts(evs []protocol.CanonicalEvent) string {
	var all []string
	for _, ev := range evs {
		if host, _ := ev.Payload["host"].(string); ev.Type == protocol.EventPolicyBlocked && host != "" {
			all = append(all, host)
		}
	}
	return strings.Join(all, " ")
}

// An environment made through the API, used by an agent on a connected cluster.
func TestE2E_SandboxEnvironmentOnAConnectedCluster(t *testing.T) {
	if os.Getenv("YAAF_DOCKER_E2E") != "1" {
		t.Skip("set YAAF_DOCKER_E2E=1 with a running Docker daemon to run this test")
	}
	in := connectedDocker(t)
	env := map[string]any{"name": "tools", "image": "python:3.12-slim", "setupScript": "mkdir -p bin\nprintf '#!/bin/sh\\necho first tool\\n' > bin/tool\nchmod +x bin/tool"}
	path := environmentsPath + "/" + in.postJSON(environmentsPath, env, http.StatusCreated)["id"].(string)
	agent := in.agentIn("tools", "claude-sonnet-4-6", true) // with a simulated model, only these run the Agent SDK
	step := func(what, prompt, want, setups string) []protocol.CanonicalEvent {
		t.Helper()
		rec, evs := in.turn(agent, "run command: "+prompt)
		if text := finalTextOf(evs); rec["status"] != "completed" || !strings.Contains(text, want) || setupsOf(evs) != setups {
			b, _ := json.MarshalIndent(evs, "", " ")
			t.Fatalf("%s: %v %q, setup %q, want %q and %q\n%s", what, rec["status"], text, setupsOf(evs), want, setups, b)
		}
		return evs
	}
	step("first run", "tool; python3 --version", "first tool\nPython 3.12", "started completed")
	evs := step("second run", `tool; python3 -c "import urllib.request as u; u.urlopen('https://example.com/')" 2>&1 | tail -1`, "first tool", "")
	if refusedHosts(evs) != "example.com" {
		t.Errorf("refused hosts: %q", refusedHosts(evs))
	}

	// The next run gets a change, and the agent stays as it is.
	env["setupScript"] = strings.ReplaceAll(env["setupScript"].(string), "first", "second")
	in.request(http.MethodPut, path, env, http.StatusOK)
	step("after a change", "tool", "second tool", "started completed")
	in.request(http.MethodPost, path+"/rebuild", nil, http.StatusOK)
	step("after a rebuild", "tool", "second tool", "started completed")

	env["resources"] = map[string]any{"cpu": 100}
	in.request(http.MethodPut, path, env, http.StatusOK)
	if rec, _ := in.turn(agent, "run command: tool"); rec["status"] != "failed" || !strings.Contains(rec["error"].(string), "asks for 100 CPUs") {
		t.Errorf("%v", rec)
	}

	in.request(http.MethodDelete, path, nil, http.StatusConflict)
	in.request(http.MethodDelete, "/v1/agents/"+agent, nil, http.StatusOK)
	in.request(http.MethodDelete, path, nil, http.StatusNoContent)
}

// Claude itself installs a package and uses it, and meets a host that isn't allowed.
func TestE2E_LiveSandboxEnvironment(t *testing.T) {
	requireLive(t)
	h := liveClaude(t)
	in := connectedDocker(t, "ANTHROPIC_API_KEY="+h.env["ANTHROPIC_API_KEY"], "ANTHROPIC_BASE_URL=")
	in.postJSON(environmentsPath, map[string]any{
		"name": "python tools", "image": "python:3.12-slim",
		"packages": map[string]any{"pip": []string{"humanize==4.12.0"}},
		"network":  map[string]any{"packageRegistries": true},
	}, http.StatusCreated)
	agent := in.agentIn("python tools", h.model, false)

	rec, evs := in.turn(agent, "Two steps, please. First, print 1234567 with Python's humanize.intcomma; the package is installed already. "+
		"Then install the Python package num2words with pip and print what num2words(4711) returns. Reply with both outputs, exactly as printed.")
	text := strings.ToLower(finalTextOf(evs))
	if rec["status"] != "completed" || !strings.Contains(text, "1,234,567") || !strings.Contains(text, "four thousand, seven hundred and eleven") {
		b, _ := json.MarshalIndent(evs, "", " ")
		t.Fatalf("%v\n%s", rec, b)
	}
	if s := setupsOf(evs); s != "started completed" {
		t.Errorf("setup: %q", s)
	}

	rec, evs = in.turn(agent, "Fetch https://example.com/ with Python's urllib, once. Reply with only the word REACHED if you got the page, or the word REFUSED if you couldn't.")
	if text := finalTextOf(evs); rec["status"] != "completed" || !strings.Contains(text, "REFUSED") || !strings.Contains(refusedHosts(evs), "example.com") {
		t.Errorf("%v %q, refused hosts: %q", rec["status"], text, refusedHosts(evs))
	}
}

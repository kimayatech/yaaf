package e2e_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestE2E_CLI_DeveloperWorkflow compiles the real yaaf CLI binary and drives
// init, push (create + version bump), agents, chat, promote, eval (pass & fail
// threshold gating), and logs against a live control plane.
func TestE2E_CLI_DeveloperWorkflow(t *testing.T) {
	env := setupTestEnv(t)
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()
	binPath := filepath.Join(workDir, "yaaf")

	build := exec.Command("go", "build", "-buildvcs=false", "-o", binPath, "./cli/cmd/yaaf")
	build.Dir = repoRoot
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build yaaf CLI failed: %v\n%s", err, string(out))
	}

	runCLI := func(wantOK bool, args ...string) string {
		t.Helper()
		cmd := exec.Command(binPath, args...)
		cmd.Dir = workDir
		cmd.Env = append(os.Environ(), "YAAF_URL="+env.cpSrv.URL)
		out, err := cmd.CombinedOutput()
		if wantOK && err != nil {
			t.Fatalf("yaaf %v failed: %v\n%s", args, err, string(out))
		}
		if !wantOK && err == nil {
			t.Fatalf("expected yaaf %v to fail, but exited 0:\n%s", args, string(out))
		}
		return string(out)
	}

	// 1. yaaf init with flags AFTER the positional name.
	specFile := filepath.Join(workDir, "cli-bot.json")
	out := runCLI(true, "init", "cli-demo-bot", "-harness", "demo", "-o", specFile)
	if !strings.Contains(out, "cli-bot.json") {
		t.Fatalf("unexpected init output: %s", out)
	}

	// 2. yaaf push creates v1 in dev and writes metadata.id back to the file.
	out = runCLI(true, "push", specFile)
	if !strings.Contains(out, "Created ") || !strings.Contains(out, "v1 in dev") {
		t.Fatalf("unexpected push create output: %s", out)
	}
	rawSpec, err := os.ReadFile(specFile)
	if err != nil {
		t.Fatal(err)
	}
	var specDoc map[string]any
	if err := json.Unmarshal(rawSpec, &specDoc); err != nil {
		t.Fatal(err)
	}
	agentID, _ := specDoc["metadata"].(map[string]any)["id"].(string)
	if agentID == "" {
		t.Fatalf("expected yaaf push to persist metadata.id into %s, got: %s", specFile, string(rawSpec))
	}

	// 3. yaaf agents lists the newly created agent.
	out = runCLI(true, "agents")
	if !strings.Contains(out, agentID) || !strings.Contains(out, "cli-demo-bot") {
		t.Fatalf("expected agent %s in yaaf agents output:\n%s", agentID, out)
	}

	// 4. yaaf chat streams a real demo reply.
	out = runCLI(true, "chat", agentID, "hello from cli e2e")
	if !strings.Contains(out, "hello from cli e2e") {
		t.Fatalf("expected echoed prompt in yaaf chat output:\n%s", out)
	}

	// 5. Second yaaf push publishes v2 to dev (since metadata.id is now in the file).
	out = runCLI(true, "push", specFile)
	if !strings.Contains(out, "Published ") || !strings.Contains(out, "v2") {
		t.Fatalf("unexpected second push output: %s", out)
	}

	// 6. yaaf promote promotes v2 to prod with a note.
	out = runCLI(true, "promote", agentID, "-env", "prod", "-note", "cli e2e release")
	if !strings.Contains(out, "prod") || !strings.Contains(out, "v2") {
		t.Fatalf("unexpected promote output: %s", out)
	}

	// 7. yaaf eval: passes with -min-pass 50, fails non-zero with -min-pass 100.
	casesFile := filepath.Join(workDir, "cases.json")
	casesJSON := `{"cases":[
		{"name":"pass-case","input":"alpha","expect":{"contains":["alpha"]}},
		{"name":"fail-case","input":"beta","expect":{"contains":["nonexistent-banana"]}}
	]}`
	if err := os.WriteFile(casesFile, []byte(casesJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	out = runCLI(true, "eval", agentID, casesFile, "-target", "env:prod", "-target", "env:dev", "-min-pass", "0.5")
	if !strings.Contains(out, "50%") {
		t.Fatalf("expected 50%% pass rate in yaaf eval output:\n%s", out)
	}
	out = runCLI(false, "eval", agentID, casesFile, "-min-pass", "1.0")
	if !strings.Contains(out, "below -min-pass") {
		t.Fatalf("expected threshold failure message in yaaf eval output:\n%s", out)
	}

	// 8. yaaf logs prints recent runs for the agent.
	out = runCLI(true, "logs", agentID, "-n", "5")
	if !strings.Contains(out, "completed") {
		t.Fatalf("expected completed run in yaaf logs output:\n%s", out)
	}
}

// TestE2E_PythonClient_AgainstLiveControlPlane exercises the stdlib Python SDK
// directly against a live Go control plane: agents, threads, empty thread_events,
// SSE chat, runs, webhooks + live Go HMAC signature verification, and evals.
func TestE2E_PythonClient_AgainstLiveControlPlane(t *testing.T) {
	pythonBin, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	env := setupTestEnv(t)
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}

	// Local receiver that captures the last signed webhook payload so Python can verify it.
	var mu sync.Mutex
	var lastSig string
	var lastBody string
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 0, 1024)
		buf := make([]byte, 1024)
		for {
			n, rerr := r.Body.Read(buf)
			b = append(b, buf[:n]...)
			if rerr != nil {
				break
			}
		}
		mu.Lock()
		lastSig = r.Header.Get("X-Yaaf-Signature")
		lastBody = string(b)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer hookSrv.Close()

	// Helper endpoint exposing the last captured signature/body to the Python subprocess.
	inspectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		sig, body := lastSig, lastBody
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"signature": sig, "body": body})
	}))
	defer inspectSrv.Close()

	pyScript := `
import json, os, urllib.request
from yaaf_ai import YaafClient, verify_webhook_signature

client = YaafClient(os.environ["YAAF_URL"])

# 1. Create and list agents (demo harness)
agent = client.create_agent({
    "metadata": {"name": "py-e2e-bot"},
    "instructions": {"system": "Be helpful."},
    "runtime": {"harness": "demo", "model": "demo"},
})
agent_id = agent["id"]
agents = client.list_agents()
assert any(a["id"] == agent_id for a in agents), f"agent {agent_id} not in list"

# 2. Empty thread_events must return a list (not None) and chat must stream
thr = client.create_thread(agent_id, end_user_id="py-user")
thread_id = thr["id"]
empty_events = client.thread_events(thread_id)
assert isinstance(empty_events, list) and len(empty_events) == 0, f"bad empty events: {empty_events!r}"

reply = client.chat(thread_id, "hello from python e2e")
assert isinstance(reply, str) and "hello from python e2e" in reply, f"unexpected chat reply: {reply!r}"

# 3. Direct run + wait_for_run
run = client.create_run(agent_id, "direct run prompt", end_user_id="py-user")
run_id = run.get("id") or run.get("runId")
assert run_id, f"missing run id: {run!r}"
done = client.wait_for_run(run_id, timeout=20.0)
assert done["status"] == "completed", f"unexpected run status: {done!r}"

# 4. Webhook create + test + verify_webhook_signature on real Go-signed delivery + delete
created_hook = client.create_webhook(os.environ["HOOK_URL"], events=["run.completed"])
hook_id = created_hook["webhook"]["id"]
secret = created_hook["secret"]
assert secret.startswith("whsec_"), f"bad secret: {secret!r}"
try:
    client.test_webhook(hook_id)
    with urllib.request.urlopen(os.environ["INSPECT_URL"], timeout=5) as resp:
        captured = json.loads(resp.read().decode("utf-8"))
    assert verify_webhook_signature(captured["body"].encode("utf-8"), captured["signature"], secret), (
        f"Go-signed webhook failed Python verification: sig={captured['signature']!r}"
    )
    assert not verify_webhook_signature(captured["body"].encode("utf-8"), captured["signature"], "whsec_wrong")
finally:
    client.delete_webhook(hook_id)

# 5. Eval create + wait_for_eval
ev = client.create_eval(
    agent_id,
    cases=[{"name": "echo", "input": "ping-python", "expect": {"contains": ["ping-python"]}}],
    name="py-e2e-eval",
)
ev_done = client.wait_for_eval(ev["id"], timeout=20.0)
assert ev_done["status"] == "completed", f"eval failed: {ev_done!r}"
assert ev_done["summary"][0]["passRate"] == 1.0, f"unexpected pass rate: {ev_done!r}"
print("PYTHON_E2E_OK")
`

	cmd := exec.Command(pythonBin, "-c", pyScript)
	cmd.Env = append(os.Environ(),
		"PYTHONPATH="+filepath.Join(repoRoot, "clients", "python"),
		"YAAF_URL="+env.cpSrv.URL,
		"HOOK_URL="+hookSrv.URL,
		"INSPECT_URL="+inspectSrv.URL,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Python client E2E failed: %v\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "PYTHON_E2E_OK") {
		t.Fatalf("expected PYTHON_E2E_OK marker, got:\n%s", string(out))
	}
}

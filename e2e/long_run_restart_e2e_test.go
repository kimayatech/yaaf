package e2e_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/e2e/simulators"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// Long-running runs while the control plane, the agent plane and sandboxes are killed.
// Everything runs in processes of its own, so that a kill leaves nothing behind.

func longEnv(sims *simulators.Bundle, extra ...string) []string {
	return append([]string{
		"ANTHROPIC_BASE_URL=" + sims.AnthropicBaseURL(), "ANTHROPIC_API_KEY=sk-ant-test",
		"YAAF_ALLOW_PROCESS_BASH=1", "YAAF_INSTANCE_TIMEOUT_SECONDS=3",
	}, extra...)
}

func (in *instance) longAgent(cluster string) string {
	return in.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "long"},
		Instructions: spec.InstructionsSpec{System: "You are a test agent."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6", LongRunning: true, ClusterID: cluster},
		Tools:        spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{Workspace: spec.WorkspacePolicy{Enabled: true, Bash: true}}},
		Policies:     spec.PoliciesSpec{Approvals: spec.ApprovalPolicy{RequireApprovalFor: []string{"workspace_write_file"}}},
	}, http.StatusCreated)["id"].(string)
}

func (in *instance) startLong(agent, prompt string) (thread, run string) {
	thread = in.postJSON("/v1/threads", map[string]any{"agentId": agent, "endUserId": "carol"}, http.StatusCreated)["id"].(string)
	return thread, in.postJSON("/v1/threads/"+thread+"/messages", map[string]any{"content": prompt}, http.StatusAccepted)["runId"].(string)
}

func (in *instance) runEvents(run string) []protocol.CanonicalEvent {
	in.t.Helper()
	code, _, raw := doJSONWithHeaders(in.t, http.MethodGet, in.cpSrv.URL+"/v1/runs/"+run+"/events", nil, nil)
	var out struct {
		Events []protocol.CanonicalEvent `json:"events"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || code != http.StatusOK {
		in.t.Fatalf("events of %s: %d %s", run, code, raw)
	}
	return out.Events
}

func countEvents(evs []protocol.CanonicalEvent, typ string) (n int) {
	for _, ev := range evs {
		if ev.Type == typ {
			n++
		}
	}
	return n
}

// waitEvents waits until the run has n events of a type, and returns the last.
func (in *instance) waitEvents(run, typ string, n int) protocol.CanonicalEvent {
	in.t.Helper()
	for deadline := time.Now().Add(40 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		evs, seen := in.runEvents(run), 0
		for _, ev := range evs {
			if ev.Type == typ {
				if seen++; seen == n {
					return ev
				}
			}
			if ev.Type == protocol.EventRunFailed {
				in.t.Fatalf("the run failed: %v", ev.Payload)
			}
		}
		if time.Now().After(deadline) {
			b, _ := json.MarshalIndent(evs, "", " ")
			in.t.Fatalf("no %s: %s", typ, b)
		}
	}
}

func (in *instance) say(run, id, text string) (int, string) {
	code, _, raw := doJSONWithHeaders(in.t, http.MethodPost, in.cpSrv.URL+"/v1/runs/"+run+"/messages", nil, map[string]any{"content": text, "messageId": id})
	return code, string(raw)
}

// finished checks a run that did all its steps, once.
func (in *instance) finished(run, want string, resumed int) {
	in.t.Helper()
	in.waitEvents(run, protocol.EventRunCompleted, 1)
	evs := in.runEvents(run)
	rec := waitRunTerminal(in.t, in.testEnv, run)
	dump, _ := json.MarshalIndent(evs, "", " ")
	if text := finalTextOf(evs); rec["status"] != "completed" || !strings.Contains(text, want) {
		in.t.Errorf("%v %q, want %q\n%s", rec["status"], text, want, dump)
	}
	for typ, n := range map[string]int{protocol.EventRunStarted: 1, protocol.EventRunCompleted: 1, protocol.EventRunFailed: 0, protocol.EventRunResumed: resumed} {
		if got := countEvents(evs, typ); got != n {
			in.t.Errorf("%d %s, want %d\n%s", got, typ, n, dump)
		}
	}
	if in.t.Failed() {
		in.t.FailNow()
	}
}

func (in *instance) kill(sig syscall.Signal, within time.Duration) {
	in.t.Helper()
	if err := in.cmd.Process.Signal(sig); err != nil {
		in.t.Fatal(err)
	}
	select {
	case <-in.exit:
	case <-time.After(within):
		in.t.Fatalf("still running %s after %s", within, sig)
	}
}

func threadFile(dataDir, thread, name string) string {
	b, err := os.ReadFile(filepath.Join(dataDir, "workspaces", thread, "files", name))
	if err != nil {
		return err.Error()
	}
	return string(b)
}

// checksTokens gives the control plane a shared secret, which no cluster here has. So it
// refuses whoever has no valid join token, as it does with sign-in on.
const checksTokens = "YAAF_CLUSTER_TOKEN=somebody-elses"

const (
	// settle is how long Claude Code may take to write its last step down.
	settle = 500 * time.Millisecond

	fourSteps = "do steps: echo one >> log ;; echo two >> log ;; [ -e third ] || { touch third; sleep 300; }; echo three >> log ;; echo four >> log ;; end"
	fourLines = "one\ntwo\nthree\nfour\n"
)

// The server has the agents too, as after `yaaf dev` or in the all-in-one image.
func TestE2E_LongRunSurvivesTheServer(t *testing.T) {
	t.Parallel()
	bin := buildBinary(t, "../control-plane/cmd/yaaf-controlplane")
	sims := simulators.Start()
	defer sims.Close()
	addr, dir := freeAddr(t), tempDataDir(t)
	start := func() *instance { return startInstanceOn(t, bin, addr, dir, sims, longEnv(sims)...) }
	in := start()
	agent := in.longAgent("")

	for _, sig := range []syscall.Signal{syscall.SIGKILL, syscall.SIGTERM} {
		thread, run := in.startLong(agent, fourSteps)
		in.waitEvents(run, protocol.EventToolCallStarted, 3)
		if code, raw := in.say(run, "m1", "the word is KEPT"); code != http.StatusAccepted {
			t.Fatalf("message: %d %s", code, raw)
		}
		time.Sleep(settle)
		in.kill(sig, 40*time.Second)
		in = start()
		in.finished(run, "Did 4 steps. KEPT", 1)
		if got := threadFile(dir, thread, "log"); got != fourLines {
			t.Fatalf("%s: log = %q", sig, got)
		}
		// Sent again, because the first answer was lost with the server.
		if code, raw := in.say(run, "m1", "the word is KEPT"); code != http.StatusConflict || !strings.Contains(raw, "run_ended") {
			t.Fatalf("message to a run that is over: %d %s", code, raw)
		}
		if n := countEvents(in.runEvents(run), protocol.EventUserMessage); n != 1 {
			t.Fatalf("%d messages", n)
		}
	}

	// A request for approval is closed, and the next sandbox asks again.
	thread, run := in.startLong(agent, "do steps: write approved ;; end")
	first := in.waitEvents(run, protocol.EventApprovalRequired, 1).Payload["callId"].(string)
	in.kill(syscall.SIGKILL, time.Second)
	in = start()
	second := in.waitEvents(run, protocol.EventApprovalRequired, 2).Payload["callId"].(string)
	if ev := in.waitEvents(run, protocol.EventApprovalResolved, 1); ev.Payload["callId"] != first || ev.Payload["approved"] != false {
		t.Fatalf("the first request: %v", ev.Payload)
	}
	in.postJSON("/v1/runs/"+run+"/approvals/"+second, map[string]any{"approved": true}, http.StatusOK)
	in.finished(run, "Did 1 steps.", 1)
	if got := threadFile(dir, thread, "approved"); got != "approved" {
		t.Fatalf("approved = %q", got)
	}

	// Stopping works after a restart, and a second restart doesn't bring the run back.
	_, run = in.startLong(agent, fourSteps)
	in.waitEvents(run, protocol.EventToolCallStarted, 3)
	in.kill(syscall.SIGKILL, time.Second)
	in = start()
	in.waitEvents(run, protocol.EventRunResumed, 1)
	in.postJSON("/v1/runs/"+run+"/cancel", nil, http.StatusOK)
	in.kill(syscall.SIGTERM, 40*time.Second)
	in = start()
	if code, _, raw := doJSONWithHeaders(t, http.MethodGet, in.cpSrv.URL+"/v1/runs/"+run, nil, nil); code != http.StatusOK || !strings.Contains(string(raw), `"cancelled"`) {
		t.Fatalf("%d %s", code, raw)
	}
}

// plane is an agent plane that dials out to a control plane.
type plane struct {
	t        *testing.T
	bin, url string
	dir      string
	env      []string
	args     []string
	cmd      *exec.Cmd
	log      *os.File
}

func newPlane(t *testing.T, controlPlane, token string, sims *simulators.Bundle) *plane {
	t.Helper()
	p := &plane{t: t, bin: buildBinary(t, "../runtime/cmd/yaaf-dataplane"), url: controlPlane, dir: tempDataDir(t)}
	var err error
	if p.log, err = os.Create(filepath.Join(t.TempDir(), "plane.log")); err != nil {
		t.Fatal(err)
	}
	p.env = longEnv(sims, "PATH="+os.Getenv("PATH"), "HOME="+t.TempDir(), "YAAF_CLUSTER_TOKEN="+token, "YAAF_ALLOW_PRIVATE_PROVIDER_URLS=1")
	t.Cleanup(func() {
		p.kill(syscall.SIGKILL)
		p.log.Close()
		if t.Failed() {
			raw, _ := os.ReadFile(p.log.Name())
			t.Logf("log of the agent plane:\n%s", raw)
		}
	})
	return p
}

func (p *plane) start() {
	p.t.Helper()
	p.cmd = exec.Command(p.bin, append([]string{"-control-plane", p.url, "-cluster-id", "vpc", "-data-dir", p.dir, "-repo-root", ".."}, p.args...)...)
	p.cmd.Stdout, p.cmd.Stderr, p.cmd.Env = p.log, p.log, p.env
	if err := p.cmd.Start(); err != nil {
		p.t.Fatal(err)
	}
}

func (p *plane) kill(sig syscall.Signal) {
	if p.cmd != nil {
		_ = p.cmd.Process.Signal(sig)
		_ = p.cmd.Wait()
		p.cmd = nil
	}
}

func (in *instance) join(url string) (token string) {
	joined := in.postJSON("/v1/fleet/clusters", map[string]any{
		"name": "vpc", "clusterId": "vpc", "target": "kubernetes", "mode": "guided", "controlPlaneUrl": url,
	}, http.StatusCreated)
	token, _ = joined["joinToken"].(string)
	return token
}

func (in *instance) waitCluster(want string) {
	in.t.Helper()
	var raw []byte
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		_, _, raw = doJSONWithHeaders(in.t, http.MethodGet, in.cpSrv.URL+"/v1/fleet/clusters", nil, nil)
		var out struct {
			Clusters []struct{ ID, Status string }
		}
		_ = json.Unmarshal(raw, &out)
		for _, c := range out.Clusters {
			if c.ID == "vpc" && c.Status == want {
				return
			}
		}
	}
	in.t.Fatalf("the cluster isn't %s: %s", want, raw)
}

// waitFile waits until a file begins with want.
func waitFile(t *testing.T, dir, thread, name, want string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !strings.HasPrefix(threadFile(dir, thread, name), want); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s = %q, want %q", name, threadFile(dir, thread, name), want)
		}
	}
}

// The agents run on a connected cluster, which outlives the control plane.
func TestE2E_LongRunOnAConnectedCluster(t *testing.T) {
	t.Parallel()
	bin := buildBinary(t, "../control-plane/cmd/yaaf-controlplane")
	sims := simulators.Start()
	defer sims.Close()
	addr, dir := freeAddr(t), tempDataDir(t)
	start := func() *instance { return startInstanceOn(t, bin, addr, dir, sims, longEnv(sims, checksTokens)...) }
	in := start()
	p := newPlane(t, "http://"+addr, in.join("http://"+addr), sims)
	p.start()
	in.waitCluster("online")
	agent := in.longAgent("vpc")

	// The control plane goes while a command runs. The command ends meanwhile, and the
	// same sandbox goes on.
	for _, sig := range []syscall.Signal{syscall.SIGKILL, syscall.SIGTERM} {
		thread, run := in.startLong(agent, "do steps: echo one >> log ;; sleep 3; echo two >> log ;; echo three >> log ;; end")
		in.waitEvents(run, protocol.EventToolCallStarted, 2)
		if code, raw := in.say(run, "m1", "the word is KEPT"); code != http.StatusAccepted {
			t.Fatalf("message: %d %s", code, raw)
		}
		in.kill(sig, 15*time.Second)
		waitFile(t, p.dir, thread, "log", "one\ntwo\n")
		time.Sleep(time.Second)
		in = start()
		in.finished(run, "Did 3 steps. KEPT", 0)
		in.waitCluster("online")
		if got := threadFile(p.dir, thread, "log"); got != "one\ntwo\nthree\n" {
			t.Fatalf("log = %q", got)
		}
	}

	// It goes while a person is asked. The request stays open.
	for _, sig := range []syscall.Signal{syscall.SIGKILL, syscall.SIGTERM} {
		thread, run := in.startLong(agent, "do steps: write approved ;; end")
		call := in.waitEvents(run, protocol.EventApprovalRequired, 1).Payload["callId"].(string)
		in.kill(sig, 15*time.Second)
		if sig == syscall.SIGKILL {
			time.Sleep(35 * time.Second) // longer than a normal run would wait
		}
		in = start()
		in.waitCluster("online")
		approved := 0
		for deadline := time.Now().Add(15 * time.Second); approved != http.StatusOK && time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
			approved, _, _ = doJSONWithHeaders(t, http.MethodPost, in.cpSrv.URL+"/v1/runs/"+run+"/approvals/"+call, nil, map[string]any{"approved": true})
		}
		in.finished(run, "Did 1 steps.", 0)
		if got := threadFile(p.dir, thread, "approved"); got != "approved" || countEvents(in.runEvents(run), protocol.EventApprovalRequired) != 1 {
			t.Fatalf("approved = %q", got)
		}
	}

	// The agent plane goes, and then both.
	for i, sig := range []syscall.Signal{syscall.SIGKILL, syscall.SIGTERM, syscall.SIGKILL} {
		thread, run := in.startLong(agent, fourSteps)
		in.waitEvents(run, protocol.EventToolCallStarted, 3)
		time.Sleep(settle)
		p.kill(sig)
		if i == 2 {
			in.kill(sig, time.Second)
			in = start()
		}
		p.start()
		in.finished(run, "Did 4 steps.", 1)
		if got := threadFile(p.dir, thread, "log"); got != fourLines {
			t.Fatalf("log = %q", got)
		}
		in.waitCluster("online")
	}

	// A run that was stopped while the cluster was away doesn't come back.
	_, run := in.startLong(agent, fourSteps)
	in.waitEvents(run, protocol.EventToolCallStarted, 3)
	p.kill(syscall.SIGKILL)
	in.postJSON("/v1/runs/"+run+"/cancel", nil, http.StatusOK)
	p.start()
	in.waitCluster("online")
	time.Sleep(4 * time.Second)
	if evs := in.runEvents(run); countEvents(evs, protocol.EventRunResumed) != 0 || countEvents(evs, protocol.EventRunCancelled) != 1 {
		t.Fatalf("%+v", evs)
	}
}

// Two instances share the runs. The one that has a run dies, and the other goes on with it.
func TestE2E_LongRunMovesToAnotherInstance(t *testing.T) {
	t.Parallel()
	pgURL, redisAddr := os.Getenv("YAAF_TEST_DATABASE_URL"), os.Getenv("YAAF_TEST_REDIS_ADDR")
	if pgURL == "" || redisAddr == "" {
		t.Skip("set YAAF_TEST_DATABASE_URL (Postgres with pgvector) and YAAF_TEST_REDIS_ADDR")
	}
	bin := buildBinary(t, "../control-plane/cmd/yaaf-controlplane")
	sims := simulators.Start()
	defer sims.Close()
	addrA, addrB := freeAddr(t), freeAddr(t)
	// The cluster reaches whichever instance answers, like behind a load balancer.
	var turn atomic.Int64
	front := httptest.NewServer(readBodyFirst(&httputil.ReverseProxy{FlushInterval: -1, Rewrite: func(r *httputil.ProxyRequest) {
		addrs := []string{addrA, addrB}
		first := int(turn.Add(1))
		to := addrs[first%2]
		if resp, err := http.Get("http://" + to + "/healthz"); err != nil {
			to = addrs[(first+1)%2]
		} else {
			resp.Body.Close()
		}
		r.SetURL(&url.URL{Scheme: "http", Host: to})
	}}))
	t.Cleanup(front.Close)
	env := longEnv(sims, checksTokens, "YAAF_DATABASE_URL="+testDatabase(t, pgURL), "YAAF_REDIS_ADDR="+redisAddr, "YAAF_CHECKPOINT_INTERVAL=1s")
	b := startInstance(t, bin, addrB, sims, env...)
	a := startInstance(t, bin, addrA, sims, env...)
	p := newPlane(t, front.URL, b.join(front.URL), sims)
	p.start()
	a.waitCluster("online")
	b.waitCluster("online")

	for _, cluster := range []string{"vpc", ""} {
		agent := b.longAgent(cluster)
		for _, sig := range []syscall.Signal{syscall.SIGKILL, syscall.SIGTERM} {
			prompt, final, resumed := "do steps: echo one >> log ;; sleep 3; echo two >> log ;; echo three >> log ;; end", "Did 3 steps. VIAB", 0
			if cluster == "" {
				prompt, final, resumed = fourSteps, "Did 4 steps. VIAB", 1
			}
			thread, run := a.startLong(agent, prompt)
			b.waitEvents(run, protocol.EventToolCallStarted, 2)
			if code, raw := b.say(run, "m1", "the word is VIAB"); code != http.StatusAccepted {
				t.Fatalf("message through the other instance: %d %s", code, raw)
			}
			if cluster == "" {
				b.waitEvents(run, protocol.EventToolCallStarted, 3)
				time.Sleep(4 * time.Second) // the files go to Postgres every other second
			}
			time.Sleep(settle)
			a.kill(sig, 40*time.Second)
			b.finished(run, final, resumed)
			// The next message finds the thread as it was, with what the user said.
			next := b.postJSON("/v1/threads/"+thread+"/messages", map[string]any{"content": "the word is NEXT"}, http.StatusAccepted)["runId"].(string)
			b.finished(next, final+" NEXT", 0)
			a = startInstance(t, bin, addrA, sims, env...)
			a.waitCluster("online")
		}
	}
}

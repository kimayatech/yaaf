package e2e_test

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/e2e"
	"github.com/kimayatech/yaaf/e2e/simulators"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// haul is one run on a connected cluster with real sandboxes, during which each part is
// killed once: the sandbox, the control plane and the agent plane.
type haul struct {
	driver  string // docker or kubernetes
	harness string
	model   string
	env     []string // for both planes, instead of those for the simulators
	prompt  string
	say     string // to the agent, while it works
	steps   int    // how many it does, each of which adds the line "batch N" to log
	want    string // in its reply
	took    time.Duration
	slack   time.Duration    // that it may take longer than usual
	fills   bool             // it needs more than the model's context
	kills   [3]time.Duration // after the start
}

func (h haul) run(t *testing.T) {
	if h.driver == "docker" {
		if err := e2e.BuildSandboxBin(); err != nil {
			t.Fatal(err)
		}
	}
	var planeEnv []string
	killSandbox := func(run string) error { return exec.Command("docker", "kill", "yaaf-run-"+run).Run() }
	if h.driver == "kubernetes" {
		kubeCtx, ns := os.Getenv("YAAF_KUBECTL_CONTEXT"), cmp.Or(os.Getenv("YAAF_SANDBOX_NAMESPACE"), "yaaf-sandboxes")
		cluster, kind := strings.CutPrefix(kubeCtx, "kind-")
		if !kind {
			t.Skip("needs a kind cluster, whose sandboxes can be killed")
		}
		if exec.Command("kubectl", "--context", kubeCtx, "get", "namespace", ns).Run() != nil {
			if out, err := exec.Command("kubectl", "--context", kubeCtx, "create", "namespace", ns).CombinedOutput(); err != nil {
				t.Fatalf("create namespace: %v\n%s", err, out)
			}
		}
		planeEnv = []string{
			"YAAF_KUBECTL_CONTEXT=" + kubeCtx, "YAAF_SANDBOX_NAMESPACE=" + ns, "YAAF_SANDBOX_IMAGE_PULL_POLICY=IfNotPresent",
			"YAAF_PROXY_ADVERTISE_HOST=" + os.Getenv("YAAF_PROXY_ADVERTISE_HOST"), "YAAF_PROXY_LISTEN_HOST=0.0.0.0",
			"KUBECONFIG=" + cmp.Or(os.Getenv("KUBECONFIG"), filepath.Join(os.Getenv("HOME"), ".kube", "config")),
		}
		killSandbox = func(string) error {
			return exec.Command("docker", "exec", cluster+"-control-plane", "pkill", "-KILL", "-f", "^/yaaf/bin/yaaf-sandbox").Run()
		}
	}
	planeEnv = append(planeEnv, "YAAF_CHECKPOINT_INTERVAL=10s")
	for _, name := range []string{"CLAUDE", "OPENAI", "PI", "PYTHON"} {
		planeEnv = append(planeEnv, "YAAF_SANDBOX_IMAGE_"+name+"="+os.Getenv("YAAF_SANDBOX_IMAGE_"+name))
	}

	bin := buildBinary(t, "../control-plane/cmd/yaaf-controlplane")
	sims := simulators.Start()
	defer sims.Close()
	addr, dir := freeAddr(t), tempDataDir(t)
	env := append(longEnv(sims, checksTokens), h.env...)
	start := func() *instance { return startInstanceOn(t, bin, addr, dir, sims, env...) }
	in := start()
	p := newPlane(t, "http://"+addr, in.join("http://"+addr), sims)
	p.args = []string{"-driver", h.driver}
	p.env = append(append(p.env, planeEnv...), h.env...)
	p.start()
	in.waitCluster("online")

	agent := in.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "long-haul"},
		Instructions: spec.InstructionsSpec{System: "You carry out long batch jobs exactly as asked."},
		Runtime:      spec.RuntimeSpec{Harness: h.harness, Model: h.model, LongRunning: true, ClusterID: "vpc"},
		Tools:        spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{Workspace: spec.WorkspacePolicy{Enabled: true, Bash: true}}},
	}, http.StatusCreated)["id"].(string)
	thread, run := in.startLong(agent, h.prompt)
	began := time.Now()
	at := func(d time.Duration, what string) {
		t.Helper()
		for time.Since(began) < d {
			if rec := in.record(run); rec["status"] != "running" {
				t.Fatalf("before %s, after %s: %v", what, time.Since(began), rec)
			}
			time.Sleep(min(5*time.Second, time.Until(began.Add(d))))
		}
		t.Logf("%s: %s", time.Since(began).Round(time.Second), what)
	}

	at(h.kills[0], "killing the sandbox")
	if err := killSandbox(run); err != nil {
		t.Fatal(err)
	}
	at(h.kills[0]+(h.kills[1]-h.kills[0])/2, "a message from the user")
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Second) {
		code, raw := in.say(run, "m1", h.say)
		if code == http.StatusAccepted {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("message: %d %s", code, raw)
		}
	}
	at(h.kills[1], "killing the control plane")
	in.kill(syscall.SIGKILL, time.Second)
	time.Sleep(min(40*time.Second, h.took/10))
	in = start()
	at(h.kills[2], "killing the agent plane")
	p.kill(syscall.SIGKILL)
	time.Sleep(5 * time.Second)
	p.start()

	var rec map[string]any
	for deadline := began.Add(h.took + h.took/2 + 3*time.Minute + h.slack); ; time.Sleep(2 * time.Second) {
		if rec = in.record(run); rec["status"] != "running" {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("it still runs after %s", time.Since(began))
		}
	}
	took := time.Since(began).Round(time.Second)
	evs := in.runEvents(run)
	t.Logf("%s after %s: %v input and %v output tokens, about $%v\n%s", rec["status"], took, rec["inputTokens"], rec["outputTokens"], rec["costUsd"], finalTextOf(evs))
	if rec["status"] != "completed" {
		t.Fatalf("%v", rec)
	}
	for typ, n := range map[string]int{protocol.EventRunStarted: 1, protocol.EventRunCompleted: 1, protocol.EventRunFailed: 0, protocol.EventRunResumed: 2, protocol.EventUserMessage: 1} {
		if got := countEvents(evs, typ); got != n {
			t.Errorf("%d %s, want %d", got, typ, n)
		}
	}
	if took < h.took {
		t.Errorf("it took only %s, not %s", took, h.took)
	}
	if text := finalTextOf(evs); !strings.Contains(text, h.want) {
		t.Errorf("the message was ignored: %q", text)
	}
	peak, shortened, lost, sizes := contextOf(evs)
	t.Logf("the largest model call had %d tokens, and the context was shortened %d times. All in thousands, with | for a kill:%s", peak, shortened, sizes)
	if lost > 0 {
		t.Errorf("the conversation was lost in %d kills", lost)
	}
	if h.fills && shortened == 0 {
		t.Error("it all fitted into the model's context, so this tested nothing new: run it for longer")
	}
	done := map[string]int{}
	log := threadFile(p.dir, thread, "log")
	for line := range strings.Lines(log) {
		done[strings.TrimSpace(line)]++
	}
	again := 0
	for i := range h.steps {
		n := done[fmt.Sprintf("batch %d", i+1)]
		if n == 0 {
			t.Errorf("batch %d is missing", i+1)
		}
		again += max(0, n-1)
	}
	// A step can be done twice when its sandbox is killed between it and its answer.
	if again > 2 || t.Failed() {
		t.Errorf("%d batches were done again:\n%s", again, log)
	}
	t.Logf("%d batches, %d of them done twice", h.steps, again)
}

// contextOf reads a run's model calls: the size of the largest, how often the context was
// shortened, and how often it was lost in a kill. Either way the next three calls stay under half
// of a large one, since a single small call can be one that the harness makes on the side.
func contextOf(evs []protocol.CanonicalEvent) (peak, shortened, lost int, sizes string) {
	top, small, killed := 0, 0, false
	for _, ev := range evs {
		if ev.Type == protocol.EventRunResumed {
			killed = small == 0 // else it had become small before
			sizes += " |"
		}
		size, _ := ev.Payload["inputTokens"].(float64)
		if ev.Type != protocol.EventUsageMetrics || size == 0 {
			continue
		}
		sizes += fmt.Sprintf(" %.0f", size/1000)
		if peak = max(peak, int(size)); int(size) >= top/2 {
			top, small, killed = max(top, int(size)), 0, false
		} else if small++; small == 3 && top > 50_000 {
			if killed {
				lost++
			} else {
				shortened++
			}
			top, small, killed = int(size), 0, false
		}
	}
	return peak, shortened, lost, sizes
}

func TestContextOf(t *testing.T) {
	for name, tc := range map[string]struct {
		sizes                 []int // 0 is a kill
		peak, shortened, lost int
	}{
		"grows":               {[]int{10_000, 60_000, 100_000, 150_000}, 150_000, 0, 0},
		"a small call":        {[]int{60_000, 100_000, 900, 150_000}, 150_000, 0, 0},
		"shortened":           {[]int{60_000, 160_000, 20_000, 40_000, 60_000, 150_000, 20_000, 30_000, 40_000}, 160_000, 2, 0},
		"killed":              {[]int{60_000, 160_000, 0, 170_000, 180_000, 190_000}, 190_000, 0, 0},
		"lost":                {[]int{60_000, 160_000, 0, 15_000, 30_000, 45_000, 60_000}, 160_000, 0, 1},
		"shortened, killed":   {[]int{60_000, 160_000, 20_000, 0, 30_000, 40_000, 60_000}, 160_000, 1, 0},
		"killed, a side call": {[]int{60_000, 160_000, 0, 900, 170_000, 20_000, 30_000, 40_000}, 170_000, 1, 0},
	} {
		var evs []protocol.CanonicalEvent
		for _, n := range tc.sizes {
			ev := protocol.CanonicalEvent{Type: protocol.EventUsageMetrics, Payload: map[string]any{"inputTokens": float64(n)}}
			if n == 0 {
				ev = protocol.CanonicalEvent{Type: protocol.EventRunResumed}
			}
			evs = append(evs, ev)
		}
		if peak, n, lost, sizes := contextOf(evs); peak != tc.peak || n != tc.shortened || lost != tc.lost {
			t.Errorf("%s: %d, %d times, lost %d times:%s", name, peak, n, lost, sizes)
		}
	}
}

func (in *instance) record(run string) (rec map[string]any) {
	in.t.Helper()
	code, _, raw := doJSONWithHeaders(in.t, http.MethodGet, in.cpSrv.URL+"/v1/runs/"+run, nil, nil)
	if err := json.Unmarshal(raw, &rec); err != nil || code != http.StatusOK {
		in.t.Fatalf("run %s: %d %s", run, code, raw)
	}
	return rec
}

// A minute and a half with a simulated model.
func simulatedHaul(driver string) haul {
	h := haul{driver: driver, harness: spec.HarnessClaudeAgentSDK, model: "claude-sonnet-4-6", steps: 18, say: "the word is HERON", want: "HERON", took: 85 * time.Second}
	var steps []string
	for i := range h.steps {
		steps = append(steps, fmt.Sprintf("sleep 5; echo batch %d >> log", i+1))
	}
	h.prompt = "do steps: " + strings.Join(steps, " ;; ") + " ;; end"
	h.kills = [3]time.Duration{22 * time.Second, 42 * time.Second, 65 * time.Second}
	return h
}

func TestE2E_LongHaulOnDocker(t *testing.T) {
	if os.Getenv("YAAF_DOCKER_E2E") != "1" {
		t.Skip("set YAAF_DOCKER_E2E=1 with a running Docker daemon to run this test")
	}
	simulatedHaul("docker").run(t)
}

func TestE2E_LongHaulOnKubernetes(t *testing.T) {
	if os.Getenv("YAAF_K8S_E2E") != "1" {
		t.Skip("set YAAF_K8S_E2E=1 with a running kind cluster to run this test")
	}
	simulatedHaul("kubernetes").run(t)
}

// The same with a real model, for as many minutes as YAAF_LIVE_LONG_MINUTES says, on the
// driver that YAAF_LIVE_LONG_DRIVER names. With YAAF_LIVE_LONG_FILL=1 the commands print so much
// that 20 minutes of them don't fit into a context of 200,000 tokens.
func TestE2E_LiveLongRun(t *testing.T) {
	requireLive(t)
	minutes, _ := strconv.Atoi(os.Getenv("YAAF_LIVE_LONG_MINUTES"))
	if minutes < 5 {
		t.Skip("set YAAF_LIVE_LONG_MINUTES to 5 or more")
	}
	live := map[string]func(*testing.T) liveHarness{
		"": liveClaude, "claude": liveClaude, "openai": liveOpenAI, "pi": livePi,
		"python": func(t *testing.T) liveHarness {
			return liveHarness{harness: spec.HarnessGoogleADK, model: livePi(t).model, env: map[string]string{"GEMINI_API_KEY": livePi(t).env["PI_API_KEY"]}}
		},
	}[os.Getenv("YAAF_LIVE_LONG_HARNESS")](t)
	fills := os.Getenv("YAAF_LIVE_LONG_FILL") == "1"
	pause, output := 100, "" // seconds, and what a batch prints before its line
	if fills {
		// Once they are more than the model holds, the harness has to make room, and the agent
		// still has to know its orders.
		pause, output = 20, "head -c 20000 /dev/urandom | base64 -w 100; "
	}
	h := haul{
		driver: os.Getenv("YAAF_LIVE_LONG_DRIVER"), harness: live.harness, model: live.model,
		steps: minutes*60/pause + 1, took: time.Duration(minutes) * time.Minute, fills: fills,
		say: "One more thing: end your final reply with the word HERON.", want: "HERON",
		// Later ones win. An empty base URL means the provider's own.
		env: []string{"ANTHROPIC_BASE_URL=", "OPENAI_BASE_URL=", "GOOGLE_ADK_BASE_URL="},
	}
	for k, v := range live.env {
		h.env = append(h.env, k+"="+v)
	}
	if fills { // each model call reads much more
		h.slack = time.Duration(h.steps) * 10 * time.Second
	}
	h.kills = [3]time.Duration{h.took / 4, h.took / 2, h.took * 3 / 4}
	h.prompt = fmt.Sprintf(`Work through batches 1 to %d, in order. Each batch is a separate call of your shell tool with exactly this command, with N replaced by the batch's number:

sleep %d; %secho "batch N" >> log; tail -n 1 log

Wait for each command to end before you start the next one. Never put several batches into one command, never change the pause, and don't run anything in the background. If a command is interrupted or you aren't sure where you were, look at the end of the file log and go on with the first batch that isn't in it. Don't stop and don't ask questions before batch %d is in the file. Then reply with the number of batches in it.`, h.steps, pause, output, h.steps)
	h.run(t)
}

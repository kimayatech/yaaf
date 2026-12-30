package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/e2e/simulators"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/spec"
)

// longRunLab runs long-running turns on one agent plane.
type longRunLab struct {
	t       *testing.T
	dp      *dataplane.AgentPlane
	broker  *broker.Broker
	dataDir string
	thread  string
	agent   spec.AgentSpec

	mu     sync.Mutex
	events []protocol.CanonicalEvent
}

func newLongRunLab(t *testing.T, cfg dataplane.Config) *longRunLab {
	t.Helper()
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
	br := broker.New()
	cfg.AllowPrivateProviderOverrides = true
	cfg.ProviderEnv = map[string]string{"ANTHROPIC_BASE_URL": sims.AnthropicBaseURL(), "ANTHROPIC_API_KEY": "sk-ant-test"}
	cfg.MemoryStore, cfg.AuthBroker, cfg.ApprovalBroker = st, vault.New("long-e2e-vault-key", "http://127.0.0.1:8080"), br
	dp, err := dataplane.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dp.Close(context.Background()) })
	return &longRunLab{t: t, dp: dp, broker: br, dataDir: cfg.DataDir, thread: "thr_long", agent: spec.AgentSpec{
		Metadata:     spec.AgentMetadata{ID: "agt_long", Name: "long-test"},
		Instructions: spec.InstructionsSpec{System: "You are a test agent."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6", LongRunning: true},
		Tools:        spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{Workspace: spec.WorkspacePolicy{Enabled: true, Bash: true}}},
		Policies:     spec.PoliciesSpec{DefaultAction: "allow"},
	}}
}

// run works on a prompt. onEvent may be nil.
func (l *longRunLab) run(ctx context.Context, id, prompt string, onEvent func(protocol.CanonicalEvent)) (final string, err error) {
	start := time.Now()
	completed := 0
	err = l.dp.RunTurn(ctx, id, l.thread, "usr_long", l.agent, prompt, nil, func(ev protocol.CanonicalEvent) {
		l.mu.Lock()
		l.events = append(l.events, ev)
		l.mu.Unlock()
		if ev.Type == protocol.EventRunCompleted {
			completed++
			final, _ = ev.Payload["finalText"].(string)
		}
		if onEvent != nil {
			onEvent(ev)
		}
	})
	l.t.Logf("%s took %s: %q, %v", id, time.Since(start).Round(time.Millisecond), final, err)
	if err == nil && completed != 1 {
		l.t.Errorf("%s completed %d times", id, completed)
	}
	return final, err
}

func (l *longRunLab) count(typ string) (n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, ev := range l.events {
		if ev.Type == typ {
			n++
		}
	}
	return n
}

func (l *longRunLab) dump() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	b, _ := json.MarshalIndent(l.events, "", " ")
	return string(b)
}

func (l *longRunLab) file(name string) string {
	b, err := os.ReadFile(filepath.Join(l.dataDir, "workspaces", l.thread, "files", name))
	if err != nil {
		return err.Error()
	}
	return string(b)
}

// survivesALostSandbox kills the sandbox in the middle of a run. kill must not tell the
// agent plane.
func (l *longRunLab) survivesALostSandbox(settle time.Duration, kill func(runID string) error) {
	t := l.t
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	const id = "run_long_1"
	var once sync.Once
	steps := 0
	final, err := l.run(ctx, id, "do steps: echo one >> log ;; echo two >> log ;; [ -e third ] || { touch third; sleep 300; }; echo three >> log ;; echo four >> log ;; end", func(ev protocol.CanonicalEvent) {
		if ev.Type != protocol.EventToolCallStarted {
			return
		}
		if steps++; steps == 3 {
			once.Do(func() {
				time.AfterFunc(settle, func() {
					if err := kill(id); err != nil {
						t.Errorf("kill the sandbox: %v", err)
						cancel()
					}
				})
			})
		}
	})
	if err != nil || !strings.Contains(final, "Did 4 steps.") {
		t.Fatalf("%q, %v\n%s", final, err, l.dump())
	}
	// The session went on: no step was done twice.
	if got := l.file("log"); got != "one\ntwo\nthree\nfour\n" {
		t.Errorf("log = %q\n%s", got, l.dump())
	}
	if n := l.count(protocol.EventRunResumed); n != 1 {
		t.Errorf("resumed %d times", n)
	}
	// And so does the thread's next run.
	final, err = l.run(ctx, "run_long_2", "the word is NEXT", nil)
	if err != nil || !strings.Contains(final, "Did 4 steps. NEXT") {
		t.Errorf("the next run: %q, %v", final, err)
	}
}

func (l *longRunLab) getsMessages() {
	t := l.t
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	l.thread = "thr_messages"
	const id = "run_messages"
	if err := l.dp.SendMessage(id, "m0", "too early"); !errors.Is(err, dataplane.ErrNoSuchRun) {
		t.Errorf("before the run: %v", err)
	}
	send := func(mid, text string) {
		if err := l.dp.SendMessage(id, mid, text); err != nil {
			t.Errorf("message %s: %v", mid, err)
		}
	}
	n := 0
	final, err := l.run(ctx, id, "do steps: sleep 2; echo a ;; sleep 2; echo b ;; end", func(ev protocol.CanonicalEvent) {
		if ev.Type == protocol.EventToolCallStarted {
			if n++; n == 1 {
				go func() {
					send("m1", "the word is FIRST")
					send("m1", "the word is FIRST") // sent again
				}()
			}
			if n == 2 {
				go send("m2", "the word is SECOND")
			}
		}
	})
	if err != nil || !strings.Contains(final, "FIRST SECOND") {
		t.Fatalf("%q, %v\n%s", final, err, l.dump())
	}
	if n := l.count(protocol.EventUserMessage); n != 2 {
		t.Errorf("%d message events", n)
	}
	if err := l.dp.SendMessage(id, "m3", "too late"); !errors.Is(err, dataplane.ErrNoSuchRun) {
		t.Errorf("after the run: %v", err)
	}
}

func (l *longRunLab) stopsAtItsWorkingTime() {
	t := l.t
	t.Helper()
	l.thread = "thr_limit"
	l.agent.Policies.Budgets.SandboxTimeoutSec = 5
	start := time.Now()
	_, err := l.run(context.Background(), "run_limit", "do steps: echo kept > kept ;; true; sleep 100 ;; end", nil)
	if err == nil || !strings.Contains(err.Error(), "time limit") || time.Since(start) > time.Minute {
		t.Errorf("%v after %s\n%s", err, time.Since(start), l.dump())
	}
	if got := l.file("kept"); got != "kept\n" {
		t.Errorf("kept = %q", got)
	}
}

// The time that a tool call waits for a person doesn't count.
func (l *longRunLab) waitsForAPerson(wait time.Duration) {
	t := l.t
	t.Helper()
	l.thread = "thr_approval"
	l.agent.Policies.Budgets.SandboxTimeoutSec = 5
	l.agent.Policies.Approvals.RequireApprovalFor = []string{"workspace_write_file"}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	final, err := l.run(ctx, "run_approval", "do steps: write approved ;; end", func(ev protocol.CanonicalEvent) {
		if ev.Type == protocol.EventApprovalRequired {
			callID, _ := ev.Payload["callId"].(string)
			time.AfterFunc(wait, func() {
				if err := l.broker.ResolveApproval("run_approval", callID, true, "yes"); err != nil {
					t.Errorf("approve: %v", err)
				}
			})
		}
	})
	if err != nil || !strings.Contains(final, "Did 1 steps.") || l.file("approved") != "approved" {
		t.Errorf("%q, %v\n%s", final, err, l.dump())
	}
}

func TestE2E_LongRunOnTheProcessDriver(t *testing.T) {
	t.Setenv("YAAF_ALLOW_PROCESS_BASH", "1")
	l := newLongRunLab(t, dataplane.Config{DriverMode: "process"})
	l.survivesALostSandbox(500*time.Millisecond, func(string) error {
		out, err := exec.Command("pkill", "-KILL", "-P", fmt.Sprint(os.Getpid()), "node").CombinedOutput()
		if err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		return nil
	})
	l.getsMessages()
	l.stopsAtItsWorkingTime()
	l.waitsForAPerson(7 * time.Second)
}

func TestE2E_LongRunOnDocker(t *testing.T) {
	if os.Getenv("YAAF_DOCKER_E2E") != "1" {
		t.Skip("set YAAF_DOCKER_E2E=1 with a running Docker daemon to run this test")
	}
	l := newLongRunLab(t, dataplane.Config{DriverMode: "docker"})
	l.survivesALostSandbox(500*time.Millisecond, func(id string) error {
		return exec.Command("docker", "kill", "yaaf-run-"+id).Run()
	})
	l.getsMessages()
	l.stopsAtItsWorkingTime()
	l.waitsForAPerson(7 * time.Second)
}

func TestE2E_LongRunOnKubernetes(t *testing.T) {
	cfg, kubeCtx, ns := k8sConfig(t)
	t.Setenv("YAAF_CHECKPOINT_INTERVAL", "2s")
	l := newLongRunLab(t, cfg)
	l.survivesALostSandbox(6*time.Second, func(id string) error {
		if cluster, ok := strings.CutPrefix(kubeCtx, "kind-"); ok {
			// SIGKILL on the node: nothing in the pod gets to save anything.
			return exec.Command("docker", "exec", cluster+"-control-plane", "pkill", "-KILL", "-f", "^/yaaf/bin/yaaf-sandbox").Run()
		}
		pod := "yaaf-sbx-" + strings.ReplaceAll(id, "_", "-")
		return k8sCmd(context.Background(), kubeCtx, "delete", "pod", pod, "-n", ns, "--grace-period=0", "--force").Run()
	})
	l.getsMessages()
	l.stopsAtItsWorkingTime()
	l.waitsForAPerson(7 * time.Second)
}

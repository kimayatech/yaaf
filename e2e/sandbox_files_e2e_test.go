package e2e

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

// keepsThread runs several turns of a Claude agent with a shell in real sandboxes. Each
// turn has a sandbox of its own, and must find the files and the Claude session of the
// turns before it.
func keepsThread(t *testing.T, cfg dataplane.Config, beforeTurn func(ctx context.Context, dp *dataplane.AgentPlane), left func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	sims := simulators.Start()
	defer sims.Close()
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
	cfg.MemoryStore, cfg.AuthBroker, cfg.ApprovalBroker = st, vault.New("files-e2e-vault-key", "http://127.0.0.1:8080"), broker.New()
	dp, err := dataplane.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer dp.Close(context.Background())
	if cfg.GKEConfig.WarmPoolSize > 0 {
		defer func() {
			if _, claimed, _ := dp.WarmPoolStats(spec.HarnessClaudeAgentSDK); claimed == 0 {
				t.Error("no turn ran in a warm pod")
			}
		}()
	}

	agent := spec.AgentSpec{
		Metadata:     spec.AgentMetadata{ID: "agt_files", Name: "files-test"},
		Instructions: spec.InstructionsSpec{System: "You are a test agent."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
		Tools:        spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{Workspace: spec.WorkspacePolicy{Enabled: true, Bash: true}}},
		Policies:     spec.PoliciesSpec{DefaultAction: "allow"},
	}
	const thread = "thr_files"
	turn := func(id, prompt, want string) {
		t.Helper()
		if beforeTurn != nil {
			beforeTurn(ctx, dp)
		}
		var final string
		var events []protocol.CanonicalEvent
		start := time.Now()
		err := dp.RunTurn(ctx, "run_files_"+id, thread, "usr_files", agent, prompt, nil, func(ev protocol.CanonicalEvent) {
			events = append(events, ev)
			if ev.Type == protocol.EventRunCompleted {
				final, _ = ev.Payload["finalText"].(string)
			}
		})
		t.Logf("%s took %s: %q", id, time.Since(start).Round(time.Millisecond), final)
		if err != nil || !strings.Contains(final, want) {
			b, _ := json.MarshalIndent(events, "", " ")
			t.Fatalf("turn %s: %v, answer %q, want it to contain %q\n%s", id, err, final, want, b)
		}
	}

	turn("write", `The secret code is PHOENIX-7. run command: mkdir -p src/deep && echo one > src/deep/a.txt && printf '#!/bin/sh\necho it ran\n' > run.sh && chmod +x run.sh && echo old > gone.txt && echo written`, "written")
	files := filepath.Join(cfg.DataDir, "workspaces", thread, "files")
	if b, err := os.ReadFile(filepath.Join(files, "src", "deep", "a.txt")); err != nil || string(b) != "one\n" {
		t.Fatalf("the agent plane doesn't have the file: %q, %v", b, err)
	}
	// As the person's upload between two turns.
	if err := os.WriteFile(filepath.Join(files, "upload.txt"), []byte("from the person\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	turn("read", `run command: ./run.sh && cat src/deep/a.txt upload.txt gone.txt && rm gone.txt && echo two >> src/deep/a.txt && pwd`, "it ran\none\nfrom the person\nold\n/workspace")
	turn("check", `run command: cat src/deep/a.txt; ls gone.txt 2>&1 | grep -c "No such file"`, "one\ntwo\n1")
	// A turn that is stopped, by a person or by its time limit, keeps what it did.
	stopped, stop := context.WithCancel(ctx)
	if beforeTurn != nil {
		beforeTurn(ctx, dp)
	}
	start := time.Now()
	err = dp.RunTurn(stopped, "run_files_stop", thread, "usr_files", agent, "run command: echo half > half.txt; sleep 100", nil, func(ev protocol.CanonicalEvent) {
		if ev.Type == protocol.EventToolCallStarted {
			time.AfterFunc(2*time.Second, stop)
		}
	})
	t.Logf("the stopped turn took %s: %v", time.Since(start).Round(time.Millisecond), err)
	if err == nil || time.Since(start) > 40*time.Second {
		t.Errorf("the stopped turn: %v after %s", err, time.Since(start))
	}
	if b, err := os.ReadFile(filepath.Join(files, "half.txt")); err != nil || string(b) != "half\n" {
		t.Errorf("the stopped turn's file: %q, %v", b, err)
	}
	if left(); t.Failed() {
		return
	}
	turn("after", "run command: cat half.txt", "half")
	// The turns got no history, so only the Claude session can know this.
	turn("remember", "repeat the code", "PHOENIX-7")

	if _, err := os.Stat(filepath.Join(files, "gone.txt")); !os.IsNotExist(err) {
		t.Errorf("the agent plane still has the file that the agent deleted: %v", err)
	}
	// The agent plane can delete all of it, whoever the sandbox ran as.
	if err := os.RemoveAll(filepath.Join(cfg.DataDir, "workspaces", thread)); err != nil {
		t.Error(err)
	}
}

// Enable with YAAF_DOCKER_E2E=1 on a machine with a running Docker daemon.
func TestE2E_DockerDriverKeepsFilesAndSession(t *testing.T) {
	if os.Getenv("YAAF_DOCKER_E2E") != "1" {
		t.Skip("set YAAF_DOCKER_E2E=1 with a running Docker daemon to run this test")
	}
	keepsThread(t, dataplane.Config{DriverMode: "docker"}, nil, func() {
		if out, err := exec.Command("docker", "ps", "-aq", "--filter", "name=yaaf-turn-").Output(); err != nil || len(out) > 0 {
			t.Errorf("containers left: %s %v", out, err)
		}
	})
}

// k8sConfig is for tests on a real cluster. Enable with YAAF_K8S_E2E=1. YAAF_KUBECTL_CONTEXT names the cluster, which has the image
// YAAF_SANDBOX_IMAGE_CLAUDE and reaches this machine at YAAF_PROXY_ADVERTISE_HOST.
// K8sConfig is for the tests with a control plane.
func K8sConfig(t *testing.T) (dataplane.Config, string, string) { return k8sConfig(t) }

func k8sConfig(t *testing.T) (cfg dataplane.Config, kubeCtx, ns string) {
	t.Helper()
	if os.Getenv("YAAF_K8S_E2E") != "1" {
		t.Skip("set YAAF_K8S_E2E=1 with a running Kubernetes cluster to run this test")
	}
	env := func(name, def string) string {
		if v := os.Getenv(name); v != "" {
			return v
		}
		return def
	}
	kubeCtx, ns = env("YAAF_KUBECTL_CONTEXT", "yaaf-k8s"), env("YAAF_SANDBOX_NAMESPACE", "yaaf-sandboxes")
	if k8sCmd(context.Background(), kubeCtx, "get", "namespace", ns).Run() != nil {
		if out, err := k8sCmd(context.Background(), kubeCtx, "create", "namespace", ns).CombinedOutput(); err != nil {
			t.Fatalf("create namespace: %v\n%s", err, out)
		}
	}
	return dataplane.Config{
		DriverMode:      "gke-gvisor",
		ProxyListenHost: "0.0.0.0",
		GKEConfig: drivers.GKEgVisorConfig{
			Namespace:       ns,
			RuntimeClass:    env("YAAF_SANDBOX_RUNTIME_CLASS", "none"),
			ImagePullPolicy: "IfNotPresent",
			AdvertiseHost:   env("YAAF_PROXY_ADVERTISE_HOST", "host.minikube.internal"),
			KubectlContext:  kubeCtx,
			CPURequest:      "50m",
			MemoryRequest:   "128Mi",
			HarnessImages:   map[string]string{spec.HarnessClaudeAgentSDK: env("YAAF_SANDBOX_IMAGE_CLAUDE", "yaaf-worker-claude:e2e")},
		},
	}, kubeCtx, ns
}

func TestE2E_KubernetesKeepsFilesAndSession(t *testing.T) {
	cfg, kubeCtx, ns := k8sConfig(t)
	config := func(warm int) dataplane.Config {
		cfg.GKEConfig.WarmPoolSize = warm
		return cfg
	}
	t.Run("new pods", func(t *testing.T) {
		keepsThread(t, config(0), nil, func() {
			out, err := k8sCmd(context.Background(), kubeCtx, "get", "pods", "-n", ns, "-o", "name").Output()
			if err != nil || strings.Contains(string(out), "filesstop") || strings.Contains(string(out), "files-stop") {
				t.Errorf("the stopped turn's pod is left: %s %v", out, err)
			}
		})
	})
	t.Run("warm pods", func(t *testing.T) {
		keepsThread(t, config(1), func(ctx context.Context, dp *dataplane.AgentPlane) {
			if err := dp.EnsureWarmPool(ctx, spec.HarnessClaudeAgentSDK); err != nil {
				t.Fatal(err)
			}
		}, func() {})
	})
}

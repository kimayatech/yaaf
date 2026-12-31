package e2e

import (
	"context"
	"encoding/json"
	"os"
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
	"github.com/kimayatech/yaaf/spec"
)

// Each turn is a new pod. What only the volume holds, such as installed packages, must be
// there in the next one.
func TestE2E_ThreadVolumesOnKubernetes(t *testing.T) {
	cfg, kubeCtx, ns := k8sConfig(t)
	cfg.GKEConfig.ThreadVolumeSize = "1Gi"
	claims := func(args ...string) string {
		out, err := k8sCmd(context.Background(), kubeCtx, append([]string{"get", "pvc", "-n", ns, "-l", "app.kubernetes.io/component=thread-volume"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	t.Cleanup(func() {
		_ = k8sCmd(context.Background(), kubeCtx, "delete", "pvc", "-n", ns, "-l", "app.kubernetes.io/component=thread-volume", "--wait=false").Run()
	})

	t.Run("files and session", func(t *testing.T) { keepsThread(t, cfg, nil, func() {}) })

	t.Run("long-running", func(t *testing.T) {
		t.Setenv("YAAF_CHECKPOINT_INTERVAL", "2s")
		l := newLongRunLab(t, cfg)
		l.survivesALostSandbox(6*time.Second, func(string) error { return killSandbox(kubeCtx) })
	})
	if t.Failed() {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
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
	cfg.MemoryStore, cfg.AuthBroker, cfg.ApprovalBroker = st, vault.New("volume-e2e-vault-key", "http://127.0.0.1:8080"), broker.New()
	dp, err := dataplane.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer dp.Close(context.Background())
	agent := spec.AgentSpec{
		Metadata:     spec.AgentMetadata{ID: "agt_volume", Name: "volume-test"},
		Instructions: spec.InstructionsSpec{System: "You are a test agent."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
		Tools:        spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{Workspace: spec.WorkspacePolicy{Enabled: true, Bash: true}}},
		Policies:     spec.PoliciesSpec{DefaultAction: "allow"},
	}
	const thread = "thr_volume"
	turn := func(id, command, want string) {
		t.Helper()
		var final string
		var events []protocol.CanonicalEvent
		start := time.Now()
		err := dp.RunTurn(ctx, "run_volume_"+id, thread, "usr_volume", agent, "run command: "+command, nil, func(ev protocol.CanonicalEvent) {
			events = append(events, ev)
			if ev.Type == protocol.EventRunCompleted {
				final, _ = ev.Payload["finalText"].(string)
			}
		})
		t.Logf("%s took %s: %q", id, time.Since(start).Round(time.Millisecond), final)
		if err != nil || !strings.Contains(final, want) {
			b, _ := json.MarshalIndent(events, "", " ")
			t.Fatalf("turn %s: %v, answer %q, want it to contain %q\n%s\n%s", id, err, final, want, b, claims("-o", "yaml"))
		}
	}
	files := filepath.Join(cfg.DataDir, "workspaces", thread, "files")
	there := func(name string, want bool) {
		t.Helper()
		if _, err := os.Lstat(filepath.Join(files, name)); (err == nil) != want {
			t.Errorf("the agent plane's %s: %v", name, err)
		}
	}

	turn("install", `mkdir -p node_modules/x && echo lib > node_modules/x/lib && ln -s node_modules/x/lib link && echo a > a.txt && head -c 300000000 /dev/zero > large && echo b > b.txt && echo installed`, "installed")
	there("a.txt", true)
	there("node_modules", false)
	there("large", false)
	if err := os.WriteFile(filepath.Join(files, "upload.txt"), []byte("from the person\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(files, "b.txt")); err != nil {
		t.Fatal(err)
	}
	turn("again", `cat link upload.txt a.txt && stat -c %s large && ls b.txt 2>&1 | grep -c "No such file" && ls -a /workspace`, "lib\nfrom the person\na\n300000000\n1")

	// The agent plane lost its disk: the volume has the files, and it gets them back.
	if err := os.RemoveAll(filepath.Join(cfg.DataDir, "workspaces", thread)); err != nil {
		t.Fatal(err)
	}
	turn("lost", "cat a.txt link", "a\nlib")
	there("a.txt", true)

	// And the volume was lost: the copy is there, without what was only on the volume.
	name := claims("--sort-by=.metadata.creationTimestamp", "-o", "jsonpath={.items[-1:].metadata.name}")
	if out, err := k8sCmd(ctx, kubeCtx, "delete", "pvc", name, "-n", ns).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	turn("new", "cat a.txt upload.txt; ls node_modules 2>&1", "a\nfrom the person\nls: ")

	if err := dp.DeleteFiles(ctx, thread); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); strings.Contains(claims("-o", "name"), name); time.Sleep(time.Second) {
		if time.Since(start) > time.Minute {
			t.Fatalf("the deleted thread's volume is left: %s", claims())
		}
	}
	if left := claims("-o", "name"); strings.Count(left, "yaaf-thread-") != 2 {
		t.Errorf("the volumes of the two threads before should be left: %s", left)
	}
}

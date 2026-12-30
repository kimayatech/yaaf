package drivers

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

func podEnv(t *testing.T, pod map[string]any) map[string]string {
	t.Helper()
	containers := pod["spec"].(map[string]any)["containers"].([]map[string]any)
	out := map[string]string{}
	for _, e := range containers[0]["env"].([]map[string]any) {
		out[e["name"].(string)] = e["value"].(string)
	}
	return out
}

func gkeTestCmd() protocol.StartRunCommand {
	var a spec.AgentSpec
	a.Runtime.Harness = spec.HarnessClaudeAgentSDK
	return protocol.StartRunCommand{
		RunID:        "run_1",
		Agent:        a,
		WorkspaceDir: "/host/data/workspaces/thr/files",
		MCPProxyURL:  "http://127.0.0.1:40001/mcp",
		SessionToken: "yaaf_sess_abc",
		ProviderEnv: map[string]string{
			"ANTHROPIC_BASE_URL": "http://127.0.0.1:40002/llm/anthropic",
			"ANTHROPIC_API_KEY":  "yaaf_sess_abc",
			"OPENAI_BASE_URL":    "http://127.0.0.1:40002/llm/openai?x=1",
			"YAAF_CLAUDE_MODE":   "agent-sdk",
		},
	}
}

func TestGKEPodSpecUsesAdvertiseHost(t *testing.T) {
	for _, tc := range []struct{ host, want, mcp string }{
		{"10.4.0.7", "http://10.4.0.7:40002/llm/anthropic", "http://10.4.0.7:40001/mcp"},
		{"fd00::7", "http://[fd00::7]:40002/llm/anthropic", "http://[fd00::7]:40001/mcp"},
	} {
		d := NewGKEgVisorDriver(GKEgVisorConfig{AdvertiseHost: tc.host})
		cmd := d.sandboxCommand(gkeTestCmd())
		pod, err := d.BuildSandboxPodSpec(cmd)
		if err != nil {
			t.Fatal(err)
		}
		env := podEnv(t, pod)
		if env["ANTHROPIC_BASE_URL"] != tc.want {
			t.Errorf("host %s: pod ANTHROPIC_BASE_URL = %q, want %q", tc.host, env["ANTHROPIC_BASE_URL"], tc.want)
		}
		if !strings.HasSuffix(env["OPENAI_BASE_URL"], "/llm/openai?x=1") || strings.Contains(env["OPENAI_BASE_URL"], "127.0.0.1") {
			t.Errorf("host %s: pod OPENAI_BASE_URL = %q", tc.host, env["OPENAI_BASE_URL"])
		}
		if env["YAAF_CLAUDE_MODE"] != "agent-sdk" {
			t.Errorf("plain values must pass through unchanged: %q", env["YAAF_CLAUDE_MODE"])
		}
		if _, ok := env["ANTHROPIC_API_KEY"]; ok {
			t.Errorf("session token placed in the pod spec env")
		}
		for k, v := range env {
			if strings.Contains(v, "127.0.0.1") || strings.Contains(v, "yaaf_sess_abc") {
				t.Errorf("pod env %s=%q still has a loopback URL or the session token", k, v)
			}
		}
		if cmd.WorkspaceDir != "/workspace" || cmd.MCPProxyURL != tc.mcp {
			t.Errorf("host %s: start_run workspace=%q mcp=%q", tc.host, cmd.WorkspaceDir, cmd.MCPProxyURL)
		}
		if cmd.NativeStatePath != "" && cmd.NativeStatePath != "/tmp/yaaf-native/session.json" {
			t.Errorf("host %s: native state path leaked host path: %q", tc.host, cmd.NativeStatePath)
		}
		// The worker still gets every value, rewritten, on stdin.
		if cmd.ProviderEnv["ANTHROPIC_API_KEY"] != "yaaf_sess_abc" || cmd.ProviderEnv["ANTHROPIC_BASE_URL"] != tc.want {
			t.Errorf("host %s: start_run provider env = %v", tc.host, cmd.ProviderEnv)
		}
	}
}

func TestRewriteLoopbackHost(t *testing.T) {
	cases := map[string]string{
		"http://127.0.0.1:9/mcp":        "http://h:9/mcp",
		"http://localhost:9/a?b=c":      "http://h:9/a?b=c",
		"http://[::1]:9/x":              "http://h:9/x",
		"http://0.0.0.0:9":              "http://h:9",
		"https://api.anthropic.com/v1":  "https://api.anthropic.com/v1",
		"http://127.0.0.1.evil.com:9/x": "http://127.0.0.1.evil.com:9/x",
		"agent-sdk":                     "agent-sdk",
	}
	for in, want := range cases {
		if got := rewriteLoopbackHost(in, "h"); got != want {
			t.Errorf("rewriteLoopbackHost(%q) = %q, want %q", in, got, want)
		}
	}
}

// proxyEgressPorts returns the ports of the NetworkPolicy rule that admits
// the agent plane's pods, failing if any port entry is missing a number.
func proxyEgressPorts(t *testing.T, d *GKEgVisorDriver) []int {
	t.Helper()
	np := d.BuildSandboxNetworkPolicy()
	egress := np["spec"].(map[string]any)["egress"].([]map[string]any)
	for _, rule := range egress {
		to, ok := rule["to"].([]map[string]any)
		if !ok || len(to) == 0 || to[0]["podSelector"] == nil {
			continue
		}
		var out []int
		for _, p := range rule["ports"].([]map[string]any) {
			n, ok := p["port"].(int)
			if !ok {
				t.Fatalf("proxy egress rule admits a port range or every port: %v", rule["ports"])
			}
			out = append(out, n)
		}
		return out
	}
	t.Fatal("no proxy egress rule")
	return nil
}

func TestSandboxNetworkPolicyAdmitsOnlyProxyPorts(t *testing.T) {
	if got := proxyEgressPorts(t, NewGKEgVisorDriver(GKEgVisorConfig{})); !reflect.DeepEqual(got, []int{DefaultSandboxLLMProxyPort, DefaultSandboxMCPProxyPort}) {
		t.Errorf("default proxy ports = %v", got)
	}
	d := NewGKEgVisorDriver(GKEgVisorConfig{ProxyPorts: []int{9100, 9101, 9100, 0}, MCPProxyURL: "http://yaaf-mcp.yaaf-system.svc:8090/mcp"})
	if got := proxyEgressPorts(t, d); !reflect.DeepEqual(got, []int{8090, 9100, 9101}) {
		t.Errorf("configured proxy ports = %v", got)
	}
}

func TestGKEgVisorImageOverrideKeepsDefaults(t *testing.T) {
	d := NewGKEgVisorDriver(GKEgVisorConfig{HarnessImages: map[string]string{spec.HarnessGoogleADK: "registry/py:1.2"}})
	if got := d.Cfg.HarnessImages[spec.HarnessGoogleADK]; got != "registry/py:1.2" {
		t.Fatalf("override lost: %q", got)
	}
	if d.Cfg.HarnessImages[spec.HarnessClaudeAgentSDK] == "" || d.Cfg.HarnessImages[spec.HarnessPi] == "" {
		t.Fatalf("defaults dropped: %v", d.Cfg.HarnessImages)
	}
}

func TestBuildWarmPodSpecHardening(t *testing.T) {
	d := NewGKEgVisorDriver(GKEgVisorConfig{
		Namespace:    "yaaf-sandboxes",
		RuntimeClass: "gvisor",
		WarmPoolSize: 2,
	})
	if d.WarmPool == nil {
		t.Fatal("expected WarmPool to initialize when WarmPoolSize > 0")
	}
	name, pod, err := d.BuildWarmPodSpec(spec.HarnessAntigravitySDK)
	if err != nil {
		t.Fatalf("BuildWarmPodSpec: %v", err)
	}
	if !strings.HasPrefix(name, "yaaf-warm-") {
		t.Errorf("unexpected warm pod name %q", name)
	}
	podSpec := pod["spec"].(map[string]any)
	if podSpec["runtimeClassName"] != "gvisor" {
		t.Errorf("runtimeClassName = %v, want gvisor", podSpec["runtimeClassName"])
	}
	if podSpec["automountServiceAccountToken"] != false {
		t.Errorf("automountServiceAccountToken must be false")
	}
	c := podSpec["containers"].([]map[string]any)[0]
	sc := c["securityContext"].(map[string]any)
	if sc["readOnlyRootFilesystem"] != true || sc["allowPrivilegeEscalation"] != false {
		t.Errorf("warm pod missing container hardening: %+v", sc)
	}
	if podSpec["activeDeadlineSeconds"] != int64(3600) {
		t.Errorf("warm pod must set activeDeadlineSeconds=3600, got %v", podSpec["activeDeadlineSeconds"])
	}
}

type fakeWarmLifecycle struct {
	mu      sync.Mutex
	spawned int
	deleted int
	release chan struct{}
}

func (f *fakeWarmLifecycle) SpawnWarmPod(ctx context.Context, harness string) (WarmPod, error) {
	if f.release != nil {
		select {
		case <-f.release:
		case <-ctx.Done():
			return WarmPod{}, ctx.Err()
		}
	}
	f.mu.Lock()
	f.spawned++
	n := f.spawned
	f.mu.Unlock()
	return WarmPod{Name: fmt.Sprintf("warm-%d", n), Harness: harness, Namespace: "yaaf-sandboxes", CreatedAt: time.Now()}, nil
}

func (f *fakeWarmLifecycle) DeletePod(_ context.Context, _ WarmPod) error {
	f.mu.Lock()
	f.deleted++
	f.mu.Unlock()
	return nil
}

func TestWarmPodPoolReplenishNoStampedeAndDrain(t *testing.T) {
	lc := &fakeWarmLifecycle{}
	pool := NewWarmPodPool(2, lc)

	// 1. Cold miss must replenish asynchronously up to targetSize=2.
	pod, hit, err := pool.Claim(context.Background(), "claude-agent-sdk")
	if err != nil || hit {
		t.Fatalf("expected cold claim without error, got hit=%v err=%v", hit, err)
	}
	if err := pool.Recycle(context.Background(), pod); err != nil {
		t.Fatalf("recycle failed: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		idle, _, _ := pool.Stats("claude-agent-sdk")
		if idle == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	idle, claimed, recycled := pool.Stats("claude-agent-sdk")
	if idle != 2 || claimed != 1 || recycled != 1 {
		t.Fatalf("expected idle=2 claimed=1 recycled=1 after cold-miss replenishment, got idle=%d claimed=%d recycled=%d", idle, claimed, recycled)
	}
	pool.Drain(context.Background())

	// 2. Concurrent EnsureWarm calls must not stampede past targetSize.
	lc2 := &fakeWarmLifecycle{release: make(chan struct{})}
	pool2 := NewWarmPodPool(2, lc2)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = pool2.EnsureWarm(context.Background(), "google-adk")
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(lc2.release)
	wg.Wait()
	lc2.mu.Lock()
	sp := lc2.spawned
	lc2.mu.Unlock()
	if sp != 2 {
		t.Fatalf("concurrent EnsureWarm stampeded: spawned=%d, want 2", sp)
	}

	// 3. Drain deletes all idle pods cleanly.
	pool2.Drain(context.Background())
	idle2, _, _ := pool2.Stats("google-adk")
	if idle2 != 0 {
		t.Fatalf("expected 0 idle pods after Drain, got %d", idle2)
	}
	lc2.mu.Lock()
	del := lc2.deleted
	lc2.mu.Unlock()
	if del != 2 {
		t.Fatalf("expected Drain to delete all 2 idle pods, deleted=%d", del)
	}
}

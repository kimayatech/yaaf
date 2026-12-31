package drivers

import (
	"context"
	"encoding/json"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

func TestPodWithAnEnvironment(t *testing.T) {
	d := NewGKEgVisorDriver(GKEgVisorConfig{ImagePullPolicy: "Never"})
	cmd := gkeTestCmd()
	cmd.MCPProxyURL = "http://127.0.0.1:8092/mcp"
	cmd.Environment = &protocol.SandboxSetup{Image: "python:3.12", Token: "yaaf_net_secret", Resources: spec.SandboxResources{CPU: 1.5, MemoryMB: 2048, DiskGB: 7}}
	cmd, err := closedCommand(context.Background(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	pod, err := d.BuildSandboxPodSpec(cmd)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(pod)
	for _, want := range []string{
		`"yaaf.dev/network":"proxy-only"`, `"dnsPolicy":"None"`, `"enableServiceLinks":false`, `"image":"python:3.12"`, `"cpu":"1500m"`, `"memory":"2048Mi"`, `"sizeLimit":"7Gi"`, `{"emptyDir":{"sizeLimit":"7Gi"},"name":"tmp"}`, `"ephemeral-storage":"7Gi"`,
		`"initContainers":[{`, `"command":["/yaaf/bin/yaaf-sandbox","/yaaf/node/node"`, `"readOnlyRootFilesystem":true`,
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("no %s in %s", want, b)
		}
	}
	if strings.Contains(string(b), "yaaf_net_secret") {
		t.Errorf("the pod's spec has the token: %s", b)
	}
	if strings.Count(string(b), `"imagePullPolicy"`) != 1 {
		t.Error("the pull policy for yaaf's images is set for the person's as well")
	}

	// Without one, nothing changes.
	pod, _ = d.BuildSandboxPodSpec(gkeTestCmd())
	if b, _ := json.Marshal(pod); strings.Contains(string(b), "yaaf.dev/network") || strings.Contains(string(b), "dnsPolicy") {
		t.Errorf("a pod without an environment: %s", b)
	}
}

func TestClosedNetworkPolicy(t *testing.T) {
	d := NewGKEgVisorDriver(GKEgVisorConfig{})
	b, _ := json.Marshal(d.BuildClosedNetworkPolicy()["spec"])
	if s := string(b); strings.Contains(s, "ipBlock") || strings.Contains(s, `"port":53`) || strings.Contains(s, `"port":443`) || !strings.Contains(s, `"port":8091`) || !strings.Contains(s, `"yaaf.dev/network":"proxy-only"`) {
		t.Errorf("%s", s)
	}
	b, _ = json.Marshal(d.BuildSandboxNetworkPolicy()["spec"].(map[string]any)["podSelector"])
	if !strings.Contains(string(b), `"NotIn"`) {
		t.Errorf("the other policy is for these pods too: %s", b)
	}
}

func TestPodProblem(t *testing.T) {
	for raw, want := range map[string]string{
		`{"status":{"containerStatuses":[{"image":"x:1","state":{"waiting":{"reason":"ErrImagePull","message":"not found"}}}]}}`:        "can't pull the image x:1: not found",
		`{"status":{"initContainerStatuses":[{"state":{"terminated":{"exitCode":1}}}]}}`:                                                "exit code 1",
		`{"status":{"containerStatuses":[{"image":"x:1","state":{"waiting":{"reason":"ContainerCreating"}}}]}}`:                         "",
		`{"status":{"initContainerStatuses":[{"state":{"terminated":{"exitCode":0}}}],"containerStatuses":[{"state":{"running":{}}}]}}`: "started",
	} {
		started, err := podProblem([]byte(raw))
		if (err == nil) != (want == "" || want == "started") || started != (want == "started") || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v %v", raw, started, err)
		}
	}
}

func TestSetupScriptIsValidShell(t *testing.T) {
	script := SetupScript(&spec.SandboxEnvironment{
		Packages:    spec.SandboxPackages{NPM: []string{"a@^1"}, Pip: []string{"b>=1, <2"}},
		SetupScript: "echo 'it''s' \"$HOME\"\r\ncat <<EOF\nx\nEOF",
	})
	if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
		t.Errorf("%v: %s\n%s", err, out, script)
	}
	if !strings.Contains(script, `'b>=1, <2'`) || strings.Contains(script, "\r") {
		t.Error(script)
	}
}

func TestEnvironmentVarsAreAllNamed(t *testing.T) {
	env := environmentEnv(protocol.StartRunCommand{MCPProxyURL: "http://10.0.0.1:8092/mcp", Environment: &protocol.SandboxSetup{Token: "t"}})
	got := slices.Sorted(maps.Keys(env))
	want := slices.Sorted(slices.Values(protocol.EnvironmentVars))
	if !slices.Equal(got, want) {
		t.Errorf("a shell in a sandbox gets %v, and the sandbox has %v", want, got)
	}
}

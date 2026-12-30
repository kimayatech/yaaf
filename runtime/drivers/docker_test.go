package drivers

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/version"
	"github.com/kimayatech/yaaf/spec"
)

// The docker driver must not put worker env values (the run's session token)
// on the docker CLI's command line, which any local process can read.
func TestDockerDriverKeepsEnvValuesOffCommandLine(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake")
	}
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	envFile := filepath.Join(dir, "env")
	fake := filepath.Join(dir, "docker")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argsFile + "\nenv > " + envFile + "\ncat > /dev/null\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	var a spec.AgentSpec
	a.Runtime.Harness = spec.HarnessClaudeAgentSDK
	d := &DockerDriver{DockerBin: fake, RepoRoot: repo, Entrypoints: HarnessEntrypointResolver{
		spec.HarnessClaudeAgentSDK: filepath.Join(repo, "workers", "worker-claude", "dist", "index.js"),
	}}
	err := d.ExecuteTurn(context.Background(), protocol.StartRunCommand{
		RunID: "r", Agent: a, WorkspaceDir: t.TempDir(), SessionToken: "yaaf_sess_secret",
		ProviderEnv: map[string]string{"ANTHROPIC_API_KEY": "yaaf_sess_secret", "ANTHROPIC_BASE_URL": "http://127.0.0.1:9/llm/anthropic"},
	}, func(protocol.CanonicalEvent) {})
	if err != nil {
		t.Fatal(err)
	}
	args, _ := os.ReadFile(argsFile)
	env, _ := os.ReadFile(envFile)
	if strings.Contains(string(args), "yaaf_sess_secret") {
		t.Fatalf("session token on the docker command line:\n%s", args)
	}
	if !strings.Contains(string(args), "ANTHROPIC_API_KEY\n") {
		t.Fatalf("env var not passed by name:\n%s", args)
	}
	if !strings.Contains(string(env), "ANTHROPIC_API_KEY=yaaf_sess_secret") || !strings.Contains(string(env), "ANTHROPIC_BASE_URL=http://host.docker.internal:9/llm/anthropic") {
		t.Fatalf("docker CLI env missing worker values:\n%s", env)
	}
}

// Python workers need a Python image and interpreter, not the Node ones.
func TestDockerDriverPicksInterpreter(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake")
	}
	dir, repo := t.TempDir(), t.TempDir()
	argsFile := filepath.Join(dir, "args")
	fake := filepath.Join(dir, "docker")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho \"$@\" > "+argsFile+"\ncat > /dev/null\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := &DockerDriver{DockerBin: fake, RepoRoot: repo, Entrypoints: HarnessEntrypointResolver{
		spec.HarnessClaudeAgentSDK: filepath.Join(repo, "workers", "worker-claude", "dist", "index.js"),
		spec.HarnessGoogleADK:      filepath.Join(repo, "workers", "worker-python", "worker.py"),
		spec.HarnessAntigravitySDK: filepath.Join(repo, "workers", "worker-antigravity", "worker.py"),
	}}
	for harness, want := range map[string]string{
		spec.HarnessClaudeAgentSDK: "--entrypoint node node:22-slim /yaaf/workers/worker-claude/dist/index.js",
		spec.HarnessGoogleADK:      "--entrypoint python3 python:3.12-slim /yaaf/workers/worker-python/worker.py",
		spec.HarnessAntigravitySDK: "--entrypoint python3 ghcr.io/kimayatech/yaaf-worker-antigravity:" + version.Version + " /yaaf/workers/worker-antigravity/worker.py",
	} {
		var a spec.AgentSpec
		a.Runtime.Harness = harness
		if err := d.ExecuteTurn(context.Background(), protocol.StartRunCommand{RunID: "r", Agent: a, WorkspaceDir: t.TempDir()}, func(protocol.CanonicalEvent) {}); err != nil {
			t.Fatal(err)
		}
		args, _ := os.ReadFile(argsFile)
		if !strings.HasSuffix(strings.TrimSpace(string(args)), " "+want) {
			t.Errorf("%s: docker %s\nwant suffix %q", harness, args, want)
		}
	}
}

// A turn that is stopped or runs out of time must take its container with it: killing
// the docker CLI alone leaves the container running.
func TestDockerDriverStopsTheContainerWithTheTurn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake")
	}
	dir := t.TempDir()
	started, killed := filepath.Join(dir, "started"), filepath.Join(dir, "killed")
	fake := filepath.Join(dir, "docker")
	script := "#!/bin/sh\nif [ \"$1\" = kill ]; then echo \"$2\" > " + killed + "; exit 0; fi\n" +
		"printf '%s\\n' \"$@\" > " + started + "\nexec sleep 60\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	var a spec.AgentSpec
	a.Runtime.Harness = spec.HarnessClaudeAgentSDK
	d := &DockerDriver{DockerBin: fake, RepoRoot: repo, Entrypoints: HarnessEntrypointResolver{
		spec.HarnessClaudeAgentSDK: filepath.Join(repo, "workers", "worker-claude", "dist", "index.js"),
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- d.ExecuteTurn(ctx, protocol.StartRunCommand{RunID: "run_ab/12", Agent: a, WorkspaceDir: t.TempDir()}, func(protocol.CanonicalEvent) {})
	}()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the container never started")
		}
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a stopped turn reported no error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the turn did not end")
	}
	args, _ := os.ReadFile(started)
	name, _ := os.ReadFile(killed)
	if got := strings.TrimSpace(string(name)); got != "yaaf-run_ab-12" {
		t.Fatalf("killed container %q, want yaaf-run_ab-12", got)
	}
	if !strings.Contains(string(args), "--name\nyaaf-run_ab-12\n") {
		t.Fatalf("the container was started under another name:\n%s", args)
	}
}

package drivers

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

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
		spec.HarnessClaudeAgentSDK: "node:22-slim|node /yaaf/workers/worker-claude/dist/index.js",
		spec.HarnessGoogleADK:      "python:3.12-slim|python3 /yaaf/workers/worker-python/worker.py",
		spec.HarnessAntigravitySDK: "ghcr.io/kimayatech/yaaf-worker-antigravity:" + version.Version + "|python3 /yaaf/workers/worker-antigravity/worker.py",
	} {
		var a spec.AgentSpec
		a.Runtime.Harness = harness
		if err := d.ExecuteTurn(context.Background(), protocol.StartRunCommand{RunID: "r", Agent: a, WorkspaceDir: t.TempDir()}, func(protocol.CanonicalEvent) {}); err != nil {
			t.Fatal(err)
		}
		args, _ := os.ReadFile(argsFile)
		image, command, _ := strings.Cut(want, "|")
		got := strings.TrimSpace(string(args))
		if runtime.GOOS == "linux" && os.Getuid() > 0 { // through sh, which hands the files over afterwards
			if !strings.Contains(got, "--entrypoint sh "+image+" -c ") || !strings.HasSuffix(got, " sh "+command) {
				t.Errorf("%s: docker %s\nwant sh in %s with %q", harness, got, image, command)
			}
			continue
		}
		interpreter, entry, _ := strings.Cut(command, " ")
		if want := "--entrypoint " + interpreter + " " + image + " " + entry; !strings.HasSuffix(got, " "+want) {
			t.Errorf("%s: docker %s\nwant suffix %q", harness, got, want)
		}
	}
}

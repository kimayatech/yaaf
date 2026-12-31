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
		if !strings.Contains(got, "--entrypoint sh "+image+" -c ") || !strings.HasSuffix(got, " "+command) {
			t.Errorf("%s: docker %s\nwant sh in %s with %q", harness, got, image, command)
		}
	}
}

// A harness without a shell starts through yaaf-sandbox: the one in the checkout, or else the
// one of the release's images.
func TestDockerDriverFindsYaafSandbox(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake")
	}
	dir, repo := t.TempDir(), t.TempDir()
	argsFile, fake := filepath.Join(dir, "args"), filepath.Join(dir, "docker")
	run := func(pull string) (string, error) {
		_ = os.Remove(argsFile)
		script := "#!/bin/sh\ncase \"$*\" in version*) echo riscv64; exit ;; *' tools') echo \"$@\" >> " + argsFile + "; " + pull + " ;; esac\necho \"$@\" >> " + argsFile + "\ncat > /dev/null\n"
		if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		d := &DockerDriver{DockerBin: fake, RepoRoot: repo, Entrypoints: WorkerEntrypoints(repo)}
		var a spec.AgentSpec
		a.Runtime.Harness = spec.HarnessPi
		err := d.ExecuteTurn(context.Background(), protocol.StartRunCommand{RunID: "r", Agent: a, WorkspaceDir: dir, SandboxTools: true}, func(protocol.CanonicalEvent) {})
		args, _ := os.ReadFile(argsFile)
		return strings.TrimSpace(string(args)), err
	}
	worker := " node /yaaf/workers/worker-pi/dist/index.js"

	if _, err := run("echo no such image >&2; exit 125"); err == nil || !strings.Contains(err.Error(), "make build") || !strings.Contains(err.Error(), "no such image") {
		t.Errorf("without either: %v", err)
	}
	got, err := run("exit 0")
	if err != nil || !strings.Contains(got, "yaaf-sandbox-"+version.Version+":/yaaf-bin:ro") || !strings.HasSuffix(got, " /yaaf-bin/yaaf-sandbox"+worker) {
		t.Errorf("from the image: %v\n%s", err, got)
	}
	bin := filepath.Join(repo, "bin", "yaaf-sandbox-linux-riscv64")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	got, err = run("exit 1")
	if err != nil || strings.Contains(got, "yaaf-bin") || !strings.HasSuffix(got, " /yaaf/bin/yaaf-sandbox-linux-riscv64"+worker) {
		t.Errorf("from the checkout: %v\n%s", err, got)
	}
}

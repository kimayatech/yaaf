package drivers

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/version"
	"github.com/kimayatech/yaaf/spec"
)

// RuntimeDriver abstracts sandbox compute backends (Local Process, Docker, GKE+gVisor, Hyperscalers).
type RuntimeDriver interface {
	Name() string
	ExecuteTurn(ctx context.Context, cmd protocol.StartRunCommand, onEvent func(protocol.CanonicalEvent)) error
}

// HarnessEntrypointResolver maps a harness identifier to a Node/worker entrypoint script or container image.
type HarnessEntrypointResolver map[string]string

// WorkerEntrypoints locates every harness worker in a yaaf checkout or image.
func WorkerEntrypoints(repoRoot string) HarnessEntrypointResolver {
	return HarnessEntrypointResolver{
		spec.HarnessClaudeAgentSDK: filepath.Join(repoRoot, "workers", "worker-claude", "dist", "index.js"),
		spec.HarnessOpenAIAgents:   filepath.Join(repoRoot, "workers", "worker-openai", "dist", "index.js"),
		spec.HarnessPi:             filepath.Join(repoRoot, "workers", "worker-pi", "dist", "index.js"),
		spec.HarnessGoogleADK:      filepath.Join(repoRoot, "workers", "worker-python", "worker.py"),
		spec.HarnessAntigravitySDK: filepath.Join(repoRoot, "workers", "worker-antigravity", "worker.py"),
	}
}

// ProcessDriver runs polyglot harness workers (TypeScript via Node, Python via Python3)
// in a strictly scrubbed local child process (zero host secrets / zero OAuth tokens).
type ProcessDriver struct {
	NodeBin     string
	PythonBin   string
	Entrypoints HarnessEntrypointResolver
}

func (d *ProcessDriver) Name() string { return "local-process" }

func (d *ProcessDriver) ExecuteTurn(ctx context.Context, startCmd protocol.StartRunCommand, onEvent func(protocol.CanonicalEvent)) error {
	entry, ok := d.Entrypoints[startCmd.Agent.Runtime.Harness]
	if !ok {
		return fmt.Errorf("no worker entrypoint registered for harness %q", startCmd.Agent.Runtime.Harness)
	}

	interpreter := d.NodeBin
	if strings.HasSuffix(entry, ".py") {
		interpreter = d.PythonBin
		if interpreter == "" {
			interpreter = workerPython(entry)
		}
	} else if interpreter == "" {
		interpreter = "node"
	}

	proc := exec.CommandContext(ctx, interpreter, entry)
	proc.Dir = startCmd.WorkspaceDir
	// Scrubbed environment: ONLY safe system vars + explicit provider endpoint config.
	// Deliberately strips any YAAF_VAULT_KEY, OAUTH_*, AWS_*, or Control Plane secrets!
	proc.Env = buildScrubbedEnv(startCmd.ProviderEnv)

	stdin, err := proc.StdinPipe()
	if err != nil {
		return fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := proc.StdoutPipe()
	if err != nil {
		return fmt.Errorf("stdout pipe: %w", err)
	}
	stderr, err := proc.StderrPipe()
	if err != nil {
		return fmt.Errorf("stderr pipe: %w", err)
	}

	if err := proc.Start(); err != nil {
		return fmt.Errorf("start worker %s: %w", startCmd.Agent.Runtime.Harness, err)
	}

	// Capture stderr for diagnostics on failure.
	var stderrBuf strings.Builder
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(&stderrBuf, stderr)
	}()

	// Send StartRun NDJSON command on stdin.
	wireCmd := protocol.WorkerCommand{
		Type:     protocol.CmdStartRun,
		StartRun: &startCmd,
	}
	payload, err := json.Marshal(wireCmd)
	if err != nil {
		_ = proc.Process.Kill()
		return err
	}
	if _, err := stdin.Write(append(payload, '\n')); err != nil {
		_ = proc.Process.Kill()
		return fmt.Errorf("write start_run: %w", err)
	}
	_ = stdin.Close()

	// Stream NDJSON canonical events from worker stdout.
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev protocol.CanonicalEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			// Ignore non-JSON diagnostic lines from underlying SDKs.
			continue
		}
		if ev.RunID == "" {
			ev.RunID = startCmd.RunID
		}
		if ev.ThreadID == "" {
			ev.ThreadID = startCmd.ThreadID
		}
		if ev.Harness == "" {
			ev.Harness = startCmd.Agent.Runtime.Harness
		}
		if ev.Model == "" {
			ev.Model = startCmd.Agent.Runtime.Model
		}
		onEvent(ev)
	}

	waitErr := proc.Wait()
	<-stderrDone
	if waitErr != nil {
		return fmt.Errorf("worker %s exited with error: %w (stderr: %s)", startCmd.Agent.Runtime.Harness, waitErr, strings.TrimSpace(stderrBuf.String()))
	}
	return nil
}

// workerPython is the interpreter for a Python worker: the virtual environment
// beside it when there is one (`make antigravity` and the container images
// install Google's SDK there), otherwise the host's python3.
func workerPython(entry string) string {
	venv := filepath.Join(filepath.Dir(entry), ".venv", "bin", "python")
	if _, err := os.Stat(venv); err == nil {
		return venv
	}
	return "python3"
}

// DockerDriver runs harness workers inside ephemeral, isolated Docker containers
// with bind-mounted workspace & scrubbed environment (Phase 1 container runtime).
type DockerDriver struct {
	DockerBin   string
	Image       string // for the Node workers; defaults to node:22-slim
	PythonImage string // for the Python workers; defaults to python:3.12-slim
	// AntigravityImage has Google's Antigravity SDK installed; it defaults to
	// this release's yaaf-worker-antigravity image.
	AntigravityImage string
	RepoRoot         string
	Entrypoints      HarnessEntrypointResolver
}

func (d *DockerDriver) Name() string { return "local-docker" }

// containerNativeDir is where a container has the harness's session state.
const containerNativeDir = "/yaaf-native"

func (d *DockerDriver) ExecuteTurn(ctx context.Context, startCmd protocol.StartRunCommand, onEvent func(protocol.CanonicalEvent)) error {
	entry, ok := d.Entrypoints[startCmd.Agent.Runtime.Harness]
	if !ok {
		return fmt.Errorf("no worker entrypoint registered for harness %q", startCmd.Agent.Runtime.Harness)
	}
	dockerBin := d.DockerBin
	if dockerBin == "" {
		dockerBin = "docker"
	}
	image, interpreter := d.Image, "node"
	if image == "" {
		image = "node:22-slim"
	}
	if strings.HasSuffix(entry, ".py") {
		image, interpreter = d.PythonImage, "python3"
		if image == "" {
			image = "python:3.12-slim"
		}
		if startCmd.Agent.Runtime.Harness == spec.HarnessAntigravitySDK && startCmd.ProviderEnv["YAAF_AGY_MODE"] != "compat" {
			image = d.AntigravityImage
			if image == "" {
				image = "ghcr.io/kimayatech/yaaf-worker-antigravity:" + version.Version
			}
		}
	}
	relEntry, err := filepath.Rel(d.RepoRoot, entry)
	if err != nil {
		return err
	}

	// Translate localhost MCP proxy URL for container access on Docker Desktop/Linux.
	containerCmd := startCmd
	containerCmd.WorkspaceDir = "/workspace"
	containerCmd.MCPProxyURL = strings.Replace(startCmd.MCPProxyURL, "127.0.0.1", "host.docker.internal", 1)

	args := []string{
		"run", "--rm", "-i",
		"--add-host=host.docker.internal:host-gateway",
		"-v", d.RepoRoot + ":/yaaf:ro",
		"-v", startCmd.WorkspaceDir + ":/workspace:rw",
		"-w", "/workspace",
	}
	env := maps.Clone(startCmd.ProviderEnv)
	if env == nil {
		env = map[string]string{}
	}
	if startCmd.NativeStatePath != "" {
		// The harness's session state and Claude's config, so the next turn goes on with
		// the same session. They stay outside the workspace.
		args = append(args, "-v", filepath.Dir(startCmd.NativeStatePath)+":"+containerNativeDir+":rw")
		containerCmd.NativeStatePath = containerNativeDir + "/" + filepath.Base(startCmd.NativeStatePath)
		env["CLAUDE_CONFIG_DIR"] = containerNativeDir + "/home/.claude"
	}
	// Values go through the docker CLI's environment ("-e NAME"), not its
	// argv: argv is world-readable in /proc/<pid>/cmdline and holds the run's
	// session token otherwise.
	cliEnv := os.Environ()
	for k, v := range env {
		if k == "GOOGLE_APPLICATION_CREDENTIALS" {
			// A path on this host: the container needs the file itself.
			const mounted = "/run/yaaf/google-credentials.json"
			args = append(args, "-v", v+":"+mounted+":ro")
			v = mounted
		}
		v = strings.Replace(v, "127.0.0.1", "host.docker.internal", 1)
		args = append(args, "-e", k)
		cliEnv = append(cliEnv, k+"="+v)
	}
	// Same user and entrypoint for every image: the worker images set their own.
	args = append(args, "--user", "0:0")
	entryPath := "/yaaf/" + filepath.ToSlash(relEntry)
	if runtime.GOOS == "linux" && os.Getuid() > 0 {
		// The container's root owns what it writes. Give it to the owner of the workspace,
		// so that the agent plane can read, change and delete the thread's files. Asking for
		// the owner in there is right for a rootless Docker too.
		args = append(args, "--entrypoint", "sh", image, "-c",
			`"$@"; code=$?; for d in /workspace `+containerNativeDir+`; do [ -d "$d" ] && chown -Rh "$(stat -c %u:%g "$d")" "$d"; done; exit $code`,
			"sh", interpreter, entryPath)
	} else {
		args = append(args, "--entrypoint", interpreter, image, entryPath)
	}

	proc := exec.CommandContext(ctx, dockerBin, args...)
	proc.Env = cliEnv
	stdin, err := proc.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := proc.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := proc.StderrPipe()
	if err != nil {
		return err
	}
	if err := proc.Start(); err != nil {
		return fmt.Errorf("start docker worker: %w", err)
	}

	var stderrBuf strings.Builder
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(&stderrBuf, stderr)
	}()

	payload, _ := json.Marshal(protocol.WorkerCommand{Type: protocol.CmdStartRun, StartRun: &containerCmd})
	_, _ = stdin.Write(append(payload, '\n'))
	_ = stdin.Close()

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev protocol.CanonicalEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		onEvent(ev)
	}
	waitErr := proc.Wait()
	<-stderrDone
	if waitErr != nil {
		return fmt.Errorf("docker worker failed: %w (stderr: %s)", waitErr, strings.TrimSpace(stderrBuf.String()))
	}
	return nil
}

func buildScrubbedEnv(providerEnv map[string]string) []string {
	allowedHostKeys := []string{"PATH", "HOME", "TMPDIR", "LANG", "NODE_ENV"}
	env := make([]string, 0, len(allowedHostKeys)+len(providerEnv)+1)
	for _, k := range allowedHostKeys {
		if _, set := providerEnv[k]; set {
			continue // the data plane chose this one (e.g. an isolated HOME)
		}
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	env = append(env, "YAAF_SANDBOX_ISOLATED=true")
	for k, v := range providerEnv {
		env = append(env, k+"="+v)
	}
	return env
}

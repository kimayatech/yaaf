package drivers

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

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
	// A worker starts programs of its own (a CLI, a shell, tool servers). End them with
	// the turn, and don't wait for one that keeps the worker's output open.
	var grace time.Duration
	if startCmd.Agent.Runtime.LongRunning {
		grace = 2 * time.Second // to write down the session, which the run goes on from
	}
	killWithChildren(proc, grace)
	proc.WaitDelay = 5 * time.Second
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
	if !startCmd.Agent.Runtime.LongRunning { // see streamWorker
		_ = stdin.Close()
	}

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

	relay   dockerRelay
	sandbox dockerSandbox
}

func (d *DockerDriver) nodeWorkerImage() string {
	if d.Image != "" {
		return d.Image
	}
	return nodeImage
}

func (d *DockerDriver) pythonWorkerImage() string {
	return cmp.Or(d.PythonImage, "python:3.12-slim")
}

// workerImage returns the image for the run's harness.
func (d *DockerDriver) workerImage(cmd protocol.StartRunCommand) string {
	switch {
	case !spec.PythonHarness(cmd.Agent.Runtime.Harness):
		if cmd.Git != nil && d.Image == "" {
			return nodeGitImage
		}
		return d.nodeWorkerImage()
	case cmd.Agent.Runtime.Harness == spec.HarnessAntigravitySDK && cmd.ProviderEnv["YAAF_AGY_MODE"] != "compat":
		return cmp.Or(d.AntigravityImage, "ghcr.io/kimayatech/yaaf-worker-antigravity:"+version.Version)
	case cmd.Git != nil && d.PythonImage == "":
		return pythonGitImage
	}
	return d.pythonWorkerImage()
}

func (d *DockerDriver) Name() string { return "local-docker" }

// MaxRunTime is when a long-running run ends whatever it waits for.
const MaxRunTime = 7 * 24 * time.Hour

// containerNativeDir is where a container has the harness's session state.
const containerNativeDir = "/yaaf-native"

// containerScript runs the worker, passes docker stop on to it, and then, if $0 is "chown",
// gives what the container's root wrote to the owner of the workspace. The agent plane can
// then read, change and delete the thread's files. Asking for the owner in there is right
// for a rootless Docker too.
const containerScript = `exec 3<&0
"$@" <&3 &
pid=$!
trap 'kill -TERM $pid; { sleep 5; kill -KILL $pid; } 2>/dev/null &' TERM
wait $pid; code=$?
while kill -0 $pid 2>/dev/null; do wait $pid; code=$?; done
trap '' TERM
if [ "$0" = chown ]; then
  for d in /workspace ` + containerNativeDir + `; do [ -d "$d" ] && chown -Rh "$(stat -c %u:%g "$d")" "$d"; done
fi
exit $code`

func (d *DockerDriver) ExecuteTurn(ctx context.Context, startCmd protocol.StartRunCommand, onEvent func(protocol.CanonicalEvent)) error {
	entry, ok := d.Entrypoints[startCmd.Agent.Runtime.Harness]
	if !ok {
		return fmt.Errorf("no worker entrypoint registered for harness %q", startCmd.Agent.Runtime.Harness)
	}
	dockerBin := d.bin()
	image, python := d.workerImage(startCmd), spec.PythonHarness(startCmd.Agent.Runtime.Harness)
	relEntry, err := filepath.Rel(d.RepoRoot, entry)
	if err != nil {
		return err
	}

	var closed []string // arguments for a sandbox with an environment
	var closedEnv map[string]string
	if e := startCmd.Environment; e != nil {
		if e.Image != "" {
			image = e.Image
		}
		if startCmd, closed, closedEnv, err = d.environment(ctx, startCmd); err != nil {
			return fmt.Errorf("prepare the sandbox's environment: %w", err)
		}
	}
	interpreter := cmp.Or(closedEnv["YAAF_NODE"], "node")
	if python {
		interpreter = "python3"
	}

	// Translate localhost MCP proxy URL for container access on Docker Desktop/Linux.
	containerCmd := startCmd
	containerCmd.Environment = nil // the worker has no use for it
	containerCmd.WorkspaceDir = "/workspace"
	reach := func(s string) string { return strings.Replace(s, "127.0.0.1", "host.docker.internal", 1) }
	if closed != nil {
		reach = func(s string) string { return s } // they are on its own 127.0.0.1
	}
	containerCmd.MCPProxyURL = reach(startCmd.MCPProxyURL)
	containerCmd.MessagesURL = reach(startCmd.MessagesURL)
	containerCmd.Git = gitAt(startCmd.Git, reach)

	name := "yaaf-turn-" + strings.ToLower(rand.Text())
	if startCmd.Agent.Runtime.LongRunning {
		// The same for all of its sandboxes, so that there is one at a time.
		name = "yaaf-run-" + containerName(startCmd.RunID)
		rm := exec.CommandContext(ctx, dockerBin, "rm", "-f", name)
		if out, err := rm.CombinedOutput(); err != nil && !bytes.Contains(out, []byte("No such container")) {
			return fmt.Errorf("remove the run's last container: %w (%s)", err, bytes.TrimSpace(out))
		}
	}
	args := []string{
		"run", "--rm", "-i", "--name", name,
		"-v", d.RepoRoot + ":/yaaf:ro",
		"-v", startCmd.WorkspaceDir + ":/workspace:rw",
		"-w", "/workspace",
	}
	if closed != nil {
		args = append(args, closed...)
	} else {
		args = append(args, "--add-host=host.docker.internal:host-gateway")
	}
	env := maps.Clone(startCmd.ProviderEnv)
	if env == nil {
		env = map[string]string{}
	}
	maps.Copy(env, closedEnv)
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
		v = reach(v)
		args = append(args, "-e", k)
		cliEnv = append(cliEnv, k+"="+v)
	}
	// Same user and entrypoint for every image: the worker images set their own.
	script := containerScript
	if closed != nil {
		script = environmentScript + script
	}
	command := []string{interpreter, "/yaaf/" + filepath.ToSlash(relEntry)}
	if startCmd.SandboxTools || startCmd.Git != nil || len(startCmd.Agent.Policies.Checks) > 0 || python && closed != nil {
		mounts, bin, err := d.sandboxBin(ctx)
		if err != nil {
			return err
		}
		args, command = append(args, mounts...), append([]string{bin}, command...)
	}
	args = append(args, "--user", "0:0", "--entrypoint", "sh", image, "-c", script)
	if runtime.GOOS == "linux" && os.Getuid() > 0 {
		args = append(args, "chown")
	} else {
		args = append(args, "keep")
	}
	args = append(args, command...)

	proc := exec.CommandContext(ctx, dockerBin, args...)
	proc.Env = cliEnv
	stop := func(args ...string) error {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
		defer cancel()
		return exec.CommandContext(sctx, dockerBin, args...).Run()
	}
	err = streamWorker(ctx, proc, containerCmd, func(<-chan struct{}) error { return stop("stop", "-t", "30", name) }, 40*time.Second, onEvent)
	if ctx.Err() != nil {
		_ = stop("rm", "-f", name) // usually gone already
	}
	if closed != nil {
		err = imageError(err, image)
	}
	if err != nil {
		return fmt.Errorf("docker worker failed: %w", err)
	}
	return nil
}

// maxSilence is after how long a sandbox that sends nothing counts as lost.
var maxSilence = 6 * protocol.KeepAlive

// maxStart is how long it may take to send its first line: a cluster may have to add a node
// and pull the image.
const maxStart = 15 * time.Minute

func containerName(id string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			return r
		}
		return '-'
	}, id)
}

// streamWorker runs a command that ends in a worker inside a sandbox, and passes on the
// worker's events. When ctx ends it calls stop, which asks the sandbox to end, and lets the
// worker's last events and files come through for up to grace. ended is closed when the
// command's output ends. A turn that completed in
// that time counts as completed.
func streamWorker(ctx context.Context, proc *exec.Cmd, cmd protocol.StartRunCommand, stop func(ended <-chan struct{}) error, grace time.Duration, onEvent func(protocol.CanonicalEvent)) error {
	ended := make(chan struct{})
	proc.Cancel = func() error {
		if err := stop(ended); err != nil {
			return proc.Process.Kill()
		}
		return nil
	}
	proc.WaitDelay = grace
	var stderr strings.Builder
	proc.Stderr = &stderr
	stdin, err := proc.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := proc.StdoutPipe()
	if err != nil {
		return err
	}
	if err := proc.Start(); err != nil {
		return err
	}
	payload, _ := json.Marshal(protocol.WorkerCommand{Type: protocol.CmdStartRun, StartRun: &cmd})
	_, _ = stdin.Write(append(payload, '\n'))
	// A long-running run's worker stops when its input ends, which it does if this process
	// is killed: the run then goes on in another sandbox.
	if !cmd.Agent.Runtime.LongRunning {
		_ = stdin.Close()
	}

	// A node can disappear without closing the connection. The pods of long-running runs are
	// never silent, once they started.
	var silent *time.Timer
	if cmd.Agent.Runtime.LongRunning && cmd.FilesURL != "" {
		silent = time.AfterFunc(maxStart, func() { _ = proc.Process.Kill() })
		defer silent.Stop()
	}
	completed, last := false, 0
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		if silent != nil {
			silent.Stop() // while onEvent may wait for the control plane
		}
		var ev struct {
			protocol.CanonicalEvent
			Line int `json:"line"` // from yaaf-sandbox
		}
		if json.Unmarshal(bytes.TrimSpace(sc.Bytes()), &ev) == nil && (ev.Line == 0 || ev.Line > last) {
			last = max(last, ev.Line)
			completed = completed || ev.Type == protocol.EventRunCompleted
			onEvent(ev.CanonicalEvent)
		}
		if silent != nil {
			silent.Reset(maxSilence)
		}
	}
	close(ended)
	err = proc.Wait()
	if err == nil || (completed && ctx.Err() != nil) {
		return nil
	}
	if ctx.Err() != nil {
		err = fmt.Errorf("stopped: %w (%v)", ctx.Err(), err)
	}
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		return fmt.Errorf("%w (stderr: %s)", err, msg)
	}
	return err
}

// WorkerEnv is the environment that the process driver gives a worker.
func WorkerEnv(providerEnv map[string]string) []string { return buildScrubbedEnv(providerEnv) }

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

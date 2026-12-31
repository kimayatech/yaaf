package drivers

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// A container with an environment has no network. It reaches yaaf's proxies like this:
//
//	program -> 127.0.0.1:port in the container -> unix socket -> relay container -> proxy
//
// The relay is one container for all, on Docker's normal network. It passes connections on
// to the two proxies and to nothing else. The sockets are in a volume of the relay, which
// the sandboxes have read-only.

//go:embed relay.js
var relayScript string

const (
	nodeImage = "node:22-slim"
	// nodeGitImage is the same with Git and tools to build with, for a run with repositories.
	nodeGitImage   = "node:22"
	pythonGitImage = "python:3.12"
	// nodeVolume holds nodeImage's Node, for images that have none.
	nodeVolume = "yaaf-node-22"
	relayDir   = "/run/yaaf-relay"
	cannotRun  = 78 // the exit code for an image that yaaf's Node doesn't run in
)

// environmentScript is what comes before the command of a container with an environment.
const environmentScript = `"$YAAF_NODE" --version >/dev/null 2>&1 || exit 78
"$YAAF_NODE" -e "$YAAF_RELAY" sandbox $YAAF_PORTS </dev/null &
i=0
while [ ! -e /tmp/.yaaf-relay ]; do
  i=$((i+1)); [ $i -gt 200 ] && { echo "yaaf: the way to the proxies didn't open" >&2; exit 1; }
  sleep 0.05
done
export HTTP_PROXY="$YAAF_PROXY" HTTPS_PROXY="$YAAF_PROXY" http_proxy="$YAAF_PROXY" https_proxy="$YAAF_PROXY"
export ` + protocol.WorkerPathVar + `="$PATH"
export PATH="` + protocol.AgentInstallDir + `/bin:` + protocol.EnvironmentDir + `/bin:` + protocol.EnvironmentDir + `/.local/bin:$PATH"
for d in ` + protocol.EnvironmentDir + `/lib/python3.*/site-packages; do
  [ -d "$d" ] && export PYTHONPATH="` + protocol.AgentInstallDir + `${d#` + protocol.EnvironmentDir + `}:$d${PYTHONPATH:+:$PYTHONPATH}"
done
unset YAAF_RELAY YAAF_PORTS YAAF_PROXY
`

// giveBack makes the owner of the environment's folder the owner of what is in it.
const giveBack = `chown -Rh "$(stat -c %u:%g ` + protocol.EnvironmentDir + `)" ` + protocol.EnvironmentDir

type dockerRelay struct {
	mu     sync.Mutex
	name   string
	in     io.WriteCloser  // the relay ends when this is closed, or this process dies
	ready  chan struct{}   // gets one for each port
	gone   chan struct{}   // closed when it ended
	ports  map[string]bool // that it passes on
	stderr *bytes.Buffer
	node   bool // nodeVolume was filled
}

func (d *DockerDriver) bin() string {
	if d.DockerBin != "" {
		return d.DockerBin
	}
	return "docker"
}

// Close ends the relay container.
func (d *DockerDriver) Close() {
	d.relay.mu.Lock()
	defer d.relay.mu.Unlock()
	if d.relay.in != nil {
		_ = d.relay.in.Close()
		select {
		case <-d.relay.gone:
		case <-time.After(5 * time.Second):
			_ = exec.Command(d.bin(), "rm", "-f", "-v", d.relay.name).Run()
		}
		d.relay.in = nil
	}
}

// startRelay makes sure that the relay runs and passes on to the proxies, given as port and
// host. It returns the relay's name.
func (d *DockerDriver) startRelay(ctx context.Context, proxies map[string]string) (string, error) {
	r := &d.relay
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.in != nil {
		select {
		case <-r.gone:
			r.in = nil
		default:
		}
	}
	if r.in == nil {
		if err := r.start(d.bin()); err != nil {
			return "", err
		}
	}
	for port, host := range proxies {
		if r.ports[port] {
			continue
		}
		_, err := fmt.Fprintf(r.in, "%s %s\n", port, host)
		if err == nil {
			select {
			case <-r.ready:
			case <-r.gone:
				err = errors.New("it ended")
			case <-ctx.Done():
				err = ctx.Err()
			}
		}
		if err != nil {
			_ = r.in.Close() // the next one that needs it starts another
			<-r.gone
			r.in = nil
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", fmt.Errorf("the relay container: %w (%s)", err, strings.TrimSpace(r.stderr.String()))
		}
		r.ports[port] = true
	}
	return r.name, nil
}

func (r *dockerRelay) start(docker string) error {
	r.name = "yaaf-relay-" + strings.ToLower(rand.Text())
	proc := exec.Command(docker, "run", "--rm", "-i", "--name", r.name, "--add-host=host.docker.internal:host-gateway",
		"--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "-v", relayDir,
		"--entrypoint", "node", nodeImage, "-e", relayScript, "relay") // it outlives this turn
	r.stderr = &bytes.Buffer{}
	proc.Stderr = r.stderr
	in, err := proc.StdinPipe()
	if err != nil {
		return err
	}
	out, err := proc.StdoutPipe()
	if err != nil {
		return err
	}
	if err := proc.Start(); err != nil {
		return fmt.Errorf("start the relay container: %w", err)
	}
	ready, gone := make(chan struct{}, 16), make(chan struct{})
	go func() {
		for sc := bufio.NewScanner(out); sc.Scan(); {
			ready <- struct{}{}
		}
		_ = proc.Wait()
		close(gone)
	}()
	r.in, r.ready, r.gone, r.ports = in, ready, gone, map[string]bool{}
	return nil
}

// fillNodeVolume copies Node into a volume. Docker does that when an empty volume is mounted
// over a folder of an image.
func (d *DockerDriver) fillNodeVolume(ctx context.Context) error {
	d.relay.mu.Lock()
	defer d.relay.mu.Unlock()
	if d.relay.node {
		return nil
	}
	for try := 1; ; try++ {
		out, err := exec.CommandContext(ctx, d.bin(), "run", "--rm", "--network", "none", "-v", nodeVolume+":/usr/local", "--entrypoint", "node", nodeImage, "--version").CombinedOutput()
		if err == nil {
			d.relay.node = true
			return nil
		}
		// Another agent plane on this machine may be filling it: until then Node isn't there.
		if try == 10 || ctx.Err() != nil {
			return fmt.Errorf("prepare Node for the image: %w (%s)", err, bytes.TrimSpace(out))
		}
		time.Sleep(time.Second)
	}
}

// environment returns the command as a container with an environment needs it, the docker
// arguments for that, and the container's additional variables.
func (d *DockerDriver) environment(ctx context.Context, cmd protocol.StartRunCommand) (protocol.StartRunCommand, []string, map[string]string, error) {
	fail := func(err error) (protocol.StartRunCommand, []string, map[string]string, error) {
		return cmd, nil, nil, err
	}
	var ports []string
	proxies := map[string]string{}
	inside := func(s string) string { return s }
	for _, addr := range []string{hostPort(cmd.MCPProxyURL), hostPort(cmd.ProviderEnv["ANTHROPIC_BASE_URL"])} {
		host, port, err := net.SplitHostPort(addr)
		if err != nil || slices.Contains(ports, port) {
			continue
		}
		if host == "127.0.0.1" {
			host = "host.docker.internal"
		}
		ports, proxies[port] = append(ports, port), host
		next := inside
		inside = func(s string) string {
			return strings.ReplaceAll(next(s), "http://"+addr, "http://127.0.0.1:"+port)
		}
	}
	relay, err := d.startRelay(ctx, proxies)
	if err != nil {
		return fail(err)
	}
	node, image := "node", cmd.Environment.Image
	args := []string{"--network", "none", "--volumes-from", relay + ":ro", "--pids-limit", "4096"}
	if image != "" || spec.PythonHarness(cmd.Agent.Runtime.Harness) {
		if err := d.fillNodeVolume(ctx); err != nil {
			return fail(err)
		}
		node = "/yaaf-node/bin/node"
		args = append(args, "-v", nodeVolume+":/yaaf-node:ro")
	}
	if r := cmd.Environment.Resources; r.CPU > 0 {
		args = append(args, "--cpus", strconv.FormatFloat(r.CPU, 'f', -1, 64))
	}
	if m := cmd.Environment.Resources.MemoryMB; m > 0 {
		args = append(args, "--memory", strconv.Itoa(m)+"m", "--memory-swap", strconv.Itoa(m)+"m")
	}
	if dir := cmd.Environment.Dir; dir != "" {
		mode := ":ro"
		if cmd.Environment.Script != "" {
			mode = ":rw"
		}
		args = append(args, "-v", dir+":"+protocol.EnvironmentDir+mode)
	}
	cmd.MCPProxyURL, cmd.MessagesURL = inside(cmd.MCPProxyURL), inside(cmd.MessagesURL)
	cmd.Git = gitAt(cmd.Git, inside)
	env := map[string]string{}
	for k, v := range cmd.ProviderEnv {
		env[k] = inside(v)
	}
	cmd.ProviderEnv = env
	extra := environmentEnv(cmd)
	extra["YAAF_NODE"], extra["YAAF_RELAY"], extra["YAAF_PORTS"] = node, relayScript, strings.Join(ports, " ")
	// Under another name, because the docker command would use these itself.
	extra["YAAF_PROXY"] = extra["HTTP_PROXY"]
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		delete(extra, k)
	}
	return cmd, args, extra, nil
}

// SetupEnvironment runs the setup in a container that has cmd.Environment.Dir as /env.
func (d *DockerDriver) SetupEnvironment(ctx context.Context, cmd protocol.StartRunCommand, say func(line string)) error {
	image := cmd.Environment.Image
	if image == "" {
		image = d.nodeWorkerImage()
		if spec.PythonHarness(cmd.Agent.Runtime.Harness) {
			image = d.pythonWorkerImage()
		}
	}
	cmd, args, env, err := d.environment(ctx, cmd)
	if err != nil {
		return err
	}
	name := "yaaf-setup-" + strings.ToLower(rand.Text())
	args = append([]string{"run", "--rm", "-i", "--name", name, "-w", "/"}, args...)
	cliEnv := os.Environ()
	for k, v := range env {
		args, cliEnv = append(args, "-e", k), append(cliEnv, k+"="+v)
	}
	args = append(args, "--user", "0:0", "--entrypoint", "sh", image, "-c", environmentScript+`
cat > /tmp/yaaf-setup
sh /tmp/yaaf-setup </dev/null 2>&1
code=$?
case $code in 78|127) code=1 ;; esac # which imageError has another meaning for
`+giveBack+`
exit $code`)
	proc := exec.CommandContext(ctx, d.bin(), args...)
	proc.Env = cliEnv
	proc.Stdin = strings.NewReader(cmd.Environment.Script)
	proc.WaitDelay = 5 * time.Second
	out, in := io.Pipe()
	proc.Stdout, proc.Stderr = in, in
	read := make(chan struct{})
	go func() {
		defer close(read)
		sayLines(out, say)
	}()
	err = proc.Run()
	_ = in.Close()
	<-read
	if ctx.Err() != nil {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = exec.CommandContext(rctx, d.bin(), "rm", "-f", name).Run()
		if dir := cmd.Environment.Dir; dir != "" {
			// It didn't get to give its files, which are root's, to the agent plane's user.
			out, err := exec.CommandContext(rctx, d.bin(), "run", "--rm", "--network", "none", "--user", "0:0", "-v", dir+":"+protocol.EnvironmentDir,
				"--entrypoint", "sh", image, "-c", giveBack).CombinedOutput()
			if err != nil {
				log.Printf("docker: files of a setup that was stopped can be left in %s: %v (%s)", dir, err, bytes.TrimSpace(out))
			}
		}
		return ctx.Err()
	}
	return imageError(err, image)
}

// imageError explains the exit code of environmentScript.
func imageError(err error, image string) error {
	var exit *exec.ExitError
	if errors.As(err, &exit) && (exit.ExitCode() == cannotRun || exit.ExitCode() == 127) {
		return errors.New(protocol.CannotRunIn(image))
	}
	return err
}

// sayLines passes on what a program prints, line by line. Lines without an end are cut.
func sayLines(r io.Reader, say func(string)) {
	br := bufio.NewReaderSize(r, 8<<10)
	for {
		line, more, err := br.ReadLine()
		if err != nil {
			return
		}
		say(string(line))
		for more && err == nil {
			_, more, err = br.ReadLine()
		}
	}
}

package dataplane

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/drivers"
	"github.com/kimayatech/yaaf/runtime/egress"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/spec"
)

var (
	// setupLimit is how long the setup of an environment may take.
	setupLimit = 30 * time.Minute
	// keepSetups is after how long without a run the result of a setup is removed. It is
	// longer than a run can last.
	keepSetups = 14 * 24 * time.Hour
	// maxArchive is how large the result can be, packed, for sandboxes that get a copy.
	maxArchive int64 = 2 << 30
)

type environmentKey struct{}

// WithSandboxEnvironment sets the environment that a run's sandboxes have.
func WithSandboxEnvironment(ctx context.Context, env *spec.SandboxEnvironment) context.Context {
	return context.WithValue(ctx, environmentKey{}, env)
}

func environmentOf(ctx context.Context) *spec.SandboxEnvironment {
	env, _ := ctx.Value(environmentKey{}).(*spec.SandboxEnvironment)
	return env
}

// environments keeps what the setups of environments installed, and lets their sandboxes
// out through the egress proxy.
type environments struct {
	dir        string
	listenHost string
	egress     *egress.Proxy

	mu     sync.Mutex
	setups map[string]*setup // in progress, by key
	grants map[string]grant  // by token
	closed net.Listener      // see closedPort

	stopping context.Context // ends the setups in progress
	stop     context.CancelFunc
	running  sync.WaitGroup
}

// setup is one in progress. err is set before done is closed.
type setup struct {
	done chan struct{}
	err  error
}

// grant lets a sandbox read or write one archive.
type grant struct {
	path  string
	write bool
}

func newEnvironments(dataDir, listenHost string) (*environments, error) {
	dir, err := filepath.Abs(filepath.Join(dataDir, "environments"))
	if err != nil {
		return nil, err
	}
	stopping, stop := context.WithCancel(context.Background())
	return &environments{
		stopping: stopping, stop: stop,
		dir: dir, listenHost: listenHost, egress: egress.New(envTrue("YAAF_ALLOW_PRIVATE_EGRESS")),
		setups: map[string]*setup{}, grants: map[string]grant{},
	}, nil
}

// SupportsEnvironments reports whether this plane's sandboxes can have an environment.
func (ap *AgentPlane) SupportsEnvironments() bool {
	_, ok := ap.driver.(drivers.EnvironmentDriver)
	return ok
}

// checkEnvironment refuses what this plane can't give a sandbox.
func (ap *AgentPlane) checkEnvironment(agent spec.AgentSpec, env *spec.SandboxEnvironment) error {
	if err := env.Validate(); err != nil {
		return fmt.Errorf("sandbox environment %q: %w", env.Name, err)
	}
	if !ap.SupportsEnvironments() {
		return fmt.Errorf("the agent has the sandbox environment %q, which needs the docker, kubernetes or gke-gvisor driver. This agent plane uses %s", env.Name, ap.driver.Name())
	}
	if env.Image != "" && spec.PythonHarness(agent.Runtime.Harness) {
		return fmt.Errorf("the sandbox environment %q has the image %s, and agents with the %s harness only work in yaaf's own image. Give the agent an environment without an image, or another harness", env.Name, env.Image, agent.Runtime.Harness)
	}
	for _, limit := range []struct {
		name, variable string
		want, max      float64
	}{
		{"CPUs", "YAAF_SANDBOX_MAX_CPU", env.Resources.CPU, 8},
		{"MB of memory", "YAAF_SANDBOX_MAX_MEMORY_MB", float64(env.Resources.MemoryMB), 16 << 10},
		{"GB of disk", "YAAF_SANDBOX_MAX_DISK_GB", float64(env.Resources.DiskGB), 50},
	} {
		most := limit.max
		if v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv(limit.variable)), 64); err == nil && v > 0 {
			most = v
		}
		if limit.want > most {
			return fmt.Errorf("sandbox environment %q asks for %v %s. This agent plane allows %v (%s)", env.Name, limit.want, limit.name, most, limit.variable)
		}
	}
	return nil
}

// setupKey names the result of a setup by everything that goes into it.
func setupKey(tenant, harness string, env *spec.SandboxEnvironment) string {
	parts := []any{tenant, env.ID, env.Image, env.Packages, env.SetupScript, env.Revision}
	if spec.PythonHarness(harness) {
		parts = append(parts, "python") // yaaf's image for these is another one
	}
	b, _ := json.Marshal(parts)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}

// setUpEnvironment makes sure that the environment's packages and script are installed,
// and returns where the result is, or "" if there is nothing to install. Runs that need the
// same one share it. It doesn't end with them: a run can have less time than it takes.
func (ap *AgentPlane) setUpEnvironment(ctx context.Context, t turn, env *spec.SandboxEnvironment) (string, error) {
	if !env.NeedsSetup() {
		return "", nil
	}
	tenant := TenantFromContext(ctx)
	if tenant == "" {
		tenant = t.agent.Metadata.Labels["tenantId"]
	}
	e := ap.envs
	key := setupKey(tenant, t.agent.Runtime.Harness, env)
	path := filepath.Join(e.dir, key)
	e.mu.Lock()
	if _, err := os.Stat(path); err == nil {
		now := time.Now()
		_ = os.Chtimes(path, now, now) // see keepSetups
		e.mu.Unlock()
		return path, nil
	}
	s := e.setups[key]
	if s == nil {
		if e.stopping.Err() != nil {
			e.mu.Unlock()
			return "", errors.New("the agent plane is stopping")
		}
		s = &setup{done: make(chan struct{})}
		e.setups[key] = s
		// The setup's events are this run's, for as long as it waits.
		var telling sync.Mutex
		tell := t.onEvent
		t.onEvent = func(ev protocol.CanonicalEvent) {
			telling.Lock()
			defer telling.Unlock()
			if tell != nil {
				tell(ev)
			}
		}
		defer func() {
			telling.Lock()
			defer telling.Unlock()
			tell = nil
		}()
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), setupLimit)
		context.AfterFunc(e.stopping, cancel)
		e.running.Go(func() {
			defer cancel()
			e.removeOld()
			s.err = ap.tellSetup(sctx, t, env, path)
			e.mu.Lock()
			delete(e.setups, key)
			e.mu.Unlock()
			close(s.done)
		})
	}
	e.mu.Unlock()
	select {
	case <-s.done:
		if ctx.Err() != nil {
			return "", ctx.Err() // both end when the agent plane stops
		}
		if s.err != nil {
			return "", s.err
		}
		return path, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (ap *AgentPlane) tellSetup(ctx context.Context, t turn, env *spec.SandboxEnvironment, path string) error {
	payload := func(status string) map[string]any { return map[string]any{"environment": env.Name, "status": status} }
	t.onEvent(t.event(protocol.EventEnvironmentSetup, payload("started")))
	began := time.Now()
	err := ap.runSetup(ctx, t, env, path)
	end := payload("completed")
	if err != nil {
		end = payload("failed")
	}
	end["durationMs"] = time.Since(began).Milliseconds()
	t.onEvent(t.event(protocol.EventEnvironmentSetup, end))
	return err
}

func (ap *AgentPlane) runSetup(ctx context.Context, t turn, env *spec.SandboxEnvironment, path string) error {
	e := ap.envs
	if err := os.MkdirAll(e.dir, 0o755); err != nil {
		return err
	}
	id := strings.ToLower(rand.Text())
	tmp := filepath.Join(e.dir, "tmp-"+id)
	defer os.RemoveAll(tmp)

	token, end := e.egress.Register(env.Network, t.refusedHost(env))
	defer end()
	cmd := protocol.StartRunCommand{
		RunID: "setup-" + id, ThreadID: t.threadID, Agent: t.agent,
		WorkspaceDir: "/workspace", MCPProxyURL: ap.mcpProxy.URL(),
		Environment: &protocol.SandboxSetup{Image: env.Image, Resources: env.Resources, Token: token, Script: drivers.SetupScript(env)},
	}
	cmd.Agent.Runtime.LongRunning = false // a setup starts over when it is interrupted
	cmd.Agent.Policies.Budgets.SandboxTimeoutSec = int(setupLimit / time.Second)
	if ap.remoteFiles() {
		port, err := ap.closedPort()
		if err != nil {
			return err
		}
		cmd.Environment.ArchiveURL, cmd.Environment.ClosedPort = ap.archiveURL(), port
		defer e.grant(token, grant{path: tmp, write: true})()
	} else {
		if err := os.Mkdir(tmp, 0o755); err != nil {
			return err
		}
		cmd.Environment.Dir = tmp
	}

	var last []string
	err := ap.driver.(drivers.EnvironmentDriver).SetupEnvironment(ctx, cmd, func(line string) {
		if last = append(last, line); len(last) > 20 {
			last = last[1:]
		}
	})
	switch {
	case ap.envs.stopping.Err() != nil:
		err = errors.New("the agent plane stopped")
	case ctx.Err() != nil:
		err = fmt.Errorf("it took longer than %s", setupLimit)
	case err == nil:
		if _, err = os.Stat(tmp); err == nil {
			err = os.Rename(tmp, path)
		}
	}
	if err != nil {
		return fmt.Errorf("the setup of the sandbox environment %q failed: %w\n%s", env.Name, err, strings.Join(last, "\n"))
	}
	return nil
}

// removeOld removes results that no run used for long, and what an earlier process left of
// a setup.
func (e *environments) removeOld() {
	entries, _ := os.ReadDir(e.dir)
	for _, d := range entries {
		fi, err := d.Info()
		if err != nil {
			continue
		}
		age := time.Since(fi.ModTime())
		if age > keepSetups || (strings.HasPrefix(d.Name(), "tmp-") && age > 24*time.Hour) {
			if err := os.RemoveAll(filepath.Join(e.dir, d.Name())); err != nil {
				log.Printf("environments: removing an old setup: %v", err)
			}
		}
	}
}

func (ap *AgentPlane) remoteFiles() bool {
	r, ok := ap.driver.(interface{ RemoteFiles() bool })
	return ok && r.RemoteFiles()
}

// closedPort opens a port that sandboxes with an environment must not reach. They try it, to
// see whether the cluster enforces their network policy.
func (ap *AgentPlane) closedPort() (int, error) {
	e := ap.envs
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed == nil {
		ln, err := net.Listen("tcp", net.JoinHostPort(e.listenHost, "0"))
		if err != nil {
			return 0, fmt.Errorf("open the port that shows whether sandboxes are closed: %w", err)
		}
		e.closed = ln
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				conn.Close()
			}
		}()
	}
	return e.closed.Addr().(*net.TCPAddr).Port, nil
}

// StopSetups ends the setups of sandbox environments that still run. Close waits for them.
func (ap *AgentPlane) StopSetups() {
	ap.envs.mu.Lock()
	defer ap.envs.mu.Unlock()
	ap.envs.stop()
}

// close waits until the sandboxes of setups are gone.
func (e *environments) close(ctx context.Context) {
	ended := make(chan struct{})
	go func() { e.running.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-ctx.Done():
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed != nil {
		e.closed.Close()
	}
}

func (ap *AgentPlane) archiveURL() string {
	return strings.TrimSuffix(ap.mcpProxy.URL(), "/mcp") + mcpproxy.ArchivePath
}

// sandboxSetup gives a run's sandbox its environment, until end is called.
func (ap *AgentPlane) sandboxSetup(t turn) (setup *protocol.SandboxSetup, end func(), err error) {
	if t.env == nil {
		return nil, func() {}, nil
	}
	port := 0
	if ap.remoteFiles() {
		if port, err = ap.closedPort(); err != nil {
			return nil, nil, err
		}
	}
	token, closeEgress := ap.envs.egress.Register(t.env.Network, t.refusedHost(t.env))
	setup = &protocol.SandboxSetup{Image: t.env.Image, Resources: t.env.Resources, Token: token, ClosedPort: port}
	if t.envResult == "" {
		return setup, closeEgress, nil
	}
	if !ap.remoteFiles() {
		setup.Dir = t.envResult
		return setup, closeEgress, nil
	}
	setup.ArchiveURL = ap.archiveURL()
	revoke := ap.envs.grant(token, grant{path: t.envResult})
	return setup, func() { revoke(); closeEgress() }, nil
}

// refusedHost reports a host that the environment doesn't allow.
func (t turn) refusedHost(env *spec.SandboxEnvironment) func(string) {
	return func(host string) {
		t.onEvent(t.event(protocol.EventPolicyBlocked, map[string]any{
			"toolName": "network", "action": spec.PolicyActionBlock, "host": host,
			"reason": fmt.Sprintf("The sandbox tried to reach %s, which the sandbox environment %q doesn't allow.", host, env.Name),
		}))
	}
}

func (e *environments) grant(token string, g grant) (revoke func()) {
	e.mu.Lock()
	e.grants[token] = g
	e.mu.Unlock()
	return func() {
		e.mu.Lock()
		delete(e.grants, token)
		e.mu.Unlock()
	}
}

// ServeHTTP gives sandboxes the result of a setup, and takes it from the setup's own.
func (e *environments) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	e.mu.Lock()
	g, ok := e.grants[token]
	e.mu.Unlock()
	switch {
	case !ok:
		http.Error(w, "invalid token", http.StatusUnauthorized)
	case r.Method == http.MethodGet && !g.write:
		f, err := os.Open(g.path)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = io.Copy(w, f)
	case r.Method == http.MethodPut && g.write:
		if err := receive(http.MaxBytesReader(w, r.Body, maxArchive), g.path); err != nil {
			var big *http.MaxBytesError
			if errors.As(err, &big) {
				http.Error(w, fmt.Sprintf("it is larger than %d MB, packed", maxArchive>>20), http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func receive(r io.Reader, path string) error {
	f, err := os.CreateTemp(filepath.Dir(path), "tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = io.Copy(f, r)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

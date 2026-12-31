// Package sandbox is what runs beside a harness worker in a sandbox. See cmd/yaaf-sandbox.
package sandbox

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/filesync"
	"github.com/kimayatech/yaaf/runtime/sandboxtools"
	"github.com/kimayatech/yaaf/spec"
)

var (
	// How long a transfer of files is tried again while the agent plane can't be reached.
	transferRetry = time.Minute
	// How long one may stand still, and how long all tries may take.
	transferIdle  = 90 * time.Second
	transferApply = 5 * time.Minute
	transferLimit = 15 * time.Minute
)

// Run starts the worker and returns its exit code.
func Run(worker []string, stdin io.Reader, stdout, stderr io.Writer) int {
	// The command is one line, without a limit on its length.
	in := bufio.NewReaderSize(stdin, 64<<10)
	line, err := in.ReadBytes('\n')
	if err != nil && (!errors.Is(err, io.EOF) || len(line) == 0) {
		fmt.Fprintf(stderr, "yaaf-sandbox: read the start_run command: %v\n", err)
		return 1
	}
	var cmd protocol.WorkerCommand
	if err := json.Unmarshal(line, &cmd); err != nil || cmd.StartRun == nil {
		fmt.Fprintf(stderr, "yaaf-sandbox: expected a start_run command (%v)\n", err)
		return 1
	}
	out := &events{to: stdout, hold: cmd.StartRun.FilesURL != "" || len(cmd.StartRun.Agent.Policies.Checks) > 0}
	s := &session{cmd: *cmd.StartRun, out: out, volume: os.Getenv(protocol.ThreadVolumeVar)}

	// Before the environment adds its folders to the PATH: a Python there isn't the worker's.
	if path, err := lookPath(worker[0], cmp.Or(os.Getenv(protocol.WorkerPathVar), os.Getenv("PATH"))); err == nil {
		worker = append([]string{path}, worker[1:]...)
	}
	_ = os.Unsetenv(protocol.WorkerPathVar)

	endTools := func() {}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	long := s.cmd.Agent.Runtime.LongRunning
	if long {
		// The input ends when the agent plane is gone. The run goes on in another sandbox.
		go func() {
			_, _ = io.Copy(io.Discard, in)
			stop()
		}()
	}
	if long {
		alive, end := context.WithCancel(context.Background())
		defer end()
		go out.keepAlive(alive)
	}
	if env := s.cmd.Environment; env != nil {
		// On Kubernetes they aren't in the pod, whose spec others can read.
		for _, name := range protocol.EnvironmentVars {
			if value, ok := s.cmd.ProviderEnv[name]; ok {
				_ = os.Setenv(name, value)
			}
		}
		if err := checkClosed(ctx, s.cmd); err != nil {
			if ctx.Err() == nil {
				s.emit(protocol.EventRunFailed, map[string]any{"error": err.Error()})
			}
			return 1
		}
		_ = os.Setenv("PATH", protocol.AgentInstallDir+"/bin:"+environmentDir+"/bin:"+environmentDir+"/.local/bin:"+os.Getenv("PATH"))
		if env.Script != "" {
			return s.setUp(ctx, stderr)
		}
		if env.ArchiveURL != "" {
			if err := s.fetchEnvironment(ctx); err != nil {
				fmt.Fprintf(stderr, "yaaf-sandbox: load what the environment's setup installed: %v\n", err)
				if ctx.Err() == nil && !long { // a long-running run gets another sandbox
					s.emit(protocol.EventRunFailed, map[string]any{"error": "could not load what the setup of the sandbox environment installed: " + err.Error()})
				}
				return 1
			}
		}
		if path := pythonPath(); path != "" {
			_ = os.Setenv("PYTHONPATH", path)
		}
	}
	if s.cmd.FilesURL != "" {
		if err := s.fetchFiles(ctx); err != nil {
			if ctx.Err() != nil {
				return 1 // stopped before it began
			}
			if long {
				fmt.Fprintf(stderr, "yaaf-sandbox: load the thread's files: %v\n", err)
				return 1 // the agent plane tries again in another sandbox
			}
			s.emit(protocol.EventRunFailed, map[string]any{"error": "could not load the thread's files into the sandbox: " + err.Error()})
			return 1
		}
	}

	if s.cmd.Git != nil {
		if err := s.checkOutRepositories(ctx); err != nil {
			if ctx.Err() == nil {
				s.emit(protocol.EventRunFailed, map[string]any{"error": err.Error()})
			}
			return 1
		}
		if text := s.repositoryInstructions(ctx); text != "" {
			system := &cmd.StartRun.Agent.Instructions.System
			*system = strings.TrimSpace(strings.TrimSpace(*system) + "\n\n" + text)
		}
		cmd.StartRun.Git = nil // done, and the worker has no use for it
	}
	if s.cmd.SandboxTools {
		closeTools, err := s.serveTools(&cmd)
		if err != nil {
			s.emit(protocol.EventRunFailed, map[string]any{"error": "could not start the sandbox's tools: " + err.Error()})
			return 1
		}
		defer closeTools()
		endTools = closeTools
	}
	if s.cmd.Git != nil || s.cmd.SandboxTools {
		if line, err = json.Marshal(cmd); err != nil {
			fmt.Fprintf(stderr, "yaaf-sandbox: %v\n", err)
			return 1
		}
		line = append(line, '\n')
	}

	proc := exec.CommandContext(ctx, worker[0], worker[1:]...)
	proc.Cancel = func() error { return proc.Process.Signal(syscall.SIGTERM) }
	proc.WaitDelay = 5 * time.Second
	if strings.HasSuffix(worker[len(worker)-1], ".py") {
		// The environment's packages are for the agent. Among the worker's own they could
		// replace those that it needs.
		proc.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
			return strings.HasPrefix(kv, "PYTHONPATH=") || strings.HasPrefix(kv, "PYTHONUSERBASE=")
		})
	}
	if long {
		in, err := proc.StdinPipe() // stays open as long as this process lives
		if err != nil {
			fmt.Fprintf(stderr, "yaaf-sandbox: %v\n", err)
			return 1
		}
		go func() { _, _ = in.Write(line) }()
	} else {
		proc.Stdin = bytes.NewReader(line)
	}
	// Not the file itself: what the agent leaves running would keep it open, and a warm
	// pod's kubectl exec waits for that.
	proc.Stderr = struct{ io.Writer }{stderr}
	proc.Stdout = out
	if err := proc.Start(); err != nil {
		msg := "could not start the worker: " + err.Error()
		if s.cmd.Environment != nil && s.cmd.Environment.Image != "" {
			msg = protocol.CannotRunIn(s.cmd.Environment.Image)
		}
		s.emit(protocol.EventRunFailed, map[string]any{"error": msg})
		return 1
	}
	background, endBackground := context.WithCancel(ctx)
	var running sync.WaitGroup
	if s.cmd.FilesURL != "" && s.cmd.CheckpointSec > 0 {
		running.Go(func() { s.checkpoints(background, time.Duration(s.cmd.CheckpointSec)*time.Second, stderr) })
	}
	// A program that the agent left running can hold on to the output. WaitDelay ends that.
	werr := proc.Wait()
	endTools() // before the files are saved
	endBackground()
	running.Wait()
	s.saveLinks() // not while a checkpoint does
	if errors.Is(werr, exec.ErrWaitDelay) {
		werr = nil
	}
	out.flush()
	if out.completed != nil && len(s.cmd.Agent.Policies.Checks) > 0 {
		s.check(ctx)
	}
	if s.cmd.FilesURL != "" {
		// Also after a failure: the next turn goes on with what this one did.
		if err := s.saveFiles(context.Background()); err != nil {
			fmt.Fprintf(stderr, "yaaf-sandbox: save the thread's files: %v\n", err)
			s.emit(protocol.EventPolicyWarning, map[string]any{
				"toolName": "workspace", "action": "warn",
				"reason": s.unsaved("The files that the agent changed in this turn could not be saved: ") + err.Error(),
			})
		}
	}
	if out.completed != nil {
		out.send(out.completed)
	}
	var exit *exec.ExitError
	switch {
	case werr == nil:
		return 0
	case errors.As(werr, &exit) && exit.ExitCode() > 0:
		return exit.ExitCode()
	}
	fmt.Fprintf(stderr, "yaaf-sandbox: worker: %v\n", werr)
	return 1
}

// lookPath finds a program in the folders of path.
func lookPath(name, path string) (string, error) {
	if strings.Contains(name, "/") {
		return name, nil
	}
	for _, dir := range filepath.SplitList(path) {
		if at, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return at, nil
		}
	}
	return "", exec.ErrNotFound
}

// serveTools starts the tools that run in this sandbox and has cmd point the worker to them.
// close ends them and what they started.
func (s *session) serveTools(cmd *protocol.WorkerCommand) (close func(), _ error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	box := s.box()
	srv := &http.Server{Handler: sandboxtools.Relay(box, s.cmd.MCPProxyURL, s.cmd.SessionToken), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	cmd.StartRun.MCPProxyURL = "http://" + ln.Addr().String() + "/mcp"
	return func() {
		_ = srv.Close() // which ends the calls in progress
		box.Close()
	}, nil
}

// box has the tools for this sandbox's workspace.
func (s *session) box() *sandboxtools.Box {
	workers := maps.Clone(s.cmd.ProviderEnv)
	if s.cmd.Environment != nil {
		for _, name := range protocol.EnvironmentVars {
			delete(workers, name)
		}
	}
	return sandboxtools.New(s.cmd.WorkspaceDir, sandboxtools.Env(os.Environ(), workers, s.cmd.SessionToken), func(name string, size int) {
		s.emit(protocol.EventArtifactCreated, map[string]any{"name": name, "sizeBytes": size})
	})
}

// check runs the agent's checks and reports each. The worker is gone by now.
func (s *session) check(ctx context.Context) {
	box := s.box()
	defer box.Close()
	home := s.cmd.WorkspaceDir
	if s.cmd.Git != nil && len(s.cmd.Git.Repositories) == 1 {
		home = filepath.Join(home, filepath.FromSlash(s.cmd.Git.Repositories[0].Path))
	}
	for _, c := range s.cmd.Agent.Policies.Checks {
		dir := home
		if c.Path != "" {
			dir = filepath.Join(s.cmd.WorkspaceDir, filepath.FromSlash(c.Path))
		}
		start := time.Now()
		output, passed := "", false
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			output = "[there is no folder " + cmp.Or(c.Path, filepath.Base(dir)) + " in the workspace]"
		} else {
			output, passed = box.Check(ctx, dir, c.Command, time.Duration(cmp.Or(c.TimeoutSec, spec.DefaultCheckTimeoutSec))*time.Second)
		}
		if ctx.Err() != nil {
			return // the run was stopped, which says nothing about the agent's work
		}
		s.emit(protocol.EventCheckCompleted, map[string]any{
			"name": c.Name, "command": c.Command, "passed": passed, "output": output, "durationMs": time.Since(start).Milliseconds(),
		})
	}
}

// events passes the worker's lines on. It holds back the one that ends the run, until the
// files are safe.
//
// It also numbers the lines. When kubectl loses its connection it can print the pod's whole
// log, and the agent plane must not take that for new events.
type events struct {
	mu        sync.Mutex
	n         int
	to        io.Writer
	hold      bool
	part      []byte
	completed []byte
}

func (e *events) Write(p []byte) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := len(p)
	for {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			e.part = append(e.part, p...)
			return n, nil
		}
		line := append(e.part, p[:i+1]...)
		e.part, p = nil, p[i+1:]
		if e.hold && isCompleted(line) {
			e.completed = line
		} else if err := e.put(line); err != nil {
			return n, err
		}
	}
}

func (e *events) send(line []byte) {
	e.mu.Lock()
	defer e.mu.Unlock()
	_ = e.put(line)
}

func (e *events) put(line []byte) error {
	if bytes.HasPrefix(line, []byte(`{"`)) {
		e.n++
		line = append(fmt.Appendf(nil, `{"line":%d,`, e.n), line[1:]...)
	}
	_, err := e.to.Write(line)
	return err
}

// keepAlive sends an empty line now and then. It tells the agent plane that this sandbox
// lives, and what is between them can cut a connection that is silent for long.
func (e *events) keepAlive(ctx context.Context) {
	t := time.NewTicker(protocol.KeepAlive)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.send([]byte("\n"))
		}
	}
}

// checkpoints saves the files while the worker runs, for the case that this sandbox is lost.
func (s *session) checkpoints(ctx context.Context, every time.Duration, stderr io.Writer) {
	told := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		s.saveLinks()
		if err := s.saveFiles(ctx); err != nil && ctx.Err() == nil {
			fmt.Fprintf(stderr, "yaaf-sandbox: save the thread's files meanwhile: %v\n", err)
			if !told {
				told = true
				s.emit(protocol.EventPolicyWarning, map[string]any{
					"toolName": "workspace", "action": "warn",
					"reason": s.unsaved("The agent's files could not be saved while it works, so its latest changes are lost if its sandbox is: ") + err.Error(),
				})
			}
		}
	}
}

// flush passes on a last line that has no end.
func (e *events) flush() {
	if len(bytes.TrimSpace(e.part)) > 0 {
		_, _ = e.Write([]byte("\n"))
	}
}

func isCompleted(line []byte) bool {
	if !bytes.Contains(line, []byte(protocol.EventRunCompleted)) {
		return false
	}
	var ev protocol.CanonicalEvent
	return json.Unmarshal(line, &ev) == nil && ev.Type == protocol.EventRunCompleted
}

type session struct {
	cmd  protocol.StartRunCommand
	out  *events
	sent filesync.State // what the agent plane has
	// volume is a folder on the thread's volume, beside its files. Empty without one.
	volume string
}

func (s *session) emit(typ string, payload map[string]any) {
	line, _ := json.Marshal(protocol.CanonicalEvent{
		RunID: s.cmd.RunID, ThreadID: s.cmd.ThreadID, AgentID: s.cmd.Agent.Metadata.ID,
		Harness: s.cmd.Agent.Runtime.Harness, Model: s.cmd.Agent.Runtime.Model,
		Type: typ, Timestamp: time.Now().UTC(), Payload: payload,
	})
	s.out.send(append(line, '\n'))
}

// tree is where the thread's files are in this sandbox.
func (s *session) tree() filesync.Tree {
	t := filesync.Tree{"files": s.cmd.WorkspaceDir}
	if s.cmd.NativeStatePath != "" {
		t["native"] = filepath.Dir(s.cmd.NativeStatePath)
	}
	return t
}

func (s *session) fetchFiles(ctx context.Context) error {
	if s.volume != "" {
		return s.updateVolume(ctx)
	}
	err := s.transfer(ctx, func(ctx context.Context) error {
		resp, err := s.request(ctx, http.MethodGet, nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		// The folders can be on two volumes, and nobody uses them yet.
		_, _, err = s.tree().Unpack(resp.Body, "", nil)
		if errors.Is(err, filesync.ErrTooBig) {
			return &refusedError{msg: err.Error()}
		}
		return err
	})
	if err == nil {
		s.sent, err = s.tree().State()
	}
	return err
}

func (s *session) saveFiles(ctx context.Context) error {
	var now filesync.State
	id := "" // stays empty if nothing changed
	err := s.transfer(ctx, func(ctx context.Context) error {
		if changed, err := s.tree().Changed(s.sent); err != nil || !changed {
			now = s.sent
			return err
		}
		pr, pw := io.Pipe()
		packed := make(chan struct{})
		go func() {
			defer close(packed)
			var err error
			now, err = s.tree().Pack(pw, s.sent)
			pw.CloseWithError(err) // cuts the request short, so that nothing is applied
		}()
		resp, err := s.request(ctx, http.MethodPost, pr)
		if err == nil {
			id = resp.Header.Get(filesync.HeaderID)
		}
		pr.CloseWithError(errors.New("the agent plane stopped reading"))
		<-packed
		if err != nil {
			return err
		}
		return resp.Body.Close()
	})
	if err == nil {
		sent := !maps.Equal(s.sent, now) || id != ""
		s.sent = now
		if s.volume != "" && sent {
			s.agree(id)
		}
	}
	return err
}

// refusedError is an answer that another try won't change.
type refusedError struct {
	msg   string
	cause error
}

func (e *refusedError) Error() string { return e.msg }
func (e *refusedError) Unwrap() error { return e.cause }

func (s *session) request(ctx context.Context, method string, body io.Reader) (*http.Response, error) {
	return s.requestTo(ctx, method, s.cmd.FilesURL, s.cmd.SessionToken, body)
}

func (s *session) requestTo(ctx context.Context, method, url, token string, body io.Reader, header ...string) (*http.Response, error) {
	ctx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(transferIdle, cancel)
	if body != nil {
		body = watched{body, timer}
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := planeClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		resp.Body.Close()
		msg := fmt.Sprintf("the agent plane answered %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
		if resp.StatusCode < 500 {
			return nil, &refusedError{msg: msg}
		}
		return nil, errors.New(msg)
	}
	resp.Body = watchedBody{watched{resp.Body, timer}, resp.Body}
	return resp, nil
}

// watched cancels a transfer that stands still. Every read of one of its bodies counts as
// progress.
type watched struct {
	io.Reader
	timer *time.Timer
}

func (w watched) Read(p []byte) (int, error) {
	n, err := w.Reader.Read(p)
	if err != nil {
		w.timer.Reset(transferApply) // sent: the agent plane puts the files in place now
	} else {
		w.timer.Reset(transferIdle)
	}
	return n, err
}

type watchedBody struct {
	watched
	io.Closer
}

// planeClient reaches the agent plane directly, whatever proxy the image is set up with.
var planeClient = &http.Client{Transport: &http.Transport{}}

func (s *session) transfer(ctx context.Context, try func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, transferLimit)
	defer cancel()
	var deadline time.Time // counts from the first failure: a try can take long to fail
	for wait := 200 * time.Millisecond; ; wait = min(2*wait, 5*time.Second) {
		err := try(ctx)
		var refused *refusedError
		if deadline.IsZero() {
			deadline = time.Now().Add(transferRetry)
		}
		if err == nil || errors.As(err, &refused) || !time.Now().Add(wait).Before(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

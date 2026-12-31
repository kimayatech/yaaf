package dataplane

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// setupDriver is a scriptedDriver whose sandboxes can have environments.
type setupDriver struct {
	scriptedDriver
	setups atomic.Int32
	setup  func(ctx context.Context, cmd protocol.StartRunCommand, say func(string)) error
}

func (d *setupDriver) SetupEnvironment(ctx context.Context, cmd protocol.StartRunCommand, say func(string)) error {
	d.setups.Add(1)
	return d.setup(ctx, cmd, say)
}

func TestSandboxEnvironmentIsRefusedWhereItCannotBe(t *testing.T) {
	ap, run := longPlane(t, &scriptedDriver{steps: []func(context.Context, protocol.StartRunCommand, func(string)) error{finish}})
	ctx := WithSandboxEnvironment(context.Background(), &spec.SandboxEnvironment{Name: "e"})
	if _, err := run(ctx, "r"); err == nil || !strings.Contains(err.Error(), "docker") {
		t.Errorf("on the process driver: %v", err)
	}
	ap.driver = &setupDriver{}
	agent := spec.AgentSpec{Runtime: spec.RuntimeSpec{Harness: spec.HarnessGoogleADK}}
	if err := ap.checkEnvironment(agent, &spec.SandboxEnvironment{Name: "e"}); err != nil {
		t.Error(err)
	}
	image := &spec.SandboxEnvironment{Name: "e", Image: "debian:12"}
	if err := ap.checkEnvironment(agent, image); err == nil || !strings.Contains(err.Error(), "yaaf's own image") {
		t.Errorf("another image for a Python worker: %v", err)
	}
	agent.Runtime.Harness = spec.HarnessPi
	if err := ap.checkEnvironment(agent, image); err != nil {
		t.Error(err)
	}
	// What was installed for one interpreter is of no use to the other.
	node, python := setupKey("t", spec.HarnessPi, image), setupKey("t", spec.HarnessGoogleADK, image)
	if node == python || node != setupKey("t", spec.HarnessClaudeAgentSDK, image) || python != setupKey("t", spec.HarnessAntigravitySDK, image) {
		t.Error("the setups of Node and of Python workers")
	}
	big := &spec.SandboxEnvironment{Name: "e", Resources: spec.SandboxResources{CPU: 9}}
	if err := ap.checkEnvironment(agent, big); err == nil || !strings.Contains(err.Error(), "YAAF_SANDBOX_MAX_CPU") {
		t.Errorf("too large: %v", err)
	}
	t.Setenv("YAAF_SANDBOX_MAX_CPU", "16")
	if err := ap.checkEnvironment(agent, big); err != nil {
		t.Error(err)
	}
}

func TestSetupRunsOnce(t *testing.T) {
	d := &setupDriver{scriptedDriver: scriptedDriver{steps: []func(context.Context, protocol.StartRunCommand, func(string)) error{finish}}}
	ap, _ := longPlane(t, &d.scriptedDriver)
	ap.driver = d
	tenant := "one"
	run := func(ctx context.Context, id string) (types []string, err error) {
		agent := spec.AgentSpec{
			Metadata: spec.AgentMetadata{ID: "a", Labels: map[string]string{"tenantId": tenant}},
			Runtime:  spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
		}
		err = ap.RunTurn(ctx, id, "thread-"+id, "u", agent, "hi", nil, func(ev protocol.CanonicalEvent) { types = append(types, ev.Type) })
		return types, err
	}
	entered, goOn := make(chan struct{}, 10), make(chan struct{})
	d.setup = func(ctx context.Context, cmd protocol.StartRunCommand, _ func(string)) error {
		entered <- struct{}{}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-goOn:
			return os.WriteFile(filepath.Join(cmd.Environment.Dir, "x"), nil, 0o644)
		}
	}
	ctx := WithSandboxEnvironment(context.Background(), &spec.SandboxEnvironment{ID: "e1", Name: "e", SetupScript: "true"})

	// The run that started it is stopped: it goes on for the others.
	first, stop := context.WithCancel(ctx)
	var all sync.WaitGroup
	all.Go(func() {
		if _, err := run(first, "r1"); !errors.Is(err, context.Canceled) {
			t.Errorf("the stopped run: %v", err)
		}
	})
	<-entered
	for _, id := range []string{"r2", "r3", "r4"} {
		all.Go(func() {
			if _, err := run(ctx, id); err != nil {
				t.Errorf("%s: %v", id, err)
			}
		})
	}
	stop()
	close(goOn)
	all.Wait()
	if n := d.setups.Load(); n != 1 || len(d.cmds) != 3 {
		t.Errorf("%d setups, %d sandboxes", n, len(d.cmds))
	}
	for _, c := range d.cmds {
		if _, err := os.Stat(filepath.Join(c.Environment.Dir, "x")); err != nil || c.Environment.Token == "" {
			t.Errorf("%+v, %v", c.Environment, err)
		}
	}
	// Another workspace has its own.
	tenant = "other"
	if _, err := run(ctx, "r5"); err != nil || d.setups.Load() != 2 {
		t.Errorf("another workspace: %v, %d setups", err, d.setups.Load())
	}

	// A failure is told with what the script printed, and isn't kept.
	d.setup = func(_ context.Context, _ protocol.StartRunCommand, say func(string)) error {
		say("no such package")
		return errors.New("exit status 1")
	}
	bad := WithSandboxEnvironment(context.Background(), &spec.SandboxEnvironment{ID: "e2", Name: "bad", SetupScript: "false"})
	for i := range 2 {
		types, err := run(bad, "r6")
		if err == nil || !strings.Contains(err.Error(), "no such package") || strings.Join(types, " ") != "environment.setup environment.setup" || d.setups.Load() != int32(3+i) {
			t.Errorf("%v, %v, %d setups", types, err, d.setups.Load())
		}
	}

	// Runs that waited for it fail with it, and don't each try again.
	entered = make(chan struct{}, 10)
	d.setup = func(context.Context, protocol.StartRunCommand, func(string)) error {
		entered <- struct{}{}
		time.Sleep(300 * time.Millisecond)
		return errors.New("exit status 1")
	}
	before := d.setups.Load()
	all.Go(func() { _, _ = run(bad, "w0") })
	<-entered
	for _, id := range []string{"w1", "w2", "w3"} {
		all.Go(func() {
			if _, err := run(bad, id); err == nil || !strings.Contains(err.Error(), "exit status 1") {
				t.Errorf("%s: %v", id, err)
			}
		})
	}
	all.Wait()
	if n := d.setups.Load() - before; n != 1 {
		t.Errorf("a failing setup ran %d times for four runs", n)
	}

	// A run with less time than the setup takes fails, but the next one has the result.
	goOn = make(chan struct{})
	d.setup = func(ctx context.Context, cmd protocol.StartRunCommand, _ func(string)) error {
		<-goOn
		return ctx.Err()
	}
	slow := WithSandboxEnvironment(context.Background(), &spec.SandboxEnvironment{ID: "e3", Name: "slow", SetupScript: "true"})
	short, cancel := context.WithTimeout(slow, 50*time.Millisecond)
	defer cancel()
	if _, err := run(short, "s1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a run without enough time: %v", err)
	}
	before = d.setups.Load()
	time.AfterFunc(50*time.Millisecond, func() { close(goOn) })
	if types, err := run(slow, "s2"); err != nil || d.setups.Load() != before || strings.Contains(strings.Join(types, " "), "environment.setup") {
		t.Errorf("the next run: %v, %v", types, err)
	}

	// Results that no run used for long go away.
	entries, _ := os.ReadDir(ap.envs.dir)
	if len(entries) != 3 {
		t.Fatalf("%v", entries)
	}
	old := time.Now().Add(-keepSetups - time.Hour)
	if err := os.Chtimes(filepath.Join(ap.envs.dir, entries[0].Name()), old, old); err != nil {
		t.Fatal(err)
	}
	ap.envs.removeOld()
	if left, _ := os.ReadDir(ap.envs.dir); len(left) != 2 || left[0].Name() != entries[1].Name() {
		t.Errorf("left: %v", left)
	}
}

func TestArchives(t *testing.T) {
	e, err := newEnvironments(t.TempDir(), "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	old := maxArchive
	maxArchive = 10
	defer func() { maxArchive = old }()
	path := filepath.Join(e.dir, "a")
	srv := httptest.NewServer(e)
	defer srv.Close()
	do := func(method, token, body string) (int, string) {
		req, _ := http.NewRequest(method, srv.URL, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	revoke := e.grant("w", grant{path: path, write: true})
	e.grant("r", grant{path: path})
	for _, c := range []struct {
		method, token, body string
		want                int
	}{
		{"PUT", "w", "more than ten bytes", 413}, {"PUT", "r", "x", 405}, {"GET", "w", "", 405}, {"GET", "", "", 401},
		{"PUT", "w", "archive", 204}, {"GET", "r", "", 200},
	} {
		if code, body := do(c.method, c.token, c.body); code != c.want || (c.want == 200 && body != "archive") {
			t.Errorf("%s with %q: %d %q", c.method, c.token, code, body)
		}
	}
	revoke()
	if code, _ := do("PUT", "w", "late"); code != 401 {
		t.Errorf("after the setup: %d", code)
	}
	if left, _ := os.ReadDir(e.dir); len(left) != 1 {
		t.Errorf("left: %v", left)
	}
}

func TestCloseEndsASetup(t *testing.T) {
	d := &setupDriver{}
	ap, _ := longPlane(t, &d.scriptedDriver)
	ap.driver = d
	entered, ended := make(chan struct{}), false
	d.setup = func(ctx context.Context, _ protocol.StartRunCommand, _ func(string)) error {
		close(entered)
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond)
		ended = true
		return ctx.Err()
	}
	failed := make(chan error, 1)
	go func() {
		agent := spec.AgentSpec{Metadata: spec.AgentMetadata{ID: "a"}, Runtime: spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"}}
		ctx := WithSandboxEnvironment(context.Background(), &spec.SandboxEnvironment{ID: "e", Name: "e", SetupScript: "true"})
		failed <- ap.RunTurn(ctx, "r", "t", "u", agent, "hi", nil, func(protocol.CanonicalEvent) {})
	}()
	<-entered
	if err := ap.Close(context.Background()); err != nil || !ended {
		t.Errorf("closed before the setup's sandbox was gone: %v", err)
	}
	if err := <-failed; err == nil || !strings.Contains(err.Error(), "the agent plane stopped") {
		t.Errorf("its run: %v", err)
	}
}

package dataplane

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/runtime/workspace"
	"github.com/kimayatech/yaaf/spec"
)

// scriptedDriver runs a function for each sandbox.
type scriptedDriver struct {
	mu    sync.Mutex
	cmds  []protocol.StartRunCommand
	steps []func(ctx context.Context, cmd protocol.StartRunCommand, emit func(typ string)) error
}

func (d *scriptedDriver) Name() string { return "local-process" }
func (d *scriptedDriver) ExecuteTurn(ctx context.Context, cmd protocol.StartRunCommand, onEvent func(protocol.CanonicalEvent)) error {
	d.mu.Lock()
	n := len(d.cmds)
	d.cmds = append(d.cmds, cmd)
	d.mu.Unlock()
	return d.steps[min(n, len(d.steps)-1)](ctx, cmd, func(typ string) {
		onEvent(protocol.CanonicalEvent{RunID: cmd.RunID, Type: typ, Payload: map[string]any{}})
	})
}

func longPlane(t *testing.T, d *scriptedDriver, objects ...workspace.ObjectStore) (*AgentPlane, func(ctx context.Context, runID string) ([]string, error)) {
	t.Helper()
	old := restartWait
	restartWait = time.Millisecond
	t.Cleanup(func() { restartWait = old })
	cfg := Config{DataDir: t.TempDir(), RepoRoot: "../..", DriverMode: "process", ProviderEnv: map[string]string{"ANTHROPIC_API_KEY": "k"}}
	if len(objects) > 0 {
		cfg.ObjectStore = objects[0]
	}
	ap, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ap.Close(context.Background()) })
	ap.driver = d
	agent := spec.AgentSpec{
		Metadata: spec.AgentMetadata{ID: "a"},
		Runtime:  spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6", LongRunning: true},
	}
	return ap, func(ctx context.Context, runID string) (types []string, err error) {
		var mu sync.Mutex
		err = ap.RunTurn(ctx, runID, "t", "u", agent, "hi", nil, func(ev protocol.CanonicalEvent) {
			mu.Lock()
			defer mu.Unlock()
			types = append(types, ev.Type)
		})
		return types, err
	}
}

var errLost = errors.New("signal: killed")

func lose(_ context.Context, _ protocol.StartRunCommand, _ func(string)) error { return errLost }
func finish(_ context.Context, _ protocol.StartRunCommand, emit func(string)) error {
	emit(protocol.EventRunCompleted)
	return nil
}

func TestLongRunGivesUpOnlyWithoutProgress(t *testing.T) {
	d := &scriptedDriver{steps: []func(context.Context, protocol.StartRunCommand, func(string)) error{lose}}
	_, run := longPlane(t, d)
	if _, err := run(context.Background(), "r1"); !errors.Is(err, errLost) || len(d.cmds) != maxSandboxLosses {
		t.Errorf("%v after %d sandboxes", err, len(d.cmds))
	}
	tokens := map[string]bool{}
	for _, c := range d.cmds {
		tokens[c.SessionToken] = true
	}
	if len(tokens) != len(d.cmds) {
		t.Error("two sandboxes had the same token")
	}

	d.cmds = nil
	d.steps = nil
	for range 5 {
		d.steps = append(d.steps, func(_ context.Context, _ protocol.StartRunCommand, emit func(string)) error {
			emit(protocol.EventToolCallResult)
			return errLost
		})
	}
	d.steps = append(d.steps, finish)
	types, err := run(context.Background(), "r2")
	if err != nil || strings.Count(strings.Join(types, " "), protocol.EventRunResumed) != 5 {
		t.Errorf("%v, %v", types, err)
	}
}

// An outage of what starts the sandboxes doesn't end a run that worked for hours.
func TestLongRunWaitsForNewSandboxes(t *testing.T) {
	progress := func(_ context.Context, _ protocol.StartRunCommand, emit func(string)) error {
		emit(protocol.EventToolCallResult)
		return errLost
	}
	d := &scriptedDriver{steps: []func(context.Context, protocol.StartRunCommand, func(string)) error{progress, lose, lose, lose, lose, lose, finish}}
	_, run := longPlane(t, d)
	if _, err := run(context.Background(), "r1"); err != nil {
		t.Error(err)
	}
	// Also if the store refuses the files meanwhile, which is reported each time.
	d.cmds = nil
	_, refused := longPlane(t, d, fullStore{})
	if types, err := refused(context.Background(), "r1"); err != nil || !slices.Contains(types, protocol.EventPolicyWarning) {
		t.Error(types, err)
	}
	// But not forever.
	old := maxOutage
	maxOutage = 20 * time.Millisecond
	defer func() { maxOutage = old }()
	d.cmds, d.steps = nil, d.steps[:2]
	if _, err := run(context.Background(), "r2"); err == nil || !strings.Contains(err.Error(), "couldn't get a new sandbox") {
		t.Error(err)
	}
	// And a sandbox that starts and dies each time is given up at once.
	d.cmds, d.steps = nil, append(d.steps[:1], func(_ context.Context, _ protocol.StartRunCommand, emit func(string)) error {
		emit(protocol.EventRunStarted)
		return errLost
	})
	if _, err := run(context.Background(), "r3"); err == nil || len(d.cmds) != 1+maxSandboxLosses-1 {
		t.Errorf("%v after %d", err, len(d.cmds))
	}
	d.cmds, d.steps = nil, d.steps[:1]
	if _, err := run(context.Background(), "r4"); err == nil || len(d.cmds) != maxSandboxes {
		t.Errorf("%v after %d", err, len(d.cmds))
	}
}

type fullStore struct{}

func (fullStore) PutObject(context.Context, string, []byte) (string, error) {
	return "", errors.New("full")
}
func (fullStore) GetObject(context.Context, string) ([]byte, error) { return nil, os.ErrNotExist }
func (fullStore) DeleteObject(context.Context, string) error        { return nil }

func TestLongRunFailsWhenItsWorkerSaysSo(t *testing.T) {
	d := &scriptedDriver{steps: []func(context.Context, protocol.StartRunCommand, func(string)) error{
		func(_ context.Context, _ protocol.StartRunCommand, emit func(string)) error {
			emit(protocol.EventRunFailed)
			return errors.New("exit status 1")
		},
	}}
	_, run := longPlane(t, d)
	if _, err := run(context.Background(), "r1"); err == nil || len(d.cmds) != 1 {
		t.Errorf("%v after %d sandboxes", err, len(d.cmds))
	}
}

// The agent plane stopped in the middle of the run. The next one goes on with it.
func TestLongRunKeepsItsStateOnDisk(t *testing.T) {
	d := &scriptedDriver{steps: []func(context.Context, protocol.StartRunCommand, func(string)) error{finish}}
	ap, run := longPlane(t, d)
	path := ap.wsMgr.RunStatePath("t")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(longState{RunID: "r1", Started: time.Now(), Sandbox: 1, WorkedMS: 1000, Messages: []protocol.UserMessage{{N: 1, ID: "m1", Text: "x"}}})
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	var got []protocol.UserMessage
	d.steps[0] = func(_ context.Context, cmd protocol.StartRunCommand, emit func(string)) error {
		got = ap.longRuns["r1"].long.After(0)
		if err := ap.SendMessage("r1", "m1", "x"); err != nil {
			t.Error(err)
		}
		emit(protocol.EventRunCompleted)
		return nil
	}
	types, err := run(context.Background(), "r1")
	if err != nil || len(got) != 1 || strings.Join(types, " ") != protocol.EventRunResumed+" "+protocol.EventUserMessage+" "+protocol.EventRunCompleted {
		t.Errorf("%v %v %v", types, got, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the state is still there: %v", err)
	}
	// Another run doesn't take it over.
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	d.steps[0] = finish
	if types, err := run(context.Background(), "r2"); err != nil || len(types) != 1 {
		t.Errorf("%v %v", types, err)
	}
}

func TestLongRunCountsOnlyWorkingTime(t *testing.T) {
	t.Setenv("YAAF_MAX_WORKING_TIME", "500ms")
	var ap *AgentPlane
	d := &scriptedDriver{}
	d.steps = []func(context.Context, protocol.StartRunCommand, func(string)) error{
		func(ctx context.Context, _ protocol.StartRunCommand, emit func(string)) error {
			l := ap.longRuns["r1"].long
			busy := l.busy()
			a, b := l.wait(), l.wait()
			time.Sleep(100 * time.Millisecond) // a model call meanwhile counts
			busy()
			time.Sleep(600 * time.Millisecond)
			a()
			a() // ends once
			time.Sleep(300 * time.Millisecond)
			b()
			if ctx.Err() != nil {
				t.Error("the time spent waiting counted")
			}
			if w := l.worked(); w < 100*time.Millisecond {
				t.Errorf("worked %s", w)
			}
			<-ctx.Done()
			return ctx.Err()
		},
	}
	plane, run := longPlane(t, d)
	ap = plane
	start := time.Now()
	_, err := run(context.Background(), "r1")
	if err == nil || !strings.Contains(err.Error(), "time limit") || time.Since(start) < 1300*time.Millisecond {
		t.Errorf("%v after %s", err, time.Since(start))
	}
}

func TestMessagesUntilTheRunEnds(t *testing.T) {
	l := &longRun{path: filepath.Join(t.TempDir(), "run.json"), onEvent: func(protocol.CanonicalEvent) {}}
	var box mcpproxy.Mailbox = l
	if err := l.send("a", "one", protocol.CanonicalEvent{}); err != nil {
		t.Fatal(err)
	}
	if got := box.Finish(0); len(got) != 1 || got[0].N != 1 {
		t.Fatalf("%v", got)
	}
	if err := l.send("b", "two", protocol.CanonicalEvent{}); err != nil {
		t.Fatal("it wasn't over yet:", err)
	}
	if got := box.After(1); len(got) != 1 || got[0].Text != "two" {
		t.Fatalf("%v", got)
	}
	if got := box.Finish(2); len(got) != 0 {
		t.Fatalf("%v", got)
	}
	if err := l.send("c", "three", protocol.CanonicalEvent{}); !errors.Is(err, ErrRunEnding) {
		t.Errorf("after the end: %v", err)
	}
	if err := l.send("a", "one", protocol.CanonicalEvent{}); err != nil {
		t.Errorf("a repeated message: %v", err)
	}
}

package fleet

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// The same user id in two customer accounts is two people, for what a cluster may ask for too.
func TestScopesFollowTheAccount(t *testing.T) {
	m := newTestManager("shared")
	m.mu.Lock()
	m.activeRuns["run_globex"] = testRun(runInfo{ClusterID: "east", TenantID: "ws_a", AccountID: "globex", EndUserID: "carol"})
	m.mu.Unlock()
	for name, token := range map[string]string{"cluster": "tok-east", "shared secret": "shared"} {
		r := httptest.NewRequest("POST", "/", nil)
		r.Header.Set("X-Yaaf-Cluster-Token", token)
		if !m.callerServesScope(r, "tenant:ws_a:account:globex:user:carol") || !m.callerServesEndUser(r, "tenant:ws_a:account:globex:user:carol") {
			t.Errorf("%s: refused its own user", name)
		}
		// How an agent plane from before customer accounts names her.
		if m.callerServesScope(r, "tenant:ws_a:user:carol") || m.callerServesEndUser(r, "tenant:ws_a:user:carol") {
			t.Errorf("%s: reached the user of the same id without an account", name)
		}
		if m.callerServesScope(r, "tenant:ws_a:account:initech:user:carol") || m.callerServesEndUser(r, "tenant:ws_a:account:initech:user:carol") {
			t.Errorf("%s: reached another account's user", name)
		}
		if m.callerServesScope(r, "tenant:ws_a:account::user:carol") {
			t.Errorf("%s: an empty account", name)
		}
	}
}

// An agent plane from before customer accounts would mix up two people with one user id.
func TestOldAgentPlaneGetsNoAccountRuns(t *testing.T) {
	f := newFleets(t, 2)
	a, b := f[0], f[1]
	id, token := a.join(t, "prod")
	old := a.connectWith(t, id, token, "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dispatch := func(in *fleetInstance, run, account string) <-chan error {
		cmd := testCommand(run)
		cmd.AccountID = account
		done := make(chan error, 1)
		go func() { done <- in.DispatchRun(ctx, id, cmd, nil) }()
		return done
	}
	refused := func(when string) {
		t.Helper()
		for i, in := range f {
			select {
			case err := <-dispatch(in, "run_refused", "globex"):
				if err == nil || !strings.Contains(err.Error(), "upgrade it") {
					t.Errorf("%s, instance %d: %v", when, i, err)
				}
			case cmd := <-old:
				t.Fatalf("%s, instance %d: the old one got %s", when, i, cmd.RunID)
			}
		}
	}
	refused("only an old one")
	dispatch(b, "run_plain", "")
	if got := nextRun(t, old); got.RunID != "run_plain" {
		t.Errorf("the old one got %+v", got)
	}

	// With a new one beside it, that one gets them, for as long as it is there.
	newer, leave := context.WithCancel(t.Context())
	runs := b.connectUntil(newer, t, id, token, "&accounts=1")
	for i, in := range f {
		dispatch(in, fmt.Sprint("run_", i), "globex")
		if got := nextRun(t, runs); got.AccountID != "globex" {
			t.Errorf("instance %d dispatched %+v", i, got)
		}
	}
	leave()
	for range runs {
	}
	refused("the new one left")
}

// An agent plane from before sandbox environments would run the agent on a machine with
// other software and a wider network.
func TestOldAgentPlaneGetsNoSandboxEnvironment(t *testing.T) {
	f := newFleets(t, 2)
	a, b := f[0], f[1]
	id, token := a.join(t, "prod")
	old := a.connectWith(t, id, token, "&accounts=1&long=1")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	run := "run_" + randHex(6)
	cmd := testCommand(run)
	cmd.SandboxEnvironment = &spec.SandboxEnvironment{Name: "tools"}
	for name, in := range map[string]*fleetInstance{"its own instance": a, "another instance": b} {
		if err := in.DispatchRun(ctx, id, cmd, nil); err == nil || !strings.Contains(err.Error(), "before sandbox environments") {
			t.Errorf("%s: %v", name, err)
		}
	}
	noRun(t, old, "it doesn't know environments")
	upgraded := a.connectWith(t, id, token, "&environments=1")
	go func() { _ = b.DispatchRun(ctx, id, cmd, func(protocol.CanonicalEvent) {}) }()
	if got := nextRun(t, upgraded); got.SandboxEnvironment == nil || got.SandboxEnvironment.Name != "tools" {
		t.Errorf("%+v", got)
	}
}

// An agent plane from before Git repositories would run the agent without its repositories.
func TestOldAgentPlaneGetsNoRepositories(t *testing.T) {
	f := newFleets(t, 2)
	a, b := f[0], f[1]
	id, token := a.join(t, "prod")
	old := a.connectWith(t, id, token, "&accounts=1&long=1&environments=1")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := testCommand("run_" + randHex(6))
	cmd.Repositories = []spec.Repository{{URL: "https://github.com/acme/shop"}}
	for name, in := range map[string]*fleetInstance{"its own instance": a, "another instance": b} {
		if err := in.DispatchRun(ctx, id, cmd, nil); err == nil || !strings.Contains(err.Error(), "before Git repositories") {
			t.Errorf("%s: %v", name, err)
		}
	}
	noRun(t, old, "it doesn't know repositories")
	upgraded := a.connectWith(t, id, token, "&environments=1&repositories=1")
	go func() { _ = b.DispatchRun(ctx, id, cmd, func(protocol.CanonicalEvent) {}) }()
	if got := nextRun(t, upgraded); len(got.Repositories) != 1 || got.Repositories[0].URL != "https://github.com/acme/shop" {
		t.Errorf("%+v", got)
	}
}

// It would run the agent without its repositories, with an open network, or from the start
// again when its sandbox is lost.
func TestOldAgentPlaneDoesLessForOtherHarnesses(t *testing.T) {
	for name, set := range map[string]func(*DispatchRunCommand){
		"repositories": func(c *DispatchRunCommand) { c.Repositories = []spec.Repository{{URL: "https://github.com/acme/shop"}} },
		"environment":  func(c *DispatchRunCommand) { c.SandboxEnvironment = &spec.SandboxEnvironment{Name: "tools"} },
		"long-running": func(c *DispatchRunCommand) { c.Agent.Runtime.LongRunning = true },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFleets(t, 1)
			id, token := f[0].join(t, "prod")
			const older = "&long=1&environments=1&repositories=1"
			old := f[0].connectWith(t, id, token, older)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cmd := testCommand("run_" + randHex(6))
			cmd.Agent.Runtime.Harness = spec.HarnessPi
			set(&cmd)
			if err := f[0].DispatchRun(ctx, id, cmd, nil); err == nil || !strings.Contains(err.Error(), "only claude-agent-sdk agents") {
				t.Errorf("%v", err)
			}
			noRun(t, old, "it has them for Claude only")
			upgraded := f[0].connectWith(t, id, token, older+"&harnesses=1&harnessLevel=2")
			for _, c := range f[0].ListClusters() {
				if c.ID == id && len(c.Harnesses) < 2 {
					t.Errorf("its harnesses: %v", c.Harnesses)
				}
			}
			go func() { _ = f[0].DispatchRun(ctx, id, cmd, func(protocol.CanonicalEvent) {}) }()
			if got := nextRun(t, upgraded); got.RunID != cmd.RunID {
				t.Errorf("%+v", got)
			}
		})
	}
}

// Versions whose "harnesses" was yes or no share their streams with this one during an upgrade.
func TestStreamsOfAnotherVersion(t *testing.T) {
	var old struct {
		Harnesses bool `json:"harnesses"`
	}
	b, _ := json.Marshal(streamInfo{Harnesses: 2, EnvironmentsOnHarnesses: true})
	if err := json.Unmarshal(b, &old); err != nil || !old.Harnesses {
		t.Errorf("%s: %v", b, err)
	}
	var s streamInfo
	if err := json.Unmarshal([]byte(`{"harnesses":true,"environments":true,"long":true}`), &s); err != nil {
		t.Fatal(err)
	}
	cmd := testCommand("run_1")
	cmd.Agent.Runtime.Harness = spec.HarnessPi
	cmd.SandboxEnvironment = &spec.SandboxEnvironment{Name: "tools"}
	if !canRun(s, cmd) {
		t.Error("it has environments on other harnesses")
	}
	cmd.Agent.Runtime.LongRunning = true
	if canRun(s, cmd) {
		t.Error("it has no long runs on other harnesses")
	}
}

// It would leave out the tools for tasks, or not run the checks.
func TestOldAgentPlaneGetsNoWork(t *testing.T) {
	for name, set := range map[string]func(*spec.AgentSpec){
		"tasks":  func(a *spec.AgentSpec) { a.Tools.BuiltIn.TaskAgents = []spec.TaskAgent{{ID: "agt_helper"}} },
		"checks": func(a *spec.AgentSpec) { a.Policies.Checks = []spec.Check{{Name: "Tests", Command: "make test"}} },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFleets(t, 1)
			id, token := f[0].join(t, "prod")
			old := f[0].connectWith(t, id, token, "&long=1&harnesses=2")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cmd := testCommand("run_" + randHex(6))
			set(&cmd.Agent)
			if err := f[0].DispatchRun(ctx, id, cmd, nil); err == nil || !strings.Contains(err.Error(), "before tasks and checks") {
				t.Errorf("%v", err)
			}
			noRun(t, old, "it knows neither")
			upgraded := f[0].connectWith(t, id, token, "&long=1&harnesses=3")
			go func() { _ = f[0].DispatchRun(ctx, id, cmd, func(protocol.CanonicalEvent) {}) }()
			if got := nextRun(t, upgraded); got.RunID != cmd.RunID {
				t.Errorf("%+v", got)
			}
		})
	}
}

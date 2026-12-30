package fleet

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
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
	id, token := f[0].join(t, "prod")
	runs := f[0].connect(t, id, token)
	cmd := testCommand("run_1")
	cmd.AccountID = "globex"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _ = f[1].DispatchRun(ctx, id, cmd, nil) }()
	if got := nextRun(t, runs); got.AccountID != "globex" {
		t.Errorf("dispatched %+v", got)
	}

	if err := f[0].changeCluster(id, func(c *ClusterInfo) { c.Accounts = false }); err != nil {
		t.Fatal(err)
	}
	cmd.RunID = "run_2"
	if err := f[1].DispatchRun(t.Context(), id, cmd, nil); err == nil || !strings.Contains(err.Error(), "upgrade it") {
		t.Errorf("an account's run on an old agent plane: %v", err)
	}
	cmd.RunID, cmd.AccountID = "run_3", ""
	go func() { _ = f[1].DispatchRun(ctx, id, cmd, nil) }()
	if got := nextRun(t, runs); got.RunID != "run_3" {
		t.Errorf("dispatched %+v", got)
	}
}

package fleet

import (
	"net/http/httptest"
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

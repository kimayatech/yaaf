package fleet

import (
	"net/http"
	"testing"

	"github.com/kimayatech/yaaf/runtime/mcpproxy"
)

// A cluster gets the token of a workspace's own connection while it runs something for
// that workspace, and not otherwise.
func TestClusterMayUseItsWorkspacesConnection(t *testing.T) {
	runs := []runInfo{{ClusterID: "c1", TenantID: "acme", EndUserID: "ada"}}
	for _, c := range []struct {
		cluster, tenant string
		want            bool
	}{
		{"c1", "acme", true},
		{"c2", "acme", false},   // another cluster, with no run for acme
		{"c1", "globex", false}, // another workspace's connection
		{"c1", "default", false},
		{anyCluster, "acme", true},
		{anyCluster, "globex", true}, // the operator's shared secret
	} {
		if got := servesEndUser(c.cluster, mcpproxy.WorkspaceConnection(c.tenant), runs); got != c.want {
			t.Errorf("cluster %s, %s's connection: %v, want %v", c.cluster, c.tenant, got, c.want)
		}
	}
	// A run for an end user who is named like the connection's owner doesn't count as it.
	odd := []runInfo{{ClusterID: "c1", TenantID: "globex", EndUserID: "workspace", AccountID: "_workspace"}}
	if servesEndUser("c1", mcpproxy.WorkspaceConnection("acme"), odd) {
		t.Error("a run in another workspace opened acme's connection")
	}

	// Of the workspace's accounts, a cluster gets those that the agents it runs use.
	m := &Manager{AgentUsesWorkspaceAccount: func(agentID, provider string) bool { return agentID == "agt_repos" && provider == "github" }}
	owner := mcpproxy.WorkspaceConnection("acme")
	runs = []runInfo{{ClusterID: "c1", TenantID: "acme", AgentID: "agt_other"}}
	if m.runUsesWorkspaceAccount("c1", owner, "github", runs) {
		t.Error("a cluster that runs an unrelated agent got the account")
	}
	runs = append(runs, runInfo{ClusterID: "c1", TenantID: "acme", AgentID: "agt_repos"})
	if !m.runUsesWorkspaceAccount("c1", owner, "github", runs) {
		t.Error("the cluster that runs the agent was refused")
	}
	if m.runUsesWorkspaceAccount("c1", owner, "slack", runs) || m.runUsesWorkspaceAccount("c2", owner, "github", runs) {
		t.Error("another provider's account, or another cluster, got through")
	}
	if !m.runUsesWorkspaceAccount("c1", "tenant:acme:user:ada", "slack", runs) {
		t.Error("an end user's connection is not this check's business")
	}
}

// A run that waits to be picked up after a restart may be the one that uses the account.
// Its cluster is told to try again, also while it runs an unrelated agent.
func TestWorkspaceAccountForARunBetweenInstances(t *testing.T) {
	f := newFleets(t, 1)[0]
	id, token := f.join(t, "between")
	f.AgentUsesWorkspaceAccount = func(agentID, provider string) bool { return agentID == "agt_repos" && provider == "github" }
	f.mu.Lock()
	f.activeRuns["run_other"] = &activeRemoteRun{runInfo: runInfo{ClusterID: id, TenantID: "acme", AgentID: "agt_other"}}
	f.mu.Unlock()
	f.PendingRuns = func(cluster string) ([]PendingRun, error) {
		return []PendingRun{{ClusterID: cluster, TenantID: "acme", AgentID: "agt_repos"}}, nil
	}
	for provider, want := range map[string]int{"github": http.StatusServiceUnavailable, "slack": http.StatusForbidden} {
		body := map[string]any{"endUserId": mcpproxy.WorkspaceConnection("acme"), "provider": provider}
		if code, _, _ := f.post(t, t.Context(), "/broker/auth/token", token, body, "X-Yaaf-Cluster", id); code != want {
			t.Errorf("%s: %d, want %d", provider, code, want)
		}
	}
}

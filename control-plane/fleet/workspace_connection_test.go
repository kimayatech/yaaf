package fleet

import (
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
}

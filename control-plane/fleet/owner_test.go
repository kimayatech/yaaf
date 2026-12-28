package fleet

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/runtime/version"
)

// A restarted control plane knows a cluster only by its stored token, which must be
// enough to give it back to the workspace that deployed it.
func TestClusterOwnerSurvivesRestart(t *testing.T) {
	v := vault.New("s", "http://x")
	start := func() *Manager {
		m := NewManager("", nil, v, nil)
		if err := m.AttachTokenStore(v); err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := start()
	info, _, _, err := m.DeployCluster(DeployClusterRequest{Name: "Prod | EU", Target: TargetDocker, Mode: DeployModeGuided, TenantID: "ws_a"}, "x", v)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := m.DeployCluster(DeployClusterRequest{Name: "ops", Target: TargetDocker, Mode: DeployModeGuided}, "x", v); err != nil {
		t.Fatal(err)
	}

	check := func(m *Manager, when string) {
		t.Helper()
		if !m.ClusterOwnedByTenant("ws_a", info.ID) || m.ClusterOwnedByTenant("ws_b", info.ID) || m.ClusterOwnedByTenant("ws_a", "ops") {
			t.Errorf("%s: wrong owner", when)
		}
		if _, ok := m.GetClusterForTenant("ws_b", info.ID); ok {
			t.Errorf("%s: another workspace sees the cluster", when)
		}
		if l := m.ListClustersForTenant("ws_b"); len(l) != 0 {
			t.Errorf("%s: another workspace lists %v", when, l)
		}
		if l := m.ListClustersForTenant("ws_a"); len(l) != 1 || l[0].ID != info.ID || l[0].TenantID != "ws_a" {
			t.Errorf("%s: owner lists %v", when, l)
		}
		if n, err := m.CountClustersOwnedBy("ws_a"); n != 1 || err != nil {
			t.Errorf("%s: count %d %v", when, n, err)
		}
	}

	m = start()
	check(m, "before it reconnects")
	if l := m.ListClustersForTenant("ws_a"); l[0].Name != "Prod | EU" || l[0].Status != "offline" {
		t.Errorf("offline cluster: %+v", l[0])
	}
	tok, err := m.RotateClusterToken(info.ID) // must keep the owner
	if err != nil {
		t.Fatal(err)
	}

	m = start()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { m.HandleClusterStream(w, r, info.ID) }))
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL, nil)
	req.Header.Set("X-Yaaf-Cluster-Token", tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("stream: %v %v", err, resp)
	}
	defer resp.Body.Close()
	check(m, "after it reconnects")
	if err := m.DeleteCluster(info.ID); err != nil {
		t.Fatal(err)
	}
	if n, _ := m.CountClustersOwnedBy("ws_a"); n != 0 {
		t.Errorf("deleted cluster still counted: %d", n)
	}
}

func TestTenantDeploymentRecordsAreCapped(t *testing.T) {
	v := vault.New("s", "http://x")
	m := NewManager("", nil, v, nil)
	for i := 0; i < maxTenantDeployments+5; i++ {
		info, _, _, err := m.DeployCluster(DeployClusterRequest{Name: "c", Target: TargetDocker, Mode: DeployModeGuided, TenantID: "ws_a"}, "x", v)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.DeleteCluster(info.ID); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(m.ListDeploymentsForTenant("ws_a")); n != maxTenantDeployments {
		t.Errorf("kept %d deployment records, want %d", n, maxTenantDeployments)
	}
}

func TestTenantKubernetesDeployIsRefused(t *testing.T) {
	m := NewManager("", nil, vault.New("s", "http://x"), nil)
	_, _, _, err := m.DeployCluster(DeployClusterRequest{Name: "k", Target: TargetKubernetes, Mode: DeployModeControlPlane, TenantID: "ws_a"}, "x", nil)
	if !errors.Is(err, ErrOperatorOnly) {
		t.Fatalf("got %v, want ErrOperatorOnly", err)
	}
}

func TestUpgradeToOnlyForOlderVersions(t *testing.T) {
	for _, c := range []struct {
		info ClusterInfo
		want string
	}{
		{ClusterInfo{Mode: "byoc", Status: "online", Version: version.Version}, ""},
		{ClusterInfo{Mode: "byoc", Status: "online", Version: "0.0.1"}, version.Version},
		{ClusterInfo{Mode: "byoc", Status: "online", Version: "999.0.0"}, ""},
		{ClusterInfo{Mode: "byoc", Status: "online"}, version.Version}, // too old to say
		{ClusterInfo{Mode: "byoc", Status: "provisioning"}, ""},
		{ClusterInfo{Mode: "embedded", Status: "online"}, ""},
		{ClusterInfo{Mode: "managed-cloud", Status: "online"}, ""},
	} {
		if got := upgradeTo(c.info); got != c.want {
			t.Errorf("%+v: got %q, want %q", c.info, got, c.want)
		}
	}
	if v := reportedVersion("<script>"); v != "" {
		t.Errorf("kept %q", v)
	}
}

func TestDeployRefusesNamespacesKubernetesWould(t *testing.T) {
	m := NewManager("", nil, nil, nil)
	for _, ns := range []string{"yaaf; touch x #", "Yaaf", "-n", "a.b", strings.Repeat("a", 64)} {
		if _, _, _, err := m.DeployCluster(DeployClusterRequest{Name: "k", Target: TargetKubernetes, Namespace: ns}, "x", nil); err == nil {
			t.Errorf("accepted namespace %q", ns)
		}
	}
}

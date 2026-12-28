package fleet

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/runtime/drivers"
)

const testImage = "us-central1-docker.pkg.dev/p/yaaf/yaaf-agent-engine:1"

// fakeVertex answers like Google's API for one project.
type fakeVertex struct {
	*httptest.Server
	mu         sync.Mutex
	calls      []string
	created    map[string]any
	pending    bool   // the deployment hasn't finished
	deployErr  string // the deployment fails with this
	probeReply string
	deleteCode int
}

const fakeEngine = "projects/123/locations/us-central1/reasoningEngines/7"

func newFakeVertex(t *testing.T) *fakeVertex {
	f := &fakeVertex{probeReply: "input.yaaf_command must be a start_run command: " + drivers.EngineProbeReply, deleteCode: http.StatusOK}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		path := strings.TrimPrefix(r.URL.Path, "/v1beta1/")
		f.calls = append(f.calls, r.Method+" "+path)
		switch {
		case r.Method == http.MethodPost && path == "projects/p/locations/us-central1/reasoningEngines":
			_ = json.NewDecoder(r.Body).Decode(&f.created)
			_, _ = fmt.Fprintf(w, `{"name":%q}`, fakeEngine+"/operations/9")
		case r.Method == http.MethodGet && path == fakeEngine+"/operations/9":
			switch {
			case f.pending:
				_, _ = io.WriteString(w, `{}`)
			case f.deployErr != "":
				_, _ = fmt.Fprintf(w, `{"done":true,"error":{"code":13,"message":%q}}`, f.deployErr)
			default:
				_, _ = io.WriteString(w, `{"done":true,"response":{}}`)
			}
		case strings.HasSuffix(path, "/reasoningEngines/7:streamQuery"):
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `[{"error":{"code":400,"message":%q}}]`, f.probeReply)
		case r.Method == http.MethodDelete:
			w.WriteHeader(f.deleteCode)
			_, _ = io.WriteString(w, `{"error":{"message":"denied"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeVertex) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeVertex) called(call string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.calls, call)
}

func vertexManager(t *testing.T, f *fakeVertex, v *vault.Vault) *Manager {
	t.Helper()
	m := NewManager("", nil, nil, nil)
	m.VertexAPIBase, m.vertexPoll = f.URL, time.Millisecond
	m.WorkerProxyURL = func() string { return "https://yaaf.example.com/v1/worker-proxy" }
	if err := m.AttachTokenStore(v); err != nil {
		t.Fatal(err)
	}
	return m
}

func vertexRequest(change func(*DeployClusterRequest)) DeployClusterRequest {
	req := DeployClusterRequest{Name: "Vertex", Target: TargetVertexAgentEngine, Region: "us-central1", ProjectID: "p", EngineImage: testImage}
	if change != nil {
		change(&req)
	}
	return req
}

func waitForStatus(t *testing.T, m *Manager, id, want string) ClusterInfo {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, _ := m.GetCluster(id)
		if c.Status == want {
			return c
		}
		if time.Now().After(deadline) {
			t.Fatalf("cluster is %q, want %q", c.Status, want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestVertexDeployCreatesAnEngine(t *testing.T) {
	f, v := newFakeVertex(t), vault.New("k", "")
	f.pending = true
	m := vertexManager(t, f, v)
	const account = "agents@p.iam.gserviceaccount.com"
	c, _, token, err := m.DeployCluster(vertexRequest(func(r *DeployClusterRequest) { r.ServiceAccount = account }), "admin", v)
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != "provisioning" || token != "" {
		t.Fatalf("before Google finished: status %q, token %q", c.Status, token)
	}
	if _, _, ok, err := m.VertexDriver(c.ID); !ok || err == nil {
		t.Fatal("runs were accepted before the engine was up")
	}
	if err := m.DeleteCluster(c.ID); err == nil {
		t.Fatal("deleted while deploying")
	}
	f.set(func() { f.pending = false })
	c = waitForStatus(t, m, c.ID, "online")
	if c.Engine != fakeEngine || !c.OwnsEngine {
		t.Fatalf("cluster: %+v", c)
	}
	f.mu.Lock()
	spec := f.created["spec"].(map[string]any)
	f.mu.Unlock()
	if spec["serviceAccount"] != account || spec["containerSpec"].(map[string]any)["imageUri"] != testImage {
		t.Fatalf("engine spec: %v", spec)
	}

	if n := spec["deploymentSpec"].(map[string]any)["minInstances"]; n != float64(0) {
		t.Errorf("an idle engine keeps %v instances", n)
	}

	drv, proxyURL, ok, err := m.VertexDriver(c.ID)
	if err != nil || !ok || drv.Name() != "gcp-vertex-agent-engine" || proxyURL != "https://yaaf.example.com/v1/worker-proxy" {
		t.Fatalf("driver: %v %q %v %v", drv, proxyURL, ok, err)
	}
	if _, err := m.RotateClusterToken(c.ID); err == nil {
		t.Error("minted a join token for an engine")
	}

	// Another control plane process on the same store, draining included.
	if _, err := m.SetDraining(c.ID, true); err != nil {
		t.Fatal(err)
	}
	m2 := vertexManager(t, f, v)
	if got := waitForStatus(t, m2, c.ID, "draining"); got.Engine != fakeEngine {
		t.Fatalf("after a restart: %+v", got)
	}
	if _, _, _, err := m2.VertexDriver(c.ID); err == nil || !strings.Contains(err.Error(), "draining") {
		t.Fatalf("draining cluster: %v", err)
	}
	if _, _, _, err := m2.DeployCluster(vertexRequest(nil), "admin", v); err == nil {
		t.Fatal("deployed over an existing cluster")
	}

	// A refused delete keeps the cluster, so the engine isn't forgotten.
	f.set(func() { f.deleteCode = http.StatusForbidden })
	if err := m2.DeleteCluster(c.ID); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("delete: %v", err)
	}
	waitForStatus(t, m2, c.ID, "draining")
	// Its owner is being deleted: only an engine that yaaf lost access to is left behind.
	f.set(func() { f.deleteCode = http.StatusServiceUnavailable })
	if left, err := m2.DropCluster(c.ID); err == nil || left != "" {
		t.Fatalf("drop while Google is down: %q %v", left, err)
	}
	f.set(func() { f.deleteCode = http.StatusNotFound }) // already gone
	if err := m2.DeleteCluster(c.ID); err != nil {
		t.Fatal(err)
	}
	if m3 := vertexManager(t, f, v); m3.HasVertexClusters() {
		t.Fatal("a deleted cluster came back")
	}
}

func TestVertexDeployWithAnExistingEngine(t *testing.T) {
	f, v := newFakeVertex(t), vault.New("k", "")
	m := vertexManager(t, f, v)
	existing := func(r *DeployClusterRequest) {
		r.EngineImage, r.ProjectID, r.Region = "", "", ""
		r.Engine = "projects/p/locations/us-central1/reasoningEngines/7"
	}
	c, _, _, err := m.DeployCluster(vertexRequest(existing), "admin", v)
	if err != nil {
		t.Fatal(err)
	}
	if c = waitForStatus(t, m, c.ID, "online"); c.OwnsEngine || c.Region != "us-central1" {
		t.Fatalf("cluster: %+v", c)
	}
	if err := m.DeleteCluster(c.ID); err != nil {
		t.Fatal(err)
	}
	if f.called("DELETE projects/p/locations/us-central1/reasoningEngines/7") || f.called("POST projects/p/locations/us-central1/reasoningEngines") {
		t.Fatalf("changed an engine yaaf didn't create: %v", f.calls)
	}

	f.set(func() { f.probeReply = "unknown method" })
	c, job, _, err := m.DeployCluster(vertexRequest(existing), "admin", v)
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, m, c.ID, "error")
	deadline := time.Now().Add(5 * time.Second)
	for job.Status == "running" && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
		job, _ = m.GetDeployment(job.ID)
	}
	if job.Status != "failed" || !strings.Contains(job.Error, "unknown method") {
		t.Fatalf("an engine without yaaf's workers: %+v", job)
	}
}

func TestVertexDeployFailureAndResume(t *testing.T) {
	f, v := newFakeVertex(t), vault.New("k", "")
	f.pending = true
	m := vertexManager(t, f, v)
	c, _, _, err := m.DeployCluster(vertexRequest(nil), "admin", v)
	if err != nil {
		t.Fatal(err)
	}
	for !f.called("GET " + fakeEngine + "/operations/9") {
		time.Sleep(time.Millisecond)
	}
	// A new process picks up the deployment Google is still working on.
	m2 := vertexManager(t, f, v)
	waitForStatus(t, m2, c.ID, "provisioning")
	f.set(func() { f.pending, f.deployErr = false, "image not found" })
	waitForStatus(t, m2, c.ID, "error")
	if _, _, ok, err := m2.VertexDriver(c.ID); !ok || err == nil {
		t.Fatal("a failed cluster accepted runs")
	}
	waitForStatus(t, m, c.ID, "error")
	if err := m2.DeleteCluster(c.ID); err != nil || !f.called("DELETE "+fakeEngine) {
		t.Fatalf("deleting a failed deployment: %v", err)
	}
}

func TestVertexDeployRequestChecks(t *testing.T) {
	m := NewManager("", nil, nil, nil)
	url := "https://yaaf.example.com/v1/worker-proxy"
	m.WorkerProxyURL = func() string { return url }
	for name, tc := range map[string]struct {
		change func(*DeployClusterRequest)
		want   string
	}{
		"nothing to run":     {func(r *DeployClusterRequest) { r.EngineImage = "" }, "engineImage"},
		"image and engine":   {func(r *DeployClusterRequest) { r.Engine = "7" }, "either"},
		"image elsewhere":    {func(r *DeployClusterRequest) { r.EngineImage = "docker.io/yaaf/x" }, "Artifact Registry"},
		"no project":         {func(r *DeployClusterRequest) { r.ProjectID = "" }, "projectId"},
		"region is a host":   {func(r *DeployClusterRequest) { r.Region = "evil.example.com/" }, "region"},
		"engine is a path":   {func(r *DeployClusterRequest) { r.EngineImage, r.Engine = "", "../7" }, "engine must"},
		"bad account":        {func(r *DeployClusterRequest) { r.ServiceAccount = "me" }, "serviceAccount"},
		"dry run":            {func(r *DeployClusterRequest) { r.DryRun = true }, "dry run"},
		"guided":             {func(r *DeployClusterRequest) { r.Mode = DeployModeGuided }, "control-plane"},
		"other credentials":  {func(r *DeployClusterRequest) { r.Credentials = `{"type":"external_account"}` }, "service account"},
		"broken credentials": {func(r *DeployClusterRequest) { r.Credentials = "AIza" }, "service account"},
	} {
		if _, _, _, err := m.DeployCluster(vertexRequest(tc.change), "admin", nil); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want an error naming %q", name, err, tc.want)
		}
	}
	for _, url = range []string{"", "http://localhost:8080/v1/worker-proxy", "https://10.0.0.5/v1/worker-proxy"} {
		if m.VertexSetup(t.Context()).CallbackURLReachable {
			t.Errorf("setup calls %q reachable", url)
		}
		if _, _, _, err := m.DeployCluster(vertexRequest(nil), "admin", nil); err == nil || !strings.Contains(err.Error(), "YAAF_PUBLIC_URL") {
			t.Errorf("proxy URL %q: %v", url, err)
		}
	}
	if len(m.ListClusters()) != 0 {
		t.Errorf("refused deployments were listed: %v", m.ListClusters())
	}
}

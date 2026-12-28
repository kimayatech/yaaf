package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/kimayatech/yaaf/runtime/drivers"
)

// Vertex AI Agent Engine clusters. Google runs the workers; this control plane
// runs everything else about a turn, so there is no agent plane to connect.
// Records are kept in the vault, so they survive restarts and other replicas
// see them.

const (
	vertexSecretPrefix      = "__fleet:vertex:"
	vertexSecretDescription = "Vertex AI Agent Engine cluster"
	// vertexDeployTimeout bounds one deployment. Google usually needs a few minutes.
	vertexDeployTimeout = 30 * time.Minute
)

// vertexSyncTTL bounds how long an instance takes to notice a cluster deployed, changed
// or deleted on another one.
var vertexSyncTTL = 2 * time.Second

// ErrVertex wraps a failure answered by Google Cloud.
var ErrVertex = errors.New("Vertex AI")

var (
	gcpProjectPattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9.:-]{0,62}$`)
	gcpRegionPattern   = regexp.MustCompile(`^[a-z]+-[a-z]+[0-9]+$`)
	engineIDPattern    = regexp.MustCompile(`^[0-9]+$`)
	engineImagePattern = regexp.MustCompile(`^[a-z0-9-]+-docker\.pkg\.dev/[A-Za-z0-9._:/@-]+$`)
	gcpAccountPattern  = regexp.MustCompile(`^[a-z0-9-]+@[a-z0-9.-]+\.gserviceaccount\.com$`)
)

// vertexCluster is what is stored for one cluster, encrypted in the vault.
type vertexCluster struct {
	Info ClusterInfo `json:"info"`
	// Operation is the deployment Google is still working on.
	Operation   string `json:"operation,omitempty"`
	Credentials string `json:"credentials,omitempty"`

	token   func(context.Context) (string, error)
	changed time.Time // last changed here
}

type secretLister interface {
	WorkspaceSecretNames(prefix string) ([]string, error)
}

// prepareVertex checks a deploy request and fills in what the engine's
// resource name already says.
func (m *Manager) prepareVertex(req *DeployClusterRequest) error {
	if req.DryRun {
		return fmt.Errorf("Vertex AI Agent Engine has no dry run")
	}
	req.Engine, req.EngineImage = strings.TrimSpace(req.Engine), strings.TrimSpace(req.EngineImage)
	req.ProjectID, req.Region = strings.TrimSpace(req.ProjectID), strings.TrimSpace(req.Region)
	req.ServiceAccount = strings.TrimSpace(req.ServiceAccount)
	if (req.Engine == "") == (req.EngineImage == "") {
		return fmt.Errorf("give either engineImage, to create an engine, or engine, to use one you already deployed")
	}
	if req.Engine != "" {
		if project, region, id, ok := drivers.ParseEngineName(req.Engine); ok {
			req.ProjectID, req.Region, req.Engine = project, region, id
		}
		if !engineIDPattern.MatchString(req.Engine) {
			return fmt.Errorf("engine must be its resource name (projects/<project>/locations/<region>/reasoningEngines/<id>) or its numeric ID")
		}
	} else if !engineImagePattern.MatchString(req.EngineImage) {
		return fmt.Errorf("engineImage must be in Artifact Registry, like us-central1-docker.pkg.dev/my-project/yaaf/yaaf-agent-engine:tag; build it with deploy/vertex-agent-engine/deploy.sh --build-only")
	}
	if !gcpProjectPattern.MatchString(req.ProjectID) {
		return fmt.Errorf("a Google Cloud projectId is required")
	}
	if !gcpRegionPattern.MatchString(req.Region) {
		return fmt.Errorf("region must be a Google Cloud region like us-central1")
	}
	if req.ServiceAccount != "" && !gcpAccountPattern.MatchString(req.ServiceAccount) {
		return fmt.Errorf("serviceAccount must be a service account's email, like yaaf-agents@my-project.iam.gserviceaccount.com")
	}
	if m.WorkerProxyURL == nil {
		return fmt.Errorf("this control plane can't run agents on Vertex AI Agent Engine: it has no agent plane")
	}
	if m.VertexAPIBase == "" && !reachableFromGoogle(m.WorkerProxyURL()) {
		return fmt.Errorf("agents on Agent Engine call back to this control plane, so Google Cloud must be able to reach it: start it with YAAF_PUBLIC_URL set to its public https address")
	}
	if t := strings.TrimSpace(req.TenantID); t != "" && t != "default" && strings.TrimSpace(req.Credentials) == "" {
		return fmt.Errorf("credentials (Google Cloud service account JSON key) are required for workspace Vertex AI Agent Engine deployments")
	}
	_, err := m.googleToken(req.Credentials)
	return err
}

// reachableFromGoogle rules out addresses that only work on this machine or
// its own network.
func reachableFromGoogle(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || isLoopbackURL(raw) {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return ip == nil || !(ip.IsPrivate() || ip.IsLinkLocalUnicast())
}

// VertexSetup is what Studio shows to help an admin prepare Google Cloud.
type VertexSetup struct {
	// ServiceAccount is the control plane's own identity, when it can be told.
	ServiceAccount string `json:"serviceAccount,omitempty"`
	ProjectID      string `json:"projectId,omitempty"`
	// CallbackURL is where agents on Agent Engine call back to.
	CallbackURL          string `json:"callbackUrl,omitempty"`
	CallbackURLReachable bool   `json:"callbackUrlReachable"`
}

// VertexSetup describes this control plane for the setup steps.
func (m *Manager) VertexSetup(ctx context.Context) VertexSetup {
	var s VertexSetup
	if m.VertexAPIBase == "" {
		s.ServiceAccount, s.ProjectID = drivers.GoogleIdentity(ctx)
	}
	if m.WorkerProxyURL != nil {
		s.CallbackURL = m.WorkerProxyURL()
		s.CallbackURLReachable = m.VertexAPIBase != "" || reachableFromGoogle(s.CallbackURL)
	}
	return s
}

func (m *Manager) googleToken(credentials string) (func(context.Context) (string, error), error) {
	if m.VertexAPIBase != "" {
		return func(context.Context) (string, error) { return "simulated", nil }, nil
	}
	return drivers.GoogleAccessToken(credentials)
}

// startVertexDeployment records the cluster and finishes deploying it in the
// background.
func (m *Manager) startVertexDeployment(depID string, info ClusterInfo, req DeployClusterRequest) error {
	token, err := m.googleToken(req.Credentials)
	if err != nil {
		return err
	}
	info.OwnsEngine = req.Engine == ""
	if req.Engine != "" {
		info.Engine = fmt.Sprintf("projects/%s/locations/%s/reasoningEngines/%s", req.ProjectID, req.Region, req.Engine)
	}
	// From here on this instance has the deployment; the others only watch.
	release, ok, err := m.takeVertexDeployment(info.ID)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrTokenStore, err)
	}
	if !ok {
		return fmt.Errorf("cluster %q already exists", info.ID)
	}
	started := false
	defer func() {
		if !started {
			release()
		}
	}()
	vc := &vertexCluster{Info: info, Credentials: strings.TrimSpace(req.Credentials), token: token}
	if st := m.secretStore(); st != nil {
		raw, _ := json.Marshal(vc)
		created, err := st.CreateWorkspaceSecret(vertexSecretPrefix+info.ID, string(raw), vertexSecretDescription)
		if err != nil {
			return fmt.Errorf("%w: save cluster: %v", ErrTokenStore, err)
		}
		if !created {
			return fmt.Errorf("cluster %q already exists", info.ID)
		}
	}
	m.mu.Lock()
	m.vertex[info.ID] = vc
	m.clusters[info.ID] = &remoteCluster{info: info, vertex: true}
	m.mu.Unlock()
	started = true
	go func() {
		defer release()
		m.finishVertexDeployment(depID, vc, req)
	}()
	return nil
}

// takeVertexDeployment makes this instance the one that works on a cluster's deployment.
// ok is false while another one does, or another goroutine here.
func (m *Manager) takeVertexDeployment(id string) (release func(), ok bool, err error) {
	m.mu.Lock()
	busy, peers := m.vertexBusy[id], m.peers
	if !busy {
		m.vertexBusy[id] = true
	}
	m.mu.Unlock()
	if busy {
		return nil, false, nil
	}
	idle := func() {
		m.mu.Lock()
		delete(m.vertexBusy, id)
		m.mu.Unlock()
	}
	if peers == nil {
		return idle, true, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	free, ok, err := peers.TakeSlot(ctx, "yaaf:vertex-deploy:"+id, 1)
	if err != nil || !ok {
		idle()
		return nil, false, err
	}
	return func() { free(); idle() }, true, nil
}

func (m *Manager) finishVertexDeployment(depID string, vc *vertexCluster, req DeployClusterRequest) {
	ctx, cancel := context.WithTimeout(context.Background(), vertexDeployTimeout)
	defer cancel()
	id := vc.Info.ID
	fail := func(err error) {
		log.Printf("fleet: deploy %s: %v", id, err)
		m.saveVertex(vc, func(v *vertexCluster) { v.Operation, v.Info.Status = "", "error" })
		m.finishDeployment(depID, id, "failed", "", err.Error(), nil)
	}

	if vc.Info.OwnsEngine {
		if vc.Operation == "" {
			m.appendDeploymentLog(depID, fmt.Sprintf("Creating an engine in %s (%s) from %s...", req.ProjectID, req.Region, req.EngineImage))
			op, err := m.createEngine(ctx, vc, req)
			if err != nil {
				fail(err)
				return
			}
			m.saveVertex(vc, func(v *vertexCluster) {
				v.Operation = op
				v.Info.Engine, _, _ = strings.Cut(op, "/operations/")
			})
			m.appendDeploymentLog(depID, "Google is starting "+vc.Info.Engine+". This usually takes a few minutes.")
		}
		if err := m.waitForEngine(ctx, vc); err != nil {
			fail(fmt.Errorf("%w. If the image is new, Google's service agents may still be getting access to it: wait a minute, remove this cluster and deploy again", err))
			return
		}
	}
	m.appendDeploymentLog(depID, "Checking that "+vc.Info.Engine+" runs yaaf's workers...")
	if err := m.probeEngine(ctx, vc); err != nil {
		fail(err)
		return
	}
	m.saveVertex(vc, func(v *vertexCluster) { v.Operation, v.Info.Status = "", "online" })
	m.finishDeployment(depID, id, "succeeded", "", "", []string{
		"The engine answered. Agents with this cluster selected now run on Vertex AI Agent Engine.",
	})
}

func (m *Manager) secretStore() TokenHashStore {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.tokenStore
}

// saveVertex changes a cluster's record here and in the store.
func (m *Manager) saveVertex(vc *vertexCluster, change func(*vertexCluster)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.saveVertexLocked(vc, change); err != nil {
		log.Printf("fleet: save Vertex cluster %s: %v", vc.Info.ID, err)
	}
}

func (m *Manager) saveVertexLocked(vc *vertexCluster, change func(*vertexCluster)) error {
	change(vc)
	vc.Info.LastSeenAt = time.Now().UTC()
	if rc, ok := m.clusters[vc.Info.ID]; ok {
		rc.info = vc.listed()
	}
	if m.tokenStore == nil {
		return nil
	}
	raw, err := json.Marshal(vc)
	if err != nil {
		return err
	}
	if err := m.tokenStore.StoreWorkspaceSecret(vertexSecretPrefix+vc.Info.ID, string(raw), vertexSecretDescription); err != nil {
		return err
	}
	vc.changed = time.Now()
	if m.state == nil {
		return nil
	}
	// The other instances read this, so they needn't decrypt every secret each time.
	return saveJSON(m.state, stateVertex, vc.Info.ID, vc.Info)
}

// listed is the cluster as Fleet shows it.
func (vc *vertexCluster) listed() ClusterInfo {
	info := vc.Info
	if info.Draining && info.Status == "online" {
		info.Status = "draining"
	}
	return info
}

// syncVertex loads clusters deployed before a restart or on another replica,
// and drops ones deleted elsewhere.
func (m *Manager) syncVertex() {
	m.mu.Lock()
	st, ok := m.tokenStore.(secretLister)
	if !ok || time.Since(m.vertexSynced) < vertexSyncTTL {
		m.mu.Unlock()
		return
	}
	started := time.Now()
	m.vertexSynced = started
	store, state := m.tokenStore, m.state
	m.mu.Unlock()

	names, err := st.WorkspaceSecretNames(vertexSecretPrefix)
	if err != nil {
		log.Printf("fleet: list Vertex clusters: %v", err)
		return
	}
	shown := map[string][]byte{}
	if state != nil {
		if shown, err = state.ListState(stateVertex); err != nil {
			log.Printf("fleet: list Vertex clusters: %v", err)
			return
		}
	}
	stored := map[string]bool{}
	for _, name := range names {
		id := strings.TrimPrefix(name, vertexSecretPrefix)
		stored[id] = true
		m.mu.Lock()
		cur, known := m.vertex[id]
		if known && !m.vertexBusy[id] && !cur.changed.After(started) {
			var info ClusterInfo
			if json.Unmarshal(shown[id], &info) == nil && info.ID == id {
				cur.Info = info
				if rc, ok := m.clusters[id]; ok {
					rc.info = cur.listed()
				}
			}
		}
		settled := known && (m.vertexBusy[id] || cur.Info.Status != "provisioning")
		m.mu.Unlock()
		if settled {
			continue
		}
		m.loadVertex(store, id)
	}
	m.mu.Lock()
	for id, vc := range m.vertex {
		// A cluster being deployed right now may not have been listed yet.
		if !stored[id] && !m.vertexBusy[id] && !vc.changed.After(started) && vc.Info.ConnectedAt.Before(started.Add(-time.Minute)) {
			delete(m.vertex, id)
			delete(m.clusters, id)
		}
	}
	m.mu.Unlock()
}

// loadVertex reads a cluster this instance doesn't know, or that is still being deployed.
// If no instance works on the deployment, this one continues it: Google keeps going
// through a restart of ours.
func (m *Manager) loadVertex(store TokenHashStore, id string) {
	release, mine, err := m.takeVertexDeployment(id)
	if err != nil {
		log.Printf("fleet: Vertex cluster %s: %v", id, err)
	}
	if !mine {
		release = func() {}
	}
	raw, found, err := store.GetWorkspaceSecretStrict(context.Background(), vertexSecretPrefix+id)
	var vc vertexCluster
	if err != nil || !found || json.Unmarshal([]byte(raw), &vc) != nil {
		log.Printf("fleet: read Vertex cluster %s: found=%v err=%v", id, found, err)
		release()
		return
	}
	if vc.token, err = m.googleToken(vc.Credentials); err != nil {
		log.Printf("fleet: Vertex cluster %s: %v", id, err)
		release()
		return
	}
	m.mu.Lock()
	m.vertex[id] = &vc
	m.clusters[id] = &remoteCluster{info: vc.listed(), vertex: true}
	m.mu.Unlock()
	if vc.Info.Status != "provisioning" || !mine {
		release()
		return
	}
	if vc.Info.OwnsEngine && vc.Operation == "" {
		// The request to create the engine never got through.
		m.saveVertex(&vc, func(v *vertexCluster) { v.Info.Status = "error" })
		m.finishDeployment(vc.Info.DeploymentID, id, "failed", "", "the control plane stopped during this deployment; delete the cluster and deploy it again", nil)
		release()
		return
	}
	go func() {
		defer release()
		m.finishVertexDeployment(vc.Info.DeploymentID, &vc, DeployClusterRequest{})
	}()
}

// HasVertexClusters reports whether workers on Agent Engine may call back.
func (m *Manager) HasVertexClusters() bool {
	m.syncVertex()
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.vertex) > 0
}

// VertexDriver returns the driver for a Vertex AI Agent Engine cluster and the
// URL its workers call back on. ok is false for other clusters.
func (m *Manager) VertexDriver(clusterID string) (drv drivers.RuntimeDriver, workerProxyURL string, ok bool, err error) {
	m.syncVertex()
	m.mu.RLock()
	defer m.mu.RUnlock()
	vc, ok := m.vertex[clusterID]
	if !ok {
		return nil, "", false, nil
	}
	if m.WorkerProxyURL == nil {
		return nil, "", true, fmt.Errorf("cluster %q needs a control plane with an agent plane, and this one has none", clusterID)
	}
	if vc.Info.Draining {
		return nil, "", true, fmt.Errorf("cluster %q is draining and not accepting new runs", clusterID)
	}
	switch vc.Info.Status {
	case "online":
	case "provisioning":
		return nil, "", true, fmt.Errorf("cluster %q is still being deployed to Vertex AI Agent Engine", clusterID)
	default:
		return nil, "", true, fmt.Errorf("cluster %q failed to deploy to Vertex AI Agent Engine: delete it under Fleet and deploy it again", clusterID)
	}
	project, location, id, _ := drivers.ParseEngineName(vc.Info.Engine)
	proxyURL := m.WorkerProxyURL()
	return drivers.NewVertexAgentEngineDriver(drivers.HyperscalerConfig{
		GCPProject: project, GCPLocation: location, GCPReasoningEngineID: id,
		GCPEndpointOverride: m.VertexAPIBase, GCPTokenSource: vc.token, WorkerProxyURL: proxyURL,
	}), proxyURL, true, nil
}

// deleteVertex removes a Vertex cluster, and its engine if yaaf created it.
// When Google refuses, the cluster stays listed rather than leaving an engine
// behind that nobody sees, unless leaveEngine is set.
func (m *Manager) deleteVertex(id string, leaveEngine bool) (leftEngine string, handled bool, err error) {
	m.syncVertex()
	m.mu.RLock()
	vc, ok := m.vertex[id]
	st := m.tokenStore
	var status, engine string
	if ok {
		status, engine = vc.Info.Status, vc.Info.Engine
	}
	m.mu.RUnlock()
	if !ok {
		return "", false, nil
	}
	if status == "provisioning" {
		return "", true, fmt.Errorf("cluster %q is still being deployed: wait until that finishes, then delete it", id)
	}
	if vc.Info.OwnsEngine && engine != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		code, _, err := m.callVertex(ctx, vc, http.MethodDelete, engine+"?force=true", nil)
		if err != nil && code != http.StatusNotFound {
			if !leaveEngine || !withdrawn(code, err) {
				return "", true, fmt.Errorf("the engine wasn't deleted, so the cluster was kept: %w", err)
			}
			log.Printf("fleet: leaving engine %s of cluster %s: %v", engine, id, err)
			leftEngine = engine
		}
	}
	if st != nil {
		if _, err := st.RemoveWorkspaceSecret(vertexSecretPrefix + id); err != nil {
			return "", true, fmt.Errorf("%w: %v", ErrTokenStore, err)
		}
	}
	if state, _ := m.shared(); state != nil {
		if err := state.DeleteState(stateVertex, id); err != nil {
			if leaveEngine {
				return leftEngine, true, err
			}
			log.Printf("fleet: delete Vertex cluster %s: %v", id, err)
		}
	}
	m.mu.Lock()
	delete(m.vertex, id)
	delete(m.clusters, id)
	m.mu.Unlock()
	return leftEngine, true, nil
}

// withdrawn reports whether a call failed because the project's owner took away yaaf's
// access, and not for a reason that may pass.
func withdrawn(code int, err error) bool {
	var refused *oauth2.RetrieveError
	if errors.As(err, &refused) {
		return refused.Response != nil && refused.Response.StatusCode < 500 && refused.Response.StatusCode != http.StatusTooManyRequests
	}
	return code == http.StatusUnauthorized || code == http.StatusForbidden
}

/* ---- Google's API ---- */

func (m *Manager) createEngine(ctx context.Context, vc *vertexCluster, req DeployClusterRequest) (operation string, err error) {
	// The same settings as deploy/vertex-agent-engine/deploy.sh. No minimum
	// instances (Google's default is 1), so an idle engine costs nothing. One turn per
	// container at a time, so agents running side by side never share one.
	spec := map[string]any{
		"containerSpec":  map[string]any{"imageUri": req.EngineImage},
		"agentFramework": "custom",
		"classMethods":   []any{map[string]any{"name": "stream_query", "api_mode": "stream"}},
		"deploymentSpec": map[string]any{
			"minInstances": 0, "maxInstances": 10, "containerConcurrency": 1,
			"resourceLimits": map[string]any{"cpu": "2", "memory": "4Gi"},
		},
	}
	if req.ServiceAccount != "" {
		spec["serviceAccount"] = req.ServiceAccount
	}
	_, out, err := m.callVertex(ctx, vc, http.MethodPost, fmt.Sprintf("projects/%s/locations/%s/reasoningEngines", req.ProjectID, req.Region),
		map[string]any{"displayName": "yaaf-" + vc.Info.ID, "spec": spec})
	if err != nil {
		return "", err
	}
	var op struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(out, &op) != nil || !strings.Contains(op.Name, "/reasoningEngines/") || !strings.Contains(op.Name, "/operations/") {
		return "", fmt.Errorf("%w sent an unexpected answer to the deployment", ErrVertex)
	}
	return op.Name, nil
}

func (m *Manager) waitForEngine(ctx context.Context, vc *vertexCluster) error {
	failures := 0
	for {
		_, out, err := m.callVertex(ctx, vc, http.MethodGet, vc.Operation, nil)
		var op struct {
			Done  bool `json:"done"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err == nil {
			err = json.Unmarshal(out, &op)
		}
		switch {
		case err != nil:
			if failures++; failures >= 5 {
				return err
			}
		case op.Error != nil:
			return fmt.Errorf("%w: %s", ErrVertex, strings.TrimRight(strings.TrimSpace(op.Error.Message), "."))
		case op.Done:
			return nil
		default:
			failures = 0
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w did not finish the deployment in %s", ErrVertex, vertexDeployTimeout)
		case <-time.After(m.vertexPoll):
		}
	}
}

// probeEngine calls the engine without a command. A yaaf engine refuses that
// with a message of its own, which also proves these credentials may call it.
func (m *Manager) probeEngine(ctx context.Context, vc *vertexCluster) error {
	var err error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(m.vertexPoll):
			}
		}
		var code int
		code, _, err = m.callVertex(ctx, vc, http.MethodPost, vc.Info.Engine+":streamQuery", map[string]any{"class_method": "stream_query", "input": map[string]any{}})
		if err != nil && strings.Contains(err.Error(), drivers.EngineProbeReply) {
			return nil
		}
		if code == http.StatusForbidden || code == http.StatusUnauthorized {
			return err
		}
	}
	if err == nil {
		return fmt.Errorf("%s doesn't run yaaf's workers: deploy it with deploy/vertex-agent-engine/deploy.sh", vc.Info.Engine)
	}
	return fmt.Errorf("the engine didn't answer like yaaf's workers do: %w", err)
}

// callVertex calls Google's API for the engine's region. path is relative to
// the API version.
func (m *Manager) callVertex(ctx context.Context, vc *vertexCluster, method, path string, body any) (int, []byte, error) {
	token, err := vc.token(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("sign in to Google Cloud: %w", err)
	}
	base := m.VertexAPIBase
	if base == "" {
		base = "https://" + vc.Info.Region + "-aiplatform.googleapis.com"
	}
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		payload = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, base+"/v1beta1/"+path, payload)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %v", ErrVertex, err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("%w: %v", ErrVertex, err)
	}
	if resp.StatusCode >= 300 {
		return resp.StatusCode, out, fmt.Errorf("%w answered %d: %s", ErrVertex, resp.StatusCode, vertexErrorMessage(out))
	}
	return resp.StatusCode, out, nil
}

// vertexErrorMessage is the message of a Google API error, which streaming
// calls wrap in a list.
func vertexErrorMessage(raw []byte) string {
	type apiError struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	var one apiError
	var many []apiError
	if json.Unmarshal(raw, &many) == nil && len(many) > 0 {
		one = many[0]
	} else {
		_ = json.Unmarshal(raw, &one)
	}
	msg := one.Error.Message
	if msg == "" {
		msg = string(raw)
	}
	msg = strings.TrimSpace(msg)
	if len(msg) > 1000 {
		msg = msg[:1000] + "..."
	}
	return msg
}

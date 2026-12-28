package fleet

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/kimayatech/yaaf/runtime/helmchart"
	"github.com/kimayatech/yaaf/runtime/version"
	"github.com/kimayatech/yaaf/spec"
)

// unsafeKubeconfigKeys make kubectl/helm run a program (exec, auth-provider),
// read local files (path-valued credentials) or route through another host
// (proxy-url). The *-data forms, which carry the value inline, are fine.
// Keys are compared case-insensitively: client-go matches JSON field names
// without regard to case.
var unsafeKubeconfigKeys = map[string]bool{
	"exec": true, "auth-provider": true, "authprovider": true,
	"tokenfile": true, "token-file": true,
	"client-certificate": true, "client-key": true, "certificate-authority": true,
	"proxy-url": true, "proxyurl": true,
}

// The kubeconfig handed to helm is rebuilt from these allowlisted fields only;
// everything else in the submitted document is dropped.
type kubeconfigDoc struct {
	APIVersion     string             `yaml:"apiVersion,omitempty"`
	Kind           string             `yaml:"kind,omitempty"`
	Clusters       []kubeNamedCluster `yaml:"clusters"`
	Contexts       []kubeNamedContext `yaml:"contexts,omitempty"`
	Users          []kubeNamedUser    `yaml:"users,omitempty"`
	CurrentContext string             `yaml:"current-context,omitempty"`
}

type kubeNamedCluster struct {
	Name    string      `yaml:"name"`
	Cluster kubeCluster `yaml:"cluster"`
}

type kubeCluster struct {
	Server                   string `yaml:"server"`
	CertificateAuthorityData string `yaml:"certificate-authority-data,omitempty"`
	InsecureSkipTLSVerify    bool   `yaml:"insecure-skip-tls-verify,omitempty"`
	TLSServerName            string `yaml:"tls-server-name,omitempty"`
}

type kubeNamedContext struct {
	Name    string      `yaml:"name"`
	Context kubeContext `yaml:"context"`
}

type kubeContext struct {
	Cluster   string `yaml:"cluster"`
	User      string `yaml:"user,omitempty"`
	Namespace string `yaml:"namespace,omitempty"`
}

type kubeNamedUser struct {
	Name string   `yaml:"name"`
	User kubeUser `yaml:"user"`
}

type kubeUser struct {
	Token                 string `yaml:"token,omitempty"`
	Username              string `yaml:"username,omitempty"`
	Password              string `yaml:"password,omitempty"`
	ClientCertificateData string `yaml:"client-certificate-data,omitempty"`
	ClientKeyData         string `yaml:"client-key-data,omitempty"`
}

// sanitizeKubeconfig parses a kubeconfig (YAML or JSON, any style), refuses
// unsafe or non-string keys anywhere in the document, and returns a new
// document built only from allowlisted fields, so the file kubectl reads can
// never carry anything that was not checked.
func sanitizeKubeconfig(raw string) (string, error) {
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &root); err != nil {
		return "", fmt.Errorf("kubeconfig is not valid YAML or JSON: %v", err)
	}
	if root.Kind != yaml.DocumentNode || len(root.Content) != 1 || root.Content[0].Kind != yaml.MappingNode {
		return "", fmt.Errorf("kubeconfig must be a mapping")
	}
	if err := checkKubeconfigNode(root.Content[0]); err != nil {
		return "", err
	}
	var doc kubeconfigDoc
	if err := root.Content[0].Decode(&doc); err != nil {
		return "", fmt.Errorf("kubeconfig is not a valid Kubernetes config: %v", err)
	}
	if len(doc.Clusters) == 0 {
		return "", fmt.Errorf("kubeconfig does not appear to be a valid Kubernetes config (missing clusters)")
	}
	for _, c := range doc.Clusters {
		u, err := url.Parse(strings.TrimSpace(c.Cluster.Server))
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return "", fmt.Errorf("kubeconfig cluster %q needs an http(s) server URL", c.Name)
		}
		host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
		if host == "localhost" || strings.HasSuffix(host, ".localhost") || host == "metadata.google.internal" {
			return "", fmt.Errorf("kubeconfig cluster %q server host %q is not allowed", c.Name, host)
		}
		if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()) {
			return "", fmt.Errorf("kubeconfig cluster %q server address %q is not allowed", c.Name, host)
		}
	}
	out, err := yaml.Marshal(&doc)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// checkKubeconfigNode walks the YAML tree and rejects anything a kubeconfig
// has no business containing: non-string keys (which can hide a subtree from
// a map[string]any walk), aliases and merge keys, and unsafe fields.
func checkKubeconfigNode(n *yaml.Node) error {
	switch n.Kind {
	case yaml.AliasNode:
		return fmt.Errorf("kubeconfig must not use YAML aliases")
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i]
			if k.Kind != yaml.ScalarNode || k.ShortTag() != "!!str" {
				return fmt.Errorf("kubeconfig keys must be strings (line %d)", k.Line)
			}
			name := strings.ToLower(strings.TrimSpace(k.Value))
			if name == "<<" {
				return fmt.Errorf("kubeconfig must not use YAML merge keys")
			}
			if unsafeKubeconfigKeys[name] {
				return fmt.Errorf("kubeconfig field %q is not allowed: it would run a program, read files or use a proxy on the control plane. Use an inline token or *-data credentials", k.Value)
			}
			if err := checkKubeconfigNode(n.Content[i+1]); err != nil {
				return err
			}
		}
	case yaml.SequenceNode, yaml.DocumentNode:
		for _, c := range n.Content {
			if err := checkKubeconfigNode(c); err != nil {
				return err
			}
		}
	}
	return nil
}

// Supported cluster deployment targets.
const (
	TargetGKEgVisor         = "gke-gvisor"
	TargetKubernetes        = "kubernetes"
	TargetDocker            = "docker"
	TargetBedrockAgentCore  = "bedrock-agentcore"
	TargetVertexAgentEngine = "vertex-agent-engine"
	TargetAzureFoundry      = "azure-foundry"
)

// Deployment modes.
const (
	DeployModeGuided       = "guided"
	DeployModeControlPlane = "control-plane"
)

// DeployClusterRequest describes a cluster registration or control-plane-executed deployment.
// Sensitive fields (Kubeconfig, Credentials) are write-only and never stored in logs or responses.
type DeployClusterRequest struct {
	ClusterID       string            `json:"clusterId,omitempty"`
	TenantID        string            `json:"tenantId,omitempty"`
	Name            string            `json:"name"`
	Target          string            `json:"target"` // gke-gvisor | kubernetes | docker | bedrock-agentcore | vertex-agent-engine | azure-foundry
	Mode            string            `json:"mode"`   // guided | control-plane
	Region          string            `json:"region"` // e.g. us-central1, us-east-1
	Namespace       string            `json:"namespace,omitempty"`
	ControlPlaneURL string            `json:"controlPlaneUrl,omitempty"`
	ImageTag        string            `json:"imageTag,omitempty"`
	Harnesses       []string          `json:"harnesses,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
	DryRun          bool              `json:"dryRun,omitempty"`

	// Kubernetes / GKE+gVisor control-plane-executed fields (write-only):
	Kubeconfig    string `json:"kubeconfig,omitempty"`
	KubeContext   string `json:"kubeContext,omitempty"`
	RuntimeClass  string `json:"runtimeClass,omitempty"` // default "gvisor" for gke-gvisor
	HelmChartPath string `json:"helmChartPath,omitempty"`

	// Cloud managed runtime fields (Bedrock / Vertex / Azure):
	Endpoint       string `json:"endpoint,omitempty"`
	ProjectID      string `json:"projectId,omitempty"`      // GCP
	AccountID      string `json:"accountId,omitempty"`      // AWS
	SubscriptionID string `json:"subscriptionId,omitempty"` // Azure
	ResourceGroup  string `json:"resourceGroup,omitempty"`  // Azure
	Credentials    string `json:"credentials,omitempty"`    // write-only JSON/key, encrypted in vault

	// Vertex AI Agent Engine: create an engine from EngineImage, whose agents run
	// as ServiceAccount, or use Engine, one that already runs yaaf's workers.
	EngineImage    string `json:"engineImage,omitempty"`
	ServiceAccount string `json:"serviceAccount,omitempty"`
	Engine         string `json:"engine,omitempty"`

	// CheckLimit, when set by the control plane, may refuse the deployment. No
	// other limited deployment is registered between the check and this one.
	CheckLimit func() error `json:"-"`
}

var (
	// ErrClusterLimit means a customer workspace's organization has as many
	// clusters as it may have.
	ErrClusterLimit = errors.New("cluster limit reached; remove a cluster first")
	// ErrOperatorOnly means only the operator workspace may deploy this way.
	ErrOperatorOnly = errors.New("only the operator can deploy to Kubernetes from the control plane, because Helm would run on its network; use mode guided and run the install command yourself")
)

// maxTenantDeployments bounds the deployment records kept per customer workspace.
const maxTenantDeployments = 50

// CredentialsSecretName is where a cluster's cloud credentials are kept. A customer
// workspace's carry its id, so they can be deleted with the workspace.
func CredentialsSecretName(tenantID, clusterID string) string {
	if t := normalizeFleetTenant(tenantID); t != "default" {
		return TenantCredentialsPrefix(t) + clusterID + ":creds"
	}
	return "__cluster:" + clusterID + ":creds"
}

// TenantCredentialsPrefix starts the name of every cluster credential of tenantID.
func TenantCredentialsPrefix(tenantID string) string { return "__cluster:" + tenantID + ":" }

// maxDeployments is how many deployment records the operator's workspace keeps.
const maxDeployments = 200

// pruneDeployments drops tenant's oldest finished deployment records.
func (m *Manager) pruneDeployments(tenant string) {
	keep := maxTenantDeployments
	if tenant == "default" {
		keep = maxDeployments
	}
	jobs := m.ListDeployments() // newest first
	n := 0
	for _, j := range jobs {
		if normalizeFleetTenant(j.TenantID) != tenant {
			continue
		}
		if n++; n > keep && j.Status != "running" {
			if err := m.deleteDeployment(j.ID); err != nil {
				log.Printf("fleet: drop old deployment %s: %v", j.ID, err)
			}
		}
	}
}

// DeploymentJob tracks a cluster provisioning or registration workflow and its streaming logs.
type DeploymentJob struct {
	ID          string            `json:"id"`
	TenantID    string            `json:"tenantId,omitempty"`
	ClusterID   string            `json:"clusterId"`
	ClusterName string            `json:"clusterName"`
	Target      string            `json:"target"`
	Mode        string            `json:"mode"`
	Region      string            `json:"region"`
	Namespace   string            `json:"namespace,omitempty"`
	Driver      string            `json:"driver"`
	DryRun      bool              `json:"dryRun,omitempty"`
	Status      string            `json:"status"` // pending | running | succeeded | failed
	Logs        []string          `json:"logs"`
	Commands    map[string]string `json:"commands,omitempty"`
	Error       string            `json:"error,omitempty"`
	CreatedBy   string            `json:"createdBy,omitempty"`
	CreatedAt   time.Time         `json:"createdAt"`
	UpdatedAt   time.Time         `json:"updatedAt"`
	CompletedAt *time.Time        `json:"completedAt,omitempty"`
}

// KubeDeployExecutor abstracts running helm/kubectl for Kubernetes deployments so tests can
// verify the exact generated Helm values and arguments without requiring a live K8s API server.
type KubeDeployExecutor func(ctx context.Context, req KubeDeployInvocation, logLine func(string)) error

type KubeDeployInvocation struct {
	ClusterID      string
	Namespace      string
	KubeconfigPath string
	KubeContext    string
	ChartPath      string
	ValuesPath     string
	DryRun         bool
}

// SecretStorer optionally encrypts cloud credentials at rest in the Control Plane Vault.
type SecretStorer interface {
	StoreWorkspaceSecret(name, value, description string) error
}

// SetRepoRoot sets the yaaf checkout (-repo-root) whose deploy/helm/yaaf-dataplane
// chart control-plane Kubernetes deployments install. Without it the chart is
// resolved relative to the working directory.
func (m *Manager) SetRepoRoot(root string) {
	m.mu.Lock()
	m.repoRoot = root
	m.mu.Unlock()
}

// SetKubeExecutor overrides the Kubernetes provisioning command runner (used in tests).
func (m *Manager) SetKubeExecutor(execFn KubeDeployExecutor) {
	m.mu.Lock()
	m.kubeExecutor = execFn
	m.mu.Unlock()
}

// helmReleaseName names a cluster's Helm release. Helm allows 53 characters and
// cluster IDs can have 48, so long IDs are shortened with a hash to stay unique.
func helmReleaseName(clusterID string) string {
	return helmchart.ReleaseName(clusterID)
}

// isLoopbackURL reports whether raw points at the machine it is used on.
func isLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && (ip.IsLoopback() || ip.IsUnspecified()))
}

var slugSanitizer = regexp.MustCompile(`[^a-z0-9-]+`)

func normalizeClusterID(id, name string) string {
	raw := strings.TrimSpace(id)
	if raw == "" {
		raw = strings.TrimSpace(name)
	}
	raw = strings.ToLower(raw)
	raw = slugSanitizer.ReplaceAllString(raw, "-")
	raw = strings.Trim(raw, "-")
	if raw == "" || raw == "local" {
		b := make([]byte, 4)
		_, _ = rand.Read(b)
		raw = "cls-" + hex.EncodeToString(b)
	}
	if len(raw) > 48 {
		raw = raw[:48]
	}
	return raw
}

func driverForTarget(target string) string {
	switch target {
	case TargetGKEgVisor:
		return "gke-gvisor"
	case TargetKubernetes:
		return "kubernetes"
	case TargetDocker:
		return "docker"
	case TargetBedrockAgentCore:
		return "bedrock-agentcore"
	case TargetVertexAgentEngine:
		return "vertex-agent-engine"
	case TargetAzureFoundry:
		return "azure-foundry"
	default:
		return ""
	}
}

func isCloudTarget(target string) bool {
	return target == TargetBedrockAgentCore || target == TargetVertexAgentEngine || target == TargetAzureFoundry
}

// DeployCluster validates the request, registers the cluster, mints a scoped join token (for
// BYOC/K8s targets), generates copy-ready install commands, and—for control-plane mode—runs
// provisioning asynchronously while streaming logs into the DeploymentJob.
func (m *Manager) DeployCluster(
	req DeployClusterRequest,
	createdBy string,
	vaultStore SecretStorer,
) (ClusterInfo, DeploymentJob, string, error) {
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		return ClusterInfo{}, DeploymentJob{}, "", fmt.Errorf("cluster name is required")
	}
	req.Target = strings.TrimSpace(req.Target)
	driver := driverForTarget(req.Target)
	if driver == "" {
		return ClusterInfo{}, DeploymentJob{}, "", fmt.Errorf("unsupported target %q", req.Target)
	}
	if req.Mode == "" {
		if isCloudTarget(req.Target) {
			req.Mode = DeployModeControlPlane
		} else {
			req.Mode = DeployModeGuided
		}
	}
	if req.Target == TargetVertexAgentEngine && req.Mode != DeployModeControlPlane {
		return ClusterInfo{}, DeploymentJob{}, "", fmt.Errorf("Vertex AI Agent Engine needs mode control-plane")
	}
	if req.Mode != DeployModeGuided && req.Mode != DeployModeControlPlane {
		return ClusterInfo{}, DeploymentJob{}, "", fmt.Errorf("mode must be guided or control-plane")
	}
	if normalizeFleetTenant(req.TenantID) != "default" && req.Mode == DeployModeControlPlane &&
		(req.Target == TargetGKEgVisor || req.Target == TargetKubernetes) {
		return ClusterInfo{}, DeploymentJob{}, "", ErrOperatorOnly
	}
	if req.Region == "" {
		req.Region = "us-central1"
	}
	if req.Namespace == "" {
		req.Namespace = "yaaf"
	}
	if len(req.Namespace) > 63 || !namespacePattern.MatchString(req.Namespace) {
		return ClusterInfo{}, DeploymentJob{}, "", fmt.Errorf("namespace %q is not a valid Kubernetes namespace (lower-case letters, digits and -)", req.Namespace)
	}
	req.ImageTag = strings.TrimSpace(req.ImageTag)
	if req.ImageTag == "" {
		req.ImageTag = version.Version
	}
	if !imageTagPattern.MatchString(req.ImageTag) {
		return ClusterInfo{}, DeploymentJob{}, "", fmt.Errorf("imageTag %q is not a valid container image tag", req.ImageTag)
	}
	if req.ControlPlaneURL == "" {
		req.ControlPlaneURL = "http://127.0.0.1:8080"
	}
	if len(req.Harnesses) == 0 {
		req.Harnesses = []string{spec.HarnessClaudeAgentSDK, spec.HarnessOpenAIAgents, spec.HarnessPi, spec.HarnessGoogleADK, spec.HarnessAntigravitySDK, spec.HarnessDemo}
	}

	// Validate control-plane-executed target requirements upfront.
	if req.Mode == DeployModeControlPlane {
		switch req.Target {
		case TargetGKEgVisor, TargetKubernetes:
			if strings.TrimSpace(req.Kubeconfig) == "" {
				return ClusterInfo{}, DeploymentJob{}, "", fmt.Errorf("kubeconfig is required for control-plane Kubernetes deployment")
			}
			clean, err := sanitizeKubeconfig(req.Kubeconfig)
			if err != nil {
				return ClusterInfo{}, DeploymentJob{}, "", err
			}
			req.Kubeconfig = clean
		case TargetBedrockAgentCore:
			if strings.TrimSpace(req.Region) == "" {
				return ClusterInfo{}, DeploymentJob{}, "", fmt.Errorf("AWS region is required for Bedrock AgentCore")
			}
		case TargetVertexAgentEngine:
			if err := m.prepareVertex(&req); err != nil {
				return ClusterInfo{}, DeploymentJob{}, "", err
			}
		case TargetAzureFoundry:
			if strings.TrimSpace(req.Endpoint) == "" && strings.TrimSpace(req.SubscriptionID) == "" {
				return ClusterInfo{}, DeploymentJob{}, "", fmt.Errorf("Azure Foundry endpoint or subscriptionId is required")
			}
		}
	}

	clusterID := normalizeClusterID(req.ClusterID, req.Name)
	now := time.Now().UTC()
	depID := "dep_" + randHex(6)

	var joinToken string
	if !isCloudTarget(req.Target) {
		joinToken = generateClusterToken()
	}

	mode := "byoc"
	if isCloudTarget(req.Target) {
		mode = "managed-cloud"
	}

	tenantID := normalizeFleetTenant(req.TenantID)
	info := ClusterInfo{
		ID:           clusterID,
		TenantID:     tenantID,
		Name:         req.Name,
		Region:       req.Region,
		Driver:       driver,
		Provider:     req.Target,
		Mode:         mode,
		Harnesses:    append([]string(nil), req.Harnesses...),
		Status:       "provisioning",
		Namespace:    req.Namespace,
		Endpoint:     strings.TrimSpace(req.Endpoint),
		DeploymentID: depID,
		Labels:       req.Labels,
		ConnectedAt:  now,
		LastSeenAt:   now,
	}

	commands := buildInstallCommands(req, clusterID, driver, joinToken)
	job := &DeploymentJob{
		ID:          depID,
		TenantID:    tenantID,
		ClusterID:   clusterID,
		ClusterName: req.Name,
		Target:      req.Target,
		Mode:        req.Mode,
		Region:      req.Region,
		Namespace:   req.Namespace,
		Driver:      driver,
		DryRun:      req.DryRun,
		Status:      "running",
		Logs: []string{
			fmt.Sprintf("[%s] Created deployment %s for cluster %s (target=%s, mode=%s, region=%s)",
				now.Format(time.RFC3339), depID, clusterID, req.Target, req.Mode, req.Region),
		},
		Commands:  commands,
		CreatedBy: createdBy,
		CreatedAt: now,
		UpdatedAt: now,
	}

	if !isCloudTarget(req.Target) && isLoopbackURL(req.ControlPlaneURL) {
		job.Logs = append(job.Logs, fmt.Sprintf("WARNING: the agent plane will dial %s, which only works on this machine. Open Studio at an address the cluster can reach, or set controlPlaneUrl.", req.ControlPlaneURL))
	}

	// A persisted token means the cluster exists on another replica or from
	// before a restart; minting a new one would silently take it over.
	if _, persisted, err := m.tokenHash(clusterID); err != nil {
		return ClusterInfo{}, DeploymentJob{}, "", err
	} else if persisted {
		return ClusterInfo{}, DeploymentJob{}, "", fmt.Errorf("cluster %q already exists", clusterID)
	}
	unlock, err := m.lockDeploys()
	if err != nil {
		return ClusterInfo{}, DeploymentJob{}, "", err
	}
	defer unlock()
	if req.CheckLimit != nil {
		if err := req.CheckLimit(); err != nil {
			return ClusterInfo{}, DeploymentJob{}, "", err
		}
	}
	m.syncVertex()
	m.syncClusters(true)
	onVertex := req.Target == TargetVertexAgentEngine
	m.mu.Lock()
	if _, exists := m.clusters[clusterID]; exists {
		m.mu.Unlock()
		return ClusterInfo{}, DeploymentJob{}, "", fmt.Errorf("cluster %q already exists", clusterID)
	}
	m.clusters[clusterID] = &remoteCluster{info: info, vertex: onVertex, changed: time.Now()}
	m.deployments[depID] = job
	m.mu.Unlock()
	forget := func() {
		m.mu.Lock()
		delete(m.clusters, clusterID)
		m.mu.Unlock()
		if st, _ := m.shared(); st != nil {
			_ = st.DeleteState(stateCluster, clusterID)
		}
		_ = m.deleteDeployment(depID)
	}
	if !onVertex {
		if err := m.saveCluster(info); err != nil {
			forget()
			return ClusterInfo{}, DeploymentJob{}, "", fmt.Errorf("%w: save cluster: %v", ErrTokenStore, err)
		}
	}
	m.changeDeployment(depID, func(*DeploymentJob) {}) // saves it
	m.pruneDeployments(tenantID)

	// The token is created only if none exists, atomically in the store, so
	// two replicas deploying the same id at once can't both succeed (the
	// check above alone would race). Cloud targets mint no token.
	if joinToken != "" {
		if err := m.createTokenHash(clusterID, sha256.Sum256([]byte(joinToken)), clusterOwner{tenant: tenantID, name: req.Name}); err != nil {
			forget()
			return ClusterInfo{}, DeploymentJob{}, "", err
		}
	}

	if req.Mode == DeployModeGuided {
		m.finishDeployment(depID, clusterID, "succeeded", "provisioning", "", []string{
			"Minted scoped cluster join token (shown once in this response).",
			"Generated install commands.",
			"Waiting for outbound connection from yaaf-dataplane (zero inbound ports required).",
		})
		outCluster, _ := m.GetCluster(clusterID)
		outJob, _ := m.GetDeployment(depID)
		return outCluster, outJob, joinToken, nil
	}

	// Control-plane-executed provisioning!
	if req.Target == TargetVertexAgentEngine {
		if err := m.startVertexDeployment(depID, info, req); err != nil {
			forget()
			return ClusterInfo{}, DeploymentJob{}, "", err
		}
	} else if isCloudTarget(req.Target) {
		m.runCloudProvision(depID, clusterID, req, vaultStore)
	} else {
		// Execute K8s/Docker provisioning synchronously for dry-run (instant feedback) or async for live helm.
		if req.DryRun {
			m.runKubeProvision(context.Background(), depID, clusterID, driver, joinToken, req)
		} else {
			m.mu.Lock()
			m.kubeBusy++
			m.mu.Unlock()
			go func() {
				defer func() {
					m.mu.Lock()
					m.kubeBusy--
					m.mu.Unlock()
				}()
				m.runKubeProvision(context.Background(), depID, clusterID, driver, joinToken, req)
			}()
		}
	}

	outCluster, _ := m.GetCluster(clusterID)
	outJob, _ := m.GetDeployment(depID)
	return outCluster, outJob, joinToken, nil
}

// Deploying reports whether this instance is working on a deployment.
func (m *Manager) Deploying() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.kubeBusy > 0 || len(m.vertexBusy) > 0
}

func (m *Manager) runCloudProvision(depID, clusterID string, req DeployClusterRequest, vaultStore SecretStorer) {
	m.appendDeploymentLog(depID, fmt.Sprintf("Validating %s configuration in region %s...", req.Target, req.Region))
	if strings.TrimSpace(req.Credentials) != "" && vaultStore != nil {
		secretName := CredentialsSecretName(req.TenantID, clusterID)
		if err := vaultStore.StoreWorkspaceSecret(secretName, req.Credentials, "Cloud runtime credentials for "+clusterID); err != nil {
			m.finishDeployment(depID, clusterID, "failed", "error", "encrypt credentials: "+err.Error(), nil)
			return
		}
		m.appendDeploymentLog(depID, "Encrypted cloud runtime credentials in Control Plane Vault (AES-256-GCM).")
	} else {
		m.appendDeploymentLog(depID, "Using ambient/workload identity credentials for cloud runtime.")
	}

	if ep := strings.TrimSpace(req.Endpoint); ep != "" && (strings.HasPrefix(ep, "http://") || strings.HasPrefix(ep, "https://")) {
		if m.EndpointClient == nil {
			m.appendDeploymentLog(depID, "Skipped the endpoint reachability preflight (no guarded HTTP client configured).")
		} else {
			m.appendDeploymentLog(depID, fmt.Sprintf("Running endpoint reachability preflight against %s...", ep))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			preq, err := http.NewRequestWithContext(ctx, http.MethodGet, ep, nil)
			var resp *http.Response
			if err == nil {
				resp, err = m.EndpointClient().Do(preq)
			}
			if err != nil {
				cancel()
				m.finishDeployment(depID, clusterID, "failed", "error", fmt.Sprintf("endpoint preflight failed: %v", err), nil)
				return
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			cancel()
			m.appendDeploymentLog(depID, fmt.Sprintf("Endpoint reachable (HTTP %d).", resp.StatusCode))
		}
	}

	if req.AccountID != "" {
		m.appendDeploymentLog(depID, fmt.Sprintf("Bound AWS account %s (%s).", req.AccountID, req.Region))
	}
	if req.SubscriptionID != "" {
		m.appendDeploymentLog(depID, fmt.Sprintf("Bound Azure subscription %s (rg=%s).", req.SubscriptionID, req.ResourceGroup))
	}

	m.finishDeployment(depID, clusterID, "succeeded", "online", "", []string{
		fmt.Sprintf("Registered managed cloud runtime cluster %s (%s) as online.", clusterID, req.Target),
	})
}

func (m *Manager) runKubeProvision(ctx context.Context, depID, clusterID, driver, joinToken string, req DeployClusterRequest) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	m.appendDeploymentLog(depID, fmt.Sprintf("Preparing Kubernetes deployment for cluster %s in namespace %q...", clusterID, req.Namespace))
	if req.Target == TargetDocker {
		m.appendDeploymentLog(depID, "Target is docker; generating container runtime spec...")
		m.finishDeployment(depID, clusterID, "succeeded", "provisioning", "", []string{
			"Docker target prepared. Run the generated docker command on your host to connect.",
		})
		return
	}

	// Write kubeconfig to an ephemeral 0600 file and shred on exit.
	tmpDir, err := os.MkdirTemp("", "yaaf-deploy-*")
	if err != nil {
		m.finishDeployment(depID, clusterID, "failed", "error", err.Error(), nil)
		return
	}
	defer os.RemoveAll(tmpDir)

	kubePath := filepath.Join(tmpDir, "kubeconfig")
	if err := os.WriteFile(kubePath, []byte(req.Kubeconfig), 0o600); err != nil {
		m.finishDeployment(depID, clusterID, "failed", "error", "write kubeconfig: "+err.Error(), nil)
		return
	}

	runtimeClass := req.RuntimeClass
	if runtimeClass == "" && req.Target == TargetGKEgVisor {
		runtimeClass = "gvisor"
	}

	valuesYAML := fmt.Sprintf(`cluster:
  id: %q
  name: %q
  region: %q
  driver: %q
controlPlane:
  url: %q
  clusterToken: %q
image:
  tag: %q
sandbox:
  runtimeClassName: %q
  egressNetworkPolicy: true
`, clusterID, req.Name, req.Region, driver, req.ControlPlaneURL, joinToken, req.ImageTag, runtimeClass)

	valuesPath := filepath.Join(tmpDir, "values.yaml")
	if err := os.WriteFile(valuesPath, []byte(valuesYAML), 0o600); err != nil {
		m.finishDeployment(depID, clusterID, "failed", "error", "write values: "+err.Error(), nil)
		return
	}
	m.appendDeploymentLog(depID, fmt.Sprintf("Generated Helm values (driver=%s, runtimeClass=%q, egressNetworkPolicy=true).", driver, runtimeClass))

	if !imageTagPattern.MatchString(req.ImageTag) {
		m.finishDeployment(depID, clusterID, "failed", "error", fmt.Sprintf("imageTag %q is not a valid container image tag", req.ImageTag), nil)
		return
	}

	m.mu.RLock()
	customExec := m.kubeExecutor
	repoRoot := m.repoRoot
	m.mu.RUnlock()

	// The chart is the one shipped with yaaf; it is not taken from requests.
	chartPath := filepath.Join(repoRoot, "deploy", "helm", "yaaf-dataplane")
	release := helmReleaseName(clusterID)

	inv := KubeDeployInvocation{
		ClusterID:      clusterID,
		Namespace:      req.Namespace,
		KubeconfigPath: kubePath,
		KubeContext:    req.KubeContext,
		ChartPath:      chartPath,
		ValuesPath:     valuesPath,
		DryRun:         req.DryRun,
	}

	if customExec != nil {
		if err := customExec(ctx, inv, func(line string) { m.appendDeploymentLog(depID, line) }); err != nil {
			m.finishDeployment(depID, clusterID, "failed", "error", err.Error(), nil)
			return
		}
		m.finishDeployment(depID, clusterID, "succeeded", "provisioning", "", []string{
			"Kubernetes deployment applied. Waiting for outbound yaaf-dataplane handshake.",
		})
		return
	}

	if req.DryRun {
		m.appendDeploymentLog(depID, fmt.Sprintf("[dry-run] Validated kubeconfig (%d bytes) and Helm values for namespace %q.", len(req.Kubeconfig), req.Namespace))
		m.appendDeploymentLog(depID, fmt.Sprintf("[dry-run] Would execute: helm upgrade --install %s %s --namespace %s --create-namespace -f values.yaml", release, chartPath, req.Namespace))
		m.finishDeployment(depID, clusterID, "succeeded", "provisioning", "", []string{
			"[dry-run] Preflight checks passed. Cluster registered and awaiting yaaf-dataplane connection.",
		})
		return
	}

	helmBin, err := exec.LookPath("helm")
	if err != nil {
		m.finishDeployment(depID, clusterID, "failed", "error",
			"helm binary not found on control-plane host; install Helm 3+ or use Guided BYOC mode / Dry-Run", nil)
		return
	}

	args := []string{
		"upgrade", "--install", release, chartPath,
		"--namespace", req.Namespace,
		"--create-namespace",
		"--kubeconfig", kubePath,
		"-f", valuesPath,
		"--wait", "--timeout", "120s",
	}
	if req.KubeContext != "" {
		args = append(args, "--kube-context", req.KubeContext)
	}
	m.appendDeploymentLog(depID, fmt.Sprintf("Running helm upgrade --install %s (namespace=%s)...", release, req.Namespace))

	cmd := exec.CommandContext(ctx, helmBin, args...)
	// Helm gets a minimal environment, never the control plane's secrets.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + tmpDir, "KUBECONFIG=" + kubePath, "HELM_CACHE_HOME=" + filepath.Join(tmpDir, "cache"), "HELM_CONFIG_HOME=" + filepath.Join(tmpDir, "config"), "HELM_DATA_HOME=" + filepath.Join(tmpDir, "data")}
	stdout, _ := cmd.StdoutPipe()
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		m.finishDeployment(depID, clusterID, "failed", "error", "start helm: "+err.Error(), nil)
		return
	}
	sc := bufio.NewScanner(stdout)
	for sc.Scan() {
		line := strings.ReplaceAll(sc.Text(), joinToken, "[REDACTED]")
		m.appendDeploymentLog(depID, line)
	}
	if err := cmd.Wait(); err != nil {
		m.finishDeployment(depID, clusterID, "failed", "error", "helm failed: "+err.Error(), nil)
		return
	}

	m.finishDeployment(depID, clusterID, "succeeded", "provisioning", "", []string{
		"Helm release deployed successfully. Waiting for outbound yaaf-dataplane connection.",
	})
}

func (m *Manager) appendDeploymentLog(depID, line string) {
	m.changeDeployment(depID, func(job *DeploymentJob) { job.Logs = append(job.Logs, line) })
}

func (m *Manager) finishDeployment(depID, clusterID, jobStatus, clusterStatus, errMsg string, extraLogs []string) {
	now := time.Now().UTC()
	m.changeDeployment(depID, func(job *DeploymentJob) {
		job.Logs = append(job.Logs, extraLogs...)
		job.Status = jobStatus
		job.Error = errMsg
		job.CompletedAt = &now
	})
	if clusterStatus == "" {
		return
	}
	// Never downgrade a cluster that connected during its deployment. The record of one
	// that did says "offline".
	if err := m.changeCluster(clusterID, func(c *ClusterInfo) {
		if !(c.Status == "offline" && clusterStatus == "provisioning") {
			c.Status, c.LastSeenAt = clusterStatus, now
		}
	}); err != nil {
		log.Printf("fleet: save cluster %s: %v", clusterID, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if rc, ok := m.clusters[clusterID]; ok {
		if !((rc.info.Status == "online" || rc.stream != nil) && clusterStatus == "provisioning") {
			rc.info.Status = clusterStatus
			rc.info.LastSeenAt = now
			rc.changed = time.Now()
		}
	}
}

func (m *Manager) GetDeploymentForTenant(tenantID, id string) (DeploymentJob, bool) {
	job, ok := m.GetDeployment(id)
	if !ok {
		return DeploymentJob{}, false
	}
	t := normalizeFleetTenant(tenantID)
	if t == "default" || normalizeFleetTenant(job.TenantID) == t {
		return job, true
	}
	return DeploymentJob{}, false
}

func (m *Manager) ListDeploymentsForTenant(tenantID string) []DeploymentJob {
	all := m.ListDeployments()
	t := normalizeFleetTenant(tenantID)
	if t == "default" {
		return all
	}
	out := make([]DeploymentJob, 0, len(all))
	for _, j := range all {
		if normalizeFleetTenant(j.TenantID) == t {
			out = append(out, j)
		}
	}
	return out
}

func (m *Manager) GetDeployment(id string) (DeploymentJob, bool) {
	job, ok := m.allDeployments()[id]
	return job, ok
}

func (m *Manager) ListDeployments() []DeploymentJob {
	all := m.allDeployments()
	out := make([]DeploymentJob, 0, len(all))
	for _, j := range all {
		out = append(out, j)
	}
	sortDeployments(out)
	return out
}

func cloneDeployment(j *DeploymentJob) DeploymentJob {
	cp := *j
	cp.Logs = append([]string(nil), j.Logs...)
	if j.Commands != nil {
		cp.Commands = make(map[string]string, len(j.Commands))
		for k, v := range j.Commands {
			cp.Commands[k] = v
		}
	}
	return cp
}

// buildInstallCommands renders copy-paste install commands. The join token is
// never embedded: deployments are readable by every workspace viewer, so the
// commands reference $YAAF_CLUSTER_TOKEN and the token itself is returned once,
// in the POST response only. Every user-supplied field is shell-quoted.
func buildInstallCommands(req DeployClusterRequest, clusterID, driver, _ string) map[string]string {
	q := shellQuote
	if req.Target == TargetVertexAgentEngine {
		return nil // nothing to run by hand
	}
	if isCloudTarget(req.Target) {
		return map[string]string{
			"cli": fmt.Sprintf("yaaf-controlplane -driver %s # managed cloud target %s", q(driver), q(clusterID)),
		}
	}
	const tok = `"$YAAF_CLUSTER_TOKEN"`
	runtimeClass := req.RuntimeClass
	if runtimeClass == "" && req.Target == TargetGKEgVisor {
		runtimeClass = "gvisor"
	}
	imageTag := req.ImageTag
	if !imageTagPattern.MatchString(imageTag) {
		imageTag = version.Version
	}
	helmCmd := fmt.Sprintf(
		"helm upgrade --install %s %s --version %s \\\n  --namespace %s --create-namespace \\\n  --set-string cluster.id=%s \\\n  --set-string cluster.name=%s \\\n  --set-string cluster.region=%s \\\n  --set-string cluster.driver=%s \\\n  --set-string controlPlane.url=%s \\\n  --set-string controlPlane.clusterToken=%s \\\n  --set-string image.tag=%s",
		q(helmReleaseName(clusterID)), helmchart.Ref, version.Version, q(req.Namespace), q(clusterID), q(helmEscape(req.Name)), q(helmEscape(req.Region)), q(driver), q(helmEscape(req.ControlPlaneURL)), tok, q(imageTag),
	)
	if runtimeClass != "" {
		helmCmd += fmt.Sprintf(" \\\n  --set-string sandbox.runtimeClassName=%s", q(helmEscape(runtimeClass)))
	}
	// The image has no docker CLI, so inside it turns run as processes and the
	// container is the boundary around the whole agent plane. A container per
	// turn needs the cli command, on a host with Docker.
	dockerCmd := fmt.Sprintf(
		"docker run -d --name %s \\\n  -e YAAF_CLUSTER_TOKEN \\\n  %s \\\n  -control-plane %s \\\n  -cluster-id %s \\\n  -cluster-name %s \\\n  -region %s \\\n  -driver process",
		q("yaaf-dataplane-"+clusterID), q("ghcr.io/kimayatech/yaaf-dataplane:"+imageTag), q(req.ControlPlaneURL), q(clusterID), q(req.Name), q(req.Region),
	)
	cliCmd := fmt.Sprintf(
		// The token goes in the environment, not on yaaf-dataplane's command
		// line, where other local processes could read it from /proc.
		"YAAF_CLUSTER_TOKEN=%s yaaf-dataplane \\\n  -control-plane %s \\\n  -cluster-id %s \\\n  -cluster-name %s \\\n  -region %s \\\n  -driver %s",
		tok, q(req.ControlPlaneURL), q(clusterID), q(req.Name), q(req.Region), q(driver),
	)
	// Offer only what can work: a bare container has no access to a Kubernetes
	// cluster, and the docker target has no cluster to install a chart in.
	if req.Target == TargetDocker {
		return map[string]string{"docker": dockerCmd, "cli": cliCmd}
	}
	return map[string]string{"helm": helmCmd, "cli": cliCmd}
}

// namespacePattern is a DNS label, as Kubernetes requires.
var namespacePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

var imageTagPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

// shellQuote wraps s in single quotes for POSIX shells.
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if safeShellWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

var safeShellWord = regexp.MustCompile(`^[A-Za-z0-9_./:@=+-]+$`)

// helmEscape escapes the characters helm --set treats specially.
func helmEscape(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `,`, `\,`, `{`, `\{`, `}`, `\}`, `[`, `\[`, `]`, `\]`)
	return r.Replace(s)
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

package fleet

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/gitproxy"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/runtime/version"
	"github.com/kimayatech/yaaf/spec"
	"golang.org/x/mod/semver"
)

// ClusterInfo describes a connected or provisioned Data Plane cluster.
type ClusterInfo struct {
	ID        string   `json:"id"`
	TenantID  string   `json:"tenantId,omitempty"`
	Name      string   `json:"name"`
	Region    string   `json:"region"`
	Driver    string   `json:"driver"`
	Provider  string   `json:"provider,omitempty"` // local | kubernetes | gke-gvisor | docker | bedrock-agentcore | vertex-agent-engine | azure-foundry
	Mode      string   `json:"mode"`               // embedded | byoc | managed-cloud
	Harnesses []string `json:"harnesses"`
	// Providers lists the model providers a connected agent plane can reach
	// with its own keys. Nil means it didn't say (an older agent plane, or a
	// cloud runtime with its own credentials); empty means it has none.
	Providers []string `json:"providers,omitzero"`
	// Version is the yaaf version a connected agent plane reports. Older ones don't.
	Version string `json:"version,omitempty"`
	// UpgradeTo is the control plane's version, when a connected agent plane runs another
	// one or doesn't say. It is set in listings only.
	UpgradeTo string `json:"upgradeTo,omitempty"`
	Status    string `json:"status"` // online | offline | provisioning | draining | error
	Draining  bool   `json:"draining,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	Endpoint  string `json:"endpoint,omitempty"`
	// Engine is a Vertex AI Agent Engine cluster's resource name. OwnsEngine:
	// yaaf created it, so deleting the cluster deletes it.
	Engine       string            `json:"engine,omitempty"`
	OwnsEngine   bool              `json:"ownsEngine,omitempty"`
	DeploymentID string            `json:"deploymentId,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`
	ConnectedAt  time.Time         `json:"connectedAt"`
	LastSeenAt   time.Time         `json:"lastSeenAt"`
}

// ErrMayPass marks a failure that can be over in a moment.
var ErrMayPass = errors.New("try again")

// DispatchRunCommand is sent from the Control Plane down an outbound-only BYOC tunnel.
type DispatchRunCommand struct {
	RunID     string         `json:"runId"`
	ThreadID  string         `json:"threadId"`
	EndUserID string         `json:"endUserId"`
	AccountID string         `json:"accountId,omitempty"`
	Agent     spec.AgentSpec `json:"agent"`
	// SandboxEnvironment is what the agent's runtime.sandboxEnvironment names.
	SandboxEnvironment *spec.SandboxEnvironment `json:"sandboxEnvironment,omitempty"`
	// Repositories are the run's, with the branches that the agent may push.
	Repositories []spec.Repository        `json:"repositories,omitempty"`
	Prompt       string                   `json:"prompt"`
	Handoff      *protocol.HandoffContext `json:"handoff,omitempty"`
	// Cancel tells the agent plane to end a run it was sent before. It goes out as the
	// stream event cancel_run, which an agent plane from before it ignores.
	Cancel bool `json:"cancel,omitempty"`
	// Message is something the user says to a long-running run that was sent before. It
	// goes out as run_message.
	Message *protocol.UserMessage `json:"message,omitempty"`
	// Resume says that another server instance sent this long-running run before, so the
	// cluster may have it already.
	Resume bool `json:"resume,omitempty"`
	// Earlier is what the user sent the run so far, in case the cluster lost it. Said
	// returns that at any time.
	Earlier []protocol.UserMessage        `json:"earlier,omitempty"`
	Said    func() []protocol.UserMessage `json:"-"`
	// Plane is the agent plane that has the run, if it was sent before. Held is called when
	// one gets it.
	Plane string             `json:"-"`
	Held  func(plane string) `json:"-"`
	// Owns reports whether the run is still this instance's.
	Owns func() bool `json:"-"`

	toPlane string             // only this agent plane may get the command
	sending func(plane string) // called before it is sent
}

// ErrRunMoved is the cause of a run's context that ends because another server instance
// goes on with the run. The cluster must keep it.
var ErrRunMoved = errors.New("another server instance goes on with the run")

type remoteCluster struct {
	info    ClusterInfo
	stream  *clusterStream // nil when the cluster never connected to this instance
	vertex  bool           // kept up to date by syncVertex
	changed time.Time      // last changed here, so a sync that started before leaves it alone
}

// Manager coordinates remote BYOC Data Plane clusters connected over outbound-only HTTP/SSE tunnels,
// plus control-plane-provisioned Kubernetes and managed cloud runtime targets.
type Manager struct {
	mu             sync.RWMutex
	clusterSecret  string
	localInfo      *ClusterInfo
	clusters       map[string]*remoteCluster
	clusterTokens  map[string][32]byte     // cache of per-cluster scoped join token SHA-256 hashes
	tokenChecked   map[string]time.Time    // when each cached hash was last read or written
	clusterOwners  map[string]clusterOwner // who each cached token was minted for
	storedTokens   []string                // cluster ids with a stored token, as of tokensListed
	tokensListed   time.Time
	deployMu       sync.Mutex // see lockDeploys
	deployments    map[string]*DeploymentJob
	activeRuns     map[string]*activeRemoteRun
	memoryStore    mcpproxy.MemoryStore
	authBroker     mcpproxy.AuthBroker
	approvalBroker mcpproxy.ApprovalBroker
	// WorkBroker answers the lead agents of pieces of work.
	WorkBroker   mcpproxy.WorkBroker
	kubeExecutor KubeDeployExecutor // optional override for testing
	repoRoot     string             // where deploy/helm/yaaf-dataplane lives

	tokenStore TokenHashStore

	// AllowUnauthenticated, when set and returning true, lets clusters connect
	// without a token while no shared secret is configured. The control plane
	// sets it only for local development (auth not enforced).
	AllowUnauthenticated func() bool

	// EndpointClient returns the HTTP client for the deploy-time endpoint
	// preflight of cloud targets. The endpoint is user input, so the client
	// must refuse private addresses and redirects (the control plane passes
	// its guarded probe client). When nil the preflight is skipped: an
	// unguarded request is never made.
	EndpointClient func() *http.Client

	// AgentUsesWorkspaceAccount, if set, reports whether an agent has a tool server that
	// signs in with its workspace's own account at an OAuth provider.
	AgentUsesWorkspaceAccount func(agentID, provider string) bool

	// WorkerProxyURL returns the public URL that workers on Vertex AI Agent
	// Engine call back on. Nil when this control plane has no agent plane.
	WorkerProxyURL func() string
	// VertexAPIBase replaces Google's endpoint with a simulator, which gets no
	// real credentials. Only tests set it.
	VertexAPIBase string

	vertex       map[string]*vertexCluster // also listed in clusters
	vertexSynced time.Time
	vertexBusy   map[string]bool // deployments this instance is working on
	kubeBusy     int             // same, on Kubernetes

	// RunPending, when set, reports whether a cluster has a long-running run that no server
	// instance looks after at the moment, because one just stopped.
	RunPending func(runID, clusterID string) bool
	// PendingRuns, when set, lists a cluster's long-running runs in progress, also those
	// that no server instance looks after.
	PendingRuns func(clusterID string) ([]PendingRun, error)
	// RepositoryCredential finds the credential for one of a run's repositories, or for its
	// pull requests.
	RepositoryCredential func(ctx context.Context, tenant string, repos []spec.Repository, url string, pullRequests bool) (gitproxy.Credential, error)

	state          StateStore    // see shared.go
	peers          *broker.Peers // nil when this is the only instance
	clustersSynced time.Time
	localChanged   time.Time
	closing        bool
	closed         chan struct{} // closed by CloseStreams
	vertexPoll     time.Duration
}

// TokenHashStore keeps the SHA-256 hashes of scoped join tokens across
// restarts and replicas. The vault implements it.
type TokenHashStore interface {
	// GetWorkspaceSecretStrict reads from the durable store and returns an
	// error, never a cached copy, when it can't: join tokens fail closed.
	GetWorkspaceSecretStrict(ctx context.Context, name string) (string, bool, error)
	StoreWorkspaceSecret(name, value, description string) error
	// CreateWorkspaceSecret stores only if name is absent, atomically across
	// replicas, and reports whether it did.
	CreateWorkspaceSecret(name, value, description string) (bool, error)
	// RemoveWorkspaceSecret reports whether name existed, or an error (with
	// the secret kept) when the durable delete failed.
	RemoveWorkspaceSecret(name string) (bool, error)
}

// Each cluster's join-token hash is its own secret, so replicas never
// overwrite each other's clusters. legacyTokenHashesSecret is the single blob
// older releases kept; AttachTokenStore migrates it.
const (
	tokenSecretPrefix       = "__fleet:token:"
	legacyTokenHashesSecret = "__fleet:token-hashes"
	tokenMigratedSecret     = "__fleet:token-migrated"
	tokenSecretDescription  = "BYOC cluster join-token hash"
)

// ErrTokenStore wraps a failure to read or write the join-token store. It
// is a server-side problem (the API answers 503), not a bad request.
var ErrTokenStore = errors.New("cluster token store unavailable")

// tokenCacheTTL bounds how long a replica trusts its cached hash before it
// reads the store again, so a token rotated or revoked on another replica
// stops working here too.
const tokenCacheTTL = 30 * time.Second

func tokenSecretName(clusterID string) string { return tokenSecretPrefix + clusterID }

// AttachTokenStore makes the store the source of truth for join-token hashes
// and migrates the legacy single-blob format to one secret per cluster.
//
// The migration runs once per installation: when it finishes it records
// tokenMigratedSecret, and a blob found after that is ignored, not migrated
// again. Otherwise a blob rewritten by a replica still on the old release
// would bring back tokens that were deleted or rotated since. Entries are
// written create-if-absent, so a per-cluster token (always newer than the
// blob) is never overwritten. All replicas must be upgraded together: an
// old-release replica keeps using the blob, which new replicas no longer read.
func (m *Manager) AttachTokenStore(st TokenHashStore) error {
	m.mu.Lock()
	m.tokenStore = st
	m.mu.Unlock()
	m.syncVertex()

	ctx := context.Background()
	raw, ok, err := st.GetWorkspaceSecretStrict(ctx, legacyTokenHashesSecret)
	if err != nil || !ok {
		return err
	}
	if _, done, err := st.GetWorkspaceSecretStrict(ctx, tokenMigratedSecret); err != nil {
		return err
	} else if done {
		log.Printf("fleet: ignoring %s, written after join tokens were migrated (is a replica still on an older release?)", legacyTokenHashesSecret)
		return nil
	}
	var hashes map[string]string
	if err := json.Unmarshal([]byte(raw), &hashes); err != nil {
		return fmt.Errorf("read cluster token hashes: %w", err)
	}
	for id, h := range hashes {
		if _, ok := decodeTokenHash(h); !ok {
			continue
		}
		// A per-cluster secret is newer than the blob: never overwrite it.
		if _, err := st.CreateWorkspaceSecret(tokenSecretName(id), h, tokenSecretDescription); err != nil {
			return fmt.Errorf("migrate cluster token %s: %w", id, err)
		}
	}
	if _, err := st.CreateWorkspaceSecret(tokenMigratedSecret, time.Now().UTC().Format(time.RFC3339), "BYOC join tokens migrated to one secret per cluster"); err != nil {
		return fmt.Errorf("record cluster token migration: %w", err)
	}
	if _, err := st.RemoveWorkspaceSecret(legacyTokenHashesSecret); err != nil {
		log.Printf("fleet: removing migrated %s: %v", legacyTokenHashesSecret, err)
	}
	return nil
}

// clusterOwner is the workspace a cluster belongs to. It is stored with the join
// token, because everything else about a cluster is forgotten in a restart.
type clusterOwner struct {
	tenant string
	name   string
}

// encodeToken is the stored form of a join token: the bare hash for the operator's
// clusters (as it always was), and "hash|tenant|name" for a customer workspace's.
func encodeToken(sum [32]byte, o clusterOwner) string {
	h := hex.EncodeToString(sum[:])
	if normalizeFleetTenant(o.tenant) == "default" {
		return h
	}
	return h + "|" + o.tenant + "|" + o.name
}

func decodeToken(raw string) ([32]byte, clusterOwner, bool) {
	parts := strings.SplitN(raw, "|", 3)
	sum, ok := decodeTokenHash(parts[0])
	o := clusterOwner{tenant: "default"}
	if len(parts) > 1 {
		o.tenant = normalizeFleetTenant(parts[1])
	}
	if len(parts) > 2 {
		o.name = parts[2]
	}
	return sum, o, ok
}

func decodeTokenHash(h string) ([32]byte, bool) {
	var sum [32]byte
	b, err := hex.DecodeString(strings.TrimSpace(h))
	if err != nil || len(b) != len(sum) {
		return sum, false
	}
	copy(sum[:], b)
	return sum, true
}

// tokenHash returns clusterID's current join-token hash. It reads through to
// the store when the cached copy is missing or older than tokenCacheTTL, and
// never holds m.mu during that I/O. When the store can't be read it returns
// the error and no hash: join tokens fail closed rather than trusting a
// cached copy that may have been rotated or revoked on another replica.
func (m *Manager) tokenHash(clusterID string) ([32]byte, bool, error) {
	m.mu.RLock()
	h, ok := m.clusterTokens[clusterID]
	st := m.tokenStore
	fresh := st == nil || (ok && time.Since(m.tokenChecked[clusterID]) < tokenCacheTTL)
	m.mu.RUnlock()
	if fresh {
		return h, ok, nil
	}

	started := time.Now()
	raw, found, err := st.GetWorkspaceSecretStrict(context.Background(), tokenSecretName(clusterID))
	if err != nil {
		return [32]byte{}, false, fmt.Errorf("%w: reading join token for cluster %s: %v", ErrTokenStore, clusterID, err)
	}
	sum, owner, valid := [32]byte{}, clusterOwner{}, false
	if found {
		sum, owner, valid = decodeToken(raw)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tokenChecked[clusterID].After(started) {
		// Changed on this replica while we were reading; that write wins.
		h, ok = m.clusterTokens[clusterID]
		return h, ok, nil
	}
	if !valid {
		delete(m.clusterTokens, clusterID)
		delete(m.tokenChecked, clusterID)
		delete(m.clusterOwners, clusterID)
		return sum, false, nil
	}
	m.clusterTokens[clusterID] = sum
	m.clusterOwners[clusterID] = owner
	m.tokenChecked[clusterID] = time.Now()
	return sum, true, nil
}

// setTokenHash persists clusterID's new hash, then caches it. The store is
// written first so a token is never handed out that a restart would forget.
func (m *Manager) setTokenHash(clusterID string, sum [32]byte, owner clusterOwner) error {
	m.mu.RLock()
	st := m.tokenStore
	m.mu.RUnlock()
	if st != nil {
		if err := st.StoreWorkspaceSecret(tokenSecretName(clusterID), encodeToken(sum, owner), tokenSecretDescription); err != nil {
			return fmt.Errorf("%w: persist cluster join token: %v", ErrTokenStore, err)
		}
	}
	m.cacheTokenHash(clusterID, sum, owner)
	return nil
}

// createTokenHash is setTokenHash for a new cluster: the store write only
// succeeds if no token exists for clusterID yet, so two replicas deploying
// the same id at once can't both mint a token (the loser gets errClusterExists).
func (m *Manager) createTokenHash(clusterID string, sum [32]byte, owner clusterOwner) error {
	m.mu.RLock()
	st := m.tokenStore
	m.mu.RUnlock()
	if st != nil {
		created, err := st.CreateWorkspaceSecret(tokenSecretName(clusterID), encodeToken(sum, owner), tokenSecretDescription)
		if err != nil {
			return fmt.Errorf("%w: persist cluster join token: %v", ErrTokenStore, err)
		}
		if !created {
			return fmt.Errorf("cluster %q already exists", clusterID)
		}
	}
	m.cacheTokenHash(clusterID, sum, owner)
	return nil
}

func (m *Manager) cacheTokenHash(clusterID string, sum [32]byte, owner clusterOwner) {
	m.mu.Lock()
	m.clusterOwners[clusterID] = owner
	m.clusterTokens[clusterID] = sum
	m.tokenChecked[clusterID] = time.Now()
	m.mu.Unlock()
}

// clearTokenHash revokes clusterID's join token everywhere. If the store
// can't delete it, the error is returned and the token stays valid (and
// cached), so nobody is told a token is revoked while it still works. The
// cache entry is dropped after the store write, and tokenChecked is bumped
// so a read that raced the delete cannot bring the old hash back.
func (m *Manager) clearTokenHash(clusterID string) error {
	m.mu.RLock()
	st := m.tokenStore
	m.mu.RUnlock()
	if st != nil {
		if _, err := st.RemoveWorkspaceSecret(tokenSecretName(clusterID)); err != nil {
			return fmt.Errorf("%w: revoke cluster join token: %v", ErrTokenStore, err)
		}
	}
	m.mu.Lock()
	delete(m.clusterTokens, clusterID)
	delete(m.clusterOwners, clusterID)
	m.tokenChecked[clusterID] = time.Now()
	m.mu.Unlock()
	return nil
}

// SetClusterSecret sets the shared join secret (YAAF_CLUSTER_TOKEN) that any
// BYOC cluster may present.
func (m *Manager) SetClusterSecret(secret string) {
	m.mu.Lock()
	m.clusterSecret = strings.TrimSpace(secret)
	m.mu.Unlock()
}

func NewManager(clusterSecret string, mem mcpproxy.MemoryStore, auth mcpproxy.AuthBroker, appr mcpproxy.ApprovalBroker) *Manager {
	return &Manager{
		clusterSecret:  clusterSecret,
		clusters:       make(map[string]*remoteCluster),
		clusterTokens:  make(map[string][32]byte),
		tokenChecked:   make(map[string]time.Time),
		clusterOwners:  make(map[string]clusterOwner),
		deployments:    make(map[string]*DeploymentJob),
		activeRuns:     make(map[string]*activeRemoteRun),
		vertex:         make(map[string]*vertexCluster),
		vertexBusy:     make(map[string]bool),
		closed:         make(chan struct{}),
		vertexPoll:     5 * time.Second,
		memoryStore:    mem,
		authBroker:     auth,
		approvalBroker: appr,
	}
}

func (m *Manager) RegisterEmbeddedLocal(driver string) {
	now := time.Now().UTC()
	m.mu.Lock()
	m.localInfo = &ClusterInfo{
		ID:          "local",
		Name:        "Embedded Local Agent Plane",
		Region:      "local",
		Driver:      driver,
		Provider:    "local",
		Mode:        "embedded",
		Harnesses:   []string{spec.HarnessClaudeAgentSDK, spec.HarnessOpenAIAgents, spec.HarnessPi, spec.HarnessGoogleADK, spec.HarnessAntigravitySDK, spec.HarnessDemo},
		Status:      "online",
		ConnectedAt: now,
		LastSeenAt:  now,
	}
	m.mu.Unlock()
}

func normalizeFleetTenant(tenantID string) string {
	t := strings.TrimSpace(tenantID)
	if t == "" {
		return "default"
	}
	return t
}

// ownerOf returns the workspace cluster id belongs to and whether the cluster exists.
// A cluster this process hasn't seen connect is looked up by its stored token. An
// unreadable store is an error: the caller must refuse rather than guess an owner.
func (m *Manager) ownerOf(id string) (clusterOwner, bool, error) {
	if _, hasToken, err := m.tokenHash(id); err != nil {
		return clusterOwner{}, false, err
	} else if hasToken {
		m.mu.RLock()
		defer m.mu.RUnlock()
		return m.clusterOwners[id], true, nil
	}
	if c, ok := m.GetCluster(id); ok {
		return clusterOwner{tenant: normalizeFleetTenant(c.TenantID), name: c.Name}, true, nil
	}
	return clusterOwner{}, false, nil
}

// storedTokenTTL is how long a listing of the stored join tokens is reused.
const storedTokenTTL = 15 * time.Second

// tenantTokenClusters returns tenant's clusters known only by their stored join token:
// ones that haven't connected since this control plane started.
func (m *Manager) tenantTokenClusters(tenant string, fresh bool) ([]ClusterInfo, error) {
	m.mu.RLock()
	lister, ok := m.tokenStore.(secretLister)
	ids, listed := m.storedTokens, m.tokensListed
	m.mu.RUnlock()
	if !ok {
		return nil, nil
	}
	if fresh || time.Since(listed) > storedTokenTTL {
		names, err := lister.WorkspaceSecretNames(tokenSecretPrefix)
		if err != nil {
			return nil, fmt.Errorf("%w: listing cluster join tokens: %v", ErrTokenStore, err)
		}
		ids = make([]string, 0, len(names))
		for _, n := range names {
			ids = append(ids, strings.TrimPrefix(n, tokenSecretPrefix))
		}
		m.mu.Lock()
		m.storedTokens, m.tokensListed = ids, time.Now()
		m.mu.Unlock()
	}
	var out []ClusterInfo
	for _, id := range ids {
		m.mu.RLock()
		_, live := m.clusters[id]
		owner, cached := m.clusterOwners[id]
		m.mu.RUnlock()
		if live {
			continue
		}
		if !cached {
			var found bool
			var err error
			if owner, found, err = m.ownerOf(id); err != nil {
				return nil, err
			} else if !found {
				continue
			}
		}
		if normalizeFleetTenant(owner.tenant) == tenant {
			out = append(out, offlineCluster(id, owner))
		}
	}
	return out, nil
}

func offlineCluster(id string, o clusterOwner) ClusterInfo {
	name := o.name
	if name == "" {
		name = id
	}
	return ClusterInfo{ID: id, TenantID: o.tenant, Name: name, Region: "byoc", Mode: "byoc", Status: "offline", Harnesses: []string{}}
}

// CountClustersOwnedBy returns how many clusters belong to tenantID, including ones
// that never connected or haven't since a restart.
func (m *Manager) CountClustersOwnedBy(tenantID string) (int, error) {
	ids, err := m.ClustersOwnedBy(tenantID)
	return len(ids), err
}

// ClustersOwnedBy lists the clusters that CountClustersOwnedBy counts.
func (m *Manager) ClustersOwnedBy(tenantID string) ([]string, error) {
	t := normalizeFleetTenant(tenantID)
	stored, err := m.tenantTokenClusters(t, true)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, c := range append(stored, m.ListClusters()...) {
		if c.ID != "local" && normalizeFleetTenant(c.TenantID) == t {
			ids = append(ids, c.ID)
		}
	}
	return ids, nil
}

// ListClustersForTenant returns the clusters visible to tenantID.
// The operator ("default" or "") sees all clusters; non-operator tenants see
// the embedded "local" plane plus clusters belonging to their own tenant.
func (m *Manager) ListClustersForTenant(tenantID string) []ClusterInfo {
	all := m.ListClusters()
	for i := range all {
		all[i].UpgradeTo = upgradeTo(all[i])
	}
	t := normalizeFleetTenant(tenantID)
	if t == "default" {
		return all
	}
	out := make([]ClusterInfo, 0, len(all))
	for _, c := range all {
		if c.ID == "local" || normalizeFleetTenant(c.TenantID) == t {
			out = append(out, c)
		}
	}
	stored, err := m.tenantTokenClusters(t, false)
	if err != nil {
		log.Printf("fleet: %v", err)
	}
	return append(out, stored...)
}

// GetClusterForTenant returns cluster id if it is visible to tenantID.
func (m *Manager) GetClusterForTenant(tenantID, id string) (ClusterInfo, bool) {
	t := normalizeFleetTenant(tenantID)
	c, ok := m.GetCluster(id)
	if !ok {
		if owner, found, err := m.ownerOf(id); err == nil && found && t != "default" && owner.tenant == t {
			return offlineCluster(id, owner), true
		}
		return ClusterInfo{}, false
	}
	if t == "default" || c.ID == "local" || normalizeFleetTenant(c.TenantID) == t {
		return c, true
	}
	return ClusterInfo{}, false
}

// ClusterOwnedByTenant reports whether tenantID may mutate (drain/delete/rotate)
// cluster id. Operators ("default") may manage all clusters; other tenants may
// manage only their own non-local clusters.
func (m *Manager) ClusterOwnedByTenant(tenantID, id string) bool {
	t := normalizeFleetTenant(tenantID)
	if t == "default" {
		return true
	}
	if id == "local" {
		return false
	}
	owner, ok, err := m.ownerOf(id)
	if err != nil {
		log.Printf("fleet: %v", err)
	}
	return err == nil && ok && normalizeFleetTenant(owner.tenant) == t
}

func (m *Manager) ListClusters() []ClusterInfo {
	m.syncVertex()
	m.syncClusters(false)
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ClusterInfo, 0, len(m.clusters)+1)
	if m.localInfo != nil {
		out = append(out, *m.localInfo)
	}
	for _, c := range m.clusters {
		out = append(out, c.info)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ID == "local" {
			return true
		}
		if out[j].ID == "local" {
			return false
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (m *Manager) GetCluster(id string) (ClusterInfo, bool) {
	m.syncVertex()
	m.syncClusters(false)
	c, ok := m.knownCluster(id)
	if !ok {
		// Perhaps another instance added it a moment ago.
		m.syncClusters(true)
		c, ok = m.knownCluster(id)
	}
	return c, ok
}

func (m *Manager) knownCluster(id string) (ClusterInfo, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if id == "local" && m.localInfo != nil {
		return *m.localInfo, true
	}
	if rc, ok := m.clusters[id]; ok {
		return rc.info, true
	}
	return ClusterInfo{}, false
}

func (m *Manager) SetDraining(id string, draining bool) (ClusterInfo, error) {
	m.syncVertex()
	m.syncClusters(true)
	m.mu.Lock()
	if id == "local" {
		defer m.mu.Unlock()
		if m.localInfo == nil {
			return ClusterInfo{}, fmt.Errorf("local cluster not registered")
		}
		if m.state != nil {
			if err := saveJSON(m.state, stateCluster, id, ClusterInfo{ID: id, Draining: draining}); err != nil {
				return ClusterInfo{}, fmt.Errorf("%w: %v", ErrTokenStore, err)
			}
		}
		m.setLocalDrainingLocked(draining)
		m.localChanged = time.Now()
		return *m.localInfo, nil
	}
	rc, ok := m.clusters[id]
	if !ok {
		m.mu.Unlock()
		return ClusterInfo{}, fmt.Errorf("cluster %q not found", id)
	}
	if vc, ok := m.vertex[id]; ok {
		defer m.mu.Unlock()
		if vc.Info.Status == "provisioning" {
			return ClusterInfo{}, fmt.Errorf("cluster %q is still being deployed", id)
		}
		if err := m.saveVertexLocked(vc, func(v *vertexCluster) { v.Info.Draining = draining }); err != nil {
			return ClusterInfo{}, err
		}
		return rc.info, nil
	}
	m.mu.Unlock()
	if err := m.changeCluster(id, func(c *ClusterInfo) { c.Draining = draining }); err != nil {
		return ClusterInfo{}, fmt.Errorf("%w: %v", ErrTokenStore, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rc.changed = time.Now()
	rc.info.Draining = draining
	if draining && rc.info.Status == "online" {
		rc.info.Status = "draining"
	} else if !draining && rc.info.Status == "draining" {
		rc.info.Status = "online"
	}
	return rc.info, nil
}

// DeleteCluster forgets a cluster and revokes its join token. A cluster known
// only by its persisted token (offline since a restart, or deployed from
// another replica) can be deleted too.
func (m *Manager) DeleteCluster(id string) error {
	_, err := m.deleteCluster(id, false)
	return err
}

// DropCluster is DeleteCluster for an owner that is being deleted too. An engine on
// Vertex AI that Google won't let us delete, because the owner withdrew our access, is
// left where it is, and its name returned.
func (m *Manager) DropCluster(id string) (leftEngine string, err error) {
	return m.deleteCluster(id, true)
}

func (m *Manager) deleteCluster(id string, leaveEngine bool) (leftEngine string, err error) {
	if id == "local" {
		return "", fmt.Errorf("cannot delete the embedded local cluster")
	}
	if left, handled, err := m.deleteVertex(id, leaveEngine); handled {
		return left, err
	}
	return "", m.deleteJoined(id)
}

func (m *Manager) deleteJoined(id string) error {
	m.syncClusters(true)
	_, hasToken, err := m.tokenHash(id)
	if err != nil {
		return err
	}
	m.mu.RLock()
	_, known := m.clusters[id]
	m.mu.RUnlock()
	if !known && !hasToken {
		return fmt.Errorf("cluster %q not found", id)
	}
	// Revoke first: if that fails the cluster stays listed, matching its
	// still-valid token.
	if err := m.clearTokenHash(id); err != nil {
		return err
	}
	if st, _ := m.shared(); st != nil {
		if err := st.DeleteState(stateCluster, id); err != nil {
			return fmt.Errorf("%w: delete cluster: %v", ErrTokenStore, err)
		}
	}
	m.mu.Lock()
	delete(m.clusters, id)
	m.mu.Unlock()
	return nil
}

// RotateClusterToken mints a new scoped join token for clusterID and stores its SHA-256 hash.
func (m *Manager) RotateClusterToken(clusterID string) (string, error) {
	m.syncVertex()
	m.syncClusters(true)
	if clusterID == "local" {
		return "", fmt.Errorf("the embedded local cluster has no join token")
	}
	m.mu.RLock()
	_, onVertex := m.vertex[clusterID]
	m.mu.RUnlock()
	if onVertex {
		return "", fmt.Errorf("cluster %q runs on Vertex AI Agent Engine, which uses no join token", clusterID)
	}
	_, hasToken, err := m.tokenHash(clusterID)
	if err != nil {
		return "", err
	}
	m.mu.RLock()
	_, known := m.clusters[clusterID]
	owner := m.clusterOwners[clusterID]
	m.mu.RUnlock()
	if !known && !hasToken {
		return "", fmt.Errorf("cluster %q not found", clusterID)
	}
	tok := generateClusterToken()
	if err := m.setTokenHash(clusterID, sha256.Sum256([]byte(tok)), owner); err != nil {
		return "", err
	}
	return tok, nil
}

func generateClusterToken() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return "yaaf_cls_" + hex.EncodeToString(b)
}

// anyCluster is the identity of a caller holding the shared secret (or of any
// caller in unauthenticated local development): it may act for every cluster.
const anyCluster = "*"

// clusterIdentity returns which cluster the request's token belongs to.
func (m *Manager) clusterIdentity(r *http.Request) (string, bool) {
	id, ok, err := m.clusterIdentityErr(r)
	if err != nil {
		log.Printf("fleet: %v", err)
		return "", false
	}
	return id, ok
}

// clusterIdentityErr is clusterIdentity, reporting a token-store failure
// (which never authenticates anyone) as an error.
func (m *Manager) clusterIdentityErr(r *http.Request) (string, bool, error) {
	tok := strings.TrimSpace(r.Header.Get("X-Yaaf-Cluster-Token"))
	if tok == "" {
		tok = strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	}
	m.mu.RLock()
	secret := m.clusterSecret
	m.mu.RUnlock()
	if tok != "" {
		if secret != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(secret)) == 1 {
			return anyCluster, true, nil
		}
		gotHash := sha256.Sum256([]byte(tok))
		id, ok := m.matchCachedToken(gotHash)
		if claimed := r.Header.Get("X-Yaaf-Cluster"); !ok && claimed != "" {
			// This instance may not have heard of the cluster since it started.
			if _, _, err := m.tokenHash(claimed); err != nil {
				return "", false, err
			}
			id, ok = m.matchCachedToken(gotHash)
		}
		if ok {
			// Confirm against the store so a token revoked or rotated on
			// another replica stops working here once the cache expires.
			want, ok, err := m.tokenHash(id)
			if err != nil {
				return "", false, err
			}
			if ok && subtle.ConstantTimeCompare(gotHash[:], want[:]) == 1 {
				return id, true, nil
			}
		}
		if secret != "" {
			return "", false, nil
		}
	}
	if secret == "" && m.AllowUnauthenticated != nil && m.AllowUnauthenticated() {
		return anyCluster, true, nil
	}
	return "", false, nil
}

func (m *Manager) matchCachedToken(gotHash [32]byte) (string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for id, wantHash := range m.clusterTokens {
		if subtle.ConstantTimeCompare(gotHash[:], wantHash[:]) == 1 {
			return id, true
		}
	}
	return "", false
}

// authorizeClusterForID admits a cluster's own scoped token or the shared
// secret. A cluster that was issued a scoped token must use it. The token is
// read through to the store, so a cluster deployed on another replica (or
// before a restart) can connect here. A store failure refuses the caller.
func (m *Manager) authorizeClusterForID(r *http.Request, clusterID string) bool {
	ok, err := m.checkClusterForID(r, clusterID)
	if err != nil {
		log.Printf("fleet: %v", err)
		return false
	}
	return ok
}

func (m *Manager) checkClusterForID(r *http.Request, clusterID string) (bool, error) {
	_, scoped, err := m.tokenHash(clusterID)
	if err != nil {
		return false, err
	}
	id, ok, err := m.clusterIdentityErr(r)
	if err != nil || !ok {
		return false, err
	}
	if id == clusterID {
		return true, nil
	}
	if id != anyCluster {
		return false, nil
	}
	m.mu.RLock()
	secret := m.clusterSecret
	m.mu.RUnlock()
	// With no shared secret configured, "any" only means local dev; a cluster
	// deployed with a scoped token still needs that token.
	return !scoped || secret != "", nil
}

// identifyCaller returns the calling cluster, or answers the request.
func (m *Manager) identifyCaller(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, ok, err := m.clusterIdentityErr(r)
	if err != nil {
		log.Printf("fleet: %v", err)
		http.Error(w, "the cluster token store is unavailable; try again", http.StatusServiceUnavailable)
		return "", false
	}
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}
	return id, ok
}

// refuseCaller answers a cluster that asks for someone it has no run for. serves looks for
// one among the runs that no instance looks after right now, which are still going on there.
func (m *Manager) refuseCaller(w http.ResponseWriter, id string, serves func([]runInfo) bool, why string) {
	if id != anyCluster && m.PendingRuns != nil {
		if runs, err := m.PendingRuns(id); err != nil || serves(runs) {
			http.Error(w, "the server is restarting; try again", http.StatusServiceUnavailable)
			return
		}
	}
	http.Error(w, why, http.StatusForbidden)
}

// runForCaller returns the run in progress if the calling cluster has it. Otherwise it
// answers the request.
func (m *Manager) runForCaller(w http.ResponseWriter, r *http.Request, runID string) (runInfo, bool) {
	id, ok := m.identifyCaller(w, r)
	if !ok {
		return runInfo{}, false
	}
	info, _, found, err := m.findRun(r.Context(), runID)
	if err != nil {
		log.Printf("fleet: find run %s: %v", runID, err)
		http.Error(w, "can't look up the run right now; try again", http.StatusServiceUnavailable)
		return runInfo{}, false
	}
	if !found && m.runPending(runID, id) {
		http.Error(w, "the server is restarting; try again", http.StatusServiceUnavailable)
		return runInfo{}, false
	}
	if !found || (id != anyCluster && info.ClusterID != id) {
		http.Error(w, "this cluster has no such run in progress", http.StatusGone)
		return runInfo{}, false
	}
	return info, true
}

// callerServesScope reports whether the calling cluster has an active run that
// owns a memory scope ("user:<id>", "thread:<id>" or "agent:<id>").
func (m *Manager) callerServesScope(r *http.Request, scope string) bool {
	id, ok := m.clusterIdentity(r)
	return ok && servesScope(id, scope, m.remoteRuns(r.Context()))
}

func servesScope(id, scope string, runs []runInfo) bool {
	// A missing or malformed scope never matches, not even for the shared
	// secret: an empty scope would otherwise search every memory.
	// Supported forms: "user:<id>", "thread:<id>", "agent:<id>",
	// tenant-scoped "tenant:<tenant>:user:<id>", and for a customer account's user
	// "tenant:<tenant>:account:<account>:user:<id>".
	scopeTenant := "default"
	rawScope := scope
	if strings.HasPrefix(scope, "tenant:") {
		rest := strings.TrimPrefix(scope, "tenant:")
		t, sub, ok := strings.Cut(rest, ":")
		if !ok || t == "" || sub == "" {
			return false
		}
		scopeTenant = t
		rawScope = sub
	}
	account := ""
	if rest, has := strings.CutPrefix(rawScope, "account:"); has {
		var ok bool
		if account, rawScope, ok = strings.Cut(rest, ":"); !ok || account == "" {
			return false
		}
	}
	kind, val, found := strings.Cut(rawScope, ":")
	if !found || val == "" || (kind != "user" && kind != "thread" && kind != "agent") {
		return false
	}
	otherAccount := false
	for _, ar := range runs {
		if id != anyCluster && ar.ClusterID != id {
			continue
		}
		if normalizeFleetTenant(ar.TenantID) != scopeTenant {
			continue
		}
		switch kind {
		case "user":
			if ar.EndUserID == val {
				if ar.AccountID == account {
					return true
				}
				otherAccount = true
			}
		case "thread":
			if ar.ThreadID == val {
				return true
			}
		case "agent":
			if ar.AgentID == val {
				return true
			}
		}
	}
	// The shared secret belongs to the operator. But an agent plane from before customer
	// accounts names an account's user without it, and that is someone else.
	return id == anyCluster && !otherAccount
}

// callerServesEndUser reports whether the calling cluster has an active run
// for this end user (an mcpproxy.ScopedEndUser), so a cluster can only reach
// the memory and connections of people whose runs it is executing. An end user
// of a customer workspace must be named with that workspace: a plain id means
// the default workspace's end user, who is someone else.
func (m *Manager) callerServesEndUser(r *http.Request, scopedUser string) bool {
	id, ok := m.clusterIdentity(r)
	return ok && servesEndUser(id, scopedUser, m.remoteRuns(r.Context()))
}

func servesEndUser(id, scopedUser string, runs []runInfo) bool {
	tenant, account, endUserID, ok := mcpproxy.SplitScopedEndUser(scopedUser)
	if !ok {
		return false
	}
	if mcpproxy.IsWorkspaceConnection(scopedUser) {
		// The workspace's own connection has no run of its own. A cluster may use it while
		// it runs something for that workspace, whoever the end user is.
		for _, ar := range runs {
			if (id == anyCluster || ar.ClusterID == id) && normalizeFleetTenant(ar.TenantID) == tenant {
				return true
			}
		}
		return id == anyCluster
	}
	someoneElse := false
	for _, ar := range runs {
		if (id != anyCluster && ar.ClusterID != id) || ar.EndUserID != endUserID {
			continue
		}
		if normalizeFleetTenant(ar.TenantID) == tenant && ar.AccountID == account {
			return true
		}
		someoneElse = true
	}
	// The shared secret belongs to the operator, and the run may have been
	// dispatched by an instance that has died. But a match in a different workspace or
	// account means an agent plane from before those is asking about the wrong person.
	return id == anyCluster && !someoneElse
}

// runUsesWorkspaceAccount narrows servesEndUser for a workspace's own connection: one of the
// cluster's runs for that workspace must be of an agent with a tool server that signs in
// with the workspace's account at this provider. So a cluster gets only the accounts that
// the agents it runs were given. It is true for anyone else's connection.
func (m *Manager) runUsesWorkspaceAccount(id, scopedUser, provider string, runs []runInfo) bool {
	if !mcpproxy.IsWorkspaceConnection(scopedUser) || m.AgentUsesWorkspaceAccount == nil {
		return true
	}
	tenant, _, _, _ := mcpproxy.SplitScopedEndUser(scopedUser)
	ours := false
	for _, ar := range runs {
		if (id != anyCluster && ar.ClusterID != id) || normalizeFleetTenant(ar.TenantID) != tenant {
			continue
		}
		ours = true
		if m.AgentUsesWorkspaceAccount(ar.AgentID, provider) {
			return true
		}
	}
	// The operator's shared secret, for a run that an instance which has died dispatched.
	return id == anyCluster && !ours
}

func pause(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// DispatchRun sends a run to a connected remote BYOC cluster and blocks until it finishes,
// streaming every CanonicalEvent through onEvent.
func (m *Manager) DispatchRun(ctx context.Context, clusterID string, cmd DispatchRunCommand, onEvent func(protocol.CanonicalEvent)) error {
	m.syncClusters(true)
	info, ok := m.knownCluster(clusterID)
	// The cluster is working on a run that goes on. Not finding it can mean that the
	// database or Redis is away for a moment.
	giveUp := time.Now().Add(lostCluster)
	for cmd.Resume && !ok && ctx.Err() == nil && time.Now().Before(giveUp) {
		pause(ctx, followEvery)
		m.syncClusters(true)
		info, ok = m.knownCluster(clusterID)
	}
	_, peers := m.shared()
	switch {
	case !ok:
		return fmt.Errorf("byoc cluster %q is not connected", clusterID)
	case info.Mode == "byoc" && cmd.Resume: // it connects again after a restart, as we do
	case info.Draining:
		return fmt.Errorf("cluster %q is draining and not accepting new runs", clusterID)
	case info.Mode != "byoc", info.Status != "online" && (peers == nil || info.Status != "offline"):
		return fmt.Errorf("byoc cluster %q is not connected (status=%s)", clusterID, info.Status)
	}
	runTenantID := "default"
	if cmd.Agent.Metadata.Labels != nil && cmd.Agent.Metadata.Labels["tenantId"] != "" {
		runTenantID = cmd.Agent.Metadata.Labels["tenantId"]
	}
	runCtx, end := context.WithCancel(ctx)
	defer end()
	ar := &activeRemoteRun{
		runInfo: runInfo{
			ClusterID: clusterID,
			TenantID:  runTenantID,
			EndUserID: cmd.EndUserID,
			AccountID: cmd.AccountID,
			ThreadID:  cmd.ThreadID,
			AgentID:   cmd.Agent.Metadata.ID,

			Repositories: cmd.Repositories,
		},
		onEvent:   onEvent,
		doneCh:    make(chan error, 1),
		ctx:       runCtx,
		owns:      cmd.Owns,
		seen:      map[string]bool{},
		approvals: map[string]*sharedApproval{},
	}
	if peers != nil {
		ar.Instance = peers.ID
		b, _ := json.Marshal(ar.runInfo)
		// Without it, the other instances would turn the agent plane away.
		release, err := peers.Announce(ctx, runList, cmd.RunID, string(b))
		for cmd.Resume && err != nil && ctx.Err() == nil && time.Now().Before(giveUp) {
			pause(ctx, followEvery)
			release, err = peers.Announce(ctx, runList, cmd.RunID, string(b))
		}
		if err != nil {
			return fmt.Errorf("announce the run to the other server instances: %w", err)
		}
		defer release()
	}
	m.mu.Lock()
	m.activeRuns[cmd.RunID] = ar
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		delete(m.activeRuns, cmd.RunID)
		m.mu.Unlock()
	}()

	var lost chan error // nil for normal runs
	if cmd.Agent.Runtime.LongRunning {
		lost = make(chan error, 1)
		ar.setHolder(cmd.Plane)
		cmd.sending = func(plane string) {
			ar.setHolder(plane)
			if cmd.Held != nil {
				cmd.Held(plane)
			}
		}
		if !cmd.Resume {
			if err := m.deliver(ctx, clusterID, cmd); err != nil {
				return err
			}
		}
		var follow sync.WaitGroup
		follow.Go(func() { lost <- m.followRun(runCtx, clusterID, ar, cmd) })
		defer follow.Wait()
		defer end()
	} else if err := m.deliver(ctx, clusterID, cmd); err != nil {
		return err
	}

	select {
	case err := <-ar.doneCh:
		return err
	case err := <-lost:
		if ctx.Err() == nil {
			return err
		}
		return ctx.Err()
	case <-ctx.Done():
		if errors.Is(context.Cause(ctx), ErrRunMoved) {
			ar.handing.Lock()
			ar.moved = true
			ar.handing.Unlock()
			select {
			case err := <-ar.doneCh: // it ended just now
				return err
			default:
				return ctx.Err()
			}
		}
		// The run was stopped or given up. The agent plane would notice with the next
		// event it reports, which a long tool call can delay, so tell it now.
		go func() {
			cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := m.deliver(cctx, clusterID, DispatchRunCommand{RunID: cmd.RunID, AccountID: cmd.AccountID, Cancel: true, toPlane: ar.holder()}); err != nil {
				log.Printf("fleet: telling cluster %s to end run %s: %v", clusterID, cmd.RunID, err)
			}
		}()
		return ctx.Err()
	}
}

// streamHeartbeat is how often a cluster stream sends a heartbeat and
// re-checks the cluster's token; streamMaxStoreErrors is how many checks in a
// row may fail to read the token store before the stream is closed.
var streamHeartbeat = 15 * time.Second

const streamMaxStoreErrors = 3

// reportedVersion keeps what an agent plane says its version is only if it can be one.
func reportedVersion(v string) string {
	if !imageTagPattern.MatchString(v) {
		return ""
	}
	return v
}

// upgradeTo returns the version c should move to, if it is a connected agent plane that
// runs an older version than this control plane, or one that doesn't say.
func upgradeTo(c ClusterInfo) string {
	if c.Mode != "byoc" || (c.Status != "online" && c.Status != "draining") || semver.Compare("v"+c.Version, "v"+version.Version) >= 0 {
		return ""
	}
	return version.Version
}

// HandleClusterStream serves GET /v1/fleet/clusters/{clusterId}/stream.
// A remote BYOC yaaf-dataplane dials OUT to this endpoint (zero inbound ports needed in customer VPC).
func (m *Manager) HandleClusterStream(w http.ResponseWriter, r *http.Request, clusterID string) {
	if ok, err := m.checkClusterForID(r, clusterID); err != nil {
		log.Printf("fleet: %v", err)
		http.Error(w, "the cluster token store is unavailable; try again", http.StatusServiceUnavailable)
		return
	} else if !ok {
		http.Error(w, "invalid cluster token", http.StatusUnauthorized)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	q := r.URL.Query()
	name := q.Get("name")
	if name == "" {
		name = clusterID
	}
	region := q.Get("region")
	if region == "" {
		region = "byoc"
	}
	driver := q.Get("driver")
	if driver == "" {
		driver = "local-process"
	}
	harnesses := []string{spec.HarnessClaudeAgentSDK, spec.HarnessOpenAIAgents, spec.HarnessPi, spec.HarnessGoogleADK, spec.HarnessAntigravitySDK, spec.HarnessDemo}
	// It is a list of names, or 1 if every harness can have environments and repositories.
	level, notLevel := strconv.Atoi(q.Get("harnesses"))
	if hs := q.Get("harnesses"); hs != "" && notLevel != nil {
		harnesses = strings.Split(hs, ",")
	}
	if n, err := strconv.Atoi(q.Get("harnessLevel")); err == nil {
		level = n
	}

	providers := parseProviders(q)

	owner, _, err := m.ownerOf(clusterID)
	if err != nil {
		log.Printf("fleet: %v", err)
		http.Error(w, "the cluster token store is unavailable; try again", http.StatusServiceUnavailable)
		return
	}

	m.syncClusters(true)
	now := time.Now().UTC()
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		http.Error(w, "this server instance is shutting down; connect again", http.StatusServiceUnavailable)
		return
	}
	peers := m.peers
	var prev ClusterInfo
	if existing, ok := m.clusters[clusterID]; ok {
		prev = existing.info
	}
	info := ClusterInfo{
		ID:           clusterID,
		TenantID:     normalizeFleetTenant(owner.tenant),
		Name:         name,
		Region:       region,
		Driver:       driver,
		Provider:     prev.Provider,
		Mode:         "byoc",
		Harnesses:    harnesses,
		Providers:    providers,
		Version:      reportedVersion(q.Get("version")),
		Status:       "online",
		Draining:     prev.Draining,
		Namespace:    prev.Namespace,
		Endpoint:     prev.Endpoint,
		DeploymentID: prev.DeploymentID,
		Labels:       prev.Labels,
		ConnectedAt:  now,
		LastSeenAt:   now,
	}
	if info.Draining {
		info.Status = "draining"
	}
	if info.Provider == "" {
		info.Provider = driver
	}
	m.mu.Unlock()
	if err := m.saveCluster(info); err != nil {
		log.Printf("fleet: save cluster %s: %v", clusterID, err)
		http.Error(w, "the cluster store is unavailable; try again", http.StatusServiceUnavailable)
		return
	}
	stream := &clusterStream{id: randHex(8), connectedAt: now, accounts: q.Get("accounts") == "1", long: q.Get("long") == "1", environments: q.Get("environments") == "1", repositories: q.Get("repositories") == "1", harnesses: level, plane: q.Get("plane"), cmds: make(chan streamCommand), gone: make(chan struct{})}
	rc := &remoteCluster{info: info, stream: stream, changed: time.Now()}
	m.mu.Lock()
	m.clusters[clusterID] = rc
	m.mu.Unlock()

	var unannounce func()
	announce := func() {
		if peers == nil || unannounce != nil {
			return
		}
		b, _ := json.Marshal(streamInfo{Instance: peers.ID, ConnectedAt: now, Accounts: stream.accounts, Long: stream.long, Environments: stream.environments, Repositories: stream.repositories, Harnesses: stream.harnesses, EnvironmentsOnHarnesses: stream.harnesses > 0, Plane: stream.plane})
		var err error
		if unannounce, err = peers.Announce(r.Context(), streamList, clusterID+"|"+stream.id, string(b)); err != nil {
			unannounce = nil // tried again on the next heartbeat
			log.Printf("fleet: announce cluster %s: %v", clusterID, err)
		}
	}
	announce()

	defer func() {
		close(stream.gone)
		if unannounce != nil {
			unannounce()
		}
		m.mu.Lock()
		seen := rc.info.LastSeenAt
		if cur, ok := m.clusters[clusterID]; ok && cur == rc {
			cur.info.Status = "offline"
		}
		m.mu.Unlock()
		if err := m.changeCluster(clusterID, func(c *ClusterInfo) {
			if seen.After(c.LastSeenAt) {
				c.LastSeenAt = seen
			}
		}); err != nil {
			log.Printf("fleet: save cluster %s: %v", clusterID, err)
		}
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	_, _ = fmt.Fprintf(w, "event: connected\ndata: {\"clusterId\":%q}\n\n", clusterID)
	flusher.Flush()

	ticker := time.NewTicker(streamHeartbeat)
	defer ticker.Stop()

	storeErrors := 0
	for {
		select {
		case <-r.Context().Done():
			return
		case <-m.closed:
			return
		case <-ticker.C:
			announce()
			// The stream was authorized once, when it opened: check again on
			// every heartbeat, so a token rotated or revoked (here or on
			// another replica, within tokenCacheTTL) ends the stream. A
			// store outage that outlasts streamMaxStoreErrors heartbeats
			// ends it too, since the token can't be confirmed.
			ok, err := m.checkClusterForID(r, clusterID)
			if err != nil {
				storeErrors++
				log.Printf("fleet: re-checking cluster %s stream (%d/%d): %v", clusterID, storeErrors, streamMaxStoreErrors, err)
				if storeErrors >= streamMaxStoreErrors {
					return
				}
			} else {
				storeErrors = 0
				if !ok {
					log.Printf("fleet: cluster %s token rotated or revoked, closing its stream", clusterID)
					_, _ = fmt.Fprint(w, "event: unauthorized\ndata: {\"error\":\"invalid cluster token\"}\n\n")
					flusher.Flush()
					return
				}
			}
			m.mu.Lock()
			rc.info.LastSeenAt = time.Now().UTC()
			m.mu.Unlock()
			_, _ = fmt.Fprint(w, ": heartbeat\n\n")
			flusher.Flush()
		case c := <-stream.cmds:
			b, _ := json.Marshal(c.cmd)
			// Under a name of its own, so that an agent plane from before it ignores it.
			event := "dispatch_run"
			if c.cmd.Cancel {
				event = "cancel_run"
			} else if c.cmd.Message != nil {
				event = "run_message"
			}
			_, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, string(b))
			flusher.Flush()
			if err != nil {
				c.sent <- ErrNotConnected
				return
			}
			c.sent <- nil
		}
	}
}

// HandleRunEvent receives POST /v1/fleet/runs/{runId}/events from a remote BYOC Data Plane.
func (m *Manager) HandleRunEvent(w http.ResponseWriter, r *http.Request, runID string) {
	run, ok := m.runForCaller(w, r, runID)
	if !ok {
		return
	}
	var ev protocol.CanonicalEvent
	r.Body = http.MaxBytesReader(w, r.Body, maxFleetBody)
	if !decodeJSONBody(w, r, &ev) {
		return
	}
	call := runCall{RunID: runID, EventID: r.Header.Get("X-Yaaf-Event-Id"), Event: &ev}
	if _, ok := m.callRun(w, r, run, call); !ok {
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// HandleRunDone receives POST /v1/fleet/runs/{runId}/done from a remote BYOC Data Plane.
func (m *Manager) HandleRunDone(w http.ResponseWriter, r *http.Request, runID string) {
	run, ok := m.runForCaller(w, r, runID)
	if !ok {
		return
	}
	var body runDone
	r.Body = http.MaxBytesReader(w, r.Body, maxFleetBody)
	// An empty body means success; anything else must be valid JSON.
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeDecodeError(w, err)
		return
	}
	if _, ok := m.callRun(w, r, run, runCall{RunID: runID, Done: &body}); !ok {
		return
	}
	w.WriteHeader(http.StatusOK)
}

// maxFleetBody caps every request body a data plane sends.
const maxFleetBody = 4 << 20

// decodeJSONBody decodes a required JSON body, answering 413 when it is too
// large and 400 when it is malformed. It reports whether decoding succeeded.
func decodeJSONBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeDecodeError(w, err)
		return false
	}
	return true
}

func writeDecodeError(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	http.Error(w, "invalid JSON body: "+err.Error(), http.StatusBadRequest)
}

// HandleBroker exposes Control Plane Memory, Zero-Secret OAuth Vault, and HITL Approval
// over outbound-authenticated HTTP endpoints for remote BYOC Data Planes.
func (m *Manager) HandleBroker(w http.ResponseWriter, r *http.Request, action string) {
	cluster, ok := m.identifyCaller(w, r)
	if !ok {
		return
	}
	// Every broker call acts for a run's end user; the cluster must be running
	// something for that user right now.
	r.Body = http.MaxBytesReader(w, r.Body, maxFleetBody)
	w.Header().Set("Content-Type", "application/json")

	switch action {
	case "memory/put":
		var entry mcpproxy.MemoryEntry
		if !decodeJSONBody(w, r, &entry) {
			return
		}
		if !m.callerServesScope(r, entry.Scope) {
			m.refuseCaller(w, cluster, func(runs []runInfo) bool { return servesScope(cluster, entry.Scope, runs) },
				"no active run for this memory scope on this cluster")
			return
		}
		entry.UpdatedAt = time.Now().UTC() // by this clock, which deletions go by
		if err := m.memoryStore.PutMemory(entry); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})

	case "memory/search":
		var req struct {
			Scope string `json:"scope"`
			Query string `json:"query"`
		}
		if !decodeJSONBody(w, r, &req) {
			return
		}
		if !m.callerServesScope(r, req.Scope) {
			m.refuseCaller(w, cluster, func(runs []runInfo) bool { return servesScope(cluster, req.Scope, runs) },
				"no active run for this memory scope on this cluster")
			return
		}
		entries, err := m.memoryStore.SearchMemory(req.Scope, req.Query)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"entries": entries})

	case "auth/token":
		var req struct {
			EndUserID string `json:"endUserId"`
			Provider  string `json:"provider"`
		}
		if !decodeJSONBody(w, r, &req) {
			return
		}
		if !m.callerServesEndUser(r, req.EndUserID) {
			m.refuseCaller(w, cluster, func(runs []runInfo) bool { return servesEndUser(cluster, req.EndUserID, runs) },
				"no active run for this end user on this cluster")
			return
		}
		if !m.runUsesWorkspaceAccount(cluster, req.EndUserID, req.Provider, m.remoteRuns(r.Context())) {
			// A run that waits to be picked up after a restart may be the one that uses it.
			m.refuseCaller(w, cluster, func(runs []runInfo) bool {
				return servesEndUser(cluster, req.EndUserID, runs) && m.runUsesWorkspaceAccount(cluster, req.EndUserID, req.Provider, runs)
			}, "no active run on this cluster uses the workspace's account at this provider")
			return
		}
		tok, ok, err := m.authBroker.GetAccessToken(r.Context(), req.EndUserID, req.Provider)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"token": tok, "found": ok})

	case "repository/credential":
		var req struct {
			RunID        string `json:"runId"`
			URL          string `json:"url"`
			PullRequests bool   `json:"pullRequests"`
		}
		if !decodeJSONBody(w, r, &req) {
			return
		}
		run, ok := m.runForCaller(w, r, req.RunID)
		if !ok {
			return
		}
		if m.RepositoryCredential == nil {
			http.Error(w, "this server has no Git access", http.StatusNotFound)
			return
		}
		c, err := m.RepositoryCredential(r.Context(), normalizeFleetTenant(run.TenantID), run.Repositories, req.URL, req.PullRequests)
		if err != nil {
			code := http.StatusUnprocessableEntity
			if errors.Is(err, ErrMayPass) {
				code = http.StatusServiceUnavailable // the agent plane asks again
			}
			http.Error(w, err.Error(), code)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(c)

	case "auth/begin":
		var req struct {
			RunID     string   `json:"runId"`
			EndUserID string   `json:"endUserId"`
			Provider  string   `json:"provider"`
			Scopes    []string `json:"scopes"`
		}
		if !decodeJSONBody(w, r, &req) {
			return
		}
		// An empty end user never matches, not even a run that has none:
		// it would start an OAuth flow for nobody in particular.
		run, ok := m.runForCaller(w, r, req.RunID)
		if !ok {
			return
		}
		if req.EndUserID == "" || mcpproxy.ScopedEndUser(normalizeFleetTenant(run.TenantID), run.AccountID, run.EndUserID) != req.EndUserID {
			http.Error(w, "run is not active on this cluster for this end user", http.StatusForbidden)
			return
		}
		connectURL, waitCh, err := m.authBroker.BeginConnectAuth(r.Context(), req.RunID, req.EndUserID, req.Provider, req.Scopes)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// Stream connectUrl immediately, then hold connection open until user completes OAuth!
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		b, _ := json.Marshal(map[string]any{"connectUrl": connectURL})
		_, _ = fmt.Fprintf(w, "%s\n", string(b))
		flusher.Flush()

		select {
		case <-waitCh:
			_, _ = fmt.Fprint(w, "{\"completed\":true}\n")
			flusher.Flush()
		case <-r.Context().Done():
			return
		}

	case "approval/request":
		var req approvalCall
		if !decodeJSONBody(w, r, &req) {
			return
		}
		run, ok := m.runForCaller(w, r, req.RunID)
		if !ok {
			return
		}
		out, ok := m.callRun(w, r, run, runCall{RunID: req.RunID, Approval: &req})
		if !ok {
			return
		}
		if out.Approval.Error != "" {
			http.Error(w, out.Approval.Error, http.StatusRequestTimeout)
			return
		}
		_ = json.NewEncoder(w).Encode(out.Approval)

	default:
		http.NotFound(w, r)
	}
}

// parseProviders reads the providers a connecting agent plane reports. It
// returns nil when the plane reports nothing, and drops names yaaf doesn't
// know, since any cluster with a join token can send them.
func parseProviders(q url.Values) []string {
	if !q.Has("providers") {
		return nil
	}
	out := []string{}
	for _, p := range strings.Split(q.Get("providers"), ",") {
		switch p {
		case "anthropic", "openai", "pi", "google":
			if !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
	}
	return out
}

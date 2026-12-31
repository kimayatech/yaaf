package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/channels"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/fleet"
	"github.com/kimayatech/yaaf/control-plane/jobs"
	"github.com/kimayatech/yaaf/control-plane/knowledge"
	"github.com/kimayatech/yaaf/control-plane/knowledge/filetext"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/spec"
)

type RunRecord struct {
	ID       string `json:"id"`
	ThreadID string `json:"threadId"`
	AgentID  string `json:"agentId"`
	// LongRunning runs take messages while they work.
	LongRunning bool   `json:"longRunning,omitempty"`
	TenantID    string `json:"tenantId,omitempty"`
	Version     int    `json:"version,omitempty"`
	// Environment is the one whose deployed version this run was started on, dev or prod.
	// Empty when the caller named none, which runs the latest version.
	Environment string `json:"environment,omitempty"`
	EndUserID   string `json:"endUserId,omitempty"`
	AccountID   string `json:"accountId,omitempty"` // the end user's customer account
	// WorkID is the piece of work that the run is for, and WorkStep its step there. The run
	// of an agent that a step's agent asked for help is a WorkHelper.
	WorkID     string `json:"workId,omitempty"`
	WorkStep   string `json:"workStep,omitempty"`
	WorkHelper bool   `json:"workHelper,omitempty"`
	// Knowledge names the collections that the run can search. Repositories are those it
	// works in, noted if it can search.
	Knowledge    []string `json:"knowledge,omitempty"`
	Repositories []string `json:"repositories,omitempty"`
	Harness      string   `json:"harness"`
	Model        string   `json:"model"`
	ClusterID    string   `json:"clusterId,omitempty"`
	Prompt       string   `json:"prompt,omitempty"`
	Status       string   `json:"status"` // running | completed | failed
	FinalText    string   `json:"finalText,omitempty"`
	Error        string   `json:"error,omitempty"`
	WebhookURL   string   `json:"webhookUrl,omitempty"`
	InputTokens  int64    `json:"inputTokens"`
	OutputTokens int64    `json:"outputTokens"`
	CostUSD      float64  `json:"costUsd"`
	DurationMs   int64    `json:"durationMs"`
	// IsEval marks runs started by an eval. It is set only by the eval
	// runner, never from a request, so an end-user id cannot fake it.
	IsEval bool `json:"isEval,omitempty"`
	// FromChannel marks a run that a message in Slack or Teams started. That conversation
	// follows the run and asks for its approvals there.
	FromChannel bool `json:"fromChannel,omitempty"`
	// StaffApprovals says only the workspace's team may answer this run's approvals:
	// its agent has policies.approvals.approvers "staff".
	StaffApprovals bool      `json:"staffApprovals,omitempty"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

func (r RunRecord) user() store.EndUser {
	return store.EndUser{AccountID: r.AccountID, ID: r.EndUserID}
}

type Server struct {
	// approvalReadings caches GET /v1/approvals by workspace, see waitingApprovals.
	approvalReadings sync.Map
	Store            store.Repository
	Vault            *vault.Vault
	Broker           *broker.Broker
	DataPlane        *dataplane.AgentPlane
	Channels         *channels.Gateway
	Fleet            *fleet.Manager
	Governance       *enterprise.Governance
	// Knowledge has the documents that agents search.
	Knowledge knowledge.Index
	// Files reads PDF and Word files.
	Files *filetext.Reader
	// Program is this server's own, which calls filetext.Main. Git runs through it with a limit
	// for its memory.
	Program   string
	syncNow   chan struct{} // see syncSoon
	announced announced
	Jobs      *jobs.Queue
	Scheduler *jobs.Scheduler
	JWTSecret []byte
	OIDC      *enterprise.OIDCClient
	SAML      *enterprise.SAMLProvider
	// OrgOIDC and OrgSAML sign people in through the identity providers that
	// organizations set up themselves. They reach only public https addresses.
	OrgOIDC *enterprise.OIDCClient
	OrgSAML *enterprise.SAMLProvider
	// LookupTXT finds the DNS record that proves an organization owns a domain.
	LookupTXT func(ctx context.Context, name string) ([]string, error)
	mux       *http.ServeMux

	// TrustProxyHeaders makes request origin and scheme come from X-Forwarded-Proto and
	// X-Forwarded-Host. Turn it on only behind a proxy that sets them (YAAF_TRUST_PROXY_HEADERS).
	TrustProxyHeaders bool
	// AllowedOrigins lists origins (scheme://host[:port]) whose pages may use the API
	// without a credential while authentication is off, besides this server's own and
	// loopback ones. Their hosts are also accepted as the request Host
	// (YAAF_ALLOWED_ORIGINS and the public URL).
	AllowedOrigins []string
	// PublicURL is the address people and MCP clients reach this server at. Clients can
	// sign in to /mcp only when it is https, or when everything is on one machine.
	PublicURL string
	// AllowPrivateWebhooks lets run webhooks target private and loopback addresses, for
	// local development and tests (YAAF_ALLOW_PRIVATE_WEBHOOKS).
	AllowPrivateWebhooks bool
	// AllowPrivateProbes lets MCP server and model provider connection tests
	// reach private and loopback addresses, for local MCP servers and model
	// endpoints in development and tests (YAAF_ALLOW_PRIVATE_PROBES). A
	// provider's built-in default URL (such as Pi's local endpoint) is always
	// allowed.
	AllowPrivateProbes bool

	// AllowProcessOpenSignup permits open signup while agents run as plain local
	// processes, which gives strangers a shell on this host
	// (YAAF_ALLOW_PROCESS_OPEN_SIGNUP).
	AllowProcessOpenSignup bool

	// MaxWorkspacesPerOrg and MaxClustersPerOrg cap what a customer organization can
	// create; 0 is unlimited, and the operator's own organization is never limited
	// (YAAF_MAX_WORKSPACES_PER_ORG, YAAF_MAX_CLUSTERS_PER_ORG).
	MaxWorkspacesPerOrg int
	MaxClustersPerOrg   int
	// DefaultOrgLimits apply to customer organizations, before the limits above and after
	// an organization's own.
	DefaultOrgLimits enterprise.OrgLimits
	// AccountPage, when set, is a page of the operator's that Studio sends customer
	// organizations' admins to.
	AccountPage *AccountPage

	// MaxTurnsPerWorkspace caps the turns each customer workspace runs at once on the
	// built-in cluster; 0 is unlimited (YAAF_MAX_TURNS_PER_WORKSPACE).
	MaxTurnsPerWorkspace int
	// MaxSchedulesPerWorkspace and MinScheduleInterval limit customer workspaces'
	// schedules; 0 is unlimited (YAAF_MAX_SCHEDULES_PER_WORKSPACE, YAAF_MIN_SCHEDULE_INTERVAL).
	MaxSchedulesPerWorkspace int
	// HelperTimeout is the least an agent waits for one it handed work to. 0 means two
	// minutes. A helper with a longer time limit of its own gets that.
	HelperTimeout       time.Duration
	MinScheduleInterval time.Duration

	background  atomic.Int32 // see inBackground
	turns       *turnSlots
	clock       *runClock
	clusterRuns clusterRuns
	life        *lifecycle
	wake        *waker   // nil unless EnableWake was called
	files       sync.Map // thread id -> *openFiles

	// Environment names this deployment (YAAF_ENVIRONMENT, e.g. "production"). Studio
	// shows it in its header.
	Environment string

	longRuns      sync.Map // run id -> *longRun, for those on this instance
	threadQueues  sync.Map // thread id -> chan struct{}, held by the next run of the thread here
	childMu       sync.Mutex
	children      map[string]map[string]bool // run id -> the runs that work for it
	stops         sync.Map                   // run id -> true, while someone has asked to stop it
	deletedAgents sync.Map                   // agent id -> true, until its data is deleted; without a Persistence

	runsMu sync.RWMutex
	runs   map[string]*RunRecord

	// delegationChains maps a delegated child thread ID to the agent IDs
	// above it (root first). A child's own delegate_to_agent call arrives as a
	// new MCP request, so depth and cycles are tracked here, not in a context.
	delegationChains sync.Map

	limiter *endUserLimiter
	// refusals are the triggers that got a delivery with a wrong signature lately.
	refusals refusals

	appClients *clientCache
	served     servedLists
	mcp        http.Handler

	// OTel, when set, receives a trace per finished run.
	OTel *OTelExporter

	webhookMu       sync.Mutex
	webhookPoolOnce sync.Once
	webhookPool     *webhookPool
	webhookClients  map[bool]*http.Client
	tracePoolOnce   sync.Once
	traces          *webhookPool // see tracePool
	traceTries      sync.Map     // kind:workspace id -> savedTraceExportTry; without a Persistence
	probeClients    map[bool]*http.Client
	channelsMu      sync.Mutex        // one RestoreChannels at a time
	channelsApplied map[string]string // stored channel configs now in use, by state id
	sending         keyedLocks        // messages being accepted, by run id
	gitRuns         sync.Map          // run id -> gitRun, on the built-in agent plane
	// GitHubAPI returns the address of the API of a GitHub host.
	GitHubAPI func(host string) string
}

func New(st store.Repository, v *vault.Vault, br *broker.Broker, dp *dataplane.AgentPlane, jwtSecret string) *Server {
	if jwtSecret == "" {
		// No shared secret configured: use a random per-process one, so end-user
		// tokens can't be forged with a well-known default. Set YAAF_JWT_SECRET to
		// keep tokens valid across restarts and replicas.
		b := make([]byte, 32)
		_, _ = rand.Read(b)
		jwtSecret = hex.EncodeToString(b)
	}
	fl := fleet.NewManager("", st, v, br)
	if dp != nil {
		fl.RegisterEmbeddedLocal(dp.DriverName())
	}
	local, _ := knowledge.NewLocal("") // without a folder it can't fail
	s := &Server{
		channelsApplied: map[string]string{},

		Store:      st,
		Knowledge:  local,
		Files:      &filetext.Reader{MaxText: knowledge.MaxText},
		syncNow:    make(chan struct{}, 1),
		Vault:      v,
		Broker:     br,
		DataPlane:  dp,
		Fleet:      fl,
		Governance: enterprise.NewGovernance(),
		JWTSecret:  []byte(jwtSecret),
		OIDC:       enterprise.NewOIDCClient(),
		mux:        http.NewServeMux(),
		runs:       make(map[string]*RunRecord),
		limiter:    newEndUserLimiter(),
		appClients: newClientCache(),
		turns:      newTurnSlots(),
		clock:      newRunClock(),
		life:       newLifecycle(),

		MaxTurnsPerWorkspace:     defaultMaxTurnsPerWorkspace,
		MaxSchedulesPerWorkspace: 10,
		MinScheduleInterval:      15 * time.Minute,
	}
	s.GitHubAPI = gitHubAPI
	if dp != nil {
		dp.SetRepositoryBroker(s)
	}
	fl.RepositoryCredential = s.credentialForRun
	fl.RunPending = s.runPending
	fl.PendingRuns = s.pendingRuns
	fl.AgentUsesWorkspaceAccount = s.agentUsesWorkspaceAccount
	if br != nil {
		br.OnApprovalWait = s.clock.approval
	}
	if v != nil {
		v.DeletedSince = func(scopedUser string, since time.Time) (bool, error) {
			tenant, account, id, ok := mcpproxy.SplitScopedEndUser(scopedUser)
			if !ok {
				return false, nil
			}
			return s.userGone(tenant, store.EndUser{AccountID: account, ID: id}, since)
		}
	}
	s.Governance.OnForget(s.forgetWorkspaces)
	s.SAML = enterprise.NewSAMLProvider()
	s.SAML.Keys = s.Governance.SAMLKeyPair
	s.OrgOIDC, s.OrgSAML = enterprise.NewOIDCClient(), enterprise.NewSAMLProvider()
	s.OrgOIDC.HTTP, s.OrgSAML.HTTP = s.idpClient(), s.idpClient()
	s.OrgSAML.Keys = s.Governance.SAMLKeyPair
	s.LookupTXT = net.DefaultResolver.LookupTXT
	s.Channels = channels.NewGateway(st, br, s)
	s.Channels.OnChannelApproval = s.onChannelApproval
	s.Channels.OnAskFailed = func(runID string, n channels.ApprovalNotice) {
		// A run whose approvals only the team answers was posted there when it asked.
		if rec, ok := s.getRun(runID); ok && !rec.StaffApprovals {
			s.postApproval(rec, n)
		}
	}
	s.Jobs = jobs.NewQueue(s.executeBackgroundJob, 500*time.Millisecond)
	s.Scheduler = jobs.NewScheduler(func(sc jobs.Schedule) (string, error) {
		job := jobs.Job{
			TenantID:    sc.TenantID,
			AgentID:     sc.AgentID,
			EndUserID:   sc.EndUserID,
			AccountID:   sc.AccountID,
			Prompt:      sc.Prompt,
			Environment: sc.Environment,
			WebhookURL:  sc.WebhookURL,
			ScheduleID:  sc.ID,
		}
		// One that was stored just after its user was deleted, until it is swept away.
		if gone, err := s.userGone(sc.TenantID, store.EndUser{AccountID: sc.AccountID, ID: sc.EndUserID}, sc.CreatedAt); err != nil {
			return "", err
		} else if gone {
			return "", errUserDeleted
		}
		defer func() { s.stayAwake() }()
		if sc.FireAt.IsZero() {
			return s.Jobs.Enqueue(job).ID, nil
		}
		// One job per slot, however many replicas fire it.
		job.ID = jobs.SlotJobID(sc.ID, sc.FireAt)
		if _, _, err := s.Jobs.EnqueueOnce(job); err != nil {
			return "", err
		}
		return job.ID, nil
	})
	if peers := s.peers(); peers != nil && dp != nil {
		dp.SetSessionSharer(peerSharer{peers})
		peers.Handle(forwardedToolCall, dp.AnswerForwarded)
	}
	if peers := s.peers(); peers != nil {
		fl.AttachPeers(peers)
		peers.Handle(forwardedFiles, s.answerFiles)
		peers.Handle(recheckRuns, s.answerRecheck)
		peers.Handle(forwardedRunMessage, s.answerRunMessage)
	}
	fl.WorkBroker = s
	if br != nil {
		br.OnApprovalRequested = s.onApprovalRequested
		br.OnApprovalResolved = s.onApprovalResolved
	}
	// Clusters may connect without a token only in local development. With
	// auth enforced they need YAAF_CLUSTER_TOKEN or their scoped join token.
	fl.AllowUnauthenticated = func() bool { return !s.Governance.AuthEnforced() }
	// The cloud-deploy endpoint preflight goes to a URL the admin typed: use
	// the guarded probe client, which refuses private addresses (unless
	// AllowPrivateProbes) and doesn't follow redirects.
	fl.EndpointClient = func() *http.Client { return s.probeClient(false) }
	if dp != nil && v != nil {
		fl.WorkerProxyURL = func() string {
			if u := strings.TrimSpace(os.Getenv("YAAF_WORKER_PROXY_URL")); u != "" {
				return u
			}
			return v.PublicBaseURL() + dataplane.WorkerProxyPath
		}
	}
	if dp != nil {
		dp.SetModelProviderResolver(s)
		dp.SetDelegationBroker(s)
		dp.SetWorkBroker(s)
	}
	if br != nil {
		s.limiter.counter = func() distributedCounter {
			rc := br.RedisClient()
			if rc == nil {
				return nil
			}
			return rc
		}
	}
	s.MaxWorkspacesPerOrg = DefaultMaxWorkspacesPerOrg
	s.MaxClustersPerOrg = DefaultMaxClustersPerOrg
	s.mcp = s.newMCPHandler()
	s.routes()
	return s
}

// Defaults for the per-organization limits. Anyone can create an organization when
// open signup is on.
const (
	DefaultMaxWorkspacesPerOrg = 10
	DefaultMaxClustersPerOrg   = 10
)

// OpenSignupError explains why open signup must not be on here, or returns nil. Agents
// under the process driver run as this server's own user, with no sandbox to contain
// them if another safeguard fails.
func (s *Server) OpenSignupError() error {
	if s.DataPlane == nil || s.AllowProcessOpenSignup || !s.DataPlane.RunsOnHost() {
		return nil
	}
	return errors.New("open signup needs a sandboxed agent plane: with the process driver, the agents of anyone who signs up would run on this server with nothing to contain them. Use -driver vertex-agent-engine, gke-gvisor, kubernetes or docker, or set YAAF_ALLOW_PROCESS_OPEN_SIGNUP=1 if you accept that")
}

// hostTurnError refuses a customer workspace's turn that would run a worker as a plain
// process of this server. OpenSignupError guards the signup setting; this covers
// customers who signed up earlier, under another driver or before signup was turned off.
// Without authentication there are no customers: everyone is an admin of this server.
func (s *Server) hostTurnError(sp spec.AgentSpec) error {
	if s.DataPlane == nil || s.AllowProcessOpenSignup || !s.DataPlane.RunsOnHost() || !s.Governance.AuthEnforced() ||
		sp.Runtime.Harness == spec.HarnessDemo || s.inOperatorOrg(runTenant(sp)) {
		return nil
	}
	return errors.New("this server can't run customers' agents: its built-in cluster has no sandbox. Connect a cluster of your own under Fleet and select it for this agent, or ask the operator to run the built-in cluster on a sandboxed driver")
}

// inOperatorOrg reports whether a workspace belongs to the operator's own organization.
// A workspace without a record, such as a deleted one, doesn't.
func (s *Server) inOperatorOrg(tenant string) bool {
	if tenant == defaultTenant {
		return true
	}
	ws, ok := s.Governance.WorkspaceByID(tenant)
	if !ok && s.Governance.Reload() == nil { // another instance may have just created it
		ws, ok = s.Governance.WorkspaceByID(tenant)
	}
	return ok && (ws.OrgID == "" || ws.OrgID == enterprise.DefaultOrgID || ws.OrgID == s.Governance.Workspace().OrgID)
}

func (s *Server) Handler() http.Handler {
	return withCORS(s.withLocalBrowserGuard(s.withCSRF(s.mux)))
}

// withCSRF refuses state-changing requests that ride only on the browser session
// cookie and come from another origin. Requests with an API key or bearer token
// aren't affected: browsers never attach those on their own. The SameSite=Lax cookie
// already blocks cross-site posts; this also covers sibling subdomains and old
// browsers.
func (s *Server) withCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Yaaf-API-Key") != "" {
			next.ServeHTTP(w, r)
			return
		}
		if enterprise.IsSAMLACSPath(r.URL.Path) {
			// The IdP posts here cross-site. The response is signed and must answer a
			// login this browser started; Finish checks the browser binding.
			next.ServeHTTP(w, r)
			return
		}
		if c, err := r.Cookie(enterprise.SessionCookieName); err != nil || c.Value == "" {
			next.ServeHTTP(w, r)
			return
		}
		origin := r.Header.Get("Origin")
		if origin == "" {
			// No Origin (some same-origin requests): require a JSON body type, which a
			// cross-site form can't send without a CORS preflight.
			ct, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
			if strings.TrimSpace(ct) == "application/json" || r.ContentLength == 0 {
				next.ServeHTTP(w, r)
				return
			}
			writeErr(w, http.StatusForbidden, "cross-site request refused")
			return
		}
		if origin != s.requestOrigin(r) {
			writeErr(w, http.StatusForbidden, "cross-site request refused")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) routes() {
	s.mux.HandleFunc("/healthz", s.handleHealth)
	s.mux.HandleFunc("/v1/healthz", s.handleHealth)
	s.mux.HandleFunc(WakePath, s.handleWake)
	if s.DataPlane != nil {
		// Authenticated by each run's session token, not by a member's sign-in.
		proxy := http.StripPrefix(dataplane.WorkerProxyPath, s.DataPlane.WorkerProxyHandler())
		s.mux.HandleFunc(dataplane.WorkerProxyPath+"/", func(w http.ResponseWriter, r *http.Request) {
			if !s.DataPlane.ServesRemoteWorkers() && !s.Fleet.HasVertexClusters() {
				http.NotFound(w, r)
				return
			}
			proxy.ServeHTTP(w, r)
		})
	}
	s.mux.HandleFunc("/v1/agents", s.handleAgents)
	s.mux.HandleFunc("/v1/agents/", s.handleAgentByID)
	s.mux.HandleFunc("/v1/threads", s.handleThreads)
	s.mux.HandleFunc("/v1/threads/", s.handleThreadByID)
	s.mux.HandleFunc("/v1/runs/", s.handleRunAction)
	s.mux.HandleFunc("/v1/oauth/providers", s.handleOAuthProviders)
	s.mux.HandleFunc("/v1/oauth/providers/", s.handleOAuthProviderByName)
	s.mux.HandleFunc("/v1/oauth/templates", s.handleOAuthTemplates)
	s.mux.HandleFunc("/v1/mcp-gallery", s.handleMCPGallery)
	s.mux.HandleFunc("/v1/bundles", s.handleBundles)
	s.mux.HandleFunc("/v1/bundles/apply", s.handleBundleApply)
	s.mux.HandleFunc("/v1/bundle-templates", s.handleBundleTemplates)
	s.mux.HandleFunc("/v1/setup-assistant", s.handleSetupAssistant)
	s.mux.HandleFunc("/v1/connections", s.handleConnections)
	s.mux.HandleFunc("/v1/connections/", s.handleConnection)
	s.mux.HandleFunc("/v1/oauth/start", s.handleOAuthStart)
	s.mux.HandleFunc("/v1/oauth/callback", s.handleOAuthCallback)
	s.mux.HandleFunc("/v1/oauth/workspaces/{workspace}/callback", s.handleOAuthCallback)
	s.mux.HandleFunc("/v1/vault/rotate", s.handleVaultRotate)
	s.mux.HandleFunc("/v1/mcp-servers", s.handleMCPServers)
	s.mux.HandleFunc("/v1/mcp-servers/", s.handleMCPServerByID)
	s.mux.HandleFunc("/v1/governance/tool-policies", s.handleToolGovernance)
	s.mux.HandleFunc("/v1/governance/tool-policies/simulate", s.handleToolGovernanceSimulate)
	s.mux.HandleFunc("/v1/secrets", s.handleSecrets)
	s.mux.HandleFunc("/v1/secrets/", s.handleSecretByName)
	s.mux.HandleFunc("/v1/webhooks", s.handleWebhooks)
	s.mux.HandleFunc("/v1/webhooks/", s.handleWebhookByID)
	s.sandboxEnvironmentRoutes()
	s.gitAccessRoutes()
	s.triggerRoutes()
	s.workRoutes()
	s.knowledgeRoutes()
	s.mux.HandleFunc("/v1/trace-export", s.handleTraceExport)
	s.mux.HandleFunc("/v1/trace-export/test", s.handleTraceExportTest)
	s.mux.HandleFunc("/v1/jobs", s.handleJobs)
	s.mux.HandleFunc("/v1/jobs/", s.handleJobByID)
	s.mux.HandleFunc("/v1/schedules", s.handleSchedules)
	s.mux.HandleFunc("/v1/schedules/", s.handleScheduleByID)
	s.mux.HandleFunc("/v1/spend", s.handleSpend)
	s.mux.HandleFunc("/v1/accounts", s.handleAccounts)
	s.mux.HandleFunc("/v1/accounts/", s.handleAccountByID)
	s.mux.HandleFunc("/v1/evals", s.handleEvals)
	s.mux.HandleFunc("/v1/evals/", s.handleEvalByID)
	s.mux.HandleFunc("/v1/models", s.handleModels)
	s.mux.HandleFunc("/v1/model-providers", s.handleModelProviders)
	s.mux.HandleFunc("/v1/model-providers/", s.handleModelProviderByID)
	s.mux.HandleFunc("/v1/users/", s.handleUser)
	s.mux.HandleFunc("/v1/auth/end-user-token", s.handleEndUserToken)
	s.mux.HandleFunc("/v1/memory", s.handleMemory)
	s.mux.HandleFunc("/v1/channels/slack/config", s.handleSlackConfig)
	s.mux.HandleFunc("/v1/channels/slack/events", s.Channels.HandleSlackEvents)
	s.mux.HandleFunc("/v1/channels/slack/{workspace}/events", s.Channels.HandleSlackEvents)
	s.mux.HandleFunc("/v1/channels/slack/{workspace}/interactions", s.Channels.HandleSlackInteractions)
	s.mux.HandleFunc("/v1/channels/teams/{workspace}/messages", s.Channels.HandleTeamsMessages)
	s.mux.HandleFunc("/v1/channels/slack/interactions", s.Channels.HandleSlackInteractions)
	s.mux.HandleFunc("/v1/channels/teams/config", s.handleTeamsConfig)
	s.mux.HandleFunc("/v1/channels/slack/routes", s.handleChannelRoutes)
	s.mux.HandleFunc("/v1/channels/slack/approvals", s.handleSlackApprovalsChannel)
	s.mux.HandleFunc("/v1/channels/teams/routes", s.handleChannelRoutes)
	s.mux.HandleFunc("/v1/channels/teams/messages", s.Channels.HandleTeamsMessages)
	s.mux.HandleFunc("/v1/fleet/clusters", s.handleFleetClusters)
	s.mux.HandleFunc("/v1/fleet/clusters/", s.handleFleetClusterAction)
	s.mux.HandleFunc("/v1/fleet/vertex-setup", s.handleFleetVertexSetup)
	s.mux.HandleFunc("/v1/fleet/deployments", s.handleFleetDeployments)
	s.mux.HandleFunc("/v1/fleet/deployments/", s.handleFleetDeployments)
	s.mux.HandleFunc("/v1/fleet/runs/", s.handleFleetRunAction)
	s.mux.HandleFunc("/v1/fleet/broker/", s.handleFleetBroker)
	s.mux.HandleFunc("/v1/metering/summary", s.handleMeteringSummary)
	s.mux.HandleFunc("/v1/audit", s.handleAudit)
	s.mux.HandleFunc("/v1/runs", s.handleRuns)
	s.mux.HandleFunc("/v1/approvals", s.handleApprovals)
	s.mux.HandleFunc("/v1/metering/timeseries", s.handleMeteringTimeseries)
	s.mux.HandleFunc("/v1/channels", s.handleChannelsStatus)
	s.mux.HandleFunc("/v1/me", s.handleMe)
	s.mux.HandleFunc("/v1/auth/sso", s.handleSSOConfig)
	s.mux.HandleFunc("/v1/auth/sso/start", s.handleSSOStart)
	s.mux.HandleFunc("/v1/auth/sso/callback", s.handleSSOCallback)
	s.mux.HandleFunc(enterprise.SAMLMetadataPath, s.handleSAMLMetadata)
	s.mux.HandleFunc(enterprise.SAMLACSPath, s.handleSAMLACS)
	s.mux.HandleFunc(enterprise.SAMLFinishPath, s.handleSAMLFinish)
	s.mux.HandleFunc("/v1/auth/sso/scim-token", s.handleSCIMToken)
	s.mux.HandleFunc("GET /v1/auth/sso/org/{org}/start", s.handleOrgSSOStart)
	s.mux.HandleFunc("GET /v1/auth/sso/org/{org}/callback", s.handleOrgSSOCallback)
	s.mux.HandleFunc("GET /v1/auth/sso/org/{org}/saml/metadata", s.handleOrgSAMLMetadata)
	s.mux.HandleFunc("POST /v1/auth/sso/org/{org}/saml/acs", s.handleOrgSAMLACS)
	s.mux.HandleFunc("GET /v1/auth/sso/org/{org}/saml/finish", s.handleOrgSAMLFinish)
	s.mux.HandleFunc("GET /v1/organizations/{org}/sso", s.handleOrgSSO)
	s.mux.HandleFunc("PUT /v1/organizations/{org}/sso", s.handleOrgSSO)
	s.mux.HandleFunc("POST /v1/organizations/{org}/sso/domains", s.handleOrgDomains)
	s.mux.HandleFunc("DELETE /v1/organizations/{org}/sso/domains/{domain}", s.handleOrgDomains)
	s.mux.HandleFunc("POST /v1/organizations/{org}/sso/domains/{domain}/verify", s.handleOrgDomains)
	s.mux.HandleFunc("POST /v1/organizations/{org}/sso/scim-token", s.handleOrgSCIMToken)
	s.mux.HandleFunc("DELETE /v1/organizations/{org}/sso/scim-token", s.handleOrgSCIMToken)
	s.mux.HandleFunc("/scim/v2/ServiceProviderConfig", s.handleSCIMConfig)
	s.mux.HandleFunc("/scim/v2/Users", s.handleSCIMUsers)
	s.mux.HandleFunc("/scim/v2/Users/", s.handleSCIMUsers)
	s.mux.HandleFunc("/v1/auth/logout", s.handleLogout)
	s.mux.HandleFunc("GET /v1/auth/join", s.handleJoining)
	s.mux.HandleFunc("POST /v1/auth/join", s.handleJoin)
	s.mux.HandleFunc("/v1/organizations", s.handleOrganizations)
	s.mux.HandleFunc("/v1/organizations/", s.handleOrganizationByID)
	s.mux.HandleFunc("PATCH /v1/organizations/{org}", s.handleRenameOrganization)
	s.mux.HandleFunc("/v1/workspace", s.handleWorkspace)
	s.mux.HandleFunc("/v1/workspaces", s.handleWorkspaces)
	s.mux.HandleFunc("/v1/workspaces/", s.handleWorkspaceByID)
	s.mux.HandleFunc("/v1/members", s.handleMembers)
	s.mux.HandleFunc("/v1/invitations", s.handleInvitations)
	s.mux.HandleFunc("/v1/invitations/", s.handleInvitations)
	s.mux.HandleFunc("/v1/members/", s.handleMemberByID)
	s.mux.HandleFunc("/v1/api-keys", s.handleAPIKeys)
	s.mux.HandleFunc("/v1/api-keys/", s.handleAPIKeyByID)
	s.mux.HandleFunc("/v1/auth/me", s.handleAuthMe)
	s.connectedAppRoutes()
}

func (s *Server) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	p, ok := s.Governance.Authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthenticated")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tenantId":     p.TenantID,
		"subject":      p.Subject,
		"role":         p.Role,
		"authEnforced": s.Governance.AuthEnforced(),
	})
}

type endUserClaims struct {
	Sub      string   `json:"sub"`
	AgentIDs []string `json:"agentIds,omitempty"`
	Env      string   `json:"env,omitempty"`
	Exp      int64    `json:"exp"`
	Iat      float64  `json:"iat"`
	// Account is the customer account of the user, and Tenant their workspace.
	Account string `json:"accountId,omitempty"`
	Tenant  string `json:"tenantId,omitempty"`
}

func (c endUserClaims) user() store.EndUser { return store.EndUser{AccountID: c.Account, ID: c.Sub} }

// endUserTokenLife is how long an end-user token is valid.
const endUserTokenLife = time.Hour

// environment is the deployment an end user's runs use: prod unless the token
// was minted for dev. Tokens minted before environments existed run prod.
func (c endUserClaims) environment() string {
	if c.Env == "" {
		return "prod"
	}
	return c.Env
}

// deployedSpec returns the agent version deployed to env, or writes 409.
func deployedSpec(w http.ResponseWriter, rec store.AgentRecord, env string) (spec.AgentSpec, bool) {
	if !store.ValidEnvironment(env) {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("unknown environment %q (expected one of %s)", env, strings.Join(store.Environments, ", ")))
		return spec.AgentSpec{}, false
	}
	sp, ok := rec.SpecFor(env)
	if !ok {
		writeErrCode(w, http.StatusConflict, codeNotDeployed, fmt.Sprintf("agent is not deployed to %s yet: deploy or promote a version to %s first", env, env))
		return spec.AgentSpec{}, false
	}
	return sp, true
}

// VerifyEndUserJWT validates an HS256 end-user token minted by POST /v1/auth/end-user-token.
func (s *Server) VerifyEndUserJWT(tokenStr string) (endUserClaims, bool) {
	parts := strings.Split(strings.TrimSpace(tokenStr), ".")
	if len(parts) != 3 {
		return endUserClaims{}, false
	}
	mac := hmac.New(sha256.New, s.JWTSecret)
	_, _ = mac.Write([]byte(parts[0] + "." + parts[1]))
	expectedSig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(expectedSig), []byte(parts[2])) {
		return endUserClaims{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return endUserClaims{}, false
	}
	var c endUserClaims
	if err := json.Unmarshal(raw, &c); err != nil || c.Sub == "" {
		return endUserClaims{}, false
	}
	if c.Exp > 0 && time.Now().Unix() > c.Exp {
		return endUserClaims{}, false
	}
	return c, true
}

// authorize authenticates the caller, checks its role and applies the workspace the
// request selects (see WorkspaceHeader).
func (s *Server) authorize(w http.ResponseWriter, r *http.Request, minRole enterprise.Role) (enterprise.Principal, bool) {
	p, ws, ok := s.authorizeSelected(w, r, minRole)
	if !ok {
		return p, false
	}
	// Narrow an operator to the selected tenant, so lists, reads and new agents are
	// that tenant's.
	if ws != s.ownTenant(p) {
		p.TenantID = ws
	}
	return p, true
}

// requireRole writes 403 when p has less than minRole.
func (s *Server) requireRole(w http.ResponseWriter, p enterprise.Principal, minRole enterprise.Role) bool {
	if !s.Governance.RequireRole(p, minRole) {
		writeErr(w, http.StatusForbidden, fmt.Sprintf("role %q insufficient; requires %q", p.Role, minRole))
		return false
	}
	return true
}

// authorizeUnscoped is authorize without the workspace selection: the role checked is
// the one in the caller's own workspace. Use it only for deployment-wide settings.
func (s *Server) authorizeUnscoped(w http.ResponseWriter, r *http.Request, minRole enterprise.Role) (enterprise.Principal, bool) {
	p, ok := s.Governance.Authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "missing or invalid API key")
		return enterprise.Principal{}, false
	}
	if !s.requireRole(w, p, minRole) {
		return enterprise.Principal{}, false
	}
	return p, true
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	drv := "fleet-only"
	if s.DataPlane != nil {
		drv = s.DataPlane.DriverName()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":      "ok",
		"driver":      drv,
		"environment": s.Environment,
		"clusters":    len(s.Fleet.ListClusters()),
	})
}

func (s *Server) handleAgents(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		p, ok := s.authorize(w, r, enterprise.RoleViewer)
		if !ok {
			return
		}
		includeArchived := r.URL.Query().Get("includeArchived") == "1" || r.URL.Query().Get("includeArchived") == "true"
		all := s.Store.ListAgents()
		out := make([]store.AgentRecord, 0, len(all))
		for _, rec := range all {
			if rec.Archived && !includeArchived {
				continue
			}
			if !s.canSeeTenant(p, agentTenant(rec)) {
				continue
			}
			out = append(out, rec)
		}
		writeJSON(w, http.StatusOK, map[string]any{"agents": out})
	case http.MethodPost:
		p, ok := s.authorize(w, r, enterprise.RoleDeveloper)
		if !ok {
			return
		}
		var a spec.AgentSpec
		if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
			return
		}
		// Agent ids are global across tenants, so a tenant that could choose
		// one would learn (from a 409) which ids other tenants use. Only the
		// operator workspace may pick an id; everyone else gets a generated
		// one.
		if !s.isOperator(p) && strings.TrimSpace(a.Metadata.ID) != "" {
			writeErr(w, http.StatusBadRequest, "metadata.id can only be set by the operator workspace; omit it to get a generated id")
			return
		}
		if p.TenantID != "" && (s.Governance.AuthEnforced() || !s.isOperator(p)) {
			if a.Metadata.Labels == nil {
				a.Metadata.Labels = map[string]string{}
			}
			a.Metadata.Labels["tenantId"] = p.TenantID
		}
		// Validate before anything touches the store, so an invalid payload
		// can never be used to probe which agent ids exist.
		if err := a.Validate(); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := s.checkSandboxEnvironment(a); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := s.checkRepositories(runTenant(a), a.Runtime.Repositories); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if a.Metadata.ID != "" {
			release, err := s.freeAgentID(r.Context(), a.Metadata.ID)
			if errors.Is(err, errStillDeleting) {
				writeErr(w, http.StatusConflict, "an agent with this id was just deleted, and its data is still being deleted; try again in a minute")
				return
			}
			if err != nil {
				log.Printf("creating agent %q: %v", a.Metadata.ID, err)
				writeErr(w, http.StatusInternalServerError, "could not create the agent; try again")
				return
			}
			defer release()
		}
		// A chosen id must be new: creating never replaces an agent (which
		// may belong to another tenant). The repository checks and inserts
		// atomically. The answer is the same whoever owns the id, and only a
		// valid spec (which would have created the agent) gets that far.
		rec, err := s.Store.CreateAgent(a)
		if errors.Is(err, store.ErrAlreadyExists) {
			writeErr(w, http.StatusConflict, "agent id "+a.Metadata.ID+" is not available; leave metadata.id empty to get a generated id")
			return
		}
		if err != nil {
			// The store's message may carry database details: log it, answer
			// generically.
			log.Printf("creating agent %q: %v", a.Metadata.ID, err)
			writeErr(w, http.StatusInternalServerError, "could not create the agent; try again")
			return
		}
		if annotated, err := s.Store.AnnotateVersion(rec.ID, 1, store.VersionMeta{Author: p.Subject, Note: "Created"}); err == nil {
			rec = annotated
		}
		s.Governance.RecordAudit(p, "agent.created", rec.ID, map[string]any{
			"name":    a.Metadata.Name,
			"harness": a.Runtime.Harness,
			"model":   a.Runtime.Model,
		})
		writeJSON(w, http.StatusCreated, rec)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleAgentByID(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/agents/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeErr(w, http.StatusNotFound, "agent id required")
		return
	}
	id := parts[0]

	if len(parts) == 2 && parts[1] == "versions" && r.Method == http.MethodGet {
		rec, _, ok := s.agentFor(w, r, id, enterprise.RoleViewer)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id":            rec.ID,
			"latestVersion": rec.LatestVersion,
			"environments":  rec.Environments,
			"versions":      rec.Versions,
		})
		return
	}

	if len(parts) == 2 && parts[1] == "promote" && r.Method == http.MethodPost {
		var body struct {
			Environment string `json:"environment"`
			Version     int    `json:"version"`
			Note        string `json:"note,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if !store.ValidEnvironment(body.Environment) {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("unknown environment %q (expected one of %s)", body.Environment, strings.Join(store.Environments, ", ")))
			return
		}
		// Developers may move dev; production needs an admin.
		minRole := enterprise.RoleDeveloper
		if body.Environment == "prod" {
			minRole = enterprise.RoleAdmin
		}
		before, p, ok := s.agentFor(w, r, id, minRole)
		if !ok {
			return
		}
		if _, exists := before.Versions[body.Version]; !exists {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("agent %s has no version %d", id, body.Version))
			return
		}
		fromVersion := before.Environments[body.Environment] // read before PromoteAgent mutates the record
		rec, err := s.Store.PromoteAgent(id, body.Environment, body.Version)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		withDep, err := s.Store.RecordDeployment(id, store.Deployment{
			Environment: body.Environment,
			Version:     body.Version,
			FromVersion: fromVersion,
			Actor:       p.Subject,
			Note:        strings.TrimSpace(body.Note),
		})
		if err != nil {
			// The promotion itself succeeded; report that the history entry is missing.
			s.Governance.RecordAudit(p, "agent.deployment_record_failed", id, map[string]any{"error": err.Error()})
			w.Header().Set("X-Yaaf-Warning", "deployment history could not be recorded")
		} else {
			rec = withDep
		}
		s.Governance.RecordAudit(p, "agent.promoted", id, map[string]any{
			"environment": body.Environment,
			"version":     body.Version,
			"fromVersion": fromVersion,
			"note":        strings.TrimSpace(body.Note),
		})
		out := struct {
			store.AgentRecord
			Warnings []string `json:"warnings,omitempty"`
		}{AgentRecord: rec}
		if body.Environment == "prod" {
			out.Warnings = s.prodWarnings(rec.Versions[body.Version])
		}
		writeJSON(w, http.StatusOK, out)
		return
	}

	// POST /v1/agents/{id}/runs — Autonomous / Background Async Run with optional webhook callback.
	if len(parts) == 2 && parts[1] == "runs" && r.Method == http.MethodPost {
		var body struct {
			EndUserID   string `json:"endUserId"`
			AccountID   string `json:"accountId,omitempty"`
			ThreadID    string `json:"threadId,omitempty"`
			Prompt      string `json:"prompt"`
			Environment string `json:"environment,omitempty"` // dev | prod
			WebhookURL  string `json:"webhookUrl,omitempty"`
			// Repositories are for the new thread, in place of the agent's.
			Repositories []spec.Repository `json:"repositories,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if strings.TrimSpace(body.Prompt) == "" {
			writeErr(w, http.StatusBadRequest, "prompt is required")
			return
		}
		var agentRec store.AgentRecord
		if tok := endUserToken(r, false); tok != "" {
			claims, ok := s.endUser(w, tok)
			if !ok {
				return
			}
			if !claimsAllowAgent(claims, id) {
				writeErr(w, http.StatusForbidden, "end-user JWT not authorized for agent "+id)
				return
			}
			rec, found := s.Store.GetAgent(id)
			if !found {
				writeErr(w, http.StatusNotFound, "agent not found")
				return
			}
			agentRec = rec
			body.EndUserID, body.AccountID = claims.Sub, claims.Account
			// End users run the environment their token was minted for.
			if body.Environment != "" && body.Environment != claims.environment() {
				writeErr(w, http.StatusForbidden, "this end-user token runs the "+claims.environment()+" environment")
				return
			}
			body.Environment = claims.environment()
		} else {
			rec, _, ok := s.agentFor(w, r, id, enterprise.RoleDeveloper)
			if !ok {
				return
			}
			agentRec = rec
		}
		if agentRec.Archived {
			writeErr(w, http.StatusConflict, "agent is archived; restore it before running")
			return
		}
		if body.WebhookURL != "" {
			if err := s.validateWebhookURL(body.WebhookURL); err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		agentSpec := agentRec.ActiveSpec()
		if body.Environment != "" {
			sp, ok := deployedSpec(w, agentRec, body.Environment)
			if !ok {
				return
			}
			agentSpec = sp
		}
		if !s.allowBudget(w, agentTenant(agentRec), agentSpec.Runtime.ClusterID) || !s.allowTurn(w, agentSpec) {
			return
		}
		isEndUser := endUserToken(r, false) != ""
		threadID := body.ThreadID
		if threadID != "" && len(body.Repositories) > 0 {
			writeErr(w, http.StatusBadRequest, "repositories are set when a thread starts, so they can't be sent with threadId")
			return
		}
		if threadID != "" {
			tr, ok := s.Store.GetThread(threadID)
			if !ok || tr.AgentID != id || (body.EndUserID != "" && tr.EndUserID != body.EndUserID) ||
				((body.EndUserID != "" || body.AccountID != "") && tr.AccountID != body.AccountID) {
				writeErr(w, http.StatusNotFound, "thread not found for this agent")
				return
			}
			if !s.allowUserRun(w, agentTenant(agentRec), tr.User(), isEndUser) {
				return
			}
		} else {
			user := store.EndUser{AccountID: body.AccountID, ID: body.EndUserID}
			if !isEndUser {
				if _, ok := s.namedUser(w, agentTenant(agentRec), body.AccountID, body.EndUserID); !ok {
					return
				}
			}
			if !s.allowUserRun(w, agentTenant(agentRec), user, isEndUser) {
				return
			}
			if !s.allowRepositories(w, agentTenant(agentRec), agentSpec, body.Repositories, isEndUser) {
				return
			}
			tr, err := s.Store.CreateUserThread(id, user, false, body.Repositories...)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			threadID = tr.ID
		}
		runRec := s.launchRun(threadID, agentSpec, body.Environment, body.Prompt, body.WebhookURL)
		writeJSON(w, http.StatusAccepted, runRec)
		return
	}

	// POST /v1/agents/{id}/archive {"archived": bool}
	if len(parts) == 2 && parts[1] == "archive" && r.Method == http.MethodPost {
		_, p, ok := s.agentFor(w, r, id, enterprise.RoleDeveloper)
		if !ok {
			return
		}
		var body struct {
			Archived bool `json:"archived"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		rec, err := s.Store.SetArchived(id, body.Archived)
		if err != nil {
			writeErr(w, http.StatusNotFound, err.Error())
			return
		}
		action := "agent.archived"
		if !body.Archived {
			action = "agent.restored"
		}
		s.Governance.RecordAudit(p, action, id, nil)
		writeJSON(w, http.StatusOK, rec)
		return
	}

	if len(parts) > 1 {
		writeErr(w, http.StatusNotFound, "unknown agent route")
		return
	}

	switch r.Method {
	case http.MethodGet:
		rec, _, ok := s.agentFor(w, r, id, enterprise.RoleViewer)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, rec)
	case http.MethodDelete:
		rec, p, ok := s.agentFor(w, r, id, enterprise.RoleAdmin)
		if !ok {
			return
		}
		data, err := s.deleteAgent(r.Context(), id, agentTenant(rec))
		if err != nil {
			log.Printf("deleting agent %s: %v", id, err)
			writeErr(w, http.StatusInternalServerError, "the agent wasn't deleted; try again")
			return
		}
		s.inBackground(func() {
			ctx, cancel := context.WithTimeout(s.life.ctx, agentDataTimeout)
			defer cancel()
			if err := s.deleteAgentData(ctx, data); err != nil {
				log.Printf("deleting the data of agent %s, to be tried again: %v", id, err)
			}
		})
		s.Governance.RecordAudit(p, "agent.deleted", id, map[string]any{"name": rec.ActiveSpec().Metadata.Name})
		writeJSON(w, http.StatusOK, map[string]any{"status": "deleted", "id": id})
	case http.MethodPut:
		current, p, ok := s.agentFor(w, r, id, enterprise.RoleDeveloper)
		if !ok {
			return
		}
		var a spec.AgentSpec
		if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
			return
		}
		// A new version keeps the agent's tenant; callers can't move it to another tenant.
		if t := agentTenant(current); t != defaultTenant || s.Governance.AuthEnforced() {
			if a.Metadata.Labels == nil {
				a.Metadata.Labels = map[string]string{}
			}
			a.Metadata.Labels["tenantId"] = t
		}
		if err := s.checkSandboxEnvironment(a); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := s.checkRepositories(runTenant(a), a.Runtime.Repositories); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		// Without basedOn, the new version goes on top of whatever is there.
		basedOn := queryInt(r, "basedOn", 0, 0)
		rec, err := s.Store.UpdateAgent(id, a, basedOn)
		if errors.Is(err, store.ErrVersionConflict) {
			writeErr(w, http.StatusConflict, "someone saved a newer version of this agent; read it again and make the change to that")
			return
		}
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		note := strings.TrimSpace(r.URL.Query().Get("note"))
		if note == "" {
			note = strings.TrimSpace(r.Header.Get("X-Yaaf-Release-Note"))
		}
		if annotated, err := s.Store.AnnotateVersion(id, rec.LatestVersion, store.VersionMeta{Author: p.Subject, Note: note}); err == nil {
			rec = annotated
		} else {
			w.Header().Set("X-Yaaf-Warning", "version note could not be saved")
		}
		s.Governance.RecordAudit(p, "agent.version_published", id, map[string]any{
			"version": rec.LatestVersion,
			"harness": a.Runtime.Harness,
			"model":   a.Runtime.Model,
			"note":    note,
		})
		writeJSON(w, http.StatusOK, rec)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleThreads(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if tok := endUserToken(r, false); tok != "" {
			s.listEndUserThreads(w, r, tok)
			return
		}
		p, ok := s.authorize(w, r, enterprise.RoleViewer)
		if !ok {
			return
		}
		s.listThreads(w, r, p)
	case http.MethodPost:
		var body struct {
			AgentID   string `json:"agentId"`
			EndUserID string `json:"endUserId"`
			AccountID string `json:"accountId"`
			// Repositories take the place of the agent's.
			Repositories []spec.Repository `json:"repositories"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		// An end-user JWT fixes the end user to its verified subject and limits the agents.
		if tok := endUserToken(r, false); tok != "" {
			claims, ok := s.endUser(w, tok)
			if !ok {
				return
			}
			body.EndUserID, body.AccountID = claims.Sub, claims.Account
			if !claimsAllowAgent(claims, body.AgentID) {
				writeErr(w, http.StatusForbidden, "end-user JWT not authorized for agent "+body.AgentID)
				return
			}
			if _, found := s.Store.GetAgent(body.AgentID); !found {
				writeErr(w, http.StatusNotFound, "agent not found")
				return
			}
			if !s.allowRepositories(w, "", spec.AgentSpec{}, body.Repositories, true) {
				return
			}
		} else if rec, _, ok := s.agentFor(w, r, body.AgentID, enterprise.RoleDeveloper); !ok {
			return
		} else if _, ok := s.namedUser(w, agentTenant(rec), body.AccountID, body.EndUserID); !ok {
			return
		} else if !s.allowRepositories(w, agentTenant(rec), rec.ActiveSpec(), body.Repositories, false) {
			return
		}
		tr, err := s.Store.CreateUserThread(body.AgentID, store.EndUser{AccountID: body.AccountID, ID: body.EndUserID}, false, body.Repositories...)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, tr)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleThreadByID(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/threads/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeErr(w, http.StatusNotFound, "thread id required")
		return
	}
	threadID := parts[0]

	if len(parts) == 1 && r.Method == http.MethodGet {
		tr, _, ok := s.authorizeThread(w, r, threadID, enterprise.RoleViewer, false)
		if !ok {
			return
		}
		messages, err := s.Store.ThreadMessages(threadID)
		if err != nil {
			log.Printf("thread %s: reading its messages: %v", threadID, err)
			writeErr(w, http.StatusInternalServerError, "could not read the thread's messages; try again")
			return
		}
		tr.Messages = append([]protocol.CanonicalMessage{}, messages[threadID]...)
		writeJSON(w, http.StatusOK, tr)
		return
	}

	if len(parts) == 2 && parts[1] == "events" && r.Method == http.MethodGet {
		if _, _, ok := s.authorizeThread(w, r, threadID, enterprise.RoleViewer, false); !ok {
			return
		}
		afterSeq, _ := strconv.ParseInt(r.URL.Query().Get("afterSeq"), 10, 64)
		events := s.Store.ListEvents(threadID, afterSeq)
		writeJSON(w, http.StatusOK, map[string]any{"events": events})
		return
	}

	if len(parts) == 2 && parts[1] == "stream" && r.Method == http.MethodGet {
		if _, _, ok := s.authorizeThread(w, r, threadID, enterprise.RoleViewer, true); !ok {
			return
		}
		s.handleThreadStream(w, r, threadID)
		return
	}

	if len(parts) == 2 && parts[1] == "attachments" && r.Method == http.MethodPost {
		s.handleThreadAttachmentUpload(w, r, threadID)
		return
	}

	if len(parts) == 2 && parts[1] == "artifacts" && r.Method == http.MethodGet {
		s.handleThreadArtifactsList(w, r, threadID)
		return
	}

	if len(parts) >= 3 && parts[1] == "artifacts" && r.Method == http.MethodGet {
		s.handleThreadArtifactDownload(w, r, threadID, strings.Join(parts[2:], "/"))
		return
	}

	if len(parts) == 2 && parts[1] == "messages" && r.Method == http.MethodPost {
		tr, access, ok := s.authorizeThread(w, r, threadID, enterprise.RoleDeveloper, false)
		if !ok {
			return
		}
		s.handleSendMessage(w, r, tr, access)
		return
	}

	writeErr(w, http.StatusNotFound, "unknown thread route")
}

func (s *Server) handleThreadStream(w http.ResponseWriter, r *http.Request, threadID string) {
	if _, ok := s.Store.GetThread(threadID); !ok {
		writeErr(w, http.StatusNotFound, "thread not found")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	afterSeq := int64(0)
	if q := r.URL.Query().Get("afterSeq"); q != "" {
		afterSeq, _ = strconv.ParseInt(q, 10, 64)
	}
	if lastID := r.Header.Get("Last-Event-ID"); lastID != "" {
		if parsed, err := strconv.ParseInt(lastID, 10, 64); err == nil && parsed > afterSeq {
			afterSeq = parsed
		}
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch, lagged, unsub := s.Broker.SubscribeLagged(threadID)
	defer unsub()

	// Replay missed events first so clients never miss state transitions.
	var lastSent int64 = afterSeq
	sendStored := func() bool {
		evs, err := s.Store.ReadEvents(threadID, lastSent)
		for _, ev := range evs {
			writeSSE(w, ev)
			lastSent = ev.Seq
		}
		flusher.Flush()
		if err != nil {
			// The client connects again and asks for what it hasn't got.
			log.Printf("thread %s: reading events for a stream: %v", threadID, err)
		}
		return err == nil
	}
	if !sendStored() {
		return
	}

	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			_, _ = fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case <-lagged:
			if !sendStored() {
				return
			}
		case ev := <-ch:
			// An event that came before this one may have been dropped.
			select {
			case <-lagged:
				if !sendStored() {
					return
				}
			default:
			}
			if ev.Seq <= lastSent {
				continue
			}
			writeSSE(w, ev)
			lastSent = ev.Seq
			flusher.Flush()
		}
	}
}

// handleSendMessage runs a turn. End users run the version deployed to their
// token's environment (prod by default). Developers run the latest version, for
// testing, unless the body names an environment.
func (s *Server) handleSendMessage(w http.ResponseWriter, r *http.Request, tr store.ThreadRecord, access threadAccess) {
	threadID := tr.ID
	agentRec, ok := s.Store.GetAgent(tr.AgentID)
	if !ok {
		writeErr(w, http.StatusNotFound, "agent not found")
		return
	}
	var body struct {
		Content string `json:"content"`
		// Optional per-turn override for harness/model testing in Playground.
		Harness     string `json:"harness,omitempty"`
		Model       string `json:"model,omitempty"`
		Environment string `json:"environment,omitempty"` // dev | prod
		// MessageID is the client's id for this message: sending it again answers with
		// the run it started.
		MessageID string `json:"messageId,omitempty"`
		// AppActions names the app actions that the sender can run.
		AppActions []string `json:"appActions,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(body.Content) == "" {
		writeErr(w, http.StatusBadRequest, "content is required")
		return
	}
	if len(body.MessageID) > maxMessageID {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("messageId may have at most %d characters", maxMessageID))
		return
	}

	msg := chatMessage{ID: body.MessageID, AppActions: body.AppActions}
	accept := func(run RunRecord) {
		writeJSON(w, http.StatusAccepted, map[string]any{
			"runId": run.ID, "threadId": threadID, "harness": run.Harness, "model": run.Model, "version": run.Version,
		})
	}
	// First of all: a message that was accepted stays accepted, whatever changed since.
	if msg.ID != "" {
		msg.RunID = messageRunID(threadID, msg.ID)
		defer s.sending.lock(msg.RunID)()
		if run, sent := s.getRun(msg.RunID); sent {
			accept(run)
			return
		}
	}
	if agentRec.Archived {
		writeErrCode(w, http.StatusConflict, codeAgentArchived, "agent is archived; restore it before running")
		return
	}

	agentSpec := agentRec.ActiveSpec()
	env := body.Environment
	if access.EndUser != "" {
		// End users cannot pick a version or override the harness.
		env = access.Env
		body.Harness, body.Model = "", ""
	}
	if env != "" {
		sp, ok := deployedSpec(w, agentRec, env)
		if !ok {
			return
		}
		agentSpec = sp
	}
	if body.Harness != "" {
		agentSpec.Runtime.Harness = body.Harness
	}
	if body.Model != "" {
		agentSpec.Runtime.Model = body.Model
	}
	if err := agentSpec.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	launched := false
	if msg.RunID != "" {
		run, taken, err := s.claimMessageRun(msg.RunID)
		if err != nil {
			log.Printf("runs: claiming %s: %v", msg.RunID, err)
			w.Header().Set("Retry-After", "1")
			writeErrCode(w, http.StatusServiceUnavailable, codeBusy, "the message could not be recorded; send it again")
			return
		}
		if taken {
			accept(run) // another instance got the same message at the same time
			return
		}
		defer func() {
			if !launched {
				s.releaseMessageRun(msg.RunID)
			}
		}()
	}
	if !s.allowBudget(w, agentTenant(agentRec), agentSpec.Runtime.ClusterID) || !s.allowTurn(w, agentSpec) {
		return
	}
	if !s.allowUserRun(w, agentTenant(agentRec), tr.User(), access.EndUser != "") {
		return
	}
	if _, ok := s.Store.GetThread(threadID); !ok { // deleted while the message came in
		writeErr(w, http.StatusNotFound, "thread not found")
		return
	}
	launched = true
	started := s.launchRunCtx(withEnvironment(withChatMessage(context.Background(), msg), env), threadID, agentSpec, body.Content, "", false)
	run, _ := s.getRun(started.ID) // a copy: the turn is already changing the record
	accept(run)
}

// RunStaffApprovals implements channels.RunStarter.
func (s *Server) RunStaffApprovals(runID string) bool {
	// A run whose record can't be read is taken to be one: the conversation doesn't
	// answer what the team may have kept for itself.
	rec, ok := s.getRun(runID)
	return !ok || rec.StaffApprovals
}

// RunTenant implements channels.RunStarter.
func (s *Server) RunTenant(runID string) string {
	rec, ok := s.getRun(runID)
	if !ok {
		return ""
	}
	if rec.TenantID == "" {
		return defaultTenant
	}
	return rec.TenantID
}

// RunOver implements channels.RunStarter.
func (s *Server) RunOver(runID string) bool {
	rec, ok := s.getRun(runID)
	return !ok || rec.Status != "running"
}

// StartThreadRun implements channels.RunStarter so Slack/Teams launch runs cleanly.
func (s *Server) StartThreadRun(threadID, prompt string) (string, error) {
	tr, ok := s.Store.GetThread(threadID)
	if !ok {
		return "", fmt.Errorf("thread %q not found", threadID)
	}
	agentRec, ok := s.Store.GetAgent(tr.AgentID)
	if !ok {
		return "", fmt.Errorf("agent %q not found", tr.AgentID)
	}
	if agentRec.Archived {
		return "", fmt.Errorf("agent %q is archived", tr.AgentID)
	}
	// Channels serve real users, so they run the production deployment.
	sp, ok := agentRec.SpecFor("prod")
	if !ok {
		return "", fmt.Errorf("%w: promote a version of %q to prod in Studio first", channels.ErrNotDeployed, agentRec.ActiveSpec().Metadata.Name)
	}
	if err := s.budgetError(agentTenant(agentRec)); err != nil {
		return "", fmt.Errorf("%w: %v", channels.ErrBudgetExceeded, err)
	}
	if err := s.usageLimitError(agentTenant(agentRec), sp.Runtime.ClusterID); err != nil {
		return "", fmt.Errorf("%w: %v", channels.ErrBudgetExceeded, err)
	}
	if s.life.isDraining() {
		return "", errors.New("the server is restarting")
	}
	if err := s.channelTurnError(sp); err != nil {
		return "", err
	}
	// Slack and Teams users are end users too: the same per-user quotas
	// apply as on POST /runs.
	if _, ok, wait := s.userRunAllowed(agentTenant(agentRec), tr.User(), true); !ok {
		return "", fmt.Errorf("%w: retry in %ds", channels.ErrRateLimited, retryAfterSeconds(wait))
	}
	rec := s.launchRunCtx(withFromChannel(withEnvironment(context.Background(), "prod")), threadID, sp, prompt, "", false)
	return rec.ID, nil
}

// runTenant is the tenant a run of this spec is charged to.
func runTenant(sp spec.AgentSpec) string {
	if sp.Metadata.Labels != nil && sp.Metadata.Labels["tenantId"] != "" {
		return sp.Metadata.Labels["tenantId"]
	}
	return defaultTenant
}

// launchRun starts a run of the version deployed to env, or of any version when env is "".
func (s *Server) launchRun(threadID string, agentSpec spec.AgentSpec, env, prompt, webhookURL string) *RunRecord {
	return s.launchRunCtx(withEnvironment(context.Background(), env), threadID, agentSpec, prompt, webhookURL, false)
}

// newRunRecord is the record of a turn that starts now.
func newRunRecord(runID, threadID string, user store.EndUser, sp spec.AgentSpec, prompt string) RunRecord {
	cluster := sp.Runtime.ClusterID
	if cluster == "" {
		cluster = "local"
	}
	now := time.Now().UTC()
	return RunRecord{
		ID:        runID,
		ThreadID:  threadID,
		AgentID:   sp.Metadata.ID,
		TenantID:  runTenant(sp),
		Version:   sp.Metadata.Version,
		EndUserID: user.ID,
		AccountID: user.AccountID,
		Harness:   sp.Runtime.Harness,
		Model:     sp.Runtime.Model,
		ClusterID: cluster,
		Prompt:    truncate(prompt, 280),
		Status:    "running",
		CreatedAt: now,
		UpdatedAt: now,
	}
}

// launchRunCtx is launchRun with a context that cancels the run. isEval marks
// runs started by the eval runner.
func (s *Server) launchRunCtx(ctx context.Context, threadID string, agentSpec spec.AgentSpec, prompt, webhookURL string, isEval bool) *RunRecord {
	runID := chatMessageOf(ctx).RunID
	if runID == "" {
		runID = newRandID("run")
	}
	if _, helper := ctx.Value(parentRunKey{}).(string); agentSpec.Runtime.LongRunning && (isEval || helper) {
		// Someone waits for these, and they mean nothing without the one who does.
		agentSpec.Runtime.LongRunning = false
		agentSpec.Policies.Budgets.SandboxTimeoutSec = min(agentSpec.Policies.Budgets.SandboxTimeoutSec, int(maxCustomerTurn/time.Second))
	}
	limitCustomerTurn(&agentSpec)
	offerAppActions(ctx, &agentSpec)
	if parent, _ := ctx.Value(parentRunKey{}).(string); parent != "" {
		// A helper works for the run that asked it: where only the team answers that
		// run's approvals, only the team answers the helper's.
		// A parent that can't be read counts as one that keeps them for the team.
		if p, ok := s.getRun(parent); !ok || p.StaffApprovals {
			agentSpec.Policies.Approvals.Approvers = spec.ApproversStaff
		}
	}
	var user store.EndUser
	recorded := prompt
	if tr, ok := s.Store.GetThread(threadID); ok {
		user = tr.User()
	} else {
		recorded = "" // it fails, and nobody could find what a deleted user wrote
	}
	r := newRunRecord(runID, threadID, user, agentSpec, recorded)
	r.WebhookURL, r.IsEval, r.Environment = webhookURL, isEval, environmentOf(ctx)
	r.FromChannel, _ = ctx.Value(fromChannelKey{}).(bool)
	r.LongRunning = agentSpec.Runtime.LongRunning
	s.noteWork(ctx, &r, &agentSpec)
	r.StaffApprovals = agentSpec.StaffApprovals()
	s.noteKnowledge(&r, &agentSpec)
	rec := &r
	s.putRun(rec)

	var lr *longRun
	if r.LongRunning {
		lr = newLongRun(longRunRecord{
			RunID: runID, ThreadID: threadID, Agent: agentSpec, Prompt: prompt, WebhookURL: webhookURL,
			MessageID: chatMessageOf(ctx).ID, Environment: r.Environment,
		})
	}
	s.startRun(ctx, runID, threadID, agentSpec, prompt, webhookURL, lr)
	return rec
}

// askFor is how long a run that goes on tries to read what it needs.
var askFor = 15 * time.Minute

// startRun executes a run in the background. lr is set for a long-running one.
func (s *Server) startRun(ctx context.Context, runID, threadID string, agentSpec spec.AgentSpec, prompt, webhookURL string, lr *longRun) {
	free := s.reserveTurn(ctx, agentSpec)
	if lr != nil {
		ctx, lr.end = context.WithCancelCause(ctx)
		s.longRuns.Store(runID, lr)
	}
	ctx, done := s.beginRun(ctx, runID, runTenant(agentSpec), agentSpec.Metadata.ID)
	if lr != nil {
		if err := s.saveLongRun(lr); err != nil {
			log.Printf("run %s: it would not survive a restart: %v", runID, err)
		}
		if s.life.isDraining() && s.runPersistence() != nil {
			lr.end(errRunMoved) // it came too late for moveLongRuns
		}
	}
	go func() {
		defer done()
		defer free()
		if lr != nil {
			defer lr.begin()
		}
		defer s.longRuns.Delete(runID)
		s.executeRun(ctx, runID, threadID, agentSpec, prompt, webhookURL, lr)
	}()
}

// genericRunFailure is the error of a run whose worker reported run.failed
// without saying why.
const genericRunFailure = "run failed"

// maxHandoffBytes bounds how much of a thread a turn is given, about 25,000 tokens. It is
// part of the model's system prompt, so a thread that never ends, such as a direct message in
// Teams, would otherwise outgrow the model's context and fail every turn from then on.
const maxHandoffBytes = 100_000

// handoffLabelBytes is about what a worker adds to each message: "[assistant]: ".
const handoffLabelBytes = 16

// recentMessages returns the latest messages that fit in maxHandoffBytes, and how many came
// before them. The last message is always there, cut short if it has to be.
func recentMessages(all []protocol.CanonicalMessage) (recent []protocol.CanonicalMessage, omitted int) {
	from, size := len(all), 0
	for from > 0 && size+len(all[from-1].Content)+handoffLabelBytes <= maxHandoffBytes {
		from--
		size += len(all[from].Content) + handoffLabelBytes
	}
	if from == len(all) && from > 0 {
		last := all[from-1]
		last.Content = strings.ToValidUTF8(last.Content[:maxHandoffBytes-handoffLabelBytes], "") + "…"
		return []protocol.CanonicalMessage{last}, from - 1
	}
	return slices.Clone(all[from:]), from
}

func (s *Server) executeRun(ctx context.Context, runID, threadID string, agentSpec spec.AgentSpec, prompt, webhookURL string, lr *longRun) {
	// What an earlier instance did of this run is in its events.
	resumed := lr != nil && lr.rec.Begun
	endEarly := func() {
		if s.moved(ctx, runID) || !s.claimOutcome(runID) {
			return
		}
		said := ""
		if rec, ok := s.getRun(runID); ok && resumed {
			said = s.countEarlier(rec)
		}
		if s.stopped(ctx, runID) {
			// Stopped while it waited for the thread's earlier run.
			if said != "" {
				if err := s.Store.AppendThreadMessage(threadID, protocol.CanonicalMessage{
					Role: "assistant", Content: said, Harness: agentSpec.Runtime.Harness, Model: agentSpec.Runtime.Model,
				}); err != nil {
					log.Printf("run %s: saving the reply so far: %v", runID, err)
				}
			}
			rec, _ := s.finishRunRecord(runID, "cancelled", said, "", webhookURL)
			s.emitCancelled(rec, said)
			return
		}
		err := context.Cause(ctx)
		rec, _ := s.finishRunRecord(runID, "failed", "", err.Error(), webhookURL)
		s.emitFailed(rec, err)
	}
	if lr != nil && lr.after != nil {
		select {
		case <-lr.after:
		case <-ctx.Done():
		}
	}
	// It may have had the thread on an earlier instance, which didn't get to note the rest.
	goesOn := resumed || (lr != nil && lr.rec.Takeovers > 0 && s.hasThread(threadID, runID))
	unlock, err := s.lockThread(ctx, threadID, runID, goesOn)
	if err != nil {
		endEarly()
		return
	}
	defer unlock()
	var before []protocol.CanonicalEvent
	if lr != nil {
		s.takeThread(threadID, runID)
		lr.begin()
		if goesOn {
			if before, err = s.earlierEvents(ctx, threadID, runID); err != nil {
				endEarly()
				return
			}
			resumed = resumed || len(before) > 0
		}
	}

	tr, ok := s.Store.GetThread(threadID)
	if !ok {
		if s.claimOutcome(runID) {
			s.finishRunRecord(runID, "failed", "", "the thread was deleted", webhookURL)
		}
		return
	}

	emit := func(ev protocol.CanonicalEvent) {
		if ev.RunID == "" {
			ev.RunID = runID
		}
		if ev.ThreadID == "" {
			ev.ThreadID = threadID
		}
		if ev.AgentID == "" {
			ev.AgentID = agentSpec.Metadata.ID
		}
		if ev.Harness == "" {
			ev.Harness = agentSpec.Runtime.Harness
		}
		if ev.Model == "" {
			ev.Model = agentSpec.Runtime.Model
		}
		persisted := s.Store.AppendEvent(ev)
		s.Broker.Publish(persisted)
		if ev.Type == protocol.EventPullRequestOpened {
			s.workOpenedPull(persisted)
		}
	}

	// Build Portable Handoff Context whenever there is prior canonical history
	// (essential when switching models + native harnesses mid-thread!).
	history, historyErr := s.Store.ThreadMessages(threadID)
	var handoff *protocol.HandoffContext
	earlier := history[threadID]
	if len(before) > 0 {
		// The run began before, but what the thread held then wasn't noted. What it has
		// from this run's prompt on is the run itself.
		earlier = earlier[:promptIndex(earlier, prompt, before)]
	}
	recent, omitted := recentMessages(earlier)
	carried := len(recent)
	if carried > 0 {
		if omitted > 0 {
			note := fmt.Sprintf("(%d earlier messages in this thread are left out here.)", omitted)
			recent = append([]protocol.CanonicalMessage{{Role: "system", Content: note}}, recent...)
		}
		handoff = &protocol.HandoffContext{
			FromHarness: tr.LastHarness,
			Messages:    recent,
			Total:       carried + omitted,
		}
	}

	if lr != nil {
		if lr.rec.Begun {
			handoff, historyErr = lr.rec.Handoff, nil
		} else if historyErr == nil {
			lr.mu.Lock()
			lr.rec.Begun, lr.rec.Handoff = true, handoff
			lr.mu.Unlock()
			if err := s.saveLongRun(lr); err != nil {
				log.Printf("run %s: it would not survive a restart: %v", runID, err)
			}
		}
	}
	if len(before) == 0 {
		s.beginTurn(ctx, runID, threadID, agentSpec, prompt, tr.LastHarness, handoff, carried, emit)
	}

	runTenantID := runTenant(agentSpec)
	ctx = dataplane.WithAccount(dataplane.WithTenant(ctx, runTenantID), tr.AccountID)

	var tally runTally // what the run said and used
	var deferredCompleted *protocol.CanonicalEvent
	var workerErr string
	startedAt := time.Now()

	// The last events may come again: their cluster didn't learn that we have them.
	again := map[string]bool{}
	for i, ev := range before {
		if i >= len(before)-20 {
			again[eventPrint(ev)] = true
		}
		tally.add(ev)
		if ev.Type == protocol.EventUserMessage {
			id, _ := ev.Payload["messageId"].(string)
			text, _ := ev.Payload["text"].(string)
			lr.heard(id, text)
		}
	}
	began := time.Now() // also on an earlier instance
	if len(before) > 0 {
		began = before[0].Timestamp
	}
	// The work itself began before: what is asked of a new run doesn't apply any more.
	underway := slices.ContainsFunc(before, func(ev protocol.CanonicalEvent) bool {
		return ev.Type != protocol.EventRunStarted && ev.Type != protocol.EventHandoffApplied
	})
	// ask reads something that the run needs. One that is under way doesn't end because the
	// database is away for a moment.
	ask := func(read func() error, answers ...error) error {
		since := time.Now()
		for {
			err := read()
			if err == nil || !underway || time.Since(since) > askFor || ctx.Err() != nil ||
				slices.ContainsFunc(answers, func(a error) bool { return errors.Is(err, a) }) {
				return err
			}
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
			}
		}
	}
	userError := func() error {
		return ask(func() error { return s.userError(runTenantID, tr.User()) }, errUserDeleted, errAccountBudget)
	}

	// Remote (BYOC) planes deliver events on HTTP handler goroutines, which
	// can outlive DispatchRun; guard the run's accumulated state.
	// finished is set once the run's outcome is decided; events that arrive
	// later (a BYOC handler that was blocked on stateMu) are dropped so
	// nothing follows run.completed or run.failed.
	var stateMu sync.Mutex
	finished := false
	heard := false     // from the worker
	onBuiltIn := false // set before the worker starts
	onWorkerEvent := func(ev protocol.CanonicalEvent) {
		stateMu.Lock()
		defer stateMu.Unlock()
		if finished || again[eventPrint(ev)] {
			return
		}
		if ev.Type == protocol.EventRunResumed && onBuiltIn && len(before) > 0 && !heard {
			p := map[string]any{newServer: true}
			maps.Copy(p, ev.Payload)
			ev.Payload = p
		}
		heard = true
		// A customer's own cluster can send anything, and what it says goes into this
		// run's thread only, under an ID of ours.
		ev.ID, ev.Seq, ev.RunID, ev.ThreadID, ev.AgentID = "", 0, runID, threadID, agentSpec.Metadata.ID
		if ev.Type == protocol.EventUserMessage && lr != nil {
			id, _ := ev.Payload["messageId"].(string)
			text, _ := ev.Payload["text"].(string)
			if !lr.heard(id, text) {
				return // repeated
			}
			if err := s.Store.AppendThreadMessage(threadID, protocol.CanonicalMessage{Role: "user", Content: text}); err != nil {
				log.Printf("run %s: saving the user's message: %v", runID, err)
			}
		}
		// The worker's own failure message says what went wrong (missing key,
		// refused flag, provider error). Keep it and report one run.failed with
		// it, instead of a second, generic "exited with error" event. A
		// run.failed without a message still fails the run.
		if ev.Type == protocol.EventRunFailed {
			msg, _ := ev.Payload["error"].(string)
			if strings.TrimSpace(msg) == "" {
				msg = genericRunFailure
			}
			if workerErr == "" || workerErr == genericRunFailure {
				workerErr = msg
			}
			return
		}
		tally.add(ev)
		if ev.Type == protocol.EventRunCompleted {
			if t, ok := ev.Payload["finalText"].(string); ok && t != "" {
				tally.final = t
			}
			cp := ev
			deferredCompleted = &cp
			return
		}
		if ev.Type == protocol.EventPolicyBlocked || ev.Type == protocol.EventPolicyWarning {
			s.Governance.RecordAudit(enterprise.Principal{
				TenantID: runTenantID,
				Subject:  "agent:" + agentSpec.Metadata.ID,
				Role:     enterprise.RoleDeveloper,
			}, ev.Type, runID, ev.Payload)
		}
		// Avoid duplicating run.started if worker also emits it.
		if ev.Type == protocol.EventRunStarted {
			return
		}
		emit(ev)
	}

	effectiveSpec := s.applyWorkspaceGovernanceForTenant(runTenantID, agentSpec.Metadata.ID, agentSpec)

	targetCluster := effectiveSpec.Runtime.ClusterID
	if targetCluster != "" && targetCluster != "local" {
		// One that is under way there passed this, and is waited for when it is dispatched.
		if _, visible := s.Fleet.GetClusterForTenant(runTenantID, targetCluster); !visible && !underway {
			err = fmt.Errorf("cluster %q not found", targetCluster)
		}
	} else {
		err = s.hostTurnError(effectiveSpec)
	}
	if err == nil && historyErr != nil {
		// Without them the agent would answer as if the thread were new.
		log.Printf("run %s: reading the thread's messages: %v", runID, historyErr)
		err = errors.New("could not read the thread's earlier messages; try again")
	}
	if err == nil {
		err = s.longRunError(effectiveSpec, targetCluster == "" || targetCluster == "local")
	}
	var sandboxEnv *spec.SandboxEnvironment
	if lr != nil && underway {
		lr.mu.Lock()
		sandboxEnv = lr.rec.SandboxEnvironment
		lr.mu.Unlock()
	}
	if err == nil && sandboxEnv == nil {
		err = ask(func() (err error) {
			sandboxEnv, err = s.sandboxEnvironmentForRun(effectiveSpec, targetCluster == "" || targetCluster == "local")
			return err
		}, errEnvironmentRefused)
		if lr != nil && sandboxEnv != nil {
			lr.mu.Lock()
			lr.rec.SandboxEnvironment = sandboxEnv
			lr.mu.Unlock()
			if serr := s.saveLongRun(lr); serr != nil {
				log.Printf("run %s: saving its sandbox environment, which is tried again: %v", runID, serr)
			}
		}
	}
	var repos []spec.Repository
	if lr != nil && underway {
		lr.mu.Lock()
		repos = lr.rec.Repositories
		lr.mu.Unlock()
	}
	if err == nil && len(repos) == 0 {
		err = ask(func() (err error) {
			repos, err = s.repositoriesForRun(effectiveSpec, tr.Repositories, targetCluster == "" || targetCluster == "local")
			return err
		}, errRepositoriesRefused)
		if lr != nil && len(repos) > 0 {
			lr.mu.Lock()
			lr.rec.Repositories = repos
			lr.mu.Unlock()
			if serr := s.saveLongRun(lr); serr != nil {
				log.Printf("run %s: saving its repositories, which is tried again: %v", runID, serr)
			}
		}
	}
	if err == nil {
		// Checked here too for schedules, delegated runs and evals.
		if !underway {
			err = s.usageLimitError(runTenantID, targetCluster)
		} else if s.Governance.TenantClosed(runTenantID) {
			err = errOwnerDeleted
		}
	}
	if err == nil {
		err = userError()
	}
	// Read before the run waits or works: its workspace may be deleted meanwhile.
	runOrgID, _ := s.tenantLimits(runTenantID)
	if err == nil {
		release, slotErr := s.acquireTurn(ctx, runID, effectiveSpec)
		for underway && errors.Is(slotErr, errTurnSlotTimeout) && ctx.Err() == nil {
			release, slotErr = s.acquireTurn(ctx, runID, effectiveSpec)
		}
		if err = slotErr; err == nil {
			defer release()
			if !underway {
				// Others may have used up the month while this one waited for its turn.
				var done func()
				if done, err = s.admitRun(ctx, runTenantID, runOrgID, targetCluster); err == nil {
					defer done()
				}
			}
			if err == nil {
				err = userError()
			}
		}
	}
	onBuiltIn = targetCluster == "" || targetCluster == "local"
	ran := err == nil
	stopClock := func() (total, idle time.Duration) { return time.Since(startedAt), 0 }
	if ran {
		startedAt = time.Now()
		if len(before) == 0 {
			began = startedAt
		}
		parentRunID, _ := ctx.Value(parentRunKey{}).(string)
		stopClock = s.clock.start(runID, parentRunID, !onBuiltIn)
	}
	if err == nil {
		var closeFiles func()
		if err = ask(func() (err error) { closeFiles, err = s.openThreadFiles(ctx, threadID); return err }); err == nil {
			defer closeFiles()
		}
	}
	if err == nil {
		if lr != nil {
			if onBuiltIn {
				closeOpenRequests(before, emit) // its sandbox is gone; the next one asks again
			}
			bctx, over := context.WithCancel(ctx)
			defer over()
			lr.mu.Lock()
			lr.account = tr.AccountID
			lr.cost = func() float64 {
				stateMu.Lock()
				defer stateMu.Unlock()
				if finished {
					return 0 // it is recorded, or another instance counts it
				}
				return tally.cost(agentSpec.Runtime.Model)
			}
			lr.send = func(ctx context.Context, m protocol.UserMessage) error {
				if onBuiltIn {
					return s.DataPlane.SendMessage(runID, m.ID, m.Text)
				}
				return s.Fleet.SendMessage(ctx, targetCluster, runID, m)
			}
			lr.mu.Unlock()
			go s.watchBudget(bctx, lr, runTenantID, tr.AccountID)
		}
		if sandboxEnv != nil {
			ctx = dataplane.WithSandboxEnvironment(ctx, sandboxEnv)
		}
		if len(repos) > 0 {
			ctx = dataplane.WithRepositories(ctx, repos)
			if len(agentSpec.Tools.BuiltIn.Collections) > 0 {
				s.updateRun(runID, func(r *RunRecord) {
					r.Repositories = nil
					for _, repo := range repos {
						r.Repositories = append(r.Repositories, repo.URL)
					}
				})
			}
			if onBuiltIn {
				s.gitRuns.Store(runID, gitRun{runTenantID, repos})
				defer s.gitRuns.Delete(runID)
			}
		}
		engine, workerProxyURL, onVertex, vertexErr := s.Fleet.VertexDriver(targetCluster)
		if onVertex && vertexErr != nil {
			err = vertexErr
		} else if onVertex && s.DataPlane != nil {
			err = s.DataPlane.WithDriver(engine, workerProxyURL).RunTurn(ctx, runID, threadID, tr.EndUserID, effectiveSpec, prompt, handoff, onWorkerEvent)
		} else if (targetCluster != "" && targetCluster != "local") || s.DataPlane == nil {
			cmd := fleet.DispatchRunCommand{
				RunID:              runID,
				ThreadID:           threadID,
				EndUserID:          tr.EndUserID,
				AccountID:          tr.AccountID,
				Agent:              effectiveSpec,
				SandboxEnvironment: sandboxEnv,
				Repositories:       repos,
				Prompt:             prompt,
				Handoff:            handoff,
				Resume:             len(before) > 0,
			}
			if lr != nil {
				cmd.Said, cmd.Plane = lr.messages, lr.rec.Plane
				cmd.Owns = func() bool { return s.ownsRun(runID) }
				cmd.Held = func(plane string) { s.setPlane(lr, plane) }
			}
			err = s.Fleet.DispatchRun(ctx, targetCluster, cmd, onWorkerEvent)
		} else {
			if len(before) > 0 {
				ctx = dataplane.WithEarlier(ctx, lr.messages())
			}
			err = s.DataPlane.RunTurn(ctx, runID, threadID, tr.EndUserID, effectiveSpec, prompt, handoff, onWorkerEvent)
		}
	}

	duration, idle := stopClock()
	if len(before) > 0 {
		took, waited := timesOf(before, onBuiltIn) // on earlier instances
		duration, idle = duration+took, idle+waited
	}

	stateMu.Lock()
	defer stateMu.Unlock()
	finished = true
	if (err != nil || workerErr != "") && s.moved(ctx, runID) {
		return
	}
	if cause := context.Cause(ctx); err != nil && errors.Is(cause, errOverBudget) {
		err, workerErr = cause, ""
	}
	if !s.claimOutcome(runID) {
		return // another instance took this one for dead and recorded the turn as failed
	}
	if (err != nil || workerErr != "") && errors.Is(context.Cause(ctx), errTurnInterrupted) {
		err, workerErr = errTurnInterrupted, ""
	}
	if (err != nil || workerErr != "") && errors.Is(context.Cause(ctx), errOwnerDeleted) {
		err, workerErr = errOwnerDeleted, ""
	}
	cost := tally.cost(agentSpec.Runtime.Model)
	if (err != nil || workerErr != "") && s.stopped(ctx, runID) {
		// Someone stopped the run. What the agent had written stays in the thread, so the
		// next message continues from what the person saw.
		partial := tally.reply()
		if partial != "" {
			if err := s.Store.AppendThreadMessage(threadID, protocol.CanonicalMessage{
				Role: "assistant", Content: partial, Harness: agentSpec.Runtime.Harness, Model: agentSpec.Runtime.Model,
			}); err != nil {
				log.Printf("run %s: saving the reply so far: %v", runID, err)
			}
		}
		if tally.in > 0 || tally.out > 0 || (ran && runOrgID != "" && (onBuiltIn || heard)) {
			s.Governance.RecordUsage(enterprise.UsageRecord{
				RunID: runID, TenantID: runTenant(agentSpec), AgentID: agentSpec.Metadata.ID,
				Harness: agentSpec.Runtime.Harness, Model: agentSpec.Runtime.Model, ClusterID: targetCluster,
				InputTokens: tally.in, OutputTokens: tally.out, EstimatedCostUSD: cost, DurationMs: duration.Milliseconds(), IdleMs: idle.Milliseconds(),
				OrgID: runOrgID, AccountID: tr.AccountID,
			})
		}
		s.setRunUsage(runID, tally.in, tally.out, time.Since(began).Milliseconds(), cost)
		s.finishRunRecord(runID, "cancelled", partial, "", webhookURL)
		emit(protocol.CanonicalEvent{Type: protocol.EventRunCancelled, Payload: map[string]any{"finalText": partial}})
		return
	}
	if err != nil || workerErr != "" {
		msg := workerErr
		hintSrc := workerErr
		if err != nil {
			hintSrc += " " + err.Error()
		}
		if msg == "" {
			msg = err.Error()
		}
		payload := map[string]any{"error": msg}
		if hint := runFailureHint(agentSpec.Runtime.Harness, hintSrc); hint != "" {
			payload["hint"] = hint
		}
		if tally.in > 0 || tally.out > 0 || (ran && runOrgID != "" && (onBuiltIn || heard)) {
			// Failed runs still spent tokens: count them toward usage and budgets. A
			// customer's counts without any too: it used the shared cluster's time, or
			// their own cluster ran it and said nothing of tokens.
			s.Governance.RecordUsage(enterprise.UsageRecord{
				RunID: runID, TenantID: runTenant(agentSpec), AgentID: agentSpec.Metadata.ID,
				Harness: agentSpec.Runtime.Harness, Model: agentSpec.Runtime.Model, ClusterID: targetCluster,
				InputTokens: tally.in, OutputTokens: tally.out, EstimatedCostUSD: cost, DurationMs: duration.Milliseconds(), IdleMs: idle.Milliseconds(),
				OrgID: runOrgID, AccountID: tr.AccountID,
			})
		}
		s.setRunUsage(runID, tally.in, tally.out, time.Since(began).Milliseconds(), cost)
		s.finishRunRecord(runID, "failed", "", msg, webhookURL)
		emit(protocol.CanonicalEvent{
			Type:    protocol.EventRunFailed,
			Payload: payload,
		})
		return
	}

	assistantText := tally.reply()
	if assistantText != "" {
		if err := s.Store.AppendThreadMessage(threadID, protocol.CanonicalMessage{
			Role:    "assistant",
			Content: assistantText,
			Harness: agentSpec.Runtime.Harness,
			Model:   agentSpec.Runtime.Model,
		}); err != nil {
			log.Printf("run %s: saving the reply: %v", runID, err)
		}
	}
	usageTenant := defaultTenant
	if agentSpec.Metadata.Labels != nil && agentSpec.Metadata.Labels["tenantId"] != "" {
		usageTenant = agentSpec.Metadata.Labels["tenantId"]
	}
	s.Governance.RecordUsage(enterprise.UsageRecord{
		RunID:            runID,
		TenantID:         usageTenant,
		AgentID:          agentSpec.Metadata.ID,
		Harness:          agentSpec.Runtime.Harness,
		Model:            agentSpec.Runtime.Model,
		ClusterID:        targetCluster,
		InputTokens:      tally.in,
		OutputTokens:     tally.out,
		EstimatedCostUSD: cost,
		DurationMs:       duration.Milliseconds(),
		IdleMs:           idle.Milliseconds(),
		OrgID:            runOrgID,
		AccountID:        tr.AccountID,
	})
	s.setRunUsage(runID, tally.in, tally.out, time.Since(began).Milliseconds(), cost)
	s.finishRunRecord(runID, "completed", assistantText, "", webhookURL)
	// The reply is kept in this event, so there always is one and it always has the text.
	completed := protocol.CanonicalEvent{Type: protocol.EventRunCompleted}
	if deferredCompleted != nil {
		completed = *deferredCompleted
	}
	completed.Harness, completed.Model = agentSpec.Runtime.Harness, agentSpec.Runtime.Model
	completed.Payload = maps.Clone(completed.Payload)
	if completed.Payload == nil {
		completed.Payload = map[string]any{}
	}
	completed.Payload["finalText"] = assistantText
	emit(completed)
}

// beginTurn records the user's message and tells the thread that the turn started.
func (s *Server) beginTurn(ctx context.Context, runID, threadID string, agentSpec spec.AgentSpec, prompt, lastHarness string, handoff *protocol.HandoffContext, carried int, emit func(protocol.CanonicalEvent)) {
	// Persist user message in canonical thread log.
	if err := s.Store.AppendThreadMessage(threadID, protocol.CanonicalMessage{
		Role:    "user",
		Content: prompt,
	}); err != nil {
		log.Printf("run %s: saving the user's message: %v", runID, err)
	}

	started := map[string]any{
		"prompt":      prompt,
		"harness":     agentSpec.Runtime.Harness,
		"model":       agentSpec.Runtime.Model,
		"fromHarness": lastHarness,
		"switched":    lastHarness != "" && lastHarness != agentSpec.Runtime.Harness,
	}
	if id := chatMessageOf(ctx).ID; id != "" {
		started["messageId"] = id
	}
	emit(protocol.CanonicalEvent{Type: protocol.EventRunStarted, Payload: started})

	if handoff != nil && lastHarness != "" && lastHarness != agentSpec.Runtime.Harness {
		emit(protocol.CanonicalEvent{
			Type: protocol.EventHandoffApplied,
			Payload: map[string]any{
				"fromHarness":  lastHarness,
				"toHarness":    agentSpec.Runtime.Harness,
				"messageCount": carried,
			},
		})
	}
}

func (s *Server) setRunUsage(runID string, inTok, outTok, durMs int64, costUSD float64) {
	s.updateRun(runID, func(rec *RunRecord) {
		rec.InputTokens = inTok
		rec.OutputTokens = outTok
		rec.DurationMs = durMs
		rec.CostUSD = costUSD
	})
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func (s *Server) finishRunRecord(runID, status, finalText, errMsg, webhookURL string) (RunRecord, bool) {
	snapshot, ok := s.updateRun(runID, func(rec *RunRecord) {
		rec.Status = status
		rec.FinalText = finalText
		rec.Error = errMsg
		rec.UpdatedAt = time.Now().UTC()
	})

	if webhookURL != "" && ok {
		s.inBackground(func() {
			b, _ := json.Marshal(snapshot)
			resp, err := s.webhookClient().Post(webhookURL, "application/json", bytes.NewReader(b))
			if err != nil {
				log.Printf("run %s: webhook delivery failed: %v", snapshot.ID, err)
				return
			}
			resp.Body.Close()
		})
	}
	if ok && snapshot.WorkID != "" {
		s.inBackground(func() { s.workRunEnded(snapshot) })
	}
	// Eval runs are internal: they never page webhook subscribers.
	if ok && !snapshot.IsEval {
		event := enterprise.WebhookRunCompleted
		switch status {
		case "failed":
			event = enterprise.WebhookRunFailed
		case "cancelled":
			event = enterprise.WebhookRunCancelled
		}
		s.emitWebhook(event, snapshot.TenantID, runWebhookData(snapshot))
	}
	if ok && s.OTel != nil {
		s.inBackground(func() { s.exportRunTrace(snapshot) })
	}
	if ok {
		s.queueRunTrace(snapshot)
	}
	return snapshot, ok
}

func (s *Server) handleRunAction(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/runs/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	// GET /v1/runs/{runId}
	if len(parts) == 1 && parts[0] != "" && r.Method == http.MethodGet {
		rec, ok := s.authorizeRun(w, r, parts[0], enterprise.RoleViewer)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, runFor(r, rec))
		return
	}
	// GET /v1/runs/{runId}/events
	if len(parts) == 2 && parts[1] == "events" && r.Method == http.MethodGet {
		rec, ok := s.authorizeRun(w, r, parts[0], enterprise.RoleViewer)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"events": s.Store.ListRunEvents(rec.ThreadID, rec.ID)})
		return
	}
	// POST /v1/runs/{runId}/approvals/{callId}
	if len(parts) == 3 && parts[1] == "approvals" && r.Method == http.MethodPost {
		runID, callID := parts[0], parts[2]
		rec, ok := s.authorizeRun(w, r, runID, enterprise.RoleDeveloper)
		if !ok {
			return
		}
		var body struct {
			Approved     bool           `json:"approved"`
			Reason       string         `json:"reason"`
			EditedArgs   map[string]any `json:"editedArgs,omitempty"`
			ModifiedArgs map[string]any `json:"modifiedArgs,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if body.EditedArgs == nil && body.ModifiedArgs != nil {
			body.EditedArgs = body.ModifiedArgs
		}
		// The person the agent works for doesn't answer for the team.
		if rec.StaffApprovals && endUserToken(r, false) != "" {
			writeErrCode(w, http.StatusForbidden, codeStaffApproval, "only the workspace's team can answer this approval")
			return
		}
		if channels.ReservedApprovalReason(body.Reason) {
			writeErr(w, http.StatusBadRequest, "reason: this wording is kept for answers given in Slack; word it another way")
			return
		}
		if err := s.Broker.ResolveApprovalWithEdits(runID, callID, body.Approved, body.Reason, body.EditedArgs); err != nil {
			writeErr(w, http.StatusNotFound, err.Error())
			return
		}
		s.approvalReadings.Delete(tenantOfRun(rec))
		actor := enterprise.Principal{TenantID: rec.TenantID, Subject: "end-user:" + rec.EndUserID}
		if p, ok := s.Governance.Authenticate(r); ok && endUserToken(r, false) == "" {
			actor = p
			if !s.isOperator(p) && rec.TenantID != "" {
				actor.TenantID = rec.TenantID // the workspace they acted in, not their home
			}
		}
		auditDetails := map[string]any{
			"approved": body.Approved,
			"reason":   body.Reason,
		}
		if body.EditedArgs != nil {
			auditDetails["editedArgs"] = body.EditedArgs
		}
		s.Governance.RecordAudit(actor, "approval.resolved", runID+"/"+callID, auditDetails)
		writeJSON(w, http.StatusOK, map[string]any{"status": "resolved", "approved": body.Approved, "edited": body.EditedArgs != nil})
		return
	}
	// POST /v1/runs/{runId}/cancel
	if len(parts) == 2 && parts[1] == "cancel" && r.Method == http.MethodPost {
		s.handleRunCancel(w, r, parts[0])
		return
	}
	// POST /v1/runs/{runId}/messages
	if len(parts) == 2 && parts[1] == "messages" && r.Method == http.MethodPost {
		s.handleRunMessage(w, r, parts[0])
		return
	}
	// POST /v1/runs/{runId}/actions/{callId}
	if len(parts) == 3 && parts[1] == "actions" && r.Method == http.MethodPost {
		s.handleActionResult(w, r, parts[0], parts[2])
		return
	}
	writeErr(w, http.StatusNotFound, "unknown run route")
}

// oauthProviderView is an OAuth app as the API lists it.
type oauthProviderView struct {
	vault.ProviderConfig
	// Shared is set on an app of the home workspace that this workspace may use.
	Shared bool `json:"shared,omitempty"`
}

// handleOAuthProviders serves GET and POST /v1/oauth/providers, the OAuth apps of the
// selected workspace.
func (s *Server) handleOAuthProviders(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		p, ok := s.authorize(w, r, enterprise.RoleViewer)
		if !ok {
			return
		}
		ws := s.ownTenant(p)
		list, err := s.Vault.ListProvidersFor(ws)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "listing OAuth providers: "+err.Error())
			return
		}
		out := make([]oauthProviderView, 0, len(list))
		for _, cfg := range list {
			out = append(out, oauthProviderView{ProviderConfig: cfg, Shared: ws != defaultTenant && cfg.Workspace == ""})
		}
		writeJSON(w, http.StatusOK, map[string]any{"providers": out, "callbackUrl": s.Vault.CallbackURL(ws)})
	case http.MethodPost:
		p, ok := s.authorize(w, r, enterprise.RoleAdmin)
		if !ok {
			return
		}
		var cfg vault.ProviderConfig
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&cfg); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		cfg.Name = strings.TrimSpace(cfg.Name)
		if err := s.Vault.RegisterProviderFor(s.ownTenant(p), cfg); errors.Is(err, vault.ErrInvalidProvider) {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		} else if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.Governance.RecordAudit(p, "oauth_provider.registered", cfg.Name, nil)
		writeJSON(w, http.StatusCreated, map[string]any{"status": "registered", "name": cfg.Name})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handleOAuthCallback serves /v1/oauth/callback for shared OAuth apps and
// /v1/oauth/workspaces/{workspace}/callback for a workspace's own.
func (s *Server) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	code := r.URL.Query().Get("code")
	if refused := r.URL.Query().Get("error"); refused != "" && code == "" {
		// Usually the user said no. The sign-in stays open, so its link works again.
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `<!doctype html>
<html>
<head><title>Not connected</title></head>
<body style="font-family: system-ui, sans-serif; padding: 2rem; text-align: center;">
  <h2>Your account wasn't connected</h2>
  <p>The provider answered <code>%s</code>. To try again, close this window and choose Connect in the chat.</p>
</body>
</html>`, html.EscapeString(refused))
		return
	}
	provider, scopedUser, err := s.Vault.ExchangeCallback(r.Context(), r.PathValue("workspace"), state, code, s.connectSecret(r, state))
	if errors.Is(err, vault.ErrOtherBrowser) {
		authorizeError(w, http.StatusForbidden, "This sign-in wasn't started in this browser, or that took over an hour, so no account was connected. Go back to where you started and connect again.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.setConnectCookie(w, r, state, "", -1)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = fmt.Fprint(w, connectedPage(provider, scopedUser))
}

// handleUser serves DELETE /v1/users/{id}, GET /v1/users/{id}/connections and
// DELETE /v1/users/{id}/connections/{provider}. ?accountId= names the customer account of
// a user who has one.
func (s *Server) handleUser(w http.ResponseWriter, r *http.Request) {
	parts, valid := pathParts(r, "/v1/users/")
	if valid && len(parts) == 1 && r.Method == http.MethodDelete {
		p, ws, ok := s.authorizeSelected(w, r, enterprise.RoleDeveloper)
		if !ok {
			return
		}
		p.TenantID = s.settingsTenant(ws)
		u := store.EndUser{AccountID: r.URL.Query().Get("accountId"), ID: parts[0]}
		// An empty accountId is a mistake: without one, this is another user.
		if u.AccountID != "" || r.URL.Query().Has("accountId") {
			if err := enterprise.CheckAccountID(u.AccountID); err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		s.serveUserDeletion(w, r, p, u)
		return
	}
	if !valid || len(parts) < 2 || parts[1] != "connections" {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	userID := parts[0]
	// An end user may manage only their own connections; otherwise a developer of the
	// workspace the end user belongs to. The same id in two workspaces is two people.
	tenant, account := defaultTenant, r.URL.Query().Get("accountId")
	if tok := endUserToken(r, false); tok != "" {
		claims, ok := s.endUser(w, tok)
		if !ok {
			return
		}
		account = claims.Account
		if claims.Sub != userID {
			writeErr(w, http.StatusForbidden, "end-user JWT is for a different user")
			return
		}
		if tenant, ok = s.agentsTenant(claims.AgentIDs); !ok {
			writeErr(w, http.StatusForbidden, "end-user JWT names no workspace: its agents were deleted or belong to different workspaces")
			return
		}
	} else {
		p, ok := s.authorize(w, r, enterprise.RoleDeveloper)
		if !ok {
			return
		}
		if !s.isOperator(p) {
			tenant = p.TenantID
		}
	}
	scoped := mcpproxy.ScopedEndUser(tenant, account, userID)
	if len(parts) == 2 && r.Method == http.MethodGet {
		conns := s.Vault.ListConnections(scoped)
		for i := range conns {
			conns[i].EndUserID = userID
		}
		writeJSON(w, http.StatusOK, map[string]any{"connections": conns})
		return
	}
	if len(parts) == 3 && r.Method == http.MethodDelete {
		if err := s.Vault.DeleteConnection(scoped, parts[2]); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "disconnected"})
		return
	}
	writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
}

// agentsTenant returns the workspace that all of agentIDs belong to. No agents means
// the default workspace, whose operators alone can mint such tokens. Agents deleted
// since don't count, unless all of them are.
func (s *Server) agentsTenant(agentIDs []string) (string, bool) {
	if len(agentIDs) == 0 {
		return defaultTenant, true
	}
	tenant := ""
	for _, id := range agentIDs {
		rec, found := s.Store.GetAgent(id)
		if !found {
			continue
		}
		t := agentTenant(rec)
		if tenant != "" && t != tenant {
			return "", false
		}
		tenant = t
	}
	return tenant, tenant != ""
}

func (s *Server) handleEndUserToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		EndUserID   string   `json:"endUserId"`
		AccountID   string   `json:"accountId,omitempty"` // the user's customer account
		AgentIDs    []string `json:"agentIds,omitempty"`
		Environment string   `json:"environment,omitempty"` // prod (default) | dev
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.EndUserID == "" {
		writeErr(w, http.StatusBadRequest, "endUserId is required")
		return
	}
	// Minting needs a developer of a tenant that can see every agent in the token.
	// A token with no agentIds reaches every agent, so only the operator workspace may mint one.
	p, ok := s.authorize(w, r, enterprise.RoleDeveloper)
	if !ok {
		return
	}
	if len(body.AgentIDs) == 0 && !s.isOperator(p) {
		writeErr(w, http.StatusBadRequest, "agentIds is required for this tenant")
		return
	}
	for _, aid := range body.AgentIDs {
		rec, found := s.Store.GetAgent(aid)
		if !found || !s.canSeeTenant(p, agentTenant(rec)) {
			writeErr(w, http.StatusNotFound, "agent not found: "+aid)
			return
		}
	}
	// An end user belongs to one workspace, which decides whose connections they see.
	tenant, ok := s.agentsTenant(body.AgentIDs)
	if !ok {
		writeErr(w, http.StatusBadRequest, "agentIds must all belong to the same workspace")
		return
	}
	env := body.Environment
	if env == "" {
		env = "prod"
	}
	if !store.ValidEnvironment(env) {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("unknown environment %q (expected one of %s)", env, strings.Join(store.Environments, ", ")))
		return
	}
	if _, ok := s.namedUser(w, tenant, body.AccountID, body.EndUserID); !ok {
		return
	}
	now := time.Now()
	claims := map[string]any{
		"sub":      body.EndUserID,
		"agentIds": body.AgentIDs,
		"env":      env,
		"tenantId": tenant,
		// With microseconds, to tell it from a token of before the user was deleted.
		"iat": float64(now.UnixMicro()) / 1e6,
		"exp": now.Add(endUserTokenLife).Unix(),
	}
	if body.AccountID != "" {
		claims["accountId"] = body.AccountID
	}
	token := s.signJWT(claims)
	writeJSON(w, http.StatusOK, map[string]any{"token": token, "expiresIn": 3600, "environment": env})
}

func (s *Server) handleMemory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleDeveloper)
	if !ok {
		return
	}
	scope := strings.TrimSpace(r.URL.Query().Get("scope"))
	query := r.URL.Query().Get("query")
	tenantPrefix := ""
	if !s.isOperator(p) {
		tenantPrefix = "tenant:" + s.ownTenant(p) + ":"
		switch {
		case scope == "":
			// Filter after search to this tenant's prefix only.
		case strings.HasPrefix(scope, tenantPrefix):
			// Already scoped to this tenant.
		case strings.HasPrefix(scope, "user:"), strings.HasPrefix(scope, "account:"):
			scope = tenantPrefix + scope
		default:
			writeErr(w, http.StatusForbidden, "memory scope does not belong to this workspace")
			return
		}
	}
	if tenantPrefix == "" && strings.HasPrefix(scope, "account:") {
		scope = "tenant:" + defaultTenant + ":" + scope
	}
	entries, err := s.Store.SearchMemory(scope, query)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if tenantPrefix != "" {
		filtered := make([]mcpproxy.MemoryEntry, 0, len(entries))
		for _, e := range entries {
			if strings.HasPrefix(e.Scope, tenantPrefix) {
				filtered = append(filtered, e)
			}
		}
		entries = filtered
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

func (s *Server) handleFleetClusterAction(w http.ResponseWriter, r *http.Request) {
	// GET    /v1/fleet/clusters/{clusterId}/stream
	// DELETE /v1/fleet/clusters/{clusterId}
	// POST   /v1/fleet/clusters/{clusterId}/drain
	// POST   /v1/fleet/clusters/{clusterId}/rotate-token
	rest := strings.TrimPrefix(r.URL.Path, "/v1/fleet/clusters/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 2 && parts[1] == "stream" && r.Method == http.MethodGet {
		s.Fleet.HandleClusterStream(w, r, parts[0])
		return
	}
	if len(parts) >= 1 && parts[0] != "" && s.handleFleetClusterLifecycleAction(w, r, parts) {
		return
	}
	writeErr(w, http.StatusNotFound, "unknown fleet cluster route")
}

func (s *Server) handleFleetRunAction(w http.ResponseWriter, r *http.Request) {
	// POST /v1/fleet/runs/{runId}/events | done
	rest := strings.TrimPrefix(r.URL.Path, "/v1/fleet/runs/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 2 && r.Method == http.MethodPost {
		switch parts[1] {
		case "events":
			s.Fleet.HandleRunEvent(w, r, parts[0])
			return
		case "done":
			s.Fleet.HandleRunDone(w, r, parts[0])
			return
		}
	}
	writeErr(w, http.StatusNotFound, "unknown fleet run route")
}

func (s *Server) handleFleetBroker(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	action := strings.TrimPrefix(r.URL.Path, "/v1/fleet/broker/")
	s.Fleet.HandleBroker(w, r, action)
}

func (s *Server) handleMeteringSummary(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, s.Governance.MeteringSummaryOf(s.tenantFilter(p), r.URL.Query().Get("accountId")))
}

func (s *Server) signJWT(claims map[string]any) string { return signHS256(s.JWTSecret, claims) }

func signHS256(secret []byte, claims map[string]any) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	plBytes, _ := json.Marshal(claims)
	pl := base64.RawURLEncoding.EncodeToString(plBytes)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(hdr + "." + pl))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return hdr + "." + pl + "." + sig
}

func writeSSE(w http.ResponseWriter, ev protocol.CanonicalEvent) {
	b, _ := json.Marshal(ev)
	_, _ = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Type, string(b))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Codes of the errors an app that embeds an agent may want to tell apart. They are part
// of the API: see docs/openapi.yaml.
const (
	codeTokenInvalid   = "token_invalid"    // expired, or not signed by this server
	codeRunLimit       = "run_limit"        // the end user's or their account's limit, by "scope"; see Retry-After
	codeBudgetReached  = "budget_reached"   // the workspace's or the account's monthly budget, by "scope"
	codeBusy           = "busy"             // too many turns wait, or a restart; see Retry-After
	codeNotDeployed    = "not_deployed"     // no version in this environment
	codeAgentArchived  = "agent_archived"   // the agent takes no messages
	codeNotFound       = "not_found"        // no such thread, or not this user's
	codeActionAnswered = "action_answered"  // the app action no longer waits
	codeRunEnded       = "run_ended"        // the run takes no more messages
	codeNotLongRunning = "not_long_running" // the agent can't take messages while it works
	codeStaffApproval  = "staff_approval"   // only the workspace's team answers this approval
)

func writeErrCode(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": msg, "code": code})
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

// limitCode marks an error about a limit of the whole organization, so that Studio can
// tell it from a workspace's own budget and point to the account page.
const limitCode = "organization_limit"

func writeLimitErr(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]any{"error": err.Error(), "code": limitCode})
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, Last-Event-ID, X-Yaaf-API-Key, X-Yaaf-Cluster-Token, X-Yaaf-Release-Note, X-Yaaf-Workspace, MCP-Protocol-Version, Mcp-Session-Id, Mcp-Method, Mcp-Name")
		w.Header().Set("Access-Control-Expose-Headers", "WWW-Authenticate, Mcp-Session-Id, Retry-After")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func newRandID(prefix string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}

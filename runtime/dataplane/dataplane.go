package dataplane

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/drivers"
	"github.com/kimayatech/yaaf/runtime/filesync"
	"github.com/kimayatech/yaaf/runtime/gitproxy"
	"github.com/kimayatech/yaaf/runtime/llmproxy"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/runtime/sandboxtools"
	"github.com/kimayatech/yaaf/runtime/workspace"
	"github.com/kimayatech/yaaf/spec"
)

type tenantCtxKey struct{}

// WithTenant attaches the active tenant/workspace ID to ctx so model provider
// resolution and host-credential checks stay strictly isolated per tenant.
func WithTenant(ctx context.Context, tenantID string) context.Context {
	return context.WithValue(ctx, tenantCtxKey{}, strings.TrimSpace(tenantID))
}

type accountKey struct{}

// WithAccount attaches the customer account that the run's end user belongs to.
func WithAccount(ctx context.Context, accountID string) context.Context {
	return context.WithValue(ctx, accountKey{}, accountID)
}

func accountOf(ctx context.Context) string {
	id, _ := ctx.Value(accountKey{}).(string)
	return id
}

// TenantFromContext returns the tenant ID attached by WithTenant, or "" if unset.
func TenantFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(tenantCtxKey{}).(string)
	return strings.TrimSpace(v)
}

func isDefaultTenantCtx(ctx context.Context) bool {
	t := TenantFromContext(ctx)
	return t == "" || t == "default"
}

// ModelProviderResolver dynamically resolves workspace-configured LLM provider endpoints and
// Vault-decrypted API keys (e.g. "anthropic", "openai", "pi", "google") strictly inside the
// Go runtime—never passed into sandboxed worker environments.
type ModelProviderResolver interface {
	ResolveModelProvider(ctx context.Context, provider string) (baseURL string, apiKey string, ok bool)
}

// Config configures the Apache 2.0 Agent/Data Plane runtime.
type Config struct {
	DataDir               string
	RepoRoot              string
	DriverMode            string // "process" | "docker" | "gke-gvisor" | "kubernetes" | "bedrock-agentcore" | "vertex-agent-engine" | "azure-foundry"
	GKEConfig             drivers.GKEgVisorConfig
	HyperscalerCfg        drivers.HyperscalerConfig
	ObjectStore           workspace.ObjectStore
	ProviderEnv           map[string]string
	MemoryStore           mcpproxy.MemoryStore
	AuthBroker            mcpproxy.AuthBroker
	SecretBroker          mcpproxy.SecretBroker
	ApprovalBroker        mcpproxy.ApprovalBroker
	DelegationBroker      mcpproxy.DelegationBroker
	RepositoryBroker      gitproxy.Broker // finds the credentials for Git hosts
	ModelProviderResolver ModelProviderResolver
	// ProxyListenHost is the interface the MCP and LLM proxies bind. It defaults to
	// YAAF_PROXY_LISTEN_HOST, else 127.0.0.1 for the process driver and 0.0.0.0 for
	// the docker and gke-gvisor drivers, whose sandboxes reach the proxies over the
	// network. Every proxy request needs a per-run session token.
	ProxyListenHost string
	// AllowPrivateProviderOverrides lets an agent's runtime.providerBaseUrl
	// reach loopback, private and link-local addresses. Off by default (also
	// enabled by YAAF_ALLOW_PRIVATE_PROVIDER_URLS=1): an agent spec must not
	// make the LLM proxy call internal services or the cloud metadata server.
	// Endpoints the operator configures (ProviderEnv, Studio model providers)
	// are never restricted, so a local Ollama or simulator keeps working.
	AllowPrivateProviderOverrides bool
	// LLMProxyPort and MCPProxyPort are the TCP ports the LLM and MCP proxies
	// bind. Zero means YAAF_LLM_PROXY_PORT / YAAF_MCP_PROXY_PORT, else fixed
	// ports for the gke-gvisor driver (drivers.DefaultSandboxLLMProxyPort and
	// DefaultSandboxMCPProxyPort), whose sandbox NetworkPolicy admits only
	// those, and ports chosen at startup for every other driver.
	LLMProxyPort int
	MCPProxyPort int
}

// AgentPlane orchestrates sandbox execution, workspace snapshotting,
// the zero-secret Credential/MCP Proxy, and the zero-secret LLM Proxy.
type AgentPlane struct {
	wsMgr         *workspace.Manager
	mcpProxy      *mcpproxy.Proxy
	llmProxy      *llmproxy.Proxy
	driver        drivers.RuntimeDriver
	longMu        sync.Mutex
	longRuns      map[string]turn // long-running runs in progress, by id
	providerEnv   map[string]string
	modelResolver ModelProviderResolver
	// allowPrivateOverrides: see Config.AllowPrivateProviderOverrides.
	allowPrivateOverrides bool
	// workerProxyURL: see drivers.HyperscalerConfig.WorkerProxyURL.
	workerProxyURL string
	// tenantDriver is set on a view from WithDriver, which runs a workspace's own
	// cluster rather than the one the operator shares with customers.
	tenantDriver bool
	shared       *sharing
	envs         *environments
	git          *gitproxy.Proxy
	gitBroker    gitproxy.Broker

	reachMu    sync.Mutex
	reachCache map[string]reachEntry
}

func New(cfg Config) (*AgentPlane, error) {
	if cfg.DriverMode == "kubernetes" {
		// The same sandbox pods, without requiring gVisor on the cluster.
		cfg.DriverMode = "gke-gvisor"
		if cfg.GKEConfig.RuntimeClass == "" && os.Getenv("YAAF_SANDBOX_RUNTIME_CLASS") == "" {
			cfg.GKEConfig.RuntimeClass = "none"
		}
	}
	if cfg.DriverMode == "vertex-agent-engine" {
		var err error
		if cfg.HyperscalerCfg, err = vertexAgentEngineConfig(cfg.HyperscalerCfg); err != nil {
			return nil, err
		}
	}
	wsMgr, err := workspace.NewManagerWithStore(cfg.DataDir, cfg.ObjectStore)
	if err != nil {
		return nil, err
	}
	proxy := mcpproxy.New(cfg.MemoryStore, cfg.AuthBroker, cfg.ApprovalBroker)
	if cfg.SecretBroker != nil {
		proxy.SetSecretBroker(cfg.SecretBroker)
	}
	if cfg.DelegationBroker != nil {
		proxy.SetDelegationBroker(cfg.DelegationBroker)
	}
	if wb, ok := cfg.ApprovalBroker.(mcpproxy.WorkBroker); ok { // a connected cluster's
		proxy.SetWorkBroker(wb)
	}
	listenHost := proxyListenHost(cfg)
	envs, err := newEnvironments(cfg.DataDir, listenHost)
	if err != nil {
		return nil, err
	}
	git := gitproxy.New(envTrue("YAAF_ALLOW_PRIVATE_EGRESS"))
	proxy.Egress, proxy.Archive, proxy.Git, proxy.Web = envs.egress, envs, git, envs.egress
	llmPort, mcpPort, err := proxyPorts(cfg)
	if err != nil {
		return nil, err
	}
	mcpURL, err := proxy.Start(net.JoinHostPort(listenHost, strconv.Itoa(mcpPort)))
	if err != nil {
		return nil, fmt.Errorf("start mcp proxy: %w", err)
	}

	lp := llmproxy.New()
	llmURL, err := lp.Start(net.JoinHostPort(listenHost, strconv.Itoa(llmPort)))
	if err != nil {
		_ = proxy.Close(context.Background())
		return nil, fmt.Errorf("start llm proxy: %w", err)
	}

	entrypoints := drivers.WorkerEntrypoints(cfg.RepoRoot)

	var drv drivers.RuntimeDriver
	switch cfg.DriverMode {
	case "docker":
		drv = &drivers.DockerDriver{
			RepoRoot:         cfg.RepoRoot,
			Entrypoints:      entrypoints,
			AntigravityImage: os.Getenv("YAAF_SANDBOX_IMAGE_ANTIGRAVITY"),
		}
	case "gke-gvisor":
		gke := cfg.GKEConfig
		if gke.AdvertiseHost == "" {
			gke.AdvertiseHost = os.Getenv("YAAF_PROXY_ADVERTISE_HOST")
		}
		if gke.Namespace == "" {
			gke.Namespace = os.Getenv("YAAF_SANDBOX_NAMESPACE")
		}
		if gke.RuntimeClass == "" {
			gke.RuntimeClass = os.Getenv("YAAF_SANDBOX_RUNTIME_CLASS")
		}
		if gke.ImagePullPolicy == "" {
			gke.ImagePullPolicy = os.Getenv("YAAF_SANDBOX_IMAGE_PULL_POLICY")
		}
		if gke.KubectlContext == "" {
			gke.KubectlContext = os.Getenv("YAAF_KUBECTL_CONTEXT")
		}
		if gke.WarmPoolSize == 0 {
			if raw := strings.TrimSpace(os.Getenv("YAAF_SANDBOX_WARM_POOL_SIZE")); raw != "" {
				if n, err := strconv.Atoi(raw); err == nil && n > 0 {
					gke.WarmPoolSize = n
				}
			}
		}
		gke.ThreadVolumeSize = cmp.Or(gke.ThreadVolumeSize, strings.TrimSpace(os.Getenv("YAAF_THREAD_VOLUME_SIZE")))
		gke.ThreadVolumeClass = cmp.Or(gke.ThreadVolumeClass, strings.TrimSpace(os.Getenv("YAAF_THREAD_VOLUME_CLASS")))
		if gke.ThreadVolumeSize != "" && !drivers.ValidVolumeSize(gke.ThreadVolumeSize) {
			return nil, fmt.Errorf("YAAF_THREAD_VOLUME_SIZE is %q. Give a size such as 20Gi", gke.ThreadVolumeSize)
		}
		if raw := strings.TrimSpace(os.Getenv("YAAF_THREAD_VOLUME_DAYS")); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < drivers.MinThreadVolumeDays {
				return nil, fmt.Errorf("YAAF_THREAD_VOLUME_DAYS is %q. Give a number of days, %d or more", raw, drivers.MinThreadVolumeDays)
			}
			gke.ThreadVolumeDays = n
		}
		envImages := map[string]string{
			spec.HarnessClaudeAgentSDK: os.Getenv("YAAF_SANDBOX_IMAGE_CLAUDE"),
			spec.HarnessOpenAIAgents:   os.Getenv("YAAF_SANDBOX_IMAGE_OPENAI"),
			spec.HarnessPi:             os.Getenv("YAAF_SANDBOX_IMAGE_PI"),
			spec.HarnessGoogleADK:      os.Getenv("YAAF_SANDBOX_IMAGE_PYTHON"),
			spec.HarnessAntigravitySDK: os.Getenv("YAAF_SANDBOX_IMAGE_ANTIGRAVITY"),
		}
		for h, img := range envImages {
			if img != "" {
				if gke.HarnessImages == nil {
					gke.HarnessImages = map[string]string{}
				}
				gke.HarnessImages[h] = img
			}
		}
		// The sandbox NetworkPolicy admits exactly the ports bound here.
		gke.ProxyPorts = []int{urlPort(llmURL), urlPort(mcpURL)}
		if gke.AdvertiseHost == "" {
			log.Printf("WARNING: gke-gvisor driver without YAAF_PROXY_ADVERTISE_HOST: sandbox pods cannot reach this data plane's LLM and MCP proxies. Set it to this pod's IP (status.podIP).")
		}
		drv = drivers.NewGKEgVisorDriver(gke)
	case "bedrock-agentcore":
		drv = drivers.NewBedrockAgentCoreDriver(cfg.HyperscalerCfg)
	case "vertex-agent-engine":
		drv = drivers.NewVertexAgentEngineDriver(cfg.HyperscalerCfg)
	case "azure-foundry":
		drv = drivers.NewAzureFoundryDriver(cfg.HyperscalerCfg)
	default:
		drv = &drivers.ProcessDriver{
			Entrypoints: entrypoints,
		}
	}

	return &AgentPlane{
		wsMgr:         wsMgr,
		mcpProxy:      proxy,
		llmProxy:      lp,
		driver:        drv,
		providerEnv:   cfg.ProviderEnv,
		modelResolver: cfg.ModelProviderResolver,
		shared:        &sharing{tokens: map[string]string{}},
		envs:          envs,
		git:           git,
		gitBroker:     cfg.RepositoryBroker,

		workerProxyURL:        cfg.HyperscalerCfg.WorkerProxyURL,
		allowPrivateOverrides: cfg.AllowPrivateProviderOverrides || envTrue("YAAF_ALLOW_PRIVATE_PROVIDER_URLS"),
	}, nil
}

// proxyPorts picks the ports the LLM and MCP proxies bind for cfg's driver
// (0: a port chosen at startup).
func proxyPorts(cfg Config) (llm, mcp int, err error) {
	pick := func(fromCfg int, env string, gkeDefault int) (int, error) {
		if fromCfg != 0 {
			if fromCfg < 0 || fromCfg > 65535 {
				return 0, fmt.Errorf("proxy port %d out of range", fromCfg)
			}
			return fromCfg, nil
		}
		if v := strings.TrimSpace(os.Getenv(env)); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 || n > 65535 {
				return 0, fmt.Errorf("%s=%q is not a TCP port", env, v)
			}
			return n, nil
		}
		if cfg.DriverMode == "gke-gvisor" {
			return gkeDefault, nil
		}
		return 0, nil
	}
	if llm, err = pick(cfg.LLMProxyPort, "YAAF_LLM_PROXY_PORT", drivers.DefaultSandboxLLMProxyPort); err != nil {
		return 0, 0, err
	}
	if mcp, err = pick(cfg.MCPProxyPort, "YAAF_MCP_PROXY_PORT", drivers.DefaultSandboxMCPProxyPort); err != nil {
		return 0, 0, err
	}
	if llm != 0 && llm == mcp {
		return 0, 0, fmt.Errorf("the LLM and MCP proxies need different ports (both %d)", llm)
	}
	return llm, mcp, nil
}

// urlPort returns the port of a proxy URL such as http://127.0.0.1:8091/mcp.
func urlPort(raw string) int {
	u, err := url.Parse(raw)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(u.Port())
	return n
}

// proxyListenHost picks the interface the proxies bind for cfg's driver.
func proxyListenHost(cfg Config) string {
	if h := strings.TrimSpace(cfg.ProxyListenHost); h != "" {
		return h
	}
	if h := strings.TrimSpace(os.Getenv("YAAF_PROXY_LISTEN_HOST")); h != "" {
		return h
	}
	switch cfg.DriverMode {
	case "docker":
		// On Linux, containers reach the host via the docker0 bridge; binding
		// only that address keeps the proxies off the LAN.
		if ip := interfaceIPv4("docker0"); ip != "" {
			return ip
		}
		// Docker Desktop (macOS, Windows) forwards host.docker.internal to the
		// host's loopback, so 127.0.0.1 is enough there. Anything else (rootless
		// Docker, Podman) must set YAAF_PROXY_LISTEN_HOST: never bind every
		// interface without being told to.
		if runtime.GOOS == "linux" {
			log.Printf("WARNING: docker driver found no docker0 bridge; proxies bind 127.0.0.1. Set YAAF_PROXY_LISTEN_HOST to an address containers can reach.")
		}
		return "127.0.0.1"
	case "gke-gvisor":
		return "0.0.0.0"
	}
	return "127.0.0.1"
}

func interfaceIPv4(name string) string {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return ""
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
			return n.IP.String()
		}
	}
	return ""
}

// SetModelProviderResolver attaches a dynamic Control Plane / Vault provider resolver.
func (ap *AgentPlane) SetModelProviderResolver(r ModelProviderResolver) {
	ap.modelResolver = r
}

// SetDelegationBroker attaches a multi-agent delegation handler to the MCP proxy.
func (ap *AgentPlane) SetDelegationBroker(d mcpproxy.DelegationBroker) {
	if ap.mcpProxy != nil {
		ap.mcpProxy.SetDelegationBroker(d)
	}
}

// SetWorkBroker attaches the handler of the lead agent's task tools to the MCP proxy.
func (ap *AgentPlane) SetWorkBroker(b mcpproxy.WorkBroker) {
	if ap.mcpProxy != nil {
		ap.mcpProxy.SetWorkBroker(b)
	}
}

// EnsureWarmPool pre-boots idle gVisor sandbox pods for the requested harnesses
// when running on the gke-gvisor driver with WarmPoolSize > 0.
func (ap *AgentPlane) EnsureWarmPool(ctx context.Context, harnesses ...string) error {
	if gke, ok := ap.driver.(*drivers.GKEgVisorDriver); ok && gke.WarmPool != nil {
		return gke.WarmPool.EnsureWarm(ctx, harnesses...)
	}
	return nil
}

// WarmPoolStats returns (idle, claimed, recycled) for a harness when a warm pool is active.
func (ap *AgentPlane) WarmPoolStats(harness string) (idle int, claimed int64, recycled int64) {
	if gke, ok := ap.driver.(*drivers.GKEgVisorDriver); ok && gke.WarmPool != nil {
		return gke.WarmPool.Stats(harness)
	}
	return 0, 0, 0
}

func (ap *AgentPlane) Close(ctx context.Context) error {
	ap.StopSetups()
	ap.envs.close(ctx)
	if gke, ok := ap.driver.(*drivers.GKEgVisorDriver); ok && gke.WarmPool != nil {
		gke.WarmPool.Drain(ctx)
	}
	if d, ok := ap.driver.(interface{ Close() }); ok {
		d.Close()
	}
	var firstErr error
	if ap.llmProxy != nil {
		if err := ap.llmProxy.Close(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if ap.mcpProxy != nil {
		if err := ap.mcpProxy.Close(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (ap *AgentPlane) DriverName() string {
	return ap.driver.Name()
}

// RunsOnHost reports whether agents run as plain processes of this server, with
// nothing between them and the host.
func (ap *AgentPlane) RunsOnHost() bool {
	return ap.driver.Name() == "local-process"
}

func (ap *AgentPlane) MCPProxyURL() string {
	return ap.mcpProxy.URL()
}

func (ap *AgentPlane) LLMProxyURL() string {
	if ap.llmProxy == nil {
		return ""
	}
	return ap.llmProxy.BaseURL()
}

// WorkspaceDir returns the jailed workspace files directory for a thread.
func (ap *AgentPlane) WorkspaceDir(threadID string) string {
	if ap.wsMgr == nil {
		return ""
	}
	return ap.wsMgr.WorkspaceDir(threadID)
}

// SharesFiles reports whether threads' files are kept where other instances get them too.
func (ap *AgentPlane) SharesFiles() bool { return ap.wsMgr != nil && ap.wsMgr.Shared() }

// LoadFiles brings a thread's directory up to date with the other instances. No turn may
// run in the thread meanwhile, here or elsewhere.
func (ap *AgentPlane) LoadFiles(threadID string) error { return ap.wsMgr.CatchUp(threadID) }

// SaveFiles gives a thread's current files to the other instances.
func (ap *AgentPlane) SaveFiles(threadID string) error {
	_, err := ap.wsMgr.Snapshot(threadID)
	return err
}

// DeleteFiles removes a thread's files for good. No turn may run in the thread meanwhile.
func (ap *AgentPlane) DeleteFiles(ctx context.Context, threadID string) error {
	if ap.wsMgr == nil {
		return nil
	}
	if err := ap.wsMgr.Delete(ctx, threadID); err != nil {
		return err
	}
	if v, ok := ap.driver.(interface {
		DeleteVolume(ctx context.Context, threadID string) error
	}); ok {
		return v.DeleteVolume(ctx, threadID)
	}
	return nil
}

// FileCopies lists the threads whose files are on this machine.
func (ap *AgentPlane) FileCopies() ([]string, error) {
	if ap.wsMgr == nil {
		return nil, nil
	}
	return ap.wsMgr.Copies()
}

// DropFileCopy removes this machine's copy of a thread's files.
func (ap *AgentPlane) DropFileCopy(threadID string) error { return ap.wsMgr.DropCopy(threadID) }

// RunTurn prepares workspace + scoped MCP proxy session, executes the native harness worker,
// streams canonical events, and snapshots workspace state on completion.
func (ap *AgentPlane) RunTurn(
	ctx context.Context,
	runID, threadID, endUserID string,
	agent spec.AgentSpec,
	prompt string,
	handoff *protocol.HandoffContext,
	onEvent func(protocol.CanonicalEvent),
) error {
	if onEvent == nil {
		onEvent = func(protocol.CanonicalEvent) {}
	}
	if agent.Runtime.Harness == spec.HarnessDemo {
		return runDemo(ctx, runID, threadID, agent, prompt, handoff, onEvent)
	}
	// A caller that forgot WithTenant must not get the operator's keys for a customer
	// workspace's agent. Remote planes have no resolver: they use their own keys.
	if TenantFromContext(ctx) == "" && ap.modelResolver != nil {
		ctx = WithTenant(ctx, agent.Metadata.Labels["tenantId"])
	}
	if err := ap.refuseHostGoogleAccount(ctx, agent); err != nil {
		return err
	}
	if err := ap.preflight(ctx, agent); err != nil {
		return err
	}
	repos := repositoriesOf(ctx)
	if len(agent.Policies.Checks) > 0 && !ap.SupportsEnvironments() {
		return fmt.Errorf("the agent has checks, which need the docker, kubernetes or gke-gvisor driver. This agent plane uses %s", ap.driver.Name())
	}
	if err := ap.checkRepositories(agent, repos); err != nil {
		return err
	}
	env, envResult := environmentOf(ctx), ""
	if env != nil {
		own := *env // the check changes it
		env = &own
		if err := ap.checkEnvironment(agent, env); err != nil {
			return err
		}
		// Before the run's time begins to count.
		var err error
		if envResult, err = ap.setUpEnvironment(ctx, turn{runID: runID, threadID: threadID, agent: agent, onEvent: onEvent}, env); err != nil {
			return err
		}
	}

	wsDir, nativeStatePath, err := ap.wsMgr.Prepare(threadID, agent.Runtime.Harness, agent.Instructions.Skills)
	if err != nil {
		return err
	}

	t := turn{runID: runID, threadID: threadID, endUserID: endUserID, agent: agent, prompt: prompt, handoff: handoff, onEvent: onEvent, wsDir: wsDir, nativeStatePath: nativeStatePath, env: env, envResult: envResult, repos: repos}
	if agent.Runtime.LongRunning {
		return ap.runLong(ctx, t)
	}
	runCtx, sec := ctx, agent.Policies.Budgets.SandboxTimeoutSec
	if sec > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, time.Duration(sec)*time.Second)
		defer cancel()
	}
	_, err = ap.runSandbox(runCtx, t)
	if err != nil && ctx.Err() == nil && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		// Otherwise the run fails with "signal: killed", which names no limit.
		err = fmt.Errorf("the run reached its time limit of %d seconds; raise policies.budgets.sandboxTimeoutSec to give it longer", sec)
	}
	return err
}

// turn is what a sandbox works on.
type turn struct {
	runID, threadID, endUserID string
	agent                      spec.AgentSpec
	prompt                     string
	handoff                    *protocol.HandoffContext
	onEvent                    func(protocol.CanonicalEvent)
	wsDir, nativeStatePath     string
	long                       *longRun                 // nil for a normal turn
	env                        *spec.SandboxEnvironment // nil for the driver's own sandbox
	envResult                  string                   // see setUpEnvironment
	repos                      []spec.Repository
}

// ended says how the worker of a sandbox ended.
type ended int

const (
	endedEarly     ended = iota // it stopped without saying anything
	endedCompleted              // run.completed was sent
	endedFailed                 // the worker reported that the run failed
)

// runSandbox works on a turn in one sandbox, with credentials that end with it.
func (ap *AgentPlane) runSandbox(ctx context.Context, t turn) (ended, error) {
	runID, threadID, endUserID, agent, onEvent := t.runID, t.threadID, t.endUserID, t.agent, t.onEvent
	var files *filesync.Plane
	var filesHandler http.Handler // nil, not a nil *Plane
	filesURL := ""
	if ap.remoteFiles() {
		tree, scratch := ap.wsMgr.SyncTree(threadID, agent.Runtime.Harness)
		files = &filesync.Plane{Tree: tree, Scratch: scratch, Agreed: ap.wsMgr.AgreedPath(threadID)}
		filesHandler = files
		filesURL = strings.TrimSuffix(ap.mcpProxy.URL(), "/mcp") + mcpproxy.FilesPath
	}
	session := &mcpproxy.SessionContext{
		RunID:        runID,
		ThreadID:     threadID,
		EndUserID:    endUserID,
		AccountID:    accountOf(ctx),
		Agent:        agent,
		WorkspaceDir: t.wsDir,
		Emit:         onEvent,
		Files:        filesHandler,
		GitHub:       ap.gitHubRepositories(t),
	}
	if t.env != nil {
		session.Network = &t.env.Network
	}
	messagesURL := ""
	if t.long != nil {
		session.Messages, session.Waiting = t.long, t.long.wait
		messagesURL = strings.TrimSuffix(ap.mcpProxy.URL(), "/mcp") + mcpproxy.MessagesPath
	}
	sessionToken := ap.mcpProxy.RegisterSession(session)
	defer ap.mcpProxy.UnregisterSession(sessionToken)

	// Resolve upstream LLM targets (Vault-backed workspace Model Providers -> static host ProviderEnv -> defaults)
	// and bind them to the run's ephemeral sessionToken inside the Go Zero-Secret LLM Proxy.
	targets := ap.resolveLLMTargets(ctx, agent)
	// A run's session token only unlocks the provider its harness calls, so a
	// compromised worker cannot spend the workspace's other provider keys.
	llmSession := &llmproxy.Session{
		Token:     sessionToken,
		RunID:     runID,
		Providers: sessionTargets(agent.Runtime.Harness, targets),
	}
	if t.long != nil {
		llmSession.Working = t.long.busy
	}
	ap.llmProxy.RegisterSession(llmSession)
	defer ap.llmProxy.UnregisterSession(sessionToken)
	defer ap.shareSession(ctx, llmSession)()

	// Build a strictly scrubbed worker environment: NEVER pass real provider API keys into the sandbox!
	// Workers authenticate to the localhost Go LLM Proxy using only the single-run ephemeral sessionToken.
	env := make(map[string]string, 12)
	for k, v := range ap.providerEnv {
		if isSensitiveProviderEnvKey(k) {
			continue
		}
		env[k] = v
	}
	env["ANTHROPIC_BASE_URL"] = ap.llmProxy.ProviderURL("anthropic")
	env["ANTHROPIC_API_KEY"] = sessionToken
	if agent.Runtime.Harness == spec.HarnessPi {
		env["OPENAI_BASE_URL"] = ap.llmProxy.ProviderURL("pi")
	} else {
		env["OPENAI_BASE_URL"] = ap.llmProxy.ProviderURL("openai")
	}
	env["OPENAI_API_KEY"] = sessionToken
	env["PI_BASE_URL"] = ap.llmProxy.ProviderURL("pi")
	env["PI_API_KEY"] = sessionToken
	env["GOOGLE_ADK_BASE_URL"] = ap.llmProxy.ProviderURL("google")
	env["GOOGLE_GEMINI_BASE_URL"] = ap.llmProxy.ProviderURL("gemini")
	env["GEMINI_API_KEY"] = sessionToken
	env["GOOGLE_API_KEY"] = sessionToken
	for k, v := range ap.vertexModelEnv(ctx, agent) {
		env[k] = v
	}

	// On the process driver workers share the host's filesystem: give them a
	// HOME and Claude config dir of their own, so host user settings
	// (~/.claude/settings.json hooks, MCP servers, permission rules) are never
	// read. It lives beside the thread's native state, outside the agent's
	// workspace, and persists per thread so native session resume works.
	// Container drivers start from a clean image HOME already.
	if ap.driver.Name() == "local-process" {
		home, err := ap.wsMgr.HarnessHomeDir(threadID, agent.Runtime.Harness)
		if err != nil {
			return endedEarly, err
		}
		env["HOME"] = home
		env["USERPROFILE"] = home
		env["CLAUDE_CONFIG_DIR"] = filepath.Join(home, ".claude")
		env["XDG_CONFIG_HOME"] = filepath.Join(home, ".config")
		env["XDG_CACHE_HOME"] = filepath.Join(home, ".cache")
	}

	// Because ANTHROPIC_BASE_URL now always points at our localhost LLM proxy, tell worker-claude
	// whether the *real* upstream target is local (simulator -> messages SDK) or remote (live -> Claude Agent SDK).
	if t.long != nil {
		env["YAAF_CLAUDE_MODE"] = "agent-sdk" // the other mode can't go on after a restart
	} else if env["YAAF_CLAUDE_MODE"] == "" {
		if isLocalURL(targets["anthropic"].BaseURL) {
			env["YAAF_CLAUDE_MODE"] = "messages"
		} else {
			env["YAAF_CLAUDE_MODE"] = "agent-sdk"
		}
	}
	if env["YAAF_AGY_MODE"] == "" {
		env["YAAF_AGY_MODE"] = antigravityMode(agent, targets["google"].BaseURL)
	}

	// Clear ProviderBaseURL on the command sent into the sandbox so workers always route via LLM Proxy.
	sandboxAgent := agent
	sandboxAgent.Runtime.ProviderBaseURL = ""
	// The process driver runs workers as the agent plane's own user, with no
	// sandbox: a shell there could read anything that user can. Bash needs a
	// sandboxing driver (docker, gke-gvisor) unless the operator opts in.
	// Agent Engine reuses a container for later runs, which a shell could
	// tamper with, and files there aren't the thread's workspace.
	// Claude Code has its own shell and file tools. For the others yaaf serves them.
	ownShell := agent.Runtime.Harness == spec.HarnessClaudeAgentSDK && env["YAAF_CLAUDE_MODE"] == "agent-sdk"
	bashOffReason := ""
	switch driver := ap.driver.Name(); {
	case driver == "local-process" && !envTrue("YAAF_ALLOW_PROCESS_BASH"):
		bashOffReason = "Bash is off on the process driver, which has no sandbox. Use the docker or gke-gvisor driver, or set YAAF_ALLOW_PROCESS_BASH=1 for trusted agents."
	case driver == "gcp-vertex-agent-engine":
		bashOffReason = "Bash is off on Vertex AI Agent Engine, where runs share containers. Use the docker or gke-gvisor driver."
	case !ownShell && driver != "local-process" && driver != "local-docker" && driver != "gke-gvisor":
		bashOffReason = "Bash is off for this harness on " + driver + ". Use the docker or gke-gvisor driver."
	}
	if sandboxAgent.Tools.BuiltIn.Workspace.Bash && bashOffReason != "" {
		sandboxAgent.Tools.BuiltIn.Workspace.Bash = false
		if onEvent != nil {
			onEvent(protocol.CanonicalEvent{
				RunID: runID, ThreadID: threadID, AgentID: agent.Metadata.ID,
				Harness: agent.Runtime.Harness, Model: agent.Runtime.Model,
				Type: protocol.EventPolicyWarning, Timestamp: time.Now().UTC(),
				Payload: map[string]any{
					"toolName": "Bash",
					"action":   spec.PolicyActionBlock,
					"reason":   bashOffReason,
				},
			})
		}
	}

	serveTools := !ownShell && sandboxAgent.Tools.BuiltIn.Workspace.Enabled && sandboxAgent.Tools.BuiltIn.Workspace.Bash
	if serveTools && ap.driver.Name() == "local-process" {
		serveTools = false // the worker shares this machine, so its tools are here too
		session.Box = sandboxtools.New(t.wsDir, sandboxtools.Env(drivers.WorkerEnv(env), env, sessionToken), func(name string, size int) {
			onEvent(t.event(protocol.EventArtifactCreated, map[string]any{"name": name, "sizeBytes": size}))
		})
		defer session.Box.Close()
	}

	setup, endSetup, err := ap.sandboxSetup(t)
	if err != nil {
		return endedEarly, err
	}
	defer endSetup()
	git, endGit := ap.gitSetup(t)
	defer endGit()
	sandboxAgent.Instructions.System = aboutRepositories(sandboxAgent, t.repos)
	startCmd := protocol.StartRunCommand{
		RunID:             runID,
		ThreadID:          threadID,
		EndUserID:         endUserID,
		Agent:             sandboxAgent,
		Prompt:            t.prompt,
		Handoff:           t.handoff,
		NativeStatePath:   t.nativeStatePath,
		WorkspaceDir:      t.wsDir,
		MCPProxyURL:       ap.mcpProxy.URL(),
		SessionToken:      sessionToken,
		RequiredApprovals: agent.Policies.Approvals.RequireApprovalFor,
		ProviderEnv:       env,
		FilesURL:          filesURL,
		MessagesURL:       messagesURL,
		Environment:       setup,
		Git:               git,
		SandboxTools:      serveTools,
	}
	if t.long != nil {
		startCmd.CheckpointSec = int(checkpointEvery() / time.Second)
		startCmd.Restarted = t.long.sandboxes() > 1
	}

	var completedEvent *protocol.CanonicalEvent
	how := endedEarly
	err = ap.driver.ExecuteTurn(ctx, startCmd, func(ev protocol.CanonicalEvent) {
		if t.long != nil {
			t.long.heard()
		}
		if ev.Type == protocol.EventRunCompleted {
			cp := ev
			completedEvent = &cp
			return
		}
		if ev.Type == protocol.EventRunFailed {
			how = endedFailed
		}
		onEvent(ev)
	})
	ap.mcpProxy.UnregisterSession(sessionToken) // the worker is gone
	if session.Box != nil {
		session.Box.Close() // before the files are saved
	}
	endGit()
	if files != nil {
		files.Close()
		if completedEvent != nil && !files.Fetched() {
			log.Printf("WARNING: run %s: the sandbox image for %s has no yaaf-sandbox, so the thread's files don't carry over to its next turn. Use the image of this version.", runID, agent.Runtime.Harness)
		}
	}
	// Snapshot workspace & native session state BEFORE emitting run.completed
	// so durability is guaranteed when clients observe completion.
	snapshot := ap.wsMgr.Snapshot
	if t.long != nil {
		if completedEvent != nil {
			t.long.forget() // so that the snapshot doesn't have it either
		}
		snapshot = t.long.snapshot
	}
	snapPath, snapErr := snapshot(threadID)
	if snapErr != nil {
		log.Printf("run %s: saving the thread's files: %v", runID, snapErr)
		onEvent(t.event(protocol.EventPolicyWarning, map[string]any{
			"toolName": "workspace", "action": "warn",
			"reason": "The thread's files could not be copied to the shared store, so its next turn may start with older ones. The agent plane's log has the details.",
		}))
	}
	if completedEvent != nil {
		if completedEvent.Payload == nil {
			completedEvent.Payload = map[string]any{}
		}
		if snapPath != "" {
			completedEvent.Payload["snapshotPath"] = snapPath
		}
		onEvent(*completedEvent)
		how = endedCompleted
	}
	return how, err
}

// antigravityMode decides how the antigravity-sdk worker runs: Google's SDK
// ("sdk"), which fails with instructions when it isn't installed, or yaaf's
// own loop ("compat") for an endpoint that only speaks the OpenAI-compatible
// API, such as a gateway or a simulator.
func antigravityMode(agent spec.AgentSpec, baseURL string) string {
	if isLocalURL(baseURL) {
		return "compat"
	}
	if vertex, _, _ := antigravityOverrides(agent); vertex {
		return "sdk"
	}
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return "compat"
	}
	host := strings.ToLower(u.Hostname())
	// A proxy that keeps Gemini's paths serves the native API too.
	if strings.HasSuffix(host, ".googleapis.com") || strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/v1beta/openai") {
		return "sdk"
	}
	return "compat"
}

// sessionTargets keeps only the provider the harness calls; a harness with
// no known provider gets none.
func sessionTargets(harness string, targets map[string]llmproxy.ProviderTarget) map[string]llmproxy.ProviderTarget {
	out := map[string]llmproxy.ProviderTarget{}
	if info, ok := ProviderForHarness(harness); ok {
		if t, ok := targets[info.Provider]; ok {
			out[info.Provider] = t
			// Antigravity SDK calls native Gemini REST paths (/v1beta/models/...)
			// rather than the OpenAI-compat /v1beta/openai subpath; expose a root
			// /llm/gemini route alongside /llm/google so zero-secret proxying works
			// for both native SDK mode and OpenAI-compat fallback.
			if harness == spec.HarnessAntigravitySDK && info.Provider == "google" {
				gt := t
				trimmed := strings.TrimRight(gt.BaseURL, "/")
				if strings.HasSuffix(trimmed, "/v1beta/openai") {
					gt.BaseURL = strings.TrimSuffix(trimmed, "/v1beta/openai")
				}
				out["gemini"] = gt
			}
		}
	}
	return out
}

func (ap *AgentPlane) resolveLLMTargets(ctx context.Context, agent spec.AgentSpec) map[string]llmproxy.ProviderTarget {
	firstNonEmpty := func(vals ...string) string {
		for _, v := range vals {
			if strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}

	useHostEnv := isDefaultTenantCtx(ctx)
	resolveOne := func(provider, defaultBase, envBaseKey, envKeyPrimary, envKeyFallback string) llmproxy.ProviderTarget {
		base := defaultBase
		key := ""
		if useHostEnv {
			base = firstNonEmpty(ap.providerEnv[envBaseKey], defaultBase)
			key = firstNonEmpty(ap.providerEnv[envKeyPrimary], ap.providerEnv[envKeyFallback])
		}
		if ap.providerDisabled(ctx, provider) {
			// Disabled in Studio: no key from anywhere, so runs are refused.
			return llmproxy.ProviderTarget{}
		}
		if ap.modelResolver != nil {
			if rBase, rKey, ok := ap.modelResolver.ResolveModelProvider(ctx, provider); ok {
				rBase, rKey = strings.TrimSpace(rBase), strings.TrimSpace(rKey)
				if rBase != "" && strings.TrimRight(rBase, "/") != strings.TrimRight(base, "/") {
					// A different endpoint set in Studio never gets the
					// host's env key, which belongs to the env endpoint.
					base = rBase
					key = ""
				}
				if rKey != "" {
					key = rKey
				}
			}
		}
		return llmproxy.ProviderTarget{
			BaseURL:              base,
			APIKey:               key,
			BlockPrivateNetworks: !useHostEnv && !ap.allowPrivateOverrides,
		}
	}

	piDefault := "http://127.0.0.1:11434/v1"
	if !useHostEnv {
		// Non-default workspaces must not inherit or probe the host's local Ollama port.
		piDefault = ""
	}
	targets := map[string]llmproxy.ProviderTarget{
		"anthropic": resolveOne("anthropic", "https://api.anthropic.com", "ANTHROPIC_BASE_URL", "ANTHROPIC_API_KEY", ""),
		"openai":    resolveOne("openai", "https://api.openai.com/v1", "OPENAI_BASE_URL", "OPENAI_API_KEY", ""),
		// Pi uses only PI_* settings: OpenAI's key and URL belong to the
		// OpenAI provider (which may be disabled) and must not reach a Pi endpoint.
		"pi":     resolveOne("pi", piDefault, "PI_BASE_URL", "PI_API_KEY", ""),
		"google": resolveOne("google", "https://generativelanguage.googleapis.com/v1beta/openai", "GOOGLE_ADK_BASE_URL", "GEMINI_API_KEY", "GOOGLE_API_KEY"),
	}

	// Per-agent runtime.providerBaseUrl overrides the active harness's upstream
	// URL. The workspace's key is never sent to an agent-chosen endpoint: an
	// override that differs from the configured URL goes out without a key.
	if override := strings.TrimRight(strings.TrimSpace(agent.Runtime.ProviderBaseURL), "/"); override != "" {
		if info, ok := ProviderForHarness(agent.Runtime.Harness); ok {
			t := targets[info.Provider]
			if t.BaseURL == "" {
				// The provider is disabled; an agent cannot re-enable it.
				return targets
			}
			if override != strings.TrimRight(t.BaseURL, "/") {
				t.BaseURL = override
				t.APIKey = ""
				t.Headers = nil
				// An agent-chosen endpoint may only reach public addresses.
				t.BlockPrivateNetworks = !ap.allowPrivateOverrides
			}
			targets[info.Provider] = t
		}
	}
	return targets
}

func isSensitiveProviderEnvKey(k string) bool {
	switch k {
	case "ANTHROPIC_API_KEY", "OPENAI_API_KEY", "PI_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY",
		"ANTHROPIC_BASE_URL", "OPENAI_BASE_URL", "PI_BASE_URL", "GOOGLE_ADK_BASE_URL", "GOOGLE_GEMINI_BASE_URL":
		return true
	default:
		return false
	}
}

// providerDisabled reports whether the provider was turned off in Studio.
func (ap *AgentPlane) providerDisabled(ctx context.Context, provider string) bool {
	if d, ok := ap.modelResolver.(interface {
		ProviderDisabledCtx(context.Context, string) bool
	}); ok {
		return d.ProviderDisabledCtx(ctx, provider)
	}
	d, ok := ap.modelResolver.(interface{ ProviderDisabled(string) bool })
	return ok && d.ProviderDisabled(provider)
}

// isLocalURL reports whether the URL's host is this machine (or the Docker
// host), matched on the parsed hostname, not anywhere in the string:
// localhost and *.localhost, 127.0.0.0/8, ::1, the unspecified addresses
// (0.0.0.0, ::), which dial this machine, and host.docker.internal.
func isLocalURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	switch {
	case host == "":
		return false
	case host == "localhost", strings.HasSuffix(host, ".localhost"), host == "host.docker.internal":
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback() || ip.IsUnspecified()
	}
	return false
}

func envTrue(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

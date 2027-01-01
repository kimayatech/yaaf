package mcpproxy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/egress"
	"github.com/kimayatech/yaaf/runtime/gitproxy"
	"github.com/kimayatech/yaaf/runtime/netguard"
	"github.com/kimayatech/yaaf/runtime/sandboxtools"
	"github.com/kimayatech/yaaf/runtime/webfetch"
	"github.com/kimayatech/yaaf/runtime/workspace"
	"github.com/kimayatech/yaaf/spec"
)

// MemoryEntry represents a persisted structured/episodic memory item with optional vector embedding.
type MemoryEntry struct {
	ID        string    `json:"id"`
	Scope     string    `json:"scope"` // user:<id> | thread:<id> | agent:<id>
	Key       string    `json:"key"`
	Value     string    `json:"value"`
	Embedding []float32 `json:"embedding,omitempty"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// MemoryStore persists cross-thread and cross-harness agent memories.
type MemoryStore interface {
	PutMemory(entry MemoryEntry) error
	SearchMemory(scope, query string) ([]MemoryEntry, error)
}

// AuthBroker retrieves short-lived end-user OAuth tokens or blocks until OAuth completes.
// The proxy passes end users as ScopedEndUser: two workspaces can have an end user with
// the same id, and they are different people.
type AuthBroker interface {
	GetAccessToken(ctx context.Context, endUserID, provider string) (string, bool, error)
	BeginConnectAuth(ctx context.Context, runID, endUserID, provider string, scopes []string) (connectURL string, waitCh <-chan struct{}, err error)
}

// SecretBroker retrieves workspace-level secrets (e.g. MCP API keys) strictly at the Go
// Agent Plane boundary so raw credentials never enter the sandbox.
type SecretBroker interface {
	GetWorkspaceSecret(ctx context.Context, secretRef string) (string, bool, error)
}

// ApprovalBroker pauses a tool call until a human approves or rejects it.
type ApprovalBroker interface {
	RequestApproval(ctx context.Context, runID, callID, toolName string, args map[string]any) (approved bool, reason string, err error)
}

// EditedApprovalBroker is an optional extension to ApprovalBroker that lets humans
// edit tool arguments before approving execution.
type EditedApprovalBroker interface {
	RequestApprovalWithEdits(ctx context.Context, runID, callID, toolName string, args map[string]any) (approved bool, reason string, editedArgs map[string]any, err error)
}

// ActionBroker passes the agent's call of an app action to the app and waits for its
// answer. An ApprovalBroker implements it when it can.
type ActionBroker interface {
	RequestAction(ctx context.Context, runID, callID, toolName string, args map[string]any) (protocol.ActionResult, error)
}

// DelegationRequest invokes another agent in the same workspace as a subagent.
type DelegationRequest struct {
	ParentRunID    string
	ParentThreadID string
	ParentAgentID  string
	TenantID       string
	EndUserID      string
	AccountID      string // see SessionContext
	TargetAgentID  string
	Prompt         string
}

// DelegationResult captures the completed subagent's output and run identifiers.
type DelegationResult struct {
	ChildRunID    string `json:"childRunId"`
	ChildThreadID string `json:"childThreadId"`
	TargetAgentID string `json:"targetAgentId"`
	FinalText     string `json:"finalText"`
}

// DelegationBroker executes authorized subagent delegation requests from the MCP proxy.
type DelegationBroker interface {
	DelegateToAgent(ctx context.Context, req DelegationRequest) (DelegationResult, error)
}

// EventSink publishes canonical proxy-level events (auth/approval interrupts & resolutions).
type EventSink func(ev protocol.CanonicalEvent)

// SessionContext binds an ephemeral sandbox session token to a running agent turn.
type SessionContext struct {
	Token     string
	RunID     string
	ThreadID  string
	EndUserID string
	// AccountID is the customer of the workspace that the end user belongs to, "" for none.
	AccountID    string
	Agent        spec.AgentSpec
	WorkspaceDir string
	Emit         EventSink
	// Box, if set, has the shell and file tools of a worker that runs on this machine. The
	// workers in sandboxes have them there.
	Box *sandboxtools.Box
	// Files, if set, exchanges the thread's files with a sandbox that has a disk of its own.
	Files http.Handler
	// Network, if set, is what the run's sandbox environment lets the agent reach.
	Network *spec.SandboxNetwork
	// GitHub names the repositories whose pull requests the agent can work with.
	GitHub []*GitHubRepository
	// Messages, if set, gives a long-running run the messages sent to it meanwhile.
	Messages Mailbox
	// Waiting, if set, is called when the run starts to wait for a person or the app, and
	// what it returns when that is over.
	Waiting func() (over func())

	remoteMu sync.Mutex
	remotes  map[string]*Remote // by tool server name, address and whether a credential is sent: this run's sessions

	ended context.Context // since RegisterSession: done once the session is unregistered
	end   context.CancelFunc
	calls sync.WaitGroup // tool calls in progress
}

// waiting marks a wait for a person or the app. It returns what ends it.
func (sc *SessionContext) waiting() func() {
	if sc.Waiting == nil {
		return func() {}
	}
	return sc.Waiting()
}

// Mailbox holds the messages that a user sent to a run in progress.
type Mailbox interface {
	// After returns the messages after the nth.
	After(n int) []protocol.UserMessage
	// Finish is After for a run that has nothing left to do: if there are no more
	// messages, none are accepted from then on.
	Finish(n int) []protocol.UserMessage
}

// Proxy is the Zero-Secret Credential & MCP Proxy at the Agent Plane boundary.
// Sandboxed workers ONLY speak MCP to this proxy with a short-lived SessionToken;
// long-lived OAuth refresh tokens and API secrets never enter the sandbox.
type Proxy struct {
	mu               sync.RWMutex
	sessions         map[string]*SessionContext
	memory           MemoryStore
	authBroker       AuthBroker
	secretBroker     SecretBroker
	approvalBroker   ApprovalBroker
	delegationBroker DelegationBroker
	workBroker       WorkBroker
	embedder         Embedder
	// httpClient reaches catalog MCP servers, whose URLs an admin set up.
	httpClient *http.Client
	// customClient reaches agent-defined MCP servers: it dials only public
	// addresses (unless the operator allows private ones), directly rather
	// than through an environment proxy, so the check sees the real address.
	customClient *http.Client
	// sessionless remembers the tool servers that answered initialize without a session id,
	// by workspace and address, so that later runs skip that round trip for a while.
	sessionless sync.Map
	server      *http.Server
	ln          net.Listener
	addr        string
	// Egress and Archive, if set before Start, serve sandboxes that have an environment: the
	// way out, and what its setup made.
	Egress, Archive, Git http.Handler
	// Web, if set, is the way to the pages that agents read.
	Web *egress.Proxy
}

func New(memory MemoryStore, auth AuthBroker, approval ApprovalBroker) *Proxy {
	var sb SecretBroker
	if b, ok := auth.(SecretBroker); ok {
		sb = b
	}
	p := &Proxy{
		sessions:       make(map[string]*SessionContext),
		memory:         memory,
		authBroker:     auth,
		secretBroker:   sb,
		approvalBroker: approval,
		embedder:       DefaultEmbedder(),
		httpClient:     newMCPClient(false),
		customClient:   newMCPClient(!allowPrivateCustomURLs()),
	}
	return p
}

// AllowPrivateMCPURLsEnv lets agent-defined MCP servers reach loopback and
// private addresses. For local development and tests against simulators;
// never set it where agent specs are not fully trusted.
const AllowPrivateMCPURLsEnv = "YAAF_ALLOW_PRIVATE_MCP_URLS"

func allowPrivateCustomURLs() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(AllowPrivateMCPURLsEnv)))
	return v == "1" || v == "true" || v == "yes"
}

var errPrivateMCP = errors.New("MCP server address is not public, or belongs to the machine yaaf runs on; agent-defined MCP servers may only reach public addresses")

// newMCPClient builds the client for remote MCP calls. Neither client follows
// redirects: Go would forward the server's bearer token to the redirect's
// target, and a redirect could reach an address the guard refuses.
func newMCPClient(publicOnly bool) *http.Client {
	proxy := http.ProxyFromEnvironment
	if publicOnly {
		proxy = nil
	}
	return &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			Proxy:               proxy,
			DialContext:         netguard.Dialer(15*time.Second, publicOnly, errPrivateMCP).DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
			MaxIdleConns:        32,
			IdleConnTimeout:     90 * time.Second,
		},
		CheckRedirect: netguard.NoRedirects,
	}
}

// clientFor picks the client for one MCP server. For the default (operator)
// tenant, catalog servers (srv.ID != "") use the operator httpClient while
// ad-hoc servers use customClient. For all non-default tenants, every MCP
// server uses customClient (public-only netguard unless YAAF_ALLOW_PRIVATE_MCP_URLS=1)
// so a tenant cannot use a catalog entry to SSRF internal or loopback addresses.
func (p *Proxy) clientFor(sc *SessionContext, srv spec.MCPServerSpec) *http.Client {
	if sessionTenant(sc) == "default" && strings.TrimSpace(srv.ID) != "" {
		return p.httpClient
	}
	return p.customClient
}

// SetSecretBroker attaches a workspace secret resolver for workspace-secret MCP auth.
func (p *Proxy) SetSecretBroker(sb SecretBroker) {
	p.mu.Lock()
	p.secretBroker = sb
	p.mu.Unlock()
}

// SetDelegationBroker attaches a multi-agent delegation handler for delegate_to_agent.
func (p *Proxy) SetDelegationBroker(db DelegationBroker) {
	p.mu.Lock()
	p.delegationBroker = db
	p.mu.Unlock()
}

// SetEmbedder overrides the embedding generator used for semantic memory writes.
func (p *Proxy) SetEmbedder(e Embedder) {
	p.mu.Lock()
	p.embedder = e
	p.mu.Unlock()
}

// Start binds the proxy on localhost (or listenAddr) and starts serving MCP Streamable HTTP.
func (p *Proxy) Start(listenAddr string) (string, error) {
	if listenAddr == "" {
		listenAddr = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return "", err
	}
	p.ln = ln
	p.addr = loopbackAddr(ln.Addr())
	p.server = &http.Server{Handler: p.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		_ = p.server.Serve(ln)
	}()
	return "http://" + p.addr + "/mcp", nil
}

// FilesPath is where a sandbox exchanges the thread's files.
const FilesPath = "/files"

// MessagesPath is where a long-running run gets its messages.
const MessagesPath = "/messages"

// Handler serves the proxy's routes. Every request needs the session token of a run in
// progress.
func (p *Proxy) Handler() http.Handler {
	mux := http.NewServeMux()
	if p.Archive != nil {
		mux.Handle(ArchivePath, p.Archive)
	}
	mux.HandleFunc("/mcp", p.handleMCP)
	mux.HandleFunc(FilesPath, func(w http.ResponseWriter, r *http.Request) {
		sc, ok := p.getSession(r)
		switch {
		case !ok:
			http.Error(w, "invalid session token", http.StatusUnauthorized)
		case sc.Files == nil:
			http.NotFound(w, r)
		default:
			sc.Files.ServeHTTP(w, r)
		}
	})
	mux.HandleFunc(MessagesPath, p.handleMessages)
	mux.HandleFunc("POST "+protocol.AuthorizePath, p.handleAuthorize)
	if p.Git != nil {
		mux.Handle(gitproxy.Path, p.Git)
	}
	if p.Egress == nil {
		return mux
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if egress.Wants(r) {
			p.Egress.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// handleAuthorize answers a sandbox about a tool call that it makes itself.
func (p *Proxy) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	sc, ok := p.getSession(r)
	if !ok {
		http.Error(w, "invalid session token", http.StatusUnauthorized)
		return
	}
	var check protocol.ToolCheck
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxRequestBytes)).Decode(&check); err != nil || len(check.Tools) == 0 {
		http.Error(w, "expected the names and arguments of a tool", http.StatusBadRequest)
		return
	}
	if check.Args == nil {
		check.Args = map[string]any{}
	}
	ctx, done, ok := p.beginCall(r.Context(), sc)
	if !ok {
		http.Error(w, "the run has ended", http.StatusGone)
		return
	}
	defer done()
	stop := KeepAlive(w)
	defer stop()
	args, refusal, err := p.authorize(ctx, sc, check.Tools, check.Args)
	stop()
	verdict := protocol.Verdict{Allowed: err == nil && refusal == "", Message: refusal, Args: args}
	if err != nil {
		verdict.Message = err.Error()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(verdict)
}

// ArchivePath is where a sandbox gets what the setup of its environment made.
const ArchivePath = "/environment"

// handleMessages answers GET ?after=n with the messages after the nth. A POST says that the
// run would end now.
func (p *Proxy) handleMessages(w http.ResponseWriter, r *http.Request) {
	sc, ok := p.getSession(r)
	n, err := strconv.Atoi(r.URL.Query().Get("after"))
	switch {
	case !ok:
		http.Error(w, "invalid session token", http.StatusUnauthorized)
		return
	case sc.Messages == nil:
		http.NotFound(w, r)
		return
	case err != nil || n < 0:
		http.Error(w, "after must be a number", http.StatusBadRequest)
		return
	}
	var msgs []protocol.UserMessage
	switch r.Method {
	case http.MethodGet:
		msgs = sc.Messages.After(n)
	case http.MethodPost:
		msgs = sc.Messages.Finish(n)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if msgs == nil {
		msgs = []protocol.UserMessage{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"messages": msgs})
}

func (p *Proxy) URL() string {
	return "http://" + p.addr + "/mcp"
}

func (p *Proxy) Close(ctx context.Context) error {
	if p.server == nil {
		return nil
	}
	err := p.server.Shutdown(ctx)
	// Shutdown misses a listener that Serve hasn't registered yet, which would
	// leave the port bound after Close returns. Closing it twice is harmless.
	_ = p.ln.Close()
	return err
}

// RegisterSession issues a random short-lived session token for one run.
func (p *Proxy) RegisterSession(sc *SessionContext) string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	tok := "yaaf_sess_" + hex.EncodeToString(b)
	sc.Token = tok
	sc.ended, sc.end = context.WithCancel(context.Background())
	p.mu.Lock()
	p.sessions[tok] = sc
	p.mu.Unlock()
	return tok
}

// UnregisterSession ends a session and what its tool calls wait for. An approval that comes
// later must not run the call: its worker is gone, and another may have asked again.
func (p *Proxy) UnregisterSession(token string) {
	p.mu.Lock()
	sc := p.sessions[token]
	delete(p.sessions, token)
	p.mu.Unlock()
	if sc == nil {
		return
	}
	sc.end()
	// Their last events belong to the run, so they should come before its end.
	idle := make(chan struct{})
	go func() {
		sc.calls.Wait()
		close(idle)
	}()
	select {
	case <-idle:
	case <-time.After(5 * time.Second):
	}
	sc.remoteMu.Lock()
	remotes := sc.remotes
	sc.remotes = nil
	sc.remoteMu.Unlock()
	for _, r := range remotes {
		go r.Close() // the run doesn't wait for tool servers to let go
	}
}

// sessionlessFor is how long a tool server that had no session is asked without initialize.
const sessionlessFor = 10 * time.Minute

// remote returns this run's conversation with a tool server, starting one if needed.
func (p *Proxy) remote(sc *SessionContext, srv spec.MCPServerSpec, withCredential bool) (*Remote, string) {
	// Requests with a credential don't go into a session that was started without one: a
	// server can tie a session to whoever started it, and tools are listed before an end
	// user has connected their account. The token itself is not part of the key, so a
	// refreshed token keeps its session. Two of an agent's servers can have one address and
	// different credentials, so the name is part of it too.
	own := remoteKey(srv, withCredential)
	key := sessionTenant(sc) + "\x00" + own
	sc.remoteMu.Lock()
	defer sc.remoteMu.Unlock()
	if r := sc.remotes[own]; r != nil {
		return r, key
	}
	r := &Remote{Client: p.clientFor(sc, srv), URL: srv.URL}
	if at, ok := p.sessionless.Load(key); ok && time.Since(at.(time.Time)) < sessionlessFor {
		r.SkipInitialize = true
	}
	if sc.remotes == nil {
		sc.remotes = map[string]*Remote{}
	}
	sc.remotes[own] = r
	return r, key
}

// remoteKey names a run's session with a tool server.
func remoteKey(srv spec.MCPServerSpec, withCredential bool) string {
	return srv.Name + "\x00" + srv.URL + "\x00" + strconv.FormatBool(withCredential)
}

// remoteRPC sends one request to a tool server within this run's session with it.
func (p *Proxy) remoteRPC(ctx context.Context, sc *SessionContext, srv spec.MCPServerSpec, bearerToken, method string, params any, limit int64) ([]byte, int, error) {
	r, key := p.remote(sc, srv, bearerToken != "")
	raw, status, err := r.Call(ctx, method, params, limit, func(req *http.Request) {
		if bearerToken != "" {
			// Secret is injected ONLY here at the Go Agent Plane boundary, never inside the sandbox.
			req.Header.Set("Authorization", "Bearer "+bearerToken)
		}
		setIdentity(req, sc, srv, bearerToken)
	})
	switch id, answered := r.Session(); {
	case id != "":
		p.sessionless.Delete(key)
	case answered:
		p.sessionless.Store(key, time.Now())
	}
	return raw, status, err
}

// beginCall returns a context for a tool call that ends with its session as well.
func (p *Proxy) beginCall(ctx context.Context, sc *SessionContext) (_ context.Context, done func(), ok bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.sessions[sc.Token] != sc {
		return nil, nil, false
	}
	sc.calls.Add(1)
	ctx, cancel := context.WithCancel(ctx)
	unhook := context.AfterFunc(sc.ended, cancel)
	return ctx, func() {
		unhook()
		cancel()
		sc.calls.Done()
	}, true
}

// HasSession reports whether token belongs to a run on this proxy.
func (p *Proxy) HasSession(token string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	_, ok := p.sessions[token]
	return ok
}

// SessionToken is the session token a worker's request carries.
func SessionToken(r *http.Request) string {
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	auth = strings.TrimSpace(auth)
	if auth == "" {
		auth = r.URL.Query().Get("token")
	}
	return auth
}

func (p *Proxy) getSession(r *http.Request) (*SessionContext, bool) {
	p.mu.RLock()
	sc, ok := p.sessions[SessionToken(r)]
	p.mu.RUnlock()
	return sc, ok
}

type jsonRPCReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCResp struct {
	JSONRPC string      `json:"jsonrpc"`
	ID      any         `json:"id"`
	Result  any         `json:"result,omitempty"`
	Error   *jsonRPCErr `json:"error,omitempty"`
}

type jsonRPCErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func (p *Proxy) handleMCP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	sc, ok := p.getSession(r)
	if !ok {
		http.Error(w, "invalid session token", http.StatusUnauthorized)
		return
	}
	var req jsonRPCReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxRequestBytes)).Decode(&req); err != nil {
		writeRPC(w, jsonRPCResp{JSONRPC: "2.0", Error: &jsonRPCErr{Code: -32700, Message: "parse error"}})
		return
	}

	switch req.Method {
	case "initialize":
		writeRPC(w, jsonRPCResp{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    "yaaf-mcp-proxy",
					"version": "0.1.0",
				},
			},
		})
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "tools/list":
		tools, err := p.listTools(r.Context(), sc)
		if err != nil {
			writeRPC(w, jsonRPCResp{JSONRPC: "2.0", ID: req.ID, Error: &jsonRPCErr{Code: -32000, Message: err.Error()}})
			return
		}
		writeRPC(w, jsonRPCResp{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"tools": tools}})
	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			writeRPC(w, jsonRPCResp{JSONRPC: "2.0", ID: req.ID, Error: &jsonRPCErr{Code: -32602, Message: "invalid params"}})
			return
		}
		// A call can wait for a person or an app for many minutes, and HTTP clients and
		// load balancers give up on a silent response long before that.
		stop := KeepAlive(w)
		defer stop() // also if the call panics
		ctx, done, ok := p.beginCall(r.Context(), sc)
		if !ok {
			stop()
			writeRPC(w, jsonRPCResp{JSONRPC: "2.0", ID: req.ID, Error: &jsonRPCErr{Code: -32000, Message: "the run has ended"}})
			return
		}
		defer done()
		res, err := p.callTool(ctx, sc, params.Name, params.Arguments)
		stop()
		if err != nil {
			writeRPC(w, jsonRPCResp{JSONRPC: "2.0", ID: req.ID, Error: &jsonRPCErr{Code: -32000, Message: err.Error()}})
			return
		}
		writeRPC(w, jsonRPCResp{JSONRPC: "2.0", ID: req.ID, Result: res})
	default:
		writeRPC(w, jsonRPCResp{JSONRPC: "2.0", ID: req.ID, Error: &jsonRPCErr{Code: -32601, Message: "method not found: " + req.Method}})
	}
}

func (p *Proxy) readsWeb(sc *SessionContext) bool {
	return sc.Agent.Tools.BuiltIn.WebFetch.Enabled && p.Web != nil
}

func (p *Proxy) listTools(ctx context.Context, sc *SessionContext) ([]mcpTool, error) {
	tools := make([]mcpTool, 0)

	if sc.Agent.Tools.BuiltIn.Memory {
		tools = append(tools,
			mcpTool{
				Name:        "memory_store",
				Description: "Store a persistent memory fact across threads and model harnesses.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"key":   map[string]any{"type": "string", "description": "Short key for this memory"},
						"value": map[string]any{"type": "string", "description": "Fact or preference to remember"},
					},
					"required": []string{"key", "value"},
				},
			},
			mcpTool{
				Name:        "memory_search",
				Description: "Search stored persistent memories for the current user.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"query": map[string]any{"type": "string", "description": "Search query (empty returns all)"},
					},
				},
			},
		)
	}

	if p.workBroker != nil {
		tools = append(tools, knowledgeTools(sc.Agent.Tools.BuiltIn.Collections)...)
	}
	if p.readsWeb(sc) {
		tools = append(tools, mcpTool{Name: webfetch.ToolName, Description: webfetch.Description, InputSchema: webfetch.InputSchema})
	}

	if sc.Box != nil {
		for _, t := range sc.Box.Tools() {
			tools = append(tools, mcpTool(t))
		}
	} else if sc.Agent.Tools.BuiltIn.Workspace.Enabled {
		tools = append(tools,
			mcpTool{
				Name:        "workspace_write_file",
				Description: "Write a text file into the thread's persistent workspace.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path":    map[string]any{"type": "string"},
						"content": map[string]any{"type": "string"},
					},
					"required": []string{"path", "content"},
				},
			},
			mcpTool{
				Name:        "workspace_read_file",
				Description: "Read a text file from the thread's persistent workspace.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path": map[string]any{"type": "string"},
					},
					"required": []string{"path"},
				},
			},
			mcpTool{
				Name:        "workspace_list_files",
				Description: "List files in the thread's persistent workspace.",
				InputSchema: map[string]any{
					"type":       "object",
					"properties": map[string]any{},
				},
			},
		)
	}

	if len(sc.Agent.Tools.BuiltIn.DelegateAgents) > 0 && p.delegationBroker != nil {
		tools = append(tools, mcpTool{
			Name:        "delegate_to_agent",
			Description: fmt.Sprintf("Delegate a sub-task to another authorized agent in this workspace. Allowed targetAgentId values: %s", strings.Join(sc.Agent.Tools.BuiltIn.DelegateAgents, ", ")),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"targetAgentId": map[string]any{"type": "string", "description": "ID of the target agent to invoke"},
					"prompt":        map[string]any{"type": "string", "description": "Task or question to delegate"},
				},
				"required": []string{"targetAgentId", "prompt"},
			},
		})
	}

	if p.workBroker != nil {
		tools = append(tools, taskTools(sc.Agent.Tools.BuiltIn.TaskAgents)...)
	}

	if _, ok := p.approvalBroker.(ActionBroker); ok {
		tools = append(tools, appActionTools(sc.Agent)...)
	}

	tools = append(tools, p.listGitHubTools(ctx, sc)...)

	// Discover tools from each configured external MCP server.
	for _, srv := range sc.Agent.Tools.MCPServers {
		var bearer string
		var missing error // why there is no credential to list with
		if srv.Auth.Type == "workspace-secret" || srv.Auth.Type == "workspace-oauth" {
			tok, err := p.workspaceCredential(ctx, sc, srv)
			if errors.Is(err, errReservedSecretRef) {
				// Never send a platform credential to an MCP server, not even to list tools.
				return nil, fmt.Errorf("discover mcp %s: %w", srv.Name, err)
			}
			// Other lookup failures list tools without credentials; calls report the error.
			bearer = tok
			missing = err
		}
		extTools, err := p.fetchRemoteTools(ctx, sc, srv, bearer)
		if err != nil && srv.Auth.Type == "workspace-oauth" {
			// The workspace's account isn't connected, or the provider has ended it, and
			// the server lists nothing without it. That is the admin's to fix, and must not
			// cost the agent its other tools.
			log.Printf("mcpproxy: run %s: leaving out MCP server %s: %v", sc.RunID, srv.Name, errors.Join(missing, err))
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("discover mcp %s: %w", srv.Name, err)
		}
		for _, t := range extTools {
			if ok, _ := spec.ServerAllowsTool(srv, t.Name); !ok {
				continue
			}
			if srv.Name == spec.AppServerName {
				// The workspace may have renamed a server to this. App actions win.
				if _, taken := appAction(sc.Agent, t.Name); taken {
					continue
				}
			}
			t.Name = srv.Name + "__" + t.Name
			tools = append(tools, t)
		}
	}

	return tools, nil
}

// authorize applies the agent's tool rules to a call, and waits for a person if they ask for
// that. It returns the arguments to use, or what to tell the model when the call must not be
// made. names are the names of the tool, its own first.
func (p *Proxy) authorize(ctx context.Context, sc *SessionContext, names []string, args map[string]any) (_ map[string]any, refusal string, _ error) {
	// Canonical colon form (e.g. "github:create_issue" or "workspace:write_file") for policy matching.
	policyName := spec.CanonicalToolName(names[0])

	// 1. Unified Governance & HITL Policy Gate (block / approve / warn / allow),
	// enforced identically across all harnesses at the Go Agent Plane boundary.
	decision := spec.EvaluateToolCall(names, args, sc.Agent, sc.Agent.Policies.DefaultAction)
	matchedPattern := ""
	if decision.MatchedRule != nil {
		matchedPattern = decision.MatchedRule.Pattern
	}

	blocked := func(d spec.ToolPolicyDecision, args map[string]any) string {
		pattern := ""
		if d.MatchedRule != nil {
			pattern = d.MatchedRule.Pattern
		}
		if sc.Emit != nil {
			sc.Emit(protocol.CanonicalEvent{
				RunID:     sc.RunID,
				ThreadID:  sc.ThreadID,
				AgentID:   sc.Agent.Metadata.ID,
				Harness:   sc.Agent.Runtime.Harness,
				Model:     sc.Agent.Runtime.Model,
				Type:      protocol.EventPolicyBlocked,
				Timestamp: time.Now().UTC(),
				Payload: map[string]any{
					"toolName": policyName,
					"action":   spec.PolicyActionBlock,
					"pattern":  pattern,
					"source":   d.Source,
					"reason":   d.Reason,
					"args":     args,
				},
			})
		}
		return "Tool execution blocked by policy: " + d.Reason
	}

	switch decision.Action {
	case spec.PolicyActionBlock:
		return nil, blocked(decision, args), nil

	case spec.PolicyActionWarn:
		if sc.Emit != nil {
			sc.Emit(protocol.CanonicalEvent{
				RunID:     sc.RunID,
				ThreadID:  sc.ThreadID,
				AgentID:   sc.Agent.Metadata.ID,
				Harness:   sc.Agent.Runtime.Harness,
				Model:     sc.Agent.Runtime.Model,
				Type:      protocol.EventPolicyWarning,
				Timestamp: time.Now().UTC(),
				Payload: map[string]any{
					"toolName": policyName,
					"action":   spec.PolicyActionWarn,
					"pattern":  matchedPattern,
					"source":   decision.Source,
					"reason":   decision.Reason,
					"args":     args,
				},
			})
		}

	case spec.PolicyActionApprove:
		if p.approvalBroker == nil {
			// Fail closed: without an approver the call can never be approved.
			return nil, fmt.Sprintf("Tool %s needs human approval, and no approver is configured on this agent plane.", policyName), nil
		}
		{
			callID := randomID("appr")
			reasonText := decision.Reason
			if reasonText == "" {
				reasonText = "Tool requires human-in-the-loop approval by agent policy"
			}
			if sc.Emit != nil {
				payload := map[string]any{
					"callId":   callID,
					"toolName": policyName,
					"args":     args,
					"reason":   reasonText,
					"pattern":  matchedPattern,
					"source":   decision.Source,
				}
				if sc.Agent.StaffApprovals() {
					// Tells a chat not to offer its user the answer. The control plane
					// enforces it from the run's record, not from this.
					payload["approvers"] = spec.ApproversStaff
				}
				sc.Emit(protocol.CanonicalEvent{
					RunID:     sc.RunID,
					ThreadID:  sc.ThreadID,
					AgentID:   sc.Agent.Metadata.ID,
					Harness:   sc.Agent.Runtime.Harness,
					Model:     sc.Agent.Runtime.Model,
					Type:      protocol.EventApprovalRequired,
					Timestamp: time.Now().UTC(),
					Payload:   payload,
				})
			}
			var (
				approved   bool
				reason     string
				editedArgs map[string]any
				err        error
			)
			over := sc.waiting()
			if eb, ok := p.approvalBroker.(EditedApprovalBroker); ok {
				approved, reason, editedArgs, err = eb.RequestApprovalWithEdits(ctx, sc.RunID, callID, policyName, args)
			} else {
				approved, reason, err = p.approvalBroker.RequestApproval(ctx, sc.RunID, callID, policyName, args)
			}
			over()
			if err == nil {
				err = ctx.Err() // answered just as the worker went away
			}
			if err != nil {
				approved, reason, editedArgs = false, "the agent stopped waiting", nil
			}
			if approved && editedArgs != nil {
				args = editedArgs
			}
			if sc.Emit != nil {
				resolvedPayload := map[string]any{
					"callId":   callID,
					"toolName": policyName,
					"approved": approved,
					"reason":   reason,
				}
				if editedArgs != nil {
					resolvedPayload["editedArgs"] = editedArgs
				}
				sc.Emit(protocol.CanonicalEvent{
					RunID:     sc.RunID,
					ThreadID:  sc.ThreadID,
					AgentID:   sc.Agent.Metadata.ID,
					Harness:   sc.Agent.Runtime.Harness,
					Model:     sc.Agent.Runtime.Model,
					Type:      protocol.EventApprovalResolved,
					Timestamp: time.Now().UTC(),
					Payload:   resolvedPayload,
				})
			}
			if err != nil {
				return nil, "", err
			}
			if !approved {
				return nil, fmt.Sprintf("Tool execution rejected by user: %s", reason), nil
			}
			if editedArgs != nil {
				// Whoever approves a call can't turn it into one that a rule blocks.
				if d := spec.EvaluateToolCall(names, args, sc.Agent, sc.Agent.Policies.DefaultAction); d.Action == spec.PolicyActionBlock {
					return nil, blocked(d, args), nil
				}
			}
		}
	}
	return args, "", nil
}

func (p *Proxy) callTool(ctx context.Context, sc *SessionContext, name string, args map[string]any) (map[string]any, error) {
	if args == nil {
		args = map[string]any{}
	}

	args, refusal, err := p.authorize(ctx, sc, []string{name}, args)
	if err != nil {
		return nil, err
	}
	if refusal != "" {
		return mcpTextResult(refusal, true), nil
	}
	policyName := spec.CanonicalToolName(name)

	if sc.Box != nil && sandboxtools.Has(name) {
		text, failed := sc.Box.Call(ctx, name, args)
		return sandboxtools.Result(text, failed), nil
	}

	if name == webfetch.ToolName {
		if !p.readsWeb(sc) {
			return mcpTextResult("Reading web pages is not enabled for this agent", true), nil
		}
		network := spec.SandboxNetwork{Access: spec.NetworkOpen}
		if sc.Network != nil {
			network = *sc.Network
		}
		return mcpTextResult(webfetch.Fetch(ctx, p.Web.Transport(network, sc.Agent.Tools.BuiltIn.WebFetch.Network()), args)), nil
	}

	// 2. Built-in Memory and Workspace tools, only when the agent enables them.
	switch name {
	case "memory_store", "memory_search":
		if !sc.Agent.Tools.BuiltIn.Memory {
			return mcpTextResult("Memory tools are not enabled for this agent", true), nil
		}
	case "workspace_write_file", "workspace_read_file", "workspace_list_files":
		if !sc.Agent.Tools.BuiltIn.Workspace.Enabled {
			return mcpTextResult("Workspace tools are not enabled for this agent", true), nil
		}
	}
	switch name {
	case "memory_store":
		key, _ := args["key"].(string)
		val, _ := args["value"].(string)
		if p.memory == nil {
			return mcpTextResult("Memory store not configured", true), nil
		}
		var emb []float32
		if p.embedder != nil {
			if vec, err := p.embedder.Embed(ctx, key+" "+val); err == nil {
				emb = vec
			}
		}
		err := p.memory.PutMemory(MemoryEntry{
			ID:        randomID("mem"),
			Scope:     memoryScope(sc),
			Key:       key,
			Value:     val,
			Embedding: emb,
			UpdatedAt: time.Now().UTC(),
		})
		if err != nil {
			return mcpTextResult("Failed to store memory: "+err.Error(), true), nil
		}
		return mcpTextResult(fmt.Sprintf("Stored memory %q = %q", key, val), false), nil

	case StartTaskTool, ListTasksTool:
		return p.callTaskTool(ctx, sc, name, args)

	case SearchKnowledgeTool, ReadDocumentTool:
		if len(sc.Agent.Tools.BuiltIn.Collections) == 0 {
			return mcpTextResult("This agent has no documents to search", true), nil
		}
		return p.askControlPlane(ctx, sc, name, args)

	case "delegate_to_agent":
		targetID, _ := args["targetAgentId"].(string)
		prompt, _ := args["prompt"].(string)
		targetID = strings.TrimSpace(targetID)
		if p.delegationBroker == nil {
			return mcpTextResult("Agent delegation is not enabled on this runtime", true), nil
		}
		allowed := false
		for _, id := range sc.Agent.Tools.BuiltIn.DelegateAgents {
			if strings.TrimSpace(id) == targetID {
				allowed = true
				break
			}
		}
		if !allowed {
			return mcpTextResult(fmt.Sprintf("Agent %q is not in tools.builtIn.delegateAgents allowlist", targetID), true), nil
		}
		if sc.Emit != nil {
			sc.Emit(protocol.CanonicalEvent{
				RunID:     sc.RunID,
				ThreadID:  sc.ThreadID,
				AgentID:   sc.Agent.Metadata.ID,
				Harness:   sc.Agent.Runtime.Harness,
				Model:     sc.Agent.Runtime.Model,
				Type:      protocol.EventSubagentSpawned,
				Timestamp: time.Now().UTC(),
				Payload: map[string]any{
					"targetAgentId": targetID,
					"prompt":        prompt,
				},
			})
		}
		tenant := ""
		if sc.Agent.Metadata.Labels != nil {
			tenant = sc.Agent.Metadata.Labels["tenantId"]
		}
		res, err := p.delegationBroker.DelegateToAgent(ctx, DelegationRequest{
			ParentRunID:    sc.RunID,
			ParentThreadID: sc.ThreadID,
			ParentAgentID:  sc.Agent.Metadata.ID,
			TenantID:       tenant,
			EndUserID:      sc.EndUserID,
			AccountID:      sc.AccountID,
			TargetAgentID:  targetID,
			Prompt:         prompt,
		})
		if err != nil {
			return mcpTextResult("Delegation failed: "+err.Error(), true), nil
		}
		if sc.Emit != nil {
			sc.Emit(protocol.CanonicalEvent{
				RunID:     sc.RunID,
				ThreadID:  sc.ThreadID,
				AgentID:   sc.Agent.Metadata.ID,
				Harness:   sc.Agent.Runtime.Harness,
				Model:     sc.Agent.Runtime.Model,
				Type:      protocol.EventSubagentEvent,
				Timestamp: time.Now().UTC(),
				Payload: map[string]any{
					"targetAgentId": res.TargetAgentID,
					"childRunId":    res.ChildRunID,
					"childThreadId": res.ChildThreadID,
					"finalText":     res.FinalText,
				},
			})
		}
		b, _ := json.Marshal(res)
		return mcpTextResult(string(b), false), nil

	case "memory_search":
		query, _ := args["query"].(string)
		if p.memory == nil {
			return mcpTextResult("[]", false), nil
		}
		entries, err := p.memory.SearchMemory(memoryScope(sc), query)
		if err != nil {
			return mcpTextResult("Search error: "+err.Error(), true), nil
		}
		b, _ := json.Marshal(entries)
		return mcpTextResult(string(b), false), nil

	case "workspace_write_file":
		rel, _ := args["path"].(string)
		content, _ := args["content"].(string)
		// The agent can put links in its workspace, which must not lead anywhere on this host.
		if _, err := workspace.SafePath(sc.WorkspaceDir, rel); err != nil {
			return mcpTextResult(err.Error(), true), nil
		}
		if err := workspace.WriteFileNoSymlinks(sc.WorkspaceDir, rel, []byte(content)); err != nil {
			return mcpTextResult(err.Error(), true), nil
		}
		if sc.Emit != nil {
			sc.Emit(protocol.CanonicalEvent{
				RunID:     sc.RunID,
				ThreadID:  sc.ThreadID,
				AgentID:   sc.Agent.Metadata.ID,
				Harness:   sc.Agent.Runtime.Harness,
				Model:     sc.Agent.Runtime.Model,
				Type:      protocol.EventArtifactCreated,
				Timestamp: time.Now().UTC(),
				Payload: map[string]any{
					"name":      rel,
					"sizeBytes": len(content),
				},
			})
		}
		return mcpTextResult(fmt.Sprintf("Wrote %d bytes to %s", len(content), rel), false), nil

	case "workspace_read_file":
		rel, _ := args["path"].(string)
		if _, err := workspace.SafePath(sc.WorkspaceDir, rel); err != nil {
			return mcpTextResult(err.Error(), true), nil
		}
		data, err := workspace.ReadFileNoSymlinks(sc.WorkspaceDir, rel, 0)
		if err != nil {
			return mcpTextResult("Read error: "+err.Error(), true), nil
		}
		return mcpTextResult(string(data), false), nil

	case "workspace_list_files":
		var files []string
		_ = filepath.Walk(sc.WorkspaceDir, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return nil
			}
			rel, _ := filepath.Rel(sc.WorkspaceDir, path)
			if !strings.HasPrefix(rel, ".yaaf") {
				files = append(files, filepath.ToSlash(rel))
			}
			return nil
		})
		b, _ := json.Marshal(files)
		return mcpTextResult(string(b), false), nil
	}

	// 3. External MCP Server call with Zero-Secret End-User OAuth token injection!
	parts := strings.SplitN(name, "__", 2)
	if len(parts) != 2 {
		return mcpTextResult("Unknown tool: "+name, true), nil
	}
	serverName, remoteToolName := parts[0], parts[1]
	if serverName == spec.AppServerName {
		if action, ok := appAction(sc.Agent, remoteToolName); ok {
			return p.callAppAction(ctx, sc, action, args)
		}
	}
	if serverName == GitHubServer && len(gitHubRepositories(sc)) > 0 {
		return p.callGitHubTool(ctx, sc, remoteToolName, args)
	}
	var target *spec.MCPServerSpec
	for i := range sc.Agent.Tools.MCPServers {
		if sc.Agent.Tools.MCPServers[i].Name == serverName {
			target = &sc.Agent.Tools.MCPServers[i]
			break
		}
	}
	if target == nil {
		return mcpTextResult("Unknown MCP server: "+serverName, true), nil
	}

	var bearerToken string
	if target.Auth.Type == "end-user-oauth" {
		if p.authBroker == nil {
			return mcpTextResult("OAuth auth broker not configured", true), nil
		}
		tok, ok, err := p.authBroker.GetAccessToken(ctx, ScopedEndUser(sessionTenant(sc), sc.AccountID, sc.EndUserID), target.Auth.Provider)
		if err != nil {
			return mcpTextResult("Auth lookup failed: "+err.Error(), true), nil
		}
		if !ok {
			// Pause and request inline end-user Connect Auth!
			connectURL, waitCh, err := p.authBroker.BeginConnectAuth(ctx, sc.RunID, ScopedEndUser(sessionTenant(sc), sc.AccountID, sc.EndUserID), target.Auth.Provider, target.Auth.Scopes)
			if err != nil {
				return mcpTextResult("Failed to begin OAuth connect flow: "+err.Error(), true), nil
			}
			if sc.Emit != nil {
				sc.Emit(protocol.CanonicalEvent{
					RunID:     sc.RunID,
					ThreadID:  sc.ThreadID,
					AgentID:   sc.Agent.Metadata.ID,
					Harness:   sc.Agent.Runtime.Harness,
					Model:     sc.Agent.Runtime.Model,
					Type:      protocol.EventAuthRequired,
					Timestamp: time.Now().UTC(),
					Payload: map[string]any{
						"provider":   target.Auth.Provider,
						"scopes":     target.Auth.Scopes,
						"connectUrl": connectURL,
						"toolName":   policyName,
					},
				})
			}
			over := sc.waiting()
			defer over()
			select {
			case <-waitCh:
				over()
				tok, ok, err = p.authBroker.GetAccessToken(ctx, ScopedEndUser(sessionTenant(sc), sc.AccountID, sc.EndUserID), target.Auth.Provider)
				if err != nil || !ok {
					return mcpTextResult("OAuth completed but token unavailable", true), nil
				}
				if sc.Emit != nil {
					sc.Emit(protocol.CanonicalEvent{
						RunID:     sc.RunID,
						ThreadID:  sc.ThreadID,
						AgentID:   sc.Agent.Metadata.ID,
						Harness:   sc.Agent.Runtime.Harness,
						Model:     sc.Agent.Runtime.Model,
						Type:      protocol.EventAuthResolved,
						Timestamp: time.Now().UTC(),
						Payload: map[string]any{
							"provider": target.Auth.Provider,
						},
					})
				}
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		bearerToken = tok
	} else if target.Auth.Type == "workspace-secret" || target.Auth.Type == "workspace-oauth" {
		tok, err := p.workspaceCredential(ctx, sc, *target)
		if err != nil {
			return mcpTextResult(err.Error(), true), nil
		}
		bearerToken = tok
	}

	return p.callRemoteTool(ctx, sc, *target, remoteToolName, args, bearerToken)
}

// MaxRequestBytes bounds one JSON-RPC request from a worker.
const MaxRequestBytes = sandboxtools.MaxRequest

// errReservedSecretRef marks a secretRef that names a platform credential
// (__llm:*, __webhook:*, __fleet:*, __cluster:*), which no MCP server may get.
var errReservedSecretRef = errors.New("MCP server secretRef is reserved for platform credentials")

func sessionTenant(sc *SessionContext) string {
	if sc != nil && sc.Agent.Metadata.Labels != nil {
		if t := strings.TrimSpace(sc.Agent.Metadata.Labels["tenantId"]); t != "" {
			return t
		}
	}
	return "default"
}

// ScopedEndUser names an end user across workspaces. End users of the default workspace
// keep their plain id, which is how connections were stored before workspaces existed;
// others become "tenant:<tenant>:user:<id>". A user of a customer account is always
// "tenant:<tenant>:account:<account>:user:<id>". An empty id stays empty.
func ScopedEndUser(tenant, account, endUserID string) string {
	// No end user is in the account that holds the workspace's own connections, whatever
	// a request says.
	if endUserID == "" || account == workspaceAccount {
		return ""
	}
	if tenant == "" {
		tenant = "default"
	}
	if account != "" {
		return AccountScope(tenant, account) + "user:" + endUserID
	}
	// A plain id must never read as another workspace's scoped one.
	if tenant == "default" && !strings.HasPrefix(endUserID, "tenant:") {
		return endUserID
	}
	return "tenant:" + tenant + ":user:" + endUserID
}

// AccountScope is what the scoped ids and memory scopes of an account's users start with.
// Neither a tenant nor an account id has a ":".
func AccountScope(tenant, account string) string {
	if tenant == "" {
		tenant = "default"
	}
	return "tenant:" + tenant + ":account:" + account + ":"
}

// workspaceAccount is not a valid account id (those start with a letter or digit), so no
// end user's scoped id can be WorkspaceConnection's.
const workspaceAccount = "_workspace"

// WorkspaceConnection is who a workspace's own connections belong to in the auth broker:
// the accounts that an admin connected for the whole workspace, as opposed to an end user's.
func WorkspaceConnection(tenant string) string {
	return AccountScope(tenant, workspaceAccount) + "user:workspace"
}

// IsWorkspaceConnection reports whether a scoped id is some workspace's WorkspaceConnection.
func IsWorkspaceConnection(scoped string) bool {
	tenant, account, _, ok := SplitScopedEndUser(scoped)
	return ok && account == workspaceAccount && scoped == WorkspaceConnection(tenant)
}

// SplitScopedEndUser undoes ScopedEndUser. ok is false for a malformed value.
func SplitScopedEndUser(scoped string) (tenant, account, endUserID string, ok bool) {
	rest, isScoped := strings.CutPrefix(scoped, "tenant:")
	if !isScoped {
		return "default", "", scoped, scoped != ""
	}
	tenant, rest, _ = strings.Cut(rest, ":")
	if after, has := strings.CutPrefix(rest, "account:"); has {
		if account, rest, _ = strings.Cut(after, ":"); account == "" {
			return "", "", "", false
		}
	}
	endUserID, found := strings.CutPrefix(rest, "user:")
	if !found || tenant == "" || endUserID == "" {
		return "", "", "", false
	}
	return tenant, account, endUserID, true
}

func memoryScope(sc *SessionContext) string {
	return MemoryScope(sessionTenant(sc), sc.AccountID, sc.EndUserID)
}

// MemoryScope is the scope of what agents remember about an end user.
func MemoryScope(tenant, account, endUserID string) string {
	switch {
	case account != "":
		return AccountScope(tenant, account) + "user:" + endUserID
	case tenant == "" || tenant == "default":
		return "user:" + endUserID
	}
	return "tenant:" + tenant + ":user:" + endUserID
}

// Headers that tell a tool server who a call is for, when its auth has sendIdentity. The
// values are percent-encoded. The account header is missing for a user without one.
const (
	EndUserHeader = "X-Yaaf-End-User-Id"
	AccountHeader = "X-Yaaf-Account-Id"
)

// setIdentity names the end user to a tool server that asked for it. The server can
// believe it because the request also carries the workspace's secret for that server:
// spec.MCPAuthSpec.CheckIdentity allows sendIdentity with nothing else.
func setIdentity(req *http.Request, sc *SessionContext, srv spec.MCPServerSpec, bearerToken string) {
	if !srv.Auth.SendIdentity || srv.Auth.Type != "workspace-secret" || bearerToken == "" {
		return
	}
	req.Header.Set(EndUserHeader, url.PathEscape(sc.EndUserID))
	if sc.AccountID != "" {
		req.Header.Set(AccountHeader, url.PathEscape(sc.AccountID))
	}
}

// errNotConnected is a workspace-oauth server whose account nobody has connected yet.
var errNotConnected = errors.New("not connected")

// workspaceCredential returns what yaaf sends to a server on the workspace's behalf: a
// secret from the vault, or the token of the account that an admin connected. It is ""
// for the other kinds of auth.
func (p *Proxy) workspaceCredential(ctx context.Context, sc *SessionContext, srv spec.MCPServerSpec) (string, error) {
	switch srv.Auth.Type {
	case "workspace-secret":
		return p.resolveWorkspaceSecret(ctx, sessionTenant(sc), srv.Auth.SecretRef)
	case "workspace-oauth":
		if p.authBroker == nil {
			return "", errors.New("OAuth auth broker not configured")
		}
		// Like a vault secret, the workspace's account goes only to servers an admin set up.
		if strings.TrimSpace(srv.ID) == "" {
			return "", fmt.Errorf("MCP server %s is not in the workspace catalog, so it can't use the workspace's %s account", srv.Name, srv.Auth.Provider)
		}
		tok, ok, err := p.authBroker.GetAccessToken(ctx, WorkspaceConnection(sessionTenant(sc)), srv.Auth.Provider)
		if err != nil {
			return "", fmt.Errorf("the workspace's %s account: %w", srv.Auth.Provider, err)
		}
		if !ok {
			return "", fmt.Errorf("the workspace's %s account is %w: an admin connects it in Studio under Integrations", srv.Auth.Provider, errNotConnected)
		}
		return tok, nil
	}
	return "", nil
}

// resolveWorkspaceSecret looks up the bearer token for a workspace-secret MCP
// server. Every path that sends a workspace secret to an MCP server (tools/list
// and tools/call) goes through here, so reserved refs are refused everywhere.
func (p *Proxy) resolveWorkspaceSecret(ctx context.Context, tenant, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", errors.New("MCP server workspace-secret is missing secretRef")
	}
	if spec.IsReservedSecretRef(ref) {
		return "", errReservedSecretRef
	}
	sb := p.getSecretBroker()
	if sb == nil {
		return "", errors.New("Workspace secret broker not configured")
	}
	lookupRef := ref
	if tenant != "" && tenant != "default" {
		lookupRef = "__tenant:" + tenant + ":secret:" + ref
	}
	tok, ok, err := sb.GetWorkspaceSecret(ctx, lookupRef)
	if err != nil {
		return "", fmt.Errorf("Workspace secret lookup failed: %w", err)
	}
	if !ok {
		return "", fmt.Errorf("Workspace secret %q not found in vault", ref)
	}
	return tok, nil
}

func (p *Proxy) getSecretBroker() SecretBroker {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.secretBroker
}

func (p *Proxy) fetchRemoteTools(ctx context.Context, sc *SessionContext, srv spec.MCPServerSpec, bearerToken string) ([]mcpTool, error) {
	raw, _, err := p.remoteRPC(ctx, sc, srv, bearerToken, "tools/list", nil, MaxToolListBytes)
	if err != nil {
		return nil, fmt.Errorf("remote tools/list: %w", err)
	}
	var rpcResp struct {
		Result struct {
			Tools []mcpTool `json:"tools"`
		} `json:"result"`
		Error *jsonRPCErr `json:"error"`
	}
	if err := json.Unmarshal(raw, &rpcResp); err != nil {
		return nil, fmt.Errorf("decode remote tools/list: %w", err)
	}
	if rpcResp.Error != nil {
		return nil, fmt.Errorf("remote tools/list error: %s", rpcResp.Error.Message)
	}
	return rpcResp.Result.Tools, nil
}

func (p *Proxy) callRemoteTool(ctx context.Context, sc *SessionContext, srv spec.MCPServerSpec, toolName string, args map[string]any, bearerToken string) (map[string]any, error) {
	raw, status, err := p.remoteRPC(ctx, sc, srv, bearerToken, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": args,
	}, maxToolResultBytes)
	if srv.Auth.Type == "workspace-oauth" && status == http.StatusUnauthorized {
		// yaaf learns that a grant has ended only when it refreshes. Until then the server
		// is the one that knows.
		return mcpTextResult(fmt.Sprintf("The server refused the workspace's %s account (HTTP 401): an admin connects it again in Studio under Integrations", srv.Auth.Provider), true), nil
	}
	if err != nil {
		return nil, fmt.Errorf("remote tools/call: %w", err)
	}
	var rpcResp struct {
		Result map[string]any `json:"result"`
		Error  *jsonRPCErr    `json:"error"`
	}
	if err := json.Unmarshal(raw, &rpcResp); err != nil {
		return nil, fmt.Errorf("decode remote tools/call: %w", err)
	}
	if rpcResp.Error != nil {
		return mcpTextResult(rpcResp.Error.Message, true), nil
	}
	return rpcResp.Result, nil
}

func mcpTextResult(text string, isError bool) map[string]any {
	return map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": text},
		},
		"isError": isError,
	}
}

// keepAliveEvery is how often a response that has no result yet sends a byte.
var keepAliveEvery = 15 * time.Second

// KeepAlive is sandboxtools.KeepAlive at this proxy's pace.
func KeepAlive(w http.ResponseWriter) (stop func() (started bool)) {
	return sandboxtools.KeepAlive(w, keepAliveEvery)
}

func writeRPC(w http.ResponseWriter, resp jsonRPCResp) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func randomID(prefix string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}

// loopbackAddr is the address local workers dial. A wildcard bind (0.0.0.0, ::)
// is reached on 127.0.0.1; drivers rewrite that host for their sandboxes.
func loopbackAddr(a net.Addr) string {
	tcp, ok := a.(*net.TCPAddr)
	if !ok || tcp.IP == nil || !tcp.IP.IsUnspecified() {
		return a.String()
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(tcp.Port))
}

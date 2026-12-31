package llmproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/runtime/netguard"
)

// ProviderTarget describes the upstream LLM API endpoint and credentials held strictly
// inside the Go Agent/Data Plane (never injected into sandboxed worker processes).
type ProviderTarget struct {
	BaseURL string
	APIKey  string
	Headers map[string]string
	// BlockPrivateNetworks refuses upstream connections to loopback, private,
	// link-local (cloud metadata) and other non-public addresses. The data
	// plane sets it for agent-chosen endpoints (runtime.providerBaseUrl), so an
	// agent spec cannot make the proxy fetch internal services. Endpoints the
	// operator configured (a local Ollama, simulators) leave it false.
	BlockPrivateNetworks bool
}

// Session binds a short-lived per-run sandbox token to its resolved upstream LLM targets.
type Session struct {
	Token     string
	RunID     string
	Providers map[string]ProviderTarget // keys: "anthropic" | "openai" | "pi" | "google"
	// Working, if set, is called for each model call, and what it returns when that is over.
	Working func() (over func()) `json:"-"`
}

// Proxy is the Zero-Secret LLM Gateway at the Go Agent Plane boundary.
// Sandboxed harness workers (Claude Agent SDK, OpenAI Agents SDK, Pi, Google ADK) receive
// ONLY an ephemeral per-run session token (`yaaf_sess_*`) and localhost proxy URLs; this
// proxy validates the session token, strips it, injects the real provider API key, and
// streams SSE responses back to the sandbox with zero buffering.
type Proxy struct {
	mu         sync.RWMutex
	sessions   map[string]*Session
	httpClient *http.Client
	// publicClient serves targets with BlockPrivateNetworks: it dials only
	// public addresses, checked on the resolved IP at connect time.
	publicClient *http.Client
	server       *http.Server
	ln           net.Listener
	addr         string
}

func New() *Proxy {
	return &Proxy{
		sessions:     make(map[string]*Session),
		httpClient:   newUpstreamClient(false),
		publicClient: newUpstreamClient(true),
	}
}

// newUpstreamClient builds the client for upstream model calls. It never
// follows redirects: Go forwards x-api-key and x-goog-api-key to a redirect's
// target, and a redirect could also reach a path or host the proxy refuses.
func newUpstreamClient(publicOnly bool) *http.Client {
	dialer := netguard.Dialer(15*time.Second, publicOnly, errPrivateUpstream)
	proxy := http.ProxyFromEnvironment
	if publicOnly {
		// The dial check must see the upstream's own address, not an egress
		// proxy's, so agent-chosen endpoints are dialed directly.
		proxy = nil
	}
	return &http.Client{
		// No total request timeout so long streaming LLM turns never get cut off prematurely;
		// request contexts handle cancellation and sandbox timeouts.
		Transport: &http.Transport{
			Proxy:                 proxy,
			DialContext:           dialer.DialContext,
			ResponseHeaderTimeout: 120 * time.Second,
			MaxIdleConns:          64,
			IdleConnTimeout:       90 * time.Second,
		},
		CheckRedirect: netguard.NoRedirects,
	}
}

var errPrivateUpstream = errors.New("upstream address is not public, or belongs to the machine yaaf runs on; agent-chosen provider endpoints may only reach public addresses")

// IsPublicIP reports whether ip is a globally routable unicast address (see
// netguard.IsPublicIP).
func IsPublicIP(ip net.IP) bool { return netguard.IsPublicIP(ip) }

// Start binds the LLM proxy on listenAddr (defaults to 127.0.0.1:0) and starts serving.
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
	return "http://" + p.addr, nil
}

// Handler serves the proxy's routes, under /llm/. Every request needs the
// session token of a run in progress.
func (p *Proxy) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/llm/", p.handleLLM)
	return mux
}

// BaseURL returns the root URL of the running proxy (e.g. http://127.0.0.1:54321).
func (p *Proxy) BaseURL() string {
	return "http://" + p.addr
}

// ProviderURL returns the localhost proxy base URL for a specific provider ("anthropic", "openai", "pi", "google").
func (p *Proxy) ProviderURL(provider string) string {
	return fmt.Sprintf("http://%s/llm/%s", p.addr, provider)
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

func (p *Proxy) RegisterSession(sess *Session) {
	if sess == nil || sess.Token == "" {
		return
	}
	p.mu.Lock()
	p.sessions[sess.Token] = sess
	p.mu.Unlock()
}

func (p *Proxy) UnregisterSession(token string) {
	p.mu.Lock()
	delete(p.sessions, token)
	p.mu.Unlock()
}

// HasSession reports whether token belongs to a run on this proxy.
func (p *Proxy) HasSession(token string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	_, ok := p.sessions[token]
	return ok
}

// SessionToken is the session token a worker's request carries, wherever its SDK puts it.
func SessionToken(r *http.Request) string {
	if k := strings.TrimSpace(r.Header.Get("x-api-key")); k != "" {
		return k
	}
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
			return strings.TrimSpace(auth[7:])
		}
		return auth
	}
	if k := strings.TrimSpace(r.Header.Get("x-goog-api-key")); k != "" {
		return k
	}
	return strings.TrimSpace(r.URL.Query().Get("key"))
}

func (p *Proxy) handleLLM(w http.ResponseWriter, r *http.Request) {
	p.mu.RLock()
	sess := p.sessions[SessionToken(r)]
	p.mu.RUnlock()
	p.ServeSession(w, r, sess)
}

// ServeSession answers a request, whose path starts with /llm/, for a session found
// elsewhere. A nil session is refused.
func (p *Proxy) ServeSession(w http.ResponseWriter, r *http.Request, sess *Session) {
	rest := strings.TrimPrefix(r.URL.Path, "/llm/")
	provider, suffix, _ := strings.Cut(rest, "/")
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		http.Error(w, "missing llm provider", http.StatusBadRequest)
		return
	}

	if sess == nil {
		http.Error(w, "invalid or expired llm proxy session token", http.StatusUnauthorized)
		return
	}

	target, ok := sess.Providers[provider]
	if !ok || strings.TrimSpace(target.BaseURL) == "" {
		http.Error(w, fmt.Sprintf("llm provider %q is not configured for this run", provider), http.StatusBadGateway)
		return
	}

	if !allowedLLMPath(r.Method, suffix) {
		http.Error(w, "path is not allowed through the llm proxy", http.StatusForbidden)
		return
	}
	upstreamURL, err := joinUpstreamURL(target.BaseURL, suffix, stripKeyParam(r.URL.Query()))
	if err != nil {
		http.Error(w, "invalid upstream url", http.StatusBadGateway)
		return
	}
	outReq, err := http.NewRequestWithContext(r.Context(), r.Method, upstreamURL, http.MaxBytesReader(w, r.Body, maxLLMRequestBytes))
	if err != nil {
		http.Error(w, "invalid upstream request: "+err.Error(), http.StatusBadGateway)
		return
	}

	// Copy safe headers while stripping sandbox session tokens and hop-by-hop headers.
	for k, vals := range r.Header {
		lk := strings.ToLower(k)
		switch lk {
		case "authorization", "x-api-key", "x-goog-api-key", "host", "connection", "keep-alive", "transfer-encoding", "te", "upgrade", "accept-encoding":
			continue
		}
		for _, v := range vals {
			outReq.Header.Add(k, v)
		}
	}

	// Inject real provider credentials strictly at the Go Data Plane boundary.
	switch provider {
	case "anthropic":
		if target.APIKey != "" {
			outReq.Header.Set("x-api-key", target.APIKey)
		}
		if outReq.Header.Get("anthropic-version") == "" {
			outReq.Header.Set("anthropic-version", "2023-06-01")
		}
	case "google":
		if target.APIKey != "" {
			outReq.Header.Set("Authorization", "Bearer "+target.APIKey)
			outReq.Header.Set("x-goog-api-key", target.APIKey)
		}
	case "gemini":
		// The native Gemini API reads Authorization as an OAuth token and
		// answers 401 to an API key there.
		if target.APIKey != "" {
			outReq.Header.Set("x-goog-api-key", target.APIKey)
		}
	default: // openai, pi, openai-compatible
		if target.APIKey != "" {
			outReq.Header.Set("Authorization", "Bearer "+target.APIKey)
		}
	}
	for hk, hv := range target.Headers {
		outReq.Header.Set(hk, hv)
	}

	if sess.Working != nil {
		defer sess.Working()()
	}
	client := p.httpClient
	if target.BlockPrivateNetworks {
		client = p.publicClient
	}
	resp, err := client.Do(outReq)
	if err != nil {
		http.Error(w, "upstream llm error: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	for k, vals := range resp.Header {
		lk := strings.ToLower(k)
		if lk == "connection" || lk == "keep-alive" || lk == "transfer-encoding" {
			continue
		}
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)

	flusher, canFlush := w.(http.Flusher)
	buf := make([]byte, 4096)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, wErr := w.Write(buf[:n]); wErr != nil {
				return
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if readErr != nil {
			if readErr != io.EOF {
				return
			}
			return
		}
	}
}

// maxLLMRequestBytes bounds one model request body.
const maxLLMRequestBytes = 32 << 20

// allowedLLMPath accepts the model API calls the harness SDKs make and refuses
// everything else (account, admin, file, assistants and fine-tuning APIs).
func allowedLLMPath(method, suffix string) bool {
	p := "/" + strings.TrimLeft(suffix, "/")
	if strings.Contains(p, "..") || strings.Contains(p, "//") || strings.ContainsAny(p, "\\%") {
		return false
	}
	if method == http.MethodGet {
		return llmModelsPath.MatchString(p)
	}
	return method == http.MethodPost && llmPostPath.MatchString(p)
}

var (
	// Anthropic, OpenAI and OpenAI-compatible (Pi, Ollama, vLLM) endpoints,
	// with or without a version prefix, and Gemini's model actions.
	llmPostPath   = regexp.MustCompile(`^(/v\d+(beta\d*|alpha\d*)?)?(/messages(/count_tokens)?|/chat/completions|/completions|/responses|/embeddings|/models/[A-Za-z0-9._-]+:(generateContent|streamGenerateContent|countTokens|embedContent|batchEmbedContents))$`)
	llmModelsPath = regexp.MustCompile(`^(/v\d+(beta\d*|alpha\d*)?)?/models(/[A-Za-z0-9._-]+)?$`)
)

// stripKeyParam drops the sandbox session token from query strings (Gemini SDKs
// send it as ?key=); the proxy injects the real key as a header instead.
func stripKeyParam(q url.Values) url.Values {
	q.Del("key")
	return q
}

func joinUpstreamURL(baseURL, suffix string, query url.Values) (string, error) {
	base, err := url.Parse(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return "", fmt.Errorf("invalid base url")
	}
	suf := strings.TrimLeft(suffix, "/")
	// Prevent double /v1/v1 when baseURL already includes /v1 and SDK also appends v1/...
	if strings.HasSuffix(base.Path, "/v1") && strings.HasPrefix(suf, "v1/") {
		suf = strings.TrimPrefix(suf, "v1/")
	}
	u := base
	if suf != "" {
		u = base.JoinPath(suf)
	}
	// Keep query parameters the base URL carries (e.g. Azure's ?api-version=);
	// they win over a worker-sent parameter of the same name.
	merged := url.Values{}
	for k, vs := range query {
		merged[k] = append([]string(nil), vs...)
	}
	for k, vs := range base.Query() {
		merged[k] = append([]string(nil), vs...)
	}
	u.RawQuery = merged.Encode()
	return u.String(), nil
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

package server

// Sign-in for MCP clients: an OAuth 2.1 authorization server for this server's own /mcp
// endpoint, and the API behind Studio's consent page and list of connected apps.
//
// Clients are identified by a client ID metadata document: their client_id is an https
// URL that this server fetches to learn their name and redirect addresses. They are
// public clients, so PKCE is required. People sign in to Studio as usual, then choose a
// workspace and permissions on the consent page.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

const (
	mcpPath = "/mcp"
	// connectAppPath is Studio's consent page.
	connectAppPath = "/connect-app"

	appRequestTTL    = 30 * time.Minute
	maxClientDoc     = 64 << 10
	maxOAuthParam    = 2048
	maxClientsCached = 512
)

var appPermissions = []string{enterprise.AppPermissionRead, enterprise.AppPermissionBuild, enterprise.AppPermissionPublish}

// oauthBase is the public origin MCP clients reach this server at, or "" when signing in
// with OAuth isn't possible: the public URL is this machine but the request came from
// elsewhere, so it wasn't configured.
func (s *Server) oauthBase(r *http.Request) string {
	u, err := url.Parse(s.PublicURL)
	if err != nil || u.Host == "" {
		return ""
	}
	if isLoopbackHost(u.Hostname()) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if !isLoopbackHost(strings.Trim(host, "[]")) {
			return ""
		}
	} else if u.Scheme != "https" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func isLoopbackHost(h string) bool {
	ip := net.ParseIP(h)
	return strings.EqualFold(h, "localhost") || (ip != nil && ip.IsLoopback())
}

func (s *Server) connectedAppRoutes() {
	s.mux.HandleFunc(mcpPath, s.handleMCP)
	s.mux.HandleFunc("GET /.well-known/oauth-protected-resource", s.handleResourceMetadata)
	s.mux.HandleFunc("GET /.well-known/oauth-protected-resource"+mcpPath, s.handleResourceMetadata)
	s.mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.handleAuthServerMetadata)
	s.mux.HandleFunc("GET /oauth/authorize", s.handleAppAuthorize)
	s.mux.HandleFunc("POST /oauth/token", s.handleAppToken)
	s.mux.HandleFunc("POST /oauth/revoke", s.handleAppRevoke)
	s.mux.HandleFunc("GET /v1/connected-apps", s.handleConnectedApps)
	s.mux.HandleFunc("DELETE /v1/connected-apps/{appId}", s.handleConnectedAppDelete)
	s.mux.HandleFunc("GET /v1/connected-apps/request", s.handleAppRequest)
	s.mux.HandleFunc("POST /v1/connected-apps/request", s.handleAppRequest)
}

// ---------------------------------------------------------------------------
// Discovery
// ---------------------------------------------------------------------------

func (s *Server) handleResourceMetadata(w http.ResponseWriter, r *http.Request) {
	base := s.oauthBase(r)
	if base == "" {
		writeErr(w, http.StatusNotFound, "signing in to /mcp is not set up on this server")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 base + mcpPath,
		"resource_name":            "yaaf",
		"authorization_servers":    []string{base},
		"scopes_supported":         appPermissions,
		"bearer_methods_supported": []string{"header"},
	})
}

func (s *Server) handleAuthServerMetadata(w http.ResponseWriter, r *http.Request) {
	base := s.oauthBase(r)
	if base == "" {
		writeErr(w, http.StatusNotFound, "signing in to /mcp is not set up on this server")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                         base,
		"authorization_endpoint":                         base + "/oauth/authorize",
		"token_endpoint":                                 base + "/oauth/token",
		"revocation_endpoint":                            base + "/oauth/revoke",
		"scopes_supported":                               append(slices.Clone(appPermissions), "offline_access"),
		"response_types_supported":                       []string{"code"},
		"response_modes_supported":                       []string{"query"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"revocation_endpoint_auth_methods_supported":     []string{"none"},
		"code_challenge_methods_supported":               []string{"S256"},
		"client_id_metadata_document_supported":          true,
		"authorization_response_iss_parameter_supported": true,
	})
}

// ---------------------------------------------------------------------------
// Clients
// ---------------------------------------------------------------------------

// oauthClient is what a client metadata document says about an app.
type oauthClient struct {
	ID           string   `json:"client_id"`
	Name         string   `json:"client_name"`
	RedirectURIs []string `json:"redirect_uris"`
}

type cachedClient struct {
	client oauthClient
	err    error
	until  time.Time
}

// Limits on fetching client documents, which strangers can ask for. Apps that worked
// before have room of their own, so new addresses can't crowd them out.
const (
	maxClientFetches      = 64
	maxKnownClientFetches = 16
	maxFetchesPerHost     = 8
	maxFetchesPerPair     = 2  // for one caller and one host
	maxFetchesPerCaller   = 16 // more, because people behind one proxy can share an address
)

var errClientFetchBusy = errors.New("too many apps are connecting at once; try again in a moment")

type clientFetch struct {
	done   chan struct{}
	client oauthClient
	err    error
}

// clientCache remembers client documents, and briefly the ones that failed, so requests
// from strangers can't make this server fetch an address over and over.
type clientCache struct {
	mu       sync.Mutex
	entries  map[string]cachedClient
	fetching map[string]*clientFetch // by client id
	busy     map[string]int          // fetches going on, by source and in total
}

func newClientCache() *clientCache {
	return &clientCache{entries: map[string]cachedClient{}, fetching: map[string]*clientFetch{}, busy: map[string]int{}}
}

func (c *clientCache) put(id string, e cachedClient) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.putLocked(id, e)
}

func (c *clientCache) putLocked(id string, e cachedClient) {
	if _, ok := c.entries[id]; !ok && len(c.entries) >= maxClientsCached {
		// Make room: expired failures, then other failures, then any.
		now := time.Now()
		for _, drop := range []func(cachedClient) bool{
			func(v cachedClient) bool { return v.err != nil && now.After(v.until) },
			func(v cachedClient) bool { return v.err != nil },
			func(cachedClient) bool { return true },
		} {
			for k, v := range c.entries {
				if len(c.entries) >= maxClientsCached && drop(v) {
					delete(c.entries, k)
				}
			}
		}
	}
	c.entries[id] = e
}

// get returns the client id names, calling fetch for one that isn't known. Requests for
// the same client wait for one fetch.
func (c *clientCache) get(ctx context.Context, id, caller string, fetch func(string) (oauthClient, time.Duration, error)) (oauthClient, error) {
	c.mu.Lock()
	old, ok := c.entries[id]
	if ok && time.Now().Before(old.until) {
		c.mu.Unlock()
		return old.client, old.err
	}
	known := ok && old.err == nil
	f := c.fetching[id]
	if f == nil {
		limits := map[string]int{"new": maxClientFetches, "caller " + caller: maxFetchesPerCaller, "host " + appHost(id): maxFetchesPerHost,
			"pair " + caller + " " + appHost(id): maxFetchesPerPair}
		if known {
			limits = map[string]int{"known": maxKnownClientFetches}
		}
		for k, limit := range limits {
			if c.busy[k] >= limit {
				c.mu.Unlock()
				if known {
					return old.client, nil
				}
				return oauthClient{}, errClientFetchBusy
			}
		}
		for k := range limits {
			c.busy[k]++
		}
		f = &clientFetch{done: make(chan struct{})}
		c.fetching[id] = f
		go func() { // not tied to the request: a caller that hangs up mustn't spoil it for others
			cl, ttl, err := fetch(id)
			c.mu.Lock()
			defer c.mu.Unlock()
			switch {
			case err == nil:
				c.putLocked(id, cachedClient{client: cl, until: time.Now().Add(ttl)})
			case known && !errors.Is(err, errBadClientDoc):
				// The app's site is having trouble. Keep what it said last.
				log.Printf("connected apps: refreshing client %q: %v", id, err)
				cl, err = old.client, nil
				c.putLocked(id, cachedClient{client: cl, until: time.Now().Add(time.Minute)})
			default:
				log.Printf("connected apps: client %q: %v", id, err)
				err = errors.New("the app's metadata document could not be read, or is not valid")
				c.putLocked(id, cachedClient{err: err, until: time.Now().Add(30 * time.Second)})
			}
			f.client, f.err = cl, err
			delete(c.fetching, id)
			for k := range limits {
				if c.busy[k]--; c.busy[k] <= 0 {
					delete(c.busy, k)
				}
			}
			close(f.done)
		}()
	}
	c.mu.Unlock()
	select {
	case <-f.done:
		return f.client, f.err
	case <-ctx.Done():
		return oauthClient{}, ctx.Err()
	}
}

// callerAddress is the address a request came from, for limits. Behind a trusted proxy
// that is the last forwarded one, which the proxy added; the others can be made up.
func (s *Server) callerAddress(r *http.Request) string {
	if s.TrustProxyHeaders {
		if vs := r.Header.Values("X-Forwarded-For"); len(vs) > 0 {
			last := vs[len(vs)-1]
			return strings.TrimSpace(last[strings.LastIndex(last, ",")+1:])
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func isASCII(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r > 127 })
}

// oauthClientByID fetches and checks the metadata document at a client_id.
func (s *Server) oauthClientByID(r *http.Request, id string) (oauthClient, error) {
	u, err := url.Parse(id)
	// http is only for tests and local development, where private addresses are allowed.
	// The consent page shows the host, so it can't have letters that look like others.
	if err != nil || (u.Scheme != "https" && !(s.AllowPrivateProbes && u.Scheme == "http")) || u.Host == "" || u.User != nil ||
		u.Fragment != "" || strings.Trim(u.Path, "/") == "" || u.String() != id || len(id) > maxOAuthParam || !isASCII(u.Host) ||
		slices.ContainsFunc(strings.Split(u.Path, "/"), func(p string) bool { return p == "." || p == ".." }) {
		return oauthClient{}, errors.New("client_id must be the https URL of a client metadata document")
	}
	return s.appClients.get(r.Context(), id, s.callerAddress(r), s.fetchOAuthClient)
}

// errBadClientDoc marks a document that was read and is wrong, or is gone.
var errBadClientDoc = errors.New("bad document")

func (s *Server) fetchOAuthClient(id string) (oauthClient, time.Duration, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, id, nil)
	if err != nil {
		return oauthClient{}, 0, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.probeClient(false).Do(req)
	if err != nil {
		return oauthClient{}, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		return oauthClient{}, 0, fmt.Errorf("status %d", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return oauthClient{}, 0, fmt.Errorf("%w: status %d", errBadClientDoc, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxClientDoc+1))
	if err != nil {
		return oauthClient{}, 0, err
	}
	if len(b) > maxClientDoc {
		return oauthClient{}, 0, fmt.Errorf("%w: too large", errBadClientDoc)
	}
	var c oauthClient
	if err := json.Unmarshal(b, &c); err != nil {
		return oauthClient{}, 0, fmt.Errorf("%w: %v", errBadClientDoc, err)
	}
	if c.ID != id {
		return oauthClient{}, 0, fmt.Errorf("%w: it is for client_id %q", errBadClientDoc, c.ID)
	}
	if len(c.RedirectURIs) == 0 {
		return oauthClient{}, 0, fmt.Errorf("%w: no redirect_uris", errBadClientDoc)
	}
	c.Name = cleanAppName(c.Name)
	if c.Name == "" {
		c.Name = appHost(id)
	}
	ttl := time.Hour
	for _, d := range strings.Split(resp.Header.Get("Cache-Control"), ",") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(strings.ToLower(d)), "max-age="); ok {
			if n, err := strconv.Atoi(v); err == nil {
				ttl = min(max(time.Duration(n)*time.Second, 5*time.Minute), 24*time.Hour)
			}
		}
	}
	return c, ttl, nil
}

// cleanAppName keeps an app's own name to one short printable line.
func cleanAppName(name string) string {
	name = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if !strconv.IsPrint(r) {
			return ' '
		}
		return r
	}, name)), " ")
	if rs := []rune(name); len(rs) > 60 {
		name = string(rs[:60])
	}
	return name
}

func appHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// allowsRedirect reports whether uri is one of the client's. Apps on the person's own
// computer listen on any port, so ports aren't compared for loopback addresses.
func (c oauthClient) allowsRedirect(uri string) bool {
	u, err := url.Parse(uri)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || strings.Contains(uri, "#") || !isASCII(u.Host) {
		return false
	}
	loopback := u.Scheme == "http" && isLoopbackHost(u.Hostname())
	if u.Scheme != "https" && !loopback {
		return false
	}
	if slices.Contains(c.RedirectURIs, uri) {
		return true
	}
	return loopback && slices.ContainsFunc(c.RedirectURIs, func(reg string) bool {
		o, err := url.Parse(reg)
		return err == nil && o.Scheme == "http" && isLoopbackHost(o.Hostname()) && o.Hostname() == u.Hostname() &&
			o.EscapedPath() == u.EscapedPath() && o.RawQuery == u.RawQuery
	})
}

// ---------------------------------------------------------------------------
// Authorization
// ---------------------------------------------------------------------------

// appRequest is an authorization request that passed its checks. It travels to the
// consent page and back signed, so unfinished ones take no storage.
type appRequest struct {
	ClientID    string   `json:"c"`
	RedirectURI string   `json:"r"`
	State       string   `json:"s,omitempty"`
	Challenge   string   `json:"p"`
	Permissions []string `json:"a"`
	Expires     int64    `json:"e"`
}

func (s *Server) appRequestMAC(payload string) []byte {
	mac := hmac.New(sha256.New, s.JWTSecret)
	mac.Write([]byte("yaaf connected app request\x00" + payload))
	return mac.Sum(nil)
}

func (s *Server) signAppRequest(q appRequest) string {
	b, _ := json.Marshal(q)
	payload := base64.RawURLEncoding.EncodeToString(b)
	return payload + "." + base64.RawURLEncoding.EncodeToString(s.appRequestMAC(payload))
}

func (s *Server) openAppRequest(raw string) (appRequest, bool) {
	payload, sig, _ := strings.Cut(raw, ".")
	mac, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(mac, s.appRequestMAC(payload)) {
		return appRequest{}, false
	}
	b, err := base64.RawURLEncoding.DecodeString(payload)
	var q appRequest
	if err != nil || json.Unmarshal(b, &q) != nil || time.Now().Unix() > q.Expires {
		return appRequest{}, false
	}
	return q, true
}

// appRedirect builds the address that sends the browser back to the app.
func (s *Server) appRedirect(base string, q appRequest, params url.Values) string {
	u, _ := url.Parse(q.RedirectURI)
	v := u.Query()
	for k, vs := range params {
		v[k] = vs
	}
	if q.State != "" {
		v.Set("state", q.State)
	}
	v.Set("iss", base)
	u.RawQuery = v.Encode()
	return u.String()
}

// GET /oauth/authorize checks an app's request and shows the consent page. It never sends
// the browser to the app by itself, not even with an error: anyone can publish a client
// document, so that would make this server an open redirector.
func (s *Server) handleAppAuthorize(w http.ResponseWriter, r *http.Request) {
	base := s.oauthBase(r)
	if base == "" {
		authorizeError(w, http.StatusNotFound, "This yaaf server isn't set up for connecting apps. Its operator needs to set the public URL.")
		return
	}
	in := r.URL.Query()
	for k, vs := range in {
		if len(vs) > 1 || len(vs[0]) > maxOAuthParam {
			authorizeError(w, http.StatusBadRequest, "The app sent a request that yaaf can't read ("+k+").")
			return
		}
	}
	client, err := s.oauthClientByID(r, in.Get("client_id"))
	if err != nil {
		authorizeError(w, http.StatusBadRequest, "yaaf can't identify this app: "+err.Error()+".")
		return
	}
	q := appRequest{ClientID: client.ID, RedirectURI: in.Get("redirect_uri"), State: in.Get("state"), Challenge: in.Get("code_challenge")}
	if !client.allowsRedirect(q.RedirectURI) {
		authorizeError(w, http.StatusBadRequest, "The app asked to send you to an address it isn't registered for, so yaaf stopped here.")
		return
	}
	fail := func(code, msg string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.WriteHeader(http.StatusBadRequest)
		_ = appErrorPage.Execute(w, map[string]string{
			"Name": client.Name, "Error": msg, "Host": appHost(q.RedirectURI),
			"Link": s.appRedirect(base, q, url.Values{"error": {code}, "error_description": {msg}}),
		})
	}
	if in.Get("response_type") != "code" {
		fail("unsupported_response_type", "response_type must be code")
		return
	}
	if b, err := base64.RawURLEncoding.DecodeString(q.Challenge); err != nil || len(b) != sha256.Size || in.Get("code_challenge_method") != "S256" {
		fail("invalid_request", "PKCE with code_challenge_method S256 is required")
		return
	}
	if res := in.Get("resource"); res != "" && res != base+mcpPath {
		fail("invalid_target", "resource must be "+base+mcpPath)
		return
	}
	asked := strings.Fields(in.Get("scope"))
	for _, p := range appPermissions {
		if slices.Contains(asked, p) {
			q.Permissions = append(q.Permissions, p)
		}
	}
	if len(q.Permissions) == 0 {
		q.Permissions = slices.Clone(appPermissions)
	}
	q.Expires = time.Now().Add(appRequestTTL).Unix()
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, connectAppPath+"?request="+url.QueryEscape(s.signAppRequest(q)), http.StatusFound)
}

// appErrorPage tells a person that an app's request was wrong, and lets them take the
// error back to it.
var appErrorPage = template.Must(template.New("").Parse(`<!doctype html>
<html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>Can't connect this app</title>
<h1>Can't connect this app</h1>
<p>{{.Name}} sent a request that yaaf can't use: {{.Error}}.</p>
<p><a rel="noreferrer" href="{{.Link}}">Go back to {{.Host}}</a></p>
</html>
`))

// authorizeError answers the browser of a person whose app sent a bad request.
func authorizeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	fmt.Fprintln(w, msg)
}

// GET  /v1/connected-apps/request?request= — what the consent page shows.
// POST /v1/connected-apps/request — the person's answer; returns where to send the browser.
func (s *Server) handleAppRequest(w http.ResponseWriter, r *http.Request) {
	base := s.oauthBase(r)
	p, method, ok := s.Governance.AuthenticateMethod(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "sign in required")
		return
	}
	if base == "" || method != enterprise.AuthMethodSession || p.Email == "" {
		writeErr(w, http.StatusForbidden, "only a person signed in to Studio can connect an app")
		return
	}
	var body struct {
		Request     string   `json:"request"`
		WorkspaceID string   `json:"workspaceId"`
		Permissions []string `json:"permissions"`
		Approve     bool     `json:"approve"`
	}
	if r.Method == http.MethodGet {
		body.Request = r.URL.Query().Get("request")
	} else if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	q, ok := s.openAppRequest(body.Request)
	if !ok {
		writeErr(w, http.StatusBadRequest, "this request has expired; go back to the app and connect again")
		return
	}
	client, err := s.oauthClientByID(r, q.ClientID)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	if !client.allowsRedirect(q.RedirectURI) { // the document changed since
		writeErr(w, http.StatusBadRequest, "this request is no longer valid; go back to the app and connect again")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	roles := s.Governance.TenantRoles(p)
	if len(roles) == 0 && s.Governance.Reload() == nil { // they may have just signed up on another instance
		roles = s.Governance.TenantRoles(p)
	}

	if r.Method == http.MethodGet {
		type workspace struct {
			ID   string          `json:"id"`
			Name string          `json:"name"`
			Role enterprise.Role `json:"role"`
		}
		list := []workspace{}
		for id, role := range roles {
			list = append(list, workspace{ID: id, Name: s.workspaceRecord(id).Name, Role: role})
		}
		slices.SortFunc(list, func(a, b workspace) int {
			if c := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
				return c
			}
			return strings.Compare(a.ID, b.ID)
		})
		writeJSON(w, http.StatusOK, map[string]any{
			"name":         client.Name,
			"clientHost":   appHost(client.ID),
			"redirectHost": appHost(q.RedirectURI),
			"local":        isLoopbackHost(appHost(q.RedirectURI)),
			"permissions":  q.Permissions,
			"email":        p.Email,
			"workspaces":   list,
		})
		return
	}

	if !body.Approve {
		writeJSON(w, http.StatusOK, map[string]any{"redirectTo": s.appRedirect(base, q, url.Values{
			"error": {"access_denied"}, "error_description": {"the person declined"}})})
		return
	}
	role, ok := roles[body.WorkspaceID]
	if !ok {
		writeErr(w, http.StatusForbidden, "you don't have access to this workspace")
		return
	}
	granted := []string{enterprise.AppPermissionRead} // the others need it
	for _, perm := range appPermissions {
		if perm == enterprise.AppPermissionPublish && role != enterprise.RoleAdmin {
			continue // or it would start to count if they became an admin later
		}
		if perm != enterprise.AppPermissionRead && slices.Contains(q.Permissions, perm) && slices.Contains(body.Permissions, perm) {
			granted = append(granted, perm)
		}
	}
	code, err := s.Governance.IssueAppCode(p, enterprise.ConnectedApp{
		TenantID: body.WorkspaceID, ClientID: client.ID, Name: client.Name, RedirectURI: q.RedirectURI, Permissions: granted,
	}, q.Challenge)
	if err != nil {
		log.Printf("connected apps: issuing a code: %v", err)
		writeErr(w, http.StatusInternalServerError, "could not connect the app; try again")
		return
	}
	p.TenantID, p.Role = body.WorkspaceID, role
	s.Governance.RecordAudit(p, "connected_app.approved", client.ID, map[string]any{"name": client.Name, "permissions": granted})
	writeJSON(w, http.StatusOK, map[string]any{"redirectTo": s.appRedirect(base, q, url.Values{"code": {code}})})
}

// ---------------------------------------------------------------------------
// Tokens
// ---------------------------------------------------------------------------

func oauthError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, map[string]any{"error": code, "error_description": msg})
}

// oauthForm reads a token or revocation request.
func oauthForm(w http.ResponseWriter, r *http.Request) (url.Values, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "the body must be form encoded")
		return nil, false
	}
	return r.PostForm, true
}

var (
	errPKCE     = errors.New("code_verifier does not match")
	errRedirect = errors.New("redirect_uri does not match the authorization request")
)

// POST /oauth/token
func (s *Server) handleAppToken(w http.ResponseWriter, r *http.Request) {
	base := s.oauthBase(r)
	if base == "" {
		oauthError(w, http.StatusNotFound, "invalid_request", "signing in to /mcp is not set up on this server")
		return
	}
	f, ok := oauthForm(w, r)
	if !ok {
		return
	}
	clientID := f.Get("client_id")
	if clientID == "" {
		oauthError(w, http.StatusBadRequest, "invalid_request", "client_id is required")
		return
	}
	if res := f.Get("resource"); res != "" && res != base+mcpPath {
		oauthError(w, http.StatusBadRequest, "invalid_target", "resource must be "+base+mcpPath)
		return
	}
	var (
		tokens enterprise.AppTokens
		err    error
	)
	switch f.Get("grant_type") {
	case "authorization_code":
		tokens, err = s.Governance.RedeemAppCode(f.Get("code"), func(c enterprise.AppCode) error {
			if c.App.ClientID != clientID {
				return enterprise.ErrAppGrant
			}
			// OAuth 2.1 clients may leave it out: PKCE ties the code to the request.
			if uri := f.Get("redirect_uri"); uri != "" && uri != c.App.RedirectURI {
				return errRedirect
			}
			sum := sha256.Sum256([]byte(f.Get("code_verifier")))
			if subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(c.Challenge)) != 1 {
				return errPKCE
			}
			return nil
		})
	case "refresh_token":
		tokens, err = s.Governance.RefreshApp(f.Get("refresh_token"), clientID)
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "grant_type must be authorization_code or refresh_token")
		return
	}
	switch {
	case errors.Is(err, enterprise.ErrAppGrant), errors.Is(err, errPKCE), errors.Is(err, errRedirect):
		oauthError(w, http.StatusBadRequest, "invalid_grant", err.Error())
		return
	case err != nil:
		log.Printf("connected apps: token: %v", err)
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "could not issue a token; try again")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  tokens.Access,
		"token_type":    "Bearer",
		"expires_in":    int(enterprise.AppAccessTokenTTL.Seconds()),
		"refresh_token": tokens.Refresh,
		"scope":         strings.Join(tokens.App.Permissions, " "),
	})
}

// POST /oauth/revoke (RFC 7009)
func (s *Server) handleAppRevoke(w http.ResponseWriter, r *http.Request) {
	f, ok := oauthForm(w, r)
	if !ok {
		return
	}
	app, ended, err := s.Governance.RevokeAppToken(f.Get("token"), f.Get("client_id"))
	if err != nil {
		log.Printf("connected apps: revoking: %v", err)
		oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "could not revoke the token; try again")
		return
	}
	if ended {
		s.Governance.RecordAudit(enterprise.Principal{TenantID: app.TenantID, Subject: app.Email, App: app.Name}, "connected_app.disconnected", app.ID, nil)
	}
	w.WriteHeader(http.StatusOK)
}

// ---------------------------------------------------------------------------
// Connected apps
// ---------------------------------------------------------------------------

// GET /v1/connected-apps — admins see everyone's connections to the workspace, other
// people their own.
func (s *Server) handleConnectedApps(w http.ResponseWriter, r *http.Request) {
	p, ok := s.authorize(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	email := p.Email
	if s.Governance.RequireRole(p, enterprise.RoleAdmin) {
		email = ""
	} else if email == "" {
		writeErr(w, http.StatusForbidden, "API keys need the admin role to list connected apps")
		return
	}
	apps, err := s.Governance.ListConnectedApps(s.ownTenant(p), email)
	if err != nil {
		log.Printf("connected apps: listing: %v", err)
		writeErr(w, http.StatusInternalServerError, "could not list connected apps; try again")
		return
	}
	mcpURL := ""
	if base := s.oauthBase(r); base != "" {
		mcpURL = base + mcpPath
	}
	writeJSON(w, http.StatusOK, map[string]any{"apps": apps, "mcpUrl": mcpURL})
}

func (s *Server) handleConnectedAppDelete(w http.ResponseWriter, r *http.Request) {
	p, ok := s.authorize(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	app, found := s.Governance.ConnectedApp(r.PathValue("appId"))
	own := p.Email != "" && app.Email == p.Email
	if !found || app.TenantID != s.ownTenant(p) || (!own && !s.Governance.RequireRole(p, enterprise.RoleAdmin)) {
		writeErr(w, http.StatusNotFound, "connected app not found")
		return
	}
	if err := s.Governance.RevokeConnectedApp(app.ID); err != nil {
		log.Printf("connected apps: disconnecting: %v", err)
		writeErr(w, http.StatusInternalServerError, "could not disconnect the app; try again")
		return
	}
	s.Governance.RecordAudit(p, "connected_app.disconnected", app.ID, map[string]any{"name": app.Name, "email": app.Email})
	writeJSON(w, http.StatusOK, map[string]any{"status": "disconnected"})
}

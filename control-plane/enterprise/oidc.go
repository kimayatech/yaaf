package enterprise

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// OIDCClient implements the OpenID Connect authorization code flow with PKCE for
// Studio single sign-on, and verifies RS256-signed ID tokens against the IdP's JWKS.
type OIDCClient struct {
	HTTP *http.Client
	// Pending, when set, keeps in-flight logins outside this process so a callback
	// can land on any replica.
	Pending PendingStore

	mu      sync.Mutex
	pending map[string]oidcPending // state -> pending login
	disc    map[string]oidcDiscovery
	jwks    map[string]map[string]*rsa.PublicKey // jwks_uri -> kid -> key
}

type oidcPending struct {
	Org          string    `json:"org,omitempty"`
	Nonce        string    `json:"nonce"`
	CodeVerifier string    `json:"codeVerifier"`
	RedirectURI  string    `json:"redirectUri"`
	ReturnTo     string    `json:"returnTo"`
	CreatedAt    time.Time `json:"createdAt"`
}

// PendingStore keeps in-flight OIDC logins by state.
type PendingStore interface {
	SavePending(state string, data []byte) error
	// TakePending returns and deletes the login, so a state is used once.
	TakePending(state string) ([]byte, bool, error)
}

// OIDCPendingStore returns a PendingStore backed by the Governance Persistence, or
// nil when Governance keeps state in memory only.
func (g *Governance) OIDCPendingStore() PendingStore {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.persist == nil {
		return nil
	}
	return govPending{p: g.persist, kind: StateOIDCPending}
}

type govPending struct {
	p    Persistence
	kind string
}

func (s govPending) SavePending(state string, data []byte) error {
	return s.p.SaveState(s.kind, state, data)
}

func (s govPending) TakePending(state string) ([]byte, bool, error) {
	b, ok, err := s.p.GetState(s.kind, state)
	if err != nil || !ok {
		return nil, false, err
	}
	if err := s.p.DeleteState(s.kind, state); err != nil {
		return nil, false, err
	}
	return b, true, nil
}

type oidcDiscovery struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
}

// OIDCIdentity is the verified identity asserted by the IdP.
type OIDCIdentity struct {
	Issuer  string
	Subject string
	Email   string
	Name    string
}

const oidcPendingTTL = 10 * time.Minute

// maxCachedProviders bounds what is remembered about identity providers.
const maxCachedProviders = 1000

func NewOIDCClient() *OIDCClient {
	return &OIDCClient{
		HTTP:    &http.Client{Timeout: 10 * time.Second},
		pending: make(map[string]oidcPending),
		disc:    make(map[string]oidcDiscovery),
		jwks:    make(map[string]map[string]*rsa.PublicKey),
	}
}

func (c *OIDCClient) discover(ctx context.Context, issuer string) (oidcDiscovery, error) {
	c.mu.Lock()
	d, ok := c.disc[issuer]
	c.mu.Unlock()
	if ok {
		return d, nil
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, issuer+"/.well-known/openid-configuration", nil)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return d, fmt.Errorf("oidc discovery: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return d, fmt.Errorf("oidc discovery: HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&d); err != nil {
		return d, fmt.Errorf("oidc discovery: %w", err)
	}
	if strings.TrimRight(d.Issuer, "/") != issuer {
		return d, fmt.Errorf("oidc discovery: issuer mismatch (%q != %q)", d.Issuer, issuer)
	}
	if d.AuthorizationEndpoint == "" || d.TokenEndpoint == "" || d.JWKSURI == "" {
		return d, errors.New("oidc discovery: missing endpoints")
	}
	c.mu.Lock()
	if len(c.disc) >= maxCachedProviders {
		clear(c.disc)
	}
	c.disc[issuer] = d
	c.mu.Unlock()
	return d, nil
}

// AuthURL starts a login and returns the IdP authorization URL and the state. The
// caller must bind the state to the browser (a cookie) and pass it back to Exchange,
// which defeats login CSRF. returnTo must be a same-origin path; anything else falls back to "/".
func (c *OIDCClient) AuthURL(ctx context.Context, cfg SSOConfig, redirectURI, returnTo string) (string, string, error) {
	d, err := c.discover(ctx, cfg.Issuer)
	if err != nil {
		return "", "", err
	}
	state := randomToken(16)
	nonce := randomToken(16)
	verifier := randomToken(32)
	challenge := sha256.Sum256([]byte(verifier))

	c.mu.Lock()
	now := time.Now()
	for k, p := range c.pending {
		if now.Sub(p.CreatedAt) > oidcPendingTTL {
			delete(c.pending, k)
		}
	}
	pend := oidcPending{
		Org:          cfg.Org,
		Nonce:        nonce,
		CodeVerifier: verifier,
		RedirectURI:  redirectURI,
		ReturnTo:     SafeReturnTo(returnTo),
		CreatedAt:    now,
	}
	if c.Pending == nil {
		if len(c.pending) >= maxPendingLogins {
			c.mu.Unlock()
			return "", "", errors.New("too many sign-ins in progress; try again in a few minutes")
		}
		c.pending[state] = pend
	}
	c.mu.Unlock()
	if c.Pending != nil {
		b, _ := json.Marshal(pend)
		if err := c.Pending.SavePending(state, b); err != nil {
			return "", "", fmt.Errorf("saving sign-in state: %w", err)
		}
	}

	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", cfg.ClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", "openid email profile")
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(challenge[:]))
	q.Set("code_challenge_method", "S256")
	sep := "?"
	if strings.Contains(d.AuthorizationEndpoint, "?") {
		sep = "&"
	}
	return d.AuthorizationEndpoint + sep + q.Encode(), state, nil
}

// maxPendingLogins bounds in-memory pending logins.
const maxPendingLogins = 10_000

// SafeReturnTo keeps only same-origin absolute paths, defeating open redirects.
func SafeReturnTo(p string) string {
	if p == "" || !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.HasPrefix(p, "/\\") {
		return "/"
	}
	return p
}

// Exchange completes a login: it redeems the code, verifies the ID token and returns
// the identity plus the path to return the browser to.
// browserState is the state bound to the browser by AuthURL's caller; it must match.
func (c *OIDCClient) Exchange(ctx context.Context, cfg SSOConfig, state, browserState, code string) (OIDCIdentity, string, error) {
	if state == "" || subtle.ConstantTimeCompare([]byte(state), []byte(browserState)) != 1 {
		return OIDCIdentity{}, "", errors.New("this sign-in was started in another browser or tab; please start again")
	}
	var p oidcPending
	ok := false
	if c.Pending != nil {
		b, found, err := c.Pending.TakePending(state)
		if err != nil {
			return OIDCIdentity{}, "", fmt.Errorf("reading sign-in state: %w", err)
		}
		ok = found && json.Unmarshal(b, &p) == nil
	} else {
		c.mu.Lock()
		p, ok = c.pending[state]
		delete(c.pending, state)
		c.mu.Unlock()
	}
	if !ok || p.Org != cfg.Org || time.Since(p.CreatedAt) > oidcPendingTTL {
		return OIDCIdentity{}, "", errors.New("sign-in expired or was already used; please try again")
	}
	d, err := c.discover(ctx, cfg.Issuer)
	if err != nil {
		return OIDCIdentity{}, "", err
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", p.RedirectURI)
	form.Set("client_id", cfg.ClientID)
	form.Set("code_verifier", p.CodeVerifier)
	if cfg.ClientSecret != "" {
		form.Set("client_secret", cfg.ClientSecret)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, d.TokenEndpoint, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return OIDCIdentity{}, "", fmt.Errorf("token exchange: %w", err)
	}
	defer resp.Body.Close()
	var tok struct {
		IDToken string `json:"id_token"`
		Error   string `json:"error"`
		Desc    string `json:"error_description"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tok)
	if resp.StatusCode != http.StatusOK || tok.IDToken == "" {
		msg := tok.Error
		if tok.Desc != "" {
			msg += ": " + tok.Desc
		}
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return OIDCIdentity{}, "", fmt.Errorf("token exchange failed: %s", msg)
	}

	claims, err := c.verifyIDToken(ctx, d, tok.IDToken)
	if err != nil {
		return OIDCIdentity{}, "", err
	}
	if iss, _ := claims["iss"].(string); strings.TrimRight(iss, "/") != cfg.Issuer {
		return OIDCIdentity{}, "", errors.New("id token: issuer mismatch")
	}
	if !audienceContains(claims["aud"], cfg.ClientID) {
		return OIDCIdentity{}, "", errors.New("id token: audience mismatch")
	}
	// With several audiences, the token must say it was issued to us (OIDC Core 3.1.3.7).
	azp, _ := claims["azp"].(string)
	if auds, multi := claims["aud"].([]any); multi && len(auds) > 1 && azp == "" {
		return OIDCIdentity{}, "", errors.New("id token: azp required with multiple audiences")
	}
	if azp != "" && azp != cfg.ClientID {
		return OIDCIdentity{}, "", errors.New("id token: authorized party mismatch")
	}
	now := time.Now().Unix()
	if exp, ok := claims["exp"].(float64); !ok || int64(exp) < now-60 {
		return OIDCIdentity{}, "", errors.New("id token: expired")
	}
	if iat, ok := claims["iat"].(float64); ok && int64(iat) > now+300 {
		return OIDCIdentity{}, "", errors.New("id token: issued in the future")
	}
	if n, _ := claims["nonce"].(string); n != p.Nonce {
		return OIDCIdentity{}, "", errors.New("id token: nonce mismatch")
	}
	id := OIDCIdentity{Issuer: cfg.Issuer}
	id.Subject, _ = claims["sub"].(string)
	id.Email, _ = claims["email"].(string)
	id.Name, _ = claims["name"].(string)
	if id.Subject == "" {
		return OIDCIdentity{}, "", errors.New("id token: missing subject")
	}
	verified, hasVerified := claims["email_verified"].(bool)
	if s, ok := claims["email_verified"].(string); ok { // some IdPs send "true"
		verified, hasVerified = s == "true", true
	}
	if hasVerified && !verified {
		return OIDCIdentity{}, "", errors.New("your email address is not verified with the identity provider")
	}
	if !hasVerified && !cfg.AllowUnverifiedEmail {
		return OIDCIdentity{}, "", errors.New("the identity provider didn't confirm your email is verified; an admin can allow this IdP in SSO settings")
	}
	if id.Email == "" && cfg.AllowUnverifiedEmail {
		if upn, ok := claims["preferred_username"].(string); ok && strings.Contains(upn, "@") {
			id.Email = upn
		}
	}
	return id, p.ReturnTo, nil
}

func audienceContains(aud any, clientID string) bool {
	switch v := aud.(type) {
	case string:
		return v == clientID
	case []any:
		for _, a := range v {
			if s, ok := a.(string); ok && s == clientID {
				return true
			}
		}
	}
	return false
}

func (c *OIDCClient) verifyIDToken(ctx context.Context, d oidcDiscovery, raw string) (map[string]any, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, errors.New("id token: malformed")
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.New("id token: malformed header")
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(hb, &hdr); err != nil {
		return nil, errors.New("id token: malformed header")
	}
	if hdr.Alg != "RS256" {
		return nil, fmt.Errorf("id token: unsupported alg %q (RS256 required)", hdr.Alg)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("id token: malformed signature")
	}
	key, err := c.key(ctx, d.JWKSURI, hdr.Kid, false)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig); err != nil {
		// Keys may have rotated: refresh once.
		key, err2 := c.key(ctx, d.JWKSURI, hdr.Kid, true)
		if err2 != nil || rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig) != nil {
			return nil, errors.New("id token: invalid signature")
		}
	}
	pb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("id token: malformed payload")
	}
	var claims map[string]any
	if err := json.Unmarshal(pb, &claims); err != nil {
		return nil, errors.New("id token: malformed payload")
	}
	return claims, nil
}

func (c *OIDCClient) key(ctx context.Context, jwksURI, kid string, refresh bool) (*rsa.PublicKey, error) {
	c.mu.Lock()
	keys, ok := c.jwks[jwksURI]
	c.mu.Unlock()
	if !ok || refresh || keys[kid] == nil {
		fetched, err := c.fetchJWKS(ctx, jwksURI)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		if len(c.jwks) >= maxCachedProviders {
			clear(c.jwks)
		}
		c.jwks[jwksURI] = fetched
		c.mu.Unlock()
		keys = fetched
	}
	if k := keys[kid]; k != nil {
		return k, nil
	}
	if kid == "" && len(keys) == 1 {
		for _, k := range keys {
			return k, nil
		}
	}
	return nil, fmt.Errorf("id token: signing key %q not found in JWKS", kid)
}

func (c *OIDCClient) fetchJWKS(ctx context.Context, uri string) (map[string]*rsa.PublicKey, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("jwks: %w", err)
	}
	defer resp.Body.Close()
	var set struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			Use string `json:"use"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&set); err != nil {
		return nil, fmt.Errorf("jwks: %w", err)
	}
	out := make(map[string]*rsa.PublicKey)
	for _, k := range set.Keys {
		if k.Kty != "RSA" || (k.Use != "" && k.Use != "sig") {
			continue
		}
		nb, err1 := base64.RawURLEncoding.DecodeString(k.N)
		eb, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil {
			continue
		}
		e := new(big.Int).SetBytes(eb)
		if !e.IsInt64() || e.Int64() < 3 {
			continue
		}
		out[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: int(e.Int64())}
	}
	if len(out) == 0 {
		return nil, errors.New("jwks: no usable RSA signing keys")
	}
	return out, nil
}

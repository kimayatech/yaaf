package channels

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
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

// DefaultTeamsOpenIDMetadataURL is the Azure Bot Framework v1 OpenID Connect metadata document.
const DefaultTeamsOpenIDMetadataURL = "https://login.botframework.com/v1/.well-known/openidconfiguration"

// DefaultTeamsIssuer is the issuer of Bot Framework service tokens, used when
// the OpenID metadata document does not state one.
const DefaultTeamsIssuer = "https://api.botframework.com"

// teamsJWKSMinRefresh is the shortest gap between two JWKS refreshes, so
// unauthenticated requests carrying random kids cannot make us refetch the
// metadata on every call.
const teamsJWKSMinRefresh = time.Minute

// Limits on what is kept: workspaces choose the metadata URL.
const (
	maxTeamsJWKS     = 200
	maxTeamsKeys     = 50
	maxTeamsKeyBytes = 1024 // of the modulus
)

// teamsJWKSRetry is the shortest gap after a refresh that failed.
const teamsJWKSRetry = 10 * time.Second

type teamsJWKSCache struct {
	mu          sync.RWMutex
	refreshMu   sync.Mutex                // one refresh at a time (singleflight)
	keys        map[string]*rsa.PublicKey // kid -> RSA public key
	issuer      string
	fetched     time.Time
	lastAttempt time.Time
	endpoint    string
}

// teamsJWKS holds one cache per metadata URL. Workspaces may use different ones, and a
// key from one must never verify a token for another.
var teamsJWKS sync.Map // metadata URL -> *teamsJWKSCache

func teamsJWKSFor(openIDURL string) *teamsJWKSCache {
	if c, ok := teamsJWKS.Load(openIDURL); ok {
		return c.(*teamsJWKSCache)
	}
	// Forget the ones that settings no longer point to, and the oldest past the limit.
	n, oldest, oldestUsed := 0, any(nil), time.Now()
	teamsJWKS.Range(func(k, v any) bool {
		c := v.(*teamsJWKSCache)
		c.mu.RLock()
		last := c.lastAttempt
		c.mu.RUnlock()
		if !last.IsZero() && time.Since(last) > time.Hour {
			teamsJWKS.Delete(k)
			return true
		}
		n++
		if last.Before(oldestUsed) {
			oldest, oldestUsed = k, last
		}
		return true
	})
	if n >= maxTeamsJWKS && oldest != nil {
		teamsJWKS.Delete(oldest)
	}
	c, _ := teamsJWKS.LoadOrStore(openIDURL, &teamsJWKSCache{keys: map[string]*rsa.PublicKey{}})
	return c.(*teamsJWKSCache)
}

type openIDConfig struct {
	Issuer  string `json:"issuer"`
	JWKSURI string `json:"jwks_uri"`
}

type jwksDoc struct {
	Keys []struct {
		Kty string `json:"kty"`
		Kid string `json:"kid"`
		N   string `json:"n"`
		E   string `json:"e"`
	} `json:"keys"`
}

func (c *teamsJWKSCache) getKey(cl *http.Client, allowPrivate bool, openIDURL, kid string) (*rsa.PublicKey, error) {
	c.mu.RLock()
	if c.endpoint == openIDURL && time.Since(c.fetched) < 30*time.Minute {
		if pub, ok := c.keys[kid]; ok {
			c.mu.RUnlock()
			return pub, nil
		}
	}
	c.mu.RUnlock()

	// Refresh at most once per teamsJWKSMinRefresh, and only one at a time.
	// Callers that arrive while a refresh runs wait for it and reuse its keys.
	c.refreshMu.Lock()
	c.mu.RLock()
	stale := c.endpoint != openIDURL || time.Since(c.fetched) >= 30*time.Minute
	sinceLast := time.Since(c.lastAttempt)
	c.mu.RUnlock()
	if stale && sinceLast < teamsJWKSRetry {
		c.refreshMu.Unlock()
		return nil, errors.New("teams signing keys are unavailable")
	}
	if stale || sinceLast >= teamsJWKSMinRefresh {
		c.mu.Lock()
		c.lastAttempt = time.Now()
		c.mu.Unlock()
		if err := c.refresh(cl, allowPrivate, openIDURL); err != nil {
			c.refreshMu.Unlock()
			return nil, err
		}
	}
	c.refreshMu.Unlock()
	c.mu.RLock()
	defer c.mu.RUnlock()
	if kid != "" {
		if pub, ok := c.keys[kid]; ok {
			return pub, nil
		}
		return nil, fmt.Errorf("jwks key %q not found", kid)
	}
	// If token omitted kid and JWKS has a single RSA key, use it.
	if len(c.keys) == 1 {
		for _, pub := range c.keys {
			return pub, nil
		}
	}
	return nil, errors.New("missing kid in JWT header")
}

func (c *teamsJWKSCache) refresh(cl *http.Client, allowPrivate bool, openIDURL string) error {
	if cl == nil {
		cl = newGuardedChannelClient(allowPrivate)
	}
	if err := validateMetadataURL(openIDURL, allowPrivate); err != nil {
		return fmt.Errorf("invalid teams openid url: %w", err)
	}
	resp, err := cl.Get(openIDURL)
	if err != nil {
		return fmt.Errorf("fetch teams openid config: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("teams openid config HTTP %d", resp.StatusCode)
	}
	var meta openIDConfig
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxChannelBody)).Decode(&meta); err != nil {
		return err
	}
	if meta.JWKSURI == "" {
		return errors.New("teams openid config missing jwks_uri")
	}
	if err := validateMetadataURL(meta.JWKSURI, allowPrivate); err != nil {
		return fmt.Errorf("invalid teams jwks_uri: %w", err)
	}
	jResp, err := cl.Get(meta.JWKSURI)
	if err != nil {
		return fmt.Errorf("fetch teams jwks: %w", err)
	}
	defer jResp.Body.Close()
	if jResp.StatusCode != http.StatusOK {
		return fmt.Errorf("teams jwks HTTP %d", jResp.StatusCode)
	}
	var doc jwksDoc
	if err := json.NewDecoder(io.LimitReader(jResp.Body, maxChannelBody)).Decode(&doc); err != nil {
		return err
	}
	parsed := make(map[string]*rsa.PublicKey, len(doc.Keys))
	for _, k := range doc.Keys {
		if k.Kty != "RSA" || k.N == "" || k.E == "" {
			continue
		}
		nBytes, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil || len(nBytes) > maxTeamsKeyBytes || len(parsed) >= maxTeamsKeys {
			continue
		}
		eBytes, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil {
			continue
		}
		var e int
		for _, b := range eBytes {
			e = (e << 8) | int(b)
		}
		if e <= 0 {
			continue
		}
		parsed[k.Kid] = &rsa.PublicKey{
			N: new(big.Int).SetBytes(nBytes),
			E: e,
		}
	}
	issuer := strings.TrimRight(meta.Issuer, "/")
	if issuer == "" {
		issuer = DefaultTeamsIssuer
	}
	c.mu.Lock()
	c.keys = parsed
	c.issuer = issuer
	c.fetched = time.Now()
	c.endpoint = openIDURL
	c.mu.Unlock()
	return nil
}

func validateMetadataURL(raw string, allowPrivate bool) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return errors.New("must be a valid URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && !(allowPrivate && scheme == "http") {
		return errors.New("must use https://")
	}
	return nil
}

// verifyTeamsRS256JWT verifies an Azure Bot Framework RS256 Bearer JWT using OpenID
// discovery + JWKS. It returns the token's serviceUrl claim, "" when it has none.
func verifyTeamsRS256JWT(cl *http.Client, allowPrivate bool, openIDURL, expectedAud, authHeader string) (string, bool) {
	if openIDURL == "" {
		openIDURL = DefaultTeamsOpenIDMetadataURL
	}
	keys := teamsJWKSFor(openIDURL)
	tok := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return "", false
	}
	rawHdr, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", false
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(rawHdr, &hdr); err != nil || hdr.Alg != "RS256" {
		return "", false
	}
	pub, err := keys.getKey(cl, allowPrivate, openIDURL, hdr.Kid)
	if err != nil {
		return "", false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", false
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err != nil {
		return "", false
	}
	rawClaims, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", false
	}
	var claims struct {
		Aud string `json:"aud"`
		Iss string `json:"iss"`
		Exp int64  `json:"exp"`
		Nbf int64  `json:"nbf"`
		// Matches serviceurl too: encoding/json ignores case.
		ServiceURL string `json:"serviceUrl"`
	}
	if err := json.Unmarshal(rawClaims, &claims); err != nil {
		return "", false
	}
	now := time.Now().Unix()
	if expectedAud != "" && claims.Aud != expectedAud {
		return "", false
	}
	keys.mu.RLock()
	wantIss := keys.issuer
	keys.mu.RUnlock()
	if wantIss == "" {
		wantIss = DefaultTeamsIssuer
	}
	if strings.TrimRight(claims.Iss, "/") != wantIss {
		return "", false
	}
	// Bot Framework tokens always carry exp; a token without one is refused.
	if claims.Exp <= 0 || now > claims.Exp+30 {
		return "", false
	}
	if claims.Nbf > 0 && now+30 < claims.Nbf {
		return "", false
	}
	// Microsoft's tokens for a bot always name the service they come from.
	if claims.ServiceURL == "" && openIDURL == DefaultTeamsOpenIDMetadataURL {
		return "", false
	}
	return claims.ServiceURL, true
}

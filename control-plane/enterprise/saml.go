package enterprise

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/crewjam/saml"
	"github.com/crewjam/saml/samlsp"
)

// SAML 2.0 single sign-on for Studio, built on github.com/crewjam/saml.
//
// The flow is SP-initiated only:
//
//  1. Start builds an AuthnRequest and redirects the browser to the IdP with the
//     HTTP-Redirect binding. RelayState is an opaque, single-use key for the
//     pending login, which remembers the request ID (so the response must answer
//     this request) and a browser-binding secret that the caller puts in a cookie.
//  2. The IdP posts the signed Response to the ACS. ACS verifies it (signature,
//     audience, recipient, InResponseTo, validity window, replay) and parks the
//     identity under a short-lived finish token.
//  3. The ACS redirects to Finish with that token. The redirect is a top-level GET,
//     so the SameSite=Lax binding cookie comes along (the cross-site POST in step 2
//     does not carry it); Finish checks the cookie against the pending login, which
//     defeats login CSRF the same way the OIDC state cookie does.
//
// IdP-initiated logins are refused: they can't be bound to a browser.

// SAML paths, relative to the control plane's origin. They sit under
// /v1/auth/sso so the SSO state cookie (path /v1/auth/sso) reaches Finish.
const (
	SAMLMetadataPath = "/v1/auth/sso/saml/metadata"
	SAMLACSPath      = "/v1/auth/sso/saml/acs"
	SAMLFinishPath   = "/v1/auth/sso/saml/finish"
)

// SSOPath is the address of a single sign-on endpoint ("start", "callback",
// "saml/acs", ...), relative to the control plane's origin. Each organization with its
// own identity provider has its own addresses, so that one provider's answer can never
// be taken for another's.
func SSOPath(org, endpoint string) string {
	if org == "" {
		return "/v1/auth/sso/" + endpoint
	}
	return "/v1/auth/sso/org/" + org + "/" + endpoint
}

// IsSAMLACSPath reports whether path is where an identity provider posts its answer.
func IsSAMLACSPath(path string) bool {
	if rest, ok := strings.CutPrefix(path, "/v1/auth/sso/org/"); ok {
		org, endpoint, _ := strings.Cut(rest, "/")
		return org != "" && endpoint == "saml/acs"
	}
	return path == SAMLACSPath
}

const (
	samlPendingTTL  = 10 * time.Minute
	samlFinishTTL   = 2 * time.Minute
	samlMetadataTTL = time.Hour
)

// State kinds for SAML.
const (
	StateSAMLPending = "saml_pending"
	stateSAMLSPKey   = "saml_sp"
)

// SAMLProvider runs the SP side of SAML sign-in.
type SAMLProvider struct {
	HTTP *http.Client
	// Pending, when set, keeps in-flight logins outside this process so the ACS
	// and Finish can land on any replica.
	Pending PendingStore
	// Keys returns the SP signing key and certificate. Governance.SAMLKeyPair
	// generates and persists one on first use.
	Keys func() (crypto.Signer, *x509.Certificate, error)

	mu      sync.Mutex
	pending map[string][]byte
	meta    map[string]samlMeta
	replay  *samlsp.MemoryReplayCache
}

type samlMeta struct {
	ed      *saml.EntityDescriptor
	fetched time.Time
}

type samlPending struct {
	Org          string    `json:"org,omitempty"`
	RequestID    string    `json:"requestId"`
	ReturnTo     string    `json:"returnTo"`
	BrowserState string    `json:"browserState"` // SHA-256 of the cookie value, hex
	CreatedAt    time.Time `json:"createdAt"`
}

type samlFinished struct {
	Org          string      `json:"org,omitempty"`
	Identity     SSOIdentity `json:"identity"`
	ReturnTo     string      `json:"returnTo"`
	BrowserState string      `json:"browserState"`
	CreatedAt    time.Time   `json:"createdAt"`
}

// NewSAMLProvider returns a provider; set Keys (and Pending for several replicas).
func NewSAMLProvider() *SAMLProvider {
	return &SAMLProvider{
		HTTP:    &http.Client{Timeout: 10 * time.Second},
		pending: make(map[string][]byte),
		meta:    make(map[string]samlMeta),
		replay:  samlsp.NewMemoryReplayCache(100_000),
	}
}

// SAMLPendingStore returns a PendingStore for SAML logins backed by the Governance
// Persistence, or nil when Governance keeps state in memory only.
func (g *Governance) SAMLPendingStore() PendingStore {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.persist == nil {
		return nil
	}
	return govPending{p: g.persist, kind: StateSAMLPending}
}

// ---------------------------------------------------------------------------
// SP key pair
// ---------------------------------------------------------------------------

type persistedSAMLKey struct {
	KeyPEM  string `json:"keyPem"`
	CertPEM string `json:"certPem"`
}

// SAMLKeyPair returns the workspace's SAML SP signing key and self-signed
// certificate, generating and persisting them on first use. IdPs pin this
// certificate from the SP metadata, so it must survive restarts.
func (g *Governance) SAMLKeyPair() (crypto.Signer, *x509.Certificate, error) {
	g.samlKeyMu.Lock()
	defer g.samlKeyMu.Unlock()
	if g.samlKey != nil {
		return g.samlKey, g.samlCert, nil
	}
	p := g.Persistence()
	if p != nil {
		if raw, ok, err := p.GetState(StateSSO, stateSAMLSPKey); err != nil {
			return nil, nil, err
		} else if ok {
			k, c, err := decodeSAMLKey(raw)
			if err != nil {
				return nil, nil, fmt.Errorf("stored SAML key: %w", err)
			}
			g.samlKey, g.samlCert = k, c
			return k, c, nil
		}
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "yaaf control plane SAML SP"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, err
	}
	if p != nil {
		rec := persistedSAMLKey{
			KeyPEM:  string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
			CertPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		}
		b, _ := json.Marshal(rec)
		if err := p.SaveState(StateSSO, stateSAMLSPKey, b); err != nil {
			return nil, nil, err
		}
		// Another replica may have saved its own key at the same moment; settle on
		// whatever the store holds so every replica signs with the same key.
		if raw, ok, err := p.GetState(StateSSO, stateSAMLSPKey); err == nil && ok {
			if k, c, err := decodeSAMLKey(raw); err == nil {
				g.samlKey, g.samlCert = k, c
				return k, c, nil
			}
		}
	}
	g.samlKey, g.samlCert = key, cert
	return key, cert, nil
}

func decodeSAMLKey(raw []byte) (crypto.Signer, *x509.Certificate, error) {
	var rec persistedSAMLKey
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, nil, err
	}
	kb, _ := pem.Decode([]byte(rec.KeyPEM))
	cb, _ := pem.Decode([]byte(rec.CertPEM))
	if kb == nil || cb == nil {
		return nil, nil, errors.New("malformed PEM")
	}
	key, err := x509.ParsePKCS1PrivateKey(kb.Bytes)
	if err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return nil, nil, err
	}
	return key, cert, nil
}

// ---------------------------------------------------------------------------
// Configuration checks
// ---------------------------------------------------------------------------

// validateSAMLConfig checks the IdP metadata settings when SAML is enabled.
func validateSAMLConfig(c SSOConfig) error {
	c.SAMLMetadata = strings.TrimSpace(c.SAMLMetadata)
	c.SAMLMetadataXML = strings.TrimSpace(c.SAMLMetadataXML)
	if c.SAMLMetadata == "" && c.SAMLMetadataXML == "" {
		return errors.New("an IdP metadata URL or metadata XML is required to enable SAML")
	}
	if c.SAMLMetadataXML != "" {
		ed, err := samlsp.ParseMetadata([]byte(c.SAMLMetadataXML))
		if err != nil {
			return fmt.Errorf("IdP metadata XML: %v", err)
		}
		if len(ed.IDPSSODescriptors) == 0 {
			return errors.New("IdP metadata XML has no IDPSSODescriptor")
		}
	}
	if c.SAMLMetadata != "" {
		u, err := url.Parse(c.SAMLMetadata)
		if err != nil || u.Host == "" {
			return errors.New("IdP metadata URL is not a valid URL")
		}
		if u.Scheme != "https" && !(u.Scheme == "http" && isLoopbackHost(u.Hostname())) {
			return errors.New("IdP metadata URL must use https")
		}
	}
	return nil
}

func isLoopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// ---------------------------------------------------------------------------
// Service provider
// ---------------------------------------------------------------------------

// idpMetadata returns the IdP metadata, from the pasted XML or the metadata URL
// (cached for an hour; a stale copy is used if a refresh fails).
func (s *SAMLProvider) idpMetadata(ctx context.Context, cfg SSOConfig) (*saml.EntityDescriptor, error) {
	if x := strings.TrimSpace(cfg.SAMLMetadataXML); x != "" {
		return samlsp.ParseMetadata([]byte(x))
	}
	raw := strings.TrimSpace(cfg.SAMLMetadata)
	if raw == "" {
		return nil, errors.New("SAML is not configured: no IdP metadata")
	}
	s.mu.Lock()
	m, ok := s.meta[raw]
	s.mu.Unlock()
	if ok && time.Since(m.fetched) < samlMetadataTTL {
		return m.ed, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("IdP metadata URL: %w", err)
	}
	ed, err := samlsp.FetchMetadata(ctx, s.HTTP, *u)
	if err != nil {
		if ok {
			return m.ed, nil
		}
		return nil, fmt.Errorf("fetching IdP metadata: %w", err)
	}
	s.mu.Lock()
	if len(s.meta) >= maxCachedProviders {
		clear(s.meta)
	}
	s.meta[raw] = samlMeta{ed: ed, fetched: time.Now()}
	s.mu.Unlock()
	return ed, nil
}

// ServiceProvider builds the SP for this workspace. origin is the control plane's
// external origin (scheme://host), which fixes the entity ID and ACS URL.
// org is the organization whose identity provider it is, "" for the operator's.
// idp may be nil when only the SP metadata is needed.
func (s *SAMLProvider) ServiceProvider(origin, org string, idp *saml.EntityDescriptor) (*saml.ServiceProvider, error) {
	if s.Keys == nil {
		return nil, errors.New("SAML keys are not configured")
	}
	key, cert, err := s.Keys()
	if err != nil {
		return nil, err
	}
	mdURL, err := url.Parse(origin + SSOPath(org, "saml/metadata"))
	if err != nil {
		return nil, err
	}
	acsURL, _ := url.Parse(origin + SSOPath(org, "saml/acs"))
	return &saml.ServiceProvider{
		EntityID:                         mdURL.String(),
		Key:                              key,
		Certificate:                      cert,
		MetadataURL:                      *mdURL,
		AcsURL:                           *acsURL,
		IDPMetadata:                      idp,
		AuthnNameIDFormat:                saml.UnspecifiedNameIDFormat,
		AssertionConsumerServiceBindings: []string{saml.HTTPPostBinding},
		AllowIDPInitiated:                false,
		ReplayCache:                      s.replay,
	}, nil
}

// Metadata returns the SP metadata XML for the admin to give the IdP.
func (s *SAMLProvider) Metadata(origin, org string) ([]byte, error) {
	sp, err := s.ServiceProvider(origin, org, nil)
	if err != nil {
		return nil, err
	}
	return xmlMarshalIndent(sp.Metadata())
}

// Start begins a login. It returns the IdP URL to redirect to and a browser-binding
// value for the caller to set as a cookie and pass back to Finish.
func (s *SAMLProvider) Start(ctx context.Context, cfg SSOConfig, origin, returnTo string) (string, string, error) {
	idp, err := s.idpMetadata(ctx, cfg)
	if err != nil {
		return "", "", err
	}
	sp, err := s.ServiceProvider(origin, cfg.Org, idp)
	if err != nil {
		return "", "", err
	}
	loc := sp.GetSSOBindingLocation(saml.HTTPRedirectBinding)
	if loc == "" {
		return "", "", errors.New("the IdP metadata has no HTTP-Redirect single sign-on endpoint")
	}
	req, err := sp.MakeAuthenticationRequest(loc, saml.HTTPRedirectBinding, saml.HTTPPostBinding)
	if err != nil {
		return "", "", err
	}
	relay := randomToken(24)
	browser := randomToken(24)
	if err := s.save(relay, samlPending{
		Org:          cfg.Org,
		RequestID:    req.ID,
		ReturnTo:     SafeReturnTo(returnTo),
		BrowserState: hashHex(browser),
		CreatedAt:    time.Now().UTC(),
	}); err != nil {
		return "", "", err
	}
	u, err := req.Redirect(relay, sp)
	if err != nil {
		return "", "", err
	}
	return u.String(), browser, nil
}

// ACS verifies the IdP's POSTed response and returns a single-use finish token.
// r must already be parsed with ParseForm.
func (s *SAMLProvider) ACS(r *http.Request, cfg SSOConfig, origin string) (string, error) {
	relay := r.PostForm.Get("RelayState")
	if relay == "" {
		return "", errors.New("Sign-in must start from Studio. Go back and choose Continue with SSO.")
	}
	var p samlPending
	if ok, err := s.take(relay, &p); err != nil {
		return "", err
	} else if !ok || p.Org != cfg.Org || time.Since(p.CreatedAt) > samlPendingTTL {
		return "", errors.New("This sign-in attempt has expired. Start again.")
	}
	idp, err := s.idpMetadata(r.Context(), cfg)
	if err != nil {
		return "", err
	}
	sp, err := s.ServiceProvider(origin, cfg.Org, idp)
	if err != nil {
		return "", err
	}
	assertion, err := sp.ParseResponse(r, []string{p.RequestID})
	if err != nil {
		var ire *saml.InvalidResponseError
		if errors.As(err, &ire) && ire.PrivateErr != nil {
			return "", fmt.Errorf("the identity provider's response was rejected: %v", ire.PrivateErr)
		}
		return "", fmt.Errorf("the identity provider's response was rejected: %v", err)
	}
	id := samlIdentity(assertion, idp.EntityID)
	token := randomToken(24)
	if err := s.save("done:"+token, samlFinished{
		Org: p.Org, Identity: id, ReturnTo: p.ReturnTo, BrowserState: p.BrowserState, CreatedAt: time.Now().UTC(),
	}); err != nil {
		return "", err
	}
	return token, nil
}

// Finish redeems the token from ACS. org is the one the login was started for, and
// browserState the cookie set at Start.
func (s *SAMLProvider) Finish(org, token, browserState string) (SSOIdentity, string, error) {
	var f samlFinished
	ok, err := s.take("done:"+token, &f)
	if err != nil {
		return SSOIdentity{}, "", err
	}
	if !ok || f.Org != org || time.Since(f.CreatedAt) > samlFinishTTL {
		return SSOIdentity{}, "", errors.New("This sign-in attempt has expired. Start again.")
	}
	if browserState == "" || subtle.ConstantTimeCompare([]byte(hashHex(browserState)), []byte(f.BrowserState)) != 1 {
		return SSOIdentity{}, "", errors.New("This sign-in was started in a different browser. Start again from Studio.")
	}
	return f.Identity, f.ReturnTo, nil
}

func (s *SAMLProvider) save(key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if s.Pending != nil {
		return s.Pending.SavePending(key, b)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, raw := range s.pending { // drop abandoned logins
		var t struct {
			CreatedAt time.Time `json:"createdAt"`
		}
		if json.Unmarshal(raw, &t) == nil && now.Sub(t.CreatedAt) > samlPendingTTL {
			delete(s.pending, k)
		}
	}
	s.pending[key] = b
	return nil
}

func (s *SAMLProvider) take(key string, v any) (bool, error) {
	var b []byte
	if s.Pending != nil {
		raw, ok, err := s.Pending.TakePending(key)
		if err != nil || !ok {
			return false, err
		}
		b = raw
	} else {
		s.mu.Lock()
		raw, ok := s.pending[key]
		delete(s.pending, key)
		s.mu.Unlock()
		if !ok {
			return false, nil
		}
		b = raw
	}
	return true, json.Unmarshal(b, v)
}

// samlIdentity maps an assertion to an SSO identity. Subject is the NameID, unless
// it is transient (different on every login), in which case the member isn't bound
// to it.
func samlIdentity(a *saml.Assertion, idpEntityID string) SSOIdentity {
	id := SSOIdentity{Issuer: idpEntityID}
	if a.Issuer.Value != "" {
		id.Issuer = a.Issuer.Value
	}
	var nameID, nameIDFormat string
	if a.Subject != nil && a.Subject.NameID != nil {
		nameID = strings.TrimSpace(a.Subject.NameID.Value)
		nameIDFormat = a.Subject.NameID.Format
	}
	if nameIDFormat != string(saml.TransientNameIDFormat) {
		id.Subject = nameID
	}
	attrs := map[string]string{}
	for _, st := range a.AttributeStatements {
		for _, at := range st.Attributes {
			if len(at.Values) == 0 {
				continue
			}
			v := strings.TrimSpace(at.Values[0].Value)
			if v == "" {
				continue
			}
			for _, k := range []string{at.Name, at.FriendlyName} {
				if k != "" {
					attrs[strings.ToLower(k)] = v
				}
			}
		}
	}
	first := func(keys ...string) string {
		for _, k := range keys {
			if v := attrs[strings.ToLower(k)]; v != "" {
				return v
			}
		}
		return ""
	}
	id.Email = first(
		"email", "mail", "emailaddress", "urn:oid:0.9.2342.19200300.100.1.3",
		"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress",
	)
	if id.Email == "" && (nameIDFormat == string(saml.EmailAddressNameIDFormat) || strings.Contains(nameID, "@")) {
		id.Email = nameID
	}
	id.Name = first(
		"displayname", "name", "cn", "urn:oid:2.5.4.3", "urn:oid:2.16.840.1.113730.3.1.241",
		"http://schemas.microsoft.com/identity/claims/displayname",
	)
	if id.Name == "" {
		given := first("givenname", "firstname", "urn:oid:2.5.4.42", "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/givenname")
		sur := first("sn", "surname", "lastname", "urn:oid:2.5.4.4", "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/surname")
		id.Name = strings.TrimSpace(given + " " + sur)
	}
	return id
}

func xmlMarshalIndent(v any) ([]byte, error) {
	b, err := xml.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append([]byte(xml.Header), b...), nil
}

func hashHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return fmt.Sprintf("%x", sum[:])
}

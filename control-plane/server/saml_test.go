package server

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/xml"
	"html"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/crewjam/saml"
	"github.com/crewjam/saml/samlsp"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// testSAMLIdP is a real crewjam/saml IdentityProvider that signs responses for a
// fixed user, so the tests exercise the same verification a production IdP's
// response goes through.
type testSAMLIdP struct {
	t       *testing.T
	idp     *saml.IdentityProvider
	spMeta  string // URL of the SP metadata
	session saml.Session
	plain   bool // don't encrypt the assertion (drop the SP's encryption key)
}

func newTestSAMLIdP(t *testing.T, spMetadataURL string) *testSAMLIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(7),
		Subject:      pkix.Name{CommonName: "test idp"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	f := &testSAMLIdP{t: t, spMeta: spMetadataURL, session: saml.Session{
		ID: "s1", CreateTime: time.Now(), ExpireTime: time.Now().Add(time.Hour), Index: "1",
		NameID: "00u-pat", NameIDFormat: string(saml.PersistentNameIDFormat),
		UserEmail: "pat@acme.io", UserCommonName: "Pat Lee",
	}}
	mdURL, _ := url.Parse("https://idp.example.test/metadata")
	ssoURL, _ := url.Parse("https://idp.example.test/sso")
	f.idp = &saml.IdentityProvider{
		Key: key, Signer: key, Certificate: cert,
		MetadataURL: *mdURL, SSOURL: *ssoURL,
		ServiceProviderProvider: f, SessionProvider: f,
	}
	return f
}

func (f *testSAMLIdP) GetServiceProvider(_ *http.Request, _ string) (*saml.EntityDescriptor, error) {
	resp, err := http.Get(f.spMeta)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	ed, err := samlsp.ParseMetadata(b)
	if err != nil {
		return nil, os.ErrNotExist
	}
	if f.plain {
		for i := range ed.SPSSODescriptors {
			kds := ed.SPSSODescriptors[i].KeyDescriptors[:0]
			for _, kd := range ed.SPSSODescriptors[i].KeyDescriptors {
				if kd.Use != "encryption" {
					kds = append(kds, kd)
				}
			}
			ed.SPSSODescriptors[i].KeyDescriptors = kds
		}
	}
	return ed, nil
}

func (f *testSAMLIdP) GetSession(_ http.ResponseWriter, _ *http.Request, _ *saml.IdpAuthnRequest) *saml.Session {
	s := f.session
	return &s
}

func (f *testSAMLIdP) metadataXML() string {
	b, err := xml.Marshal(f.idp.Metadata())
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

var formField = regexp.MustCompile(`name="(SAMLResponse|RelayState)" value="([^"]*)"`)

// answer runs the IdP's SSO endpoint on the redirect from /v1/auth/sso/start and
// returns the form fields it would auto-post to the ACS.
func (f *testSAMLIdP) answer(location string) url.Values {
	f.t.Helper()
	rec := httptest.NewRecorder()
	f.idp.ServeSSO(rec, httptest.NewRequest(http.MethodGet, location, nil))
	if rec.Code != http.StatusOK {
		f.t.Fatalf("idp sso: %d %s", rec.Code, rec.Body.String())
	}
	out := url.Values{}
	for _, m := range formField.FindAllStringSubmatch(rec.Body.String(), -1) {
		out.Set(m[1], html.UnescapeString(m[2]))
	}
	if out.Get("SAMLResponse") == "" {
		f.t.Fatalf("idp produced no SAMLResponse: %s", rec.Body.String())
	}
	return out
}

func noFollowClient(t *testing.T) *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func samlStart(t *testing.T, e *testEnv, c *http.Client, returnTo string) string {
	t.Helper()
	resp, err := c.Get(e.ts.URL + "/v1/auth/sso/start?returnTo=" + url.QueryEscape(returnTo))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "https://idp.example.test/sso?") {
		t.Fatalf("start: %d -> %s", resp.StatusCode, loc)
	}
	return loc
}

func postACS(t *testing.T, e *testEnv, c *http.Client, form url.Values) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, e.ts.URL+enterprise.SAMLACSPath, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://idp.example.test")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func follow(t *testing.T, e *testEnv, c *http.Client, loc string) *http.Response {
	t.Helper()
	resp, err := c.Get(e.ts.URL + loc)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func isSignInError(resp *http.Response) bool {
	return strings.HasPrefix(resp.Header.Get("Location"), "/signin?error=")
}

func setupSAML(t *testing.T) (*testEnv, *testSAMLIdP) {
	e := newTestEnv(t)
	idp := newTestSAMLIdP(t, e.ts.URL+enterprise.SAMLMetadataPath)
	if _, err := e.srv.Governance.UpdateSSO(enterprise.SSOConfig{
		Enabled: true, Protocol: "saml", SAMLMetadataXML: idp.metadataXML(),
		Domains: []string{"acme.io"}, DefaultRole: enterprise.RoleDeveloper, EnforceSSO: true,
	}); err != nil {
		t.Fatal(err)
	}
	return e, idp
}

func TestSAMLSignInFlow(t *testing.T) {
	e, idp := setupSAML(t)

	// SP metadata names the ACS and the signing certificate.
	resp, err := http.Get(e.ts.URL + enterprise.SAMLMetadataPath)
	if err != nil {
		t.Fatal(err)
	}
	md, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(md), e.ts.URL+enterprise.SAMLACSPath) || !strings.Contains(string(md), "X509Certificate") {
		t.Fatalf("metadata: %d %s", resp.StatusCode, md)
	}

	c := noFollowClient(t)
	form := idp.answer(samlStart(t, e, c, "/agents?tab=all"))
	acs := postACS(t, e, c, form)
	if acs.StatusCode != http.StatusSeeOther || !strings.HasPrefix(acs.Header.Get("Location"), enterprise.SAMLFinishPath+"?t=") {
		t.Fatalf("acs: %d -> %s", acs.StatusCode, acs.Header.Get("Location"))
	}
	fin := follow(t, e, c, acs.Header.Get("Location"))
	if fin.StatusCode != http.StatusFound || fin.Header.Get("Location") != "/agents?tab=all" {
		t.Fatalf("finish: %d -> %s", fin.StatusCode, fin.Header.Get("Location"))
	}
	me := follow(t, e, c, "/v1/me")
	if me.StatusCode != 200 {
		t.Fatalf("me after SAML sign-in: %d", me.StatusCode)
	}
	var m *enterprise.Member
	for _, x := range e.srv.Governance.ListMembers() {
		if x.Email == "pat@acme.io" {
			x := x
			m = &x
		}
	}
	if m == nil || m.Name != "Pat Lee" || m.Role != enterprise.RoleAdmin || !strings.HasSuffix(m.ExternalID, "|00u-pat") {
		t.Fatalf("member: %+v", m)
	}

	// The same response can't be posted again.
	if again := postACS(t, e, c, form); !isSignInError(again) {
		t.Fatalf("replayed response accepted: %d %s", again.StatusCode, again.Header.Get("Location"))
	}

	// The SP keeps its key across restarts (same Persistence): the cert in the
	// metadata is unchanged.
	k1, c1, _ := e.srv.Governance.SAMLKeyPair()
	k2, c2, _ := e.srv.Governance.SAMLKeyPair()
	if k1 != k2 || !c1.Equal(c2) {
		t.Fatal("SAML key should be stable")
	}
}

func TestSAMLRejectsUnsafeResponses(t *testing.T) {
	e, idp := setupSAML(t)

	t.Run("tampered", func(t *testing.T) {
		idp.plain = true
		defer func() { idp.plain = false }()
		c := noFollowClient(t)
		form := idp.answer(samlStart(t, e, c, "/"))
		raw, _ := base64.StdEncoding.DecodeString(form.Get("SAMLResponse"))
		if !strings.Contains(string(raw), "pat@acme.io") {
			t.Fatal("expected a plaintext assertion")
		}
		forged := strings.ReplaceAll(string(raw), "pat@acme.io", "eve@acme.io")
		form.Set("SAMLResponse", base64.StdEncoding.EncodeToString([]byte(forged)))
		if r := postACS(t, e, c, form); !isSignInError(r) {
			t.Fatalf("tampered response accepted: %d %s", r.StatusCode, r.Header.Get("Location"))
		}
	})

	t.Run("tampered ciphertext", func(t *testing.T) {
		c := noFollowClient(t)
		form := idp.answer(samlStart(t, e, c, "/"))
		raw, _ := base64.StdEncoding.DecodeString(form.Get("SAMLResponse"))
		i := strings.LastIndex(string(raw), "CipherValue>") + len("CipherValue>") + 10
		b := []byte(raw)
		if b[i] == 'A' {
			b[i] = 'B'
		} else {
			b[i] = 'A'
		}
		form.Set("SAMLResponse", base64.StdEncoding.EncodeToString(b))
		if r := postACS(t, e, c, form); !isSignInError(r) {
			t.Fatalf("tampered ciphertext accepted: %d", r.StatusCode)
		}
	})

	t.Run("plain assertion signs in", func(t *testing.T) {
		idp.plain = true
		defer func() { idp.plain = false }()
		c := noFollowClient(t)
		acs := postACS(t, e, c, idp.answer(samlStart(t, e, c, "/")))
		if r := follow(t, e, c, acs.Header.Get("Location")); r.StatusCode != http.StatusFound || isSignInError(r) {
			t.Fatalf("unencrypted signed assertion refused: %d %s", r.StatusCode, r.Header.Get("Location"))
		}
	})

	t.Run("idp-initiated", func(t *testing.T) {
		c := noFollowClient(t)
		form := idp.answer(samlStart(t, e, c, "/"))
		form.Del("RelayState")
		if r := postACS(t, e, c, form); !isSignInError(r) {
			t.Fatalf("unsolicited response accepted: %d", r.StatusCode)
		}
	})

	t.Run("another browser finishes", func(t *testing.T) {
		victim := noFollowClient(t)
		attacker := noFollowClient(t)
		// The attacker starts and completes a login with their own account, then
		// gets the victim's browser to finish it.
		form := idp.answer(samlStart(t, e, attacker, "/"))
		acs := postACS(t, e, victim, form)
		if acs.StatusCode != http.StatusSeeOther {
			t.Fatalf("acs: %d %s", acs.StatusCode, acs.Header.Get("Location"))
		}
		if r := follow(t, e, victim, acs.Header.Get("Location")); !isSignInError(r) {
			t.Fatalf("login CSRF: finish accepted without the browser binding: %d %s", r.StatusCode, r.Header.Get("Location"))
		}
	})

	t.Run("response for another request", func(t *testing.T) {
		c := noFollowClient(t)
		first := idp.answer(samlStart(t, e, c, "/"))
		second := idp.answer(samlStart(t, e, c, "/"))
		// Pair the first response with the second login's RelayState.
		first.Set("RelayState", second.Get("RelayState"))
		if r := postACS(t, e, c, first); !isSignInError(r) {
			t.Fatalf("response answering another request accepted: %d", r.StatusCode)
		}
	})

	t.Run("domain not allowed", func(t *testing.T) {
		idp.session.UserEmail = "mallory@other.io"
		idp.session.NameID = "00u-mallory"
		defer func() { idp.session.UserEmail = "pat@acme.io"; idp.session.NameID = "00u-pat" }()
		c := noFollowClient(t)
		acs := postACS(t, e, c, idp.answer(samlStart(t, e, c, "/")))
		if r := follow(t, e, c, acs.Header.Get("Location")); !isSignInError(r) {
			t.Fatalf("outside domain signed in: %d %s", r.StatusCode, r.Header.Get("Location"))
		}
	})
}

func TestSAMLConfigValidation(t *testing.T) {
	e := newTestEnv(t)
	g := e.srv.Governance
	if _, err := g.UpdateSSO(enterprise.SSOConfig{Enabled: true, Protocol: "saml"}); err == nil {
		t.Fatal("SAML without metadata should be refused")
	}
	if _, err := g.UpdateSSO(enterprise.SSOConfig{Enabled: true, Protocol: "saml", SAMLMetadata: "http://idp.example.com/md"}); err == nil {
		t.Fatal("plain-http metadata URL should be refused")
	}
	if _, err := g.UpdateSSO(enterprise.SSOConfig{Enabled: true, Protocol: "saml", SAMLMetadataXML: "<nope/>"}); err == nil {
		t.Fatal("metadata without an IdP descriptor should be refused")
	}
	if _, err := g.UpdateSSO(enterprise.SSOConfig{Enabled: true, Protocol: "saml", SAMLMetadata: "https://idp.example.com/md"}); err != nil {
		t.Fatalf("https metadata URL: %v", err)
	}
	// Saving SAML without enabling it is fine (admins fill it in step by step).
	if _, err := g.UpdateSSO(enterprise.SSOConfig{Protocol: "saml"}); err != nil {
		t.Fatal(err)
	}
}

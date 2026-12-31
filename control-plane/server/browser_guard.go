package server

import (
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// withLocalBrowserGuard keeps other websites out while authentication is off.
//
// In that mode a request without a credential acts as the local admin, so the only
// thing between a web page the developer happens to open and the API is the
// browser. CORS answers "*" (embeds need it), and DNS rebinding makes a hostile
// page same-origin, so requests that would act as the local admin must:
//
//   - name a Host that a public DNS name can't take (see trustedHost), and
//   - come from this server's own pages, a loopback origin or an allowed origin.
//
// Requests with a valid API key, session or end-user token are not affected, and
// neither are clients that aren't browsers, as long as they use a trusted Host.
func (s *Server) withLocalBrowserGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/v1/healthz" || isTriggerEvent(r) || !s.actsAsLocalAdmin(r) {
			next.ServeHTTP(w, r)
			return
		}
		if !s.trustedHost(r.Host) {
			writeErr(w, http.StatusForbidden, "host not allowed while authentication is off: add its origin to YAAF_ALLOWED_ORIGINS or set YAAF_ENFORCE_AUTH=1")
			return
		}
		// The SAML IdP posts here cross-site; Finish checks the browser binding.
		if !enterprise.IsSAMLACSPath(r.URL.Path) && !s.trustedOrigin(r) {
			writeErr(w, http.StatusForbidden, "cross-site request refused while authentication is off: add the origin to YAAF_ALLOWED_ORIGINS or set YAAF_ENFORCE_AUTH=1")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// actsAsLocalAdmin reports whether r carries no valid credential and would be
// treated as the local admin because authentication is off.
func (s *Server) actsAsLocalAdmin(r *http.Request) bool {
	if _, method, ok := s.Governance.AuthenticateMethod(r); !ok || method != enterprise.AuthMethodLocal {
		return false
	}
	if tok := endUserToken(r, true); tok != "" {
		if _, ok := s.VerifyEndUserJWT(tok); ok {
			return false
		}
	}
	return true
}

// trustedHost reports whether a Host header can't belong to a DNS rebinding
// attack: an IP address, a name public DNS doesn't serve, or a configured origin.
func (s *Server) trustedHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if host == "" {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	// Single-label names: localhost, and service names on a container network.
	if !strings.Contains(host, ".") {
		return true
	}
	for _, suffix := range []string{".localhost", ".internal", ".svc", ".cluster.local"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	for _, o := range s.AllowedOrigins {
		if u, err := url.Parse(o); err == nil && strings.EqualFold(u.Hostname(), host) {
			return true
		}
	}
	return false
}

// trustedOrigin reports whether the page that sent r may use the API as the
// local admin. The caller has already checked r.Host.
func (s *Server) trustedOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		// Not a browser, a same-origin read, a navigation (OAuth callbacks), or a
		// cross-site subresource such as <img>, which browsers label.
		return r.Header.Get("Sec-Fetch-Site") != "cross-site" || r.Header.Get("Sec-Fetch-Mode") == "navigate"
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" { // includes "null"
		return false
	}
	// Compare hosts, not schemes: a proxy in front may terminate TLS.
	own, err := url.Parse(s.requestOrigin(r))
	if err == nil && strings.EqualFold(u.Host, own.Host) {
		return true
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	if ip, err := netip.ParseAddr(host); err == nil && ip.IsLoopback() {
		return true
	}
	for _, o := range s.AllowedOrigins {
		if a, err := url.Parse(o); err == nil && strings.EqualFold(a.Scheme, u.Scheme) && strings.EqualFold(a.Host, u.Host) {
			return true
		}
	}
	return false
}
